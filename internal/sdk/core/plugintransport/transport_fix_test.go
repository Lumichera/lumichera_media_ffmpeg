package plugintransport

import (
	"context"
	"errors"
	"io"
	"net"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	commonv1 "lumichera_media_ffmpeg/internal/sdk/proto/plugin/common/v1"
	storagev1 "lumichera_media_ffmpeg/internal/sdk/proto/plugin/storage/v1"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

type noopCallbackHandler struct{}

func (noopCallbackHandler) PersistToken(context.Context, Identity, *storagev1.PersistTokenRequest) (*storagev1.PersistTokenResponse, error) {
	return &storagev1.PersistTokenResponse{}, nil
}

func (noopCallbackHandler) VerifyCallback(context.Context, Identity, *storagev1.VerifyCallbackRequest) (*storagev1.VerifyCallbackResponse, error) {
	return &storagev1.VerifyCallbackResponse{Verified: true}, nil
}

func TestRotationSchedulerBackoffDoesNotStarveSessions(t *testing.T) {
	cb, err := NewCallbackServer(noopCallbackHandler{})
	if err != nil {
		t.Fatalf("NewCallbackServer: %v", err)
	}
	// 故意关闭 cb 让服务端轮换失败。
	cb.Stop()

	now := time.Now()
	var dueChecks atomic.Int32
	sched := NewSessionRotationScheduler(RotationSchedulerConfig{
		Now:            func() time.Time { return now },
		CallbackServer: cb,
		BackoffMax:     5 * time.Minute,
		ServerRotationDue: func(*CallbackServer, time.Time) bool {
			dueChecks.Add(1)
			return true
		},
	})

	// 登记一个会话，通过检查 session backoff 写入验证 tick 确实推进到了会话轮换循环。
	expiredAuth, err := NewAuthority(1, time.Second)
	if err != nil {
		t.Fatalf("NewAuthority: %v", err)
	}
	leaf, err := expiredAuth.IssueLeaf(PluginServerIdentity("p1", "s1"), time.Second)
	if err != nil {
		t.Fatalf("IssueLeaf: %v", err)
	}
	sess := &ManagedSession{
		Request:    SessionRequest{PluginID: "p1"},
		sessionID:  "s1",
		root:       expiredAuth,
		serverLeaf: leaf,
		clientLeaf: leaf,
	}
	sched.RegisterSession(sess)

	// 第一次 tick：服务端轮换失败并进入 5 分钟退避，但不能 return，必须继续检查会话。
	sched.tick(context.Background())
	if got := dueChecks.Load(); got != 1 {
		t.Fatalf("first tick dueChecks = %d, want 1", got)
	}
	sched.mu.RLock()
	retryAt := sched.serverRetryAt
	sessBackoff := sched.backoff["s1"]
	sched.mu.RUnlock()
	if retryAt.IsZero() {
		t.Fatal("expected serverRetryAt to be set after failed server rotation")
	}
	if sessBackoff.IsZero() {
		t.Fatal("expected session rotation loop to run even when callback server rotation failed")
	}

	// 退避期内再次 tick：不应再次尝试服务端轮换。
	now = now.Add(time.Minute)
	sched.tick(context.Background())
	if got := dueChecks.Load(); got != 1 {
		t.Fatalf("during backoff dueChecks = %d, want 1 (must skip server rotation)", got)
	}

	// 退避期过后再次 tick：允许重新尝试服务端轮换。
	now = now.Add(5 * time.Minute)
	sched.tick(context.Background())
	if got := dueChecks.Load(); got != 2 {
		t.Fatalf("after backoff dueChecks = %d, want 2", got)
	}
}

func TestAcquireCallbackConnReleaseIsIdempotent(t *testing.T) {
	cb, err := NewCallbackServer(noopCallbackHandler{})
	if err != nil {
		t.Fatalf("NewCallbackServer: %v", err)
	}
	if err := cb.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer cb.Stop()

	root, err := NewAuthority(1, DefaultRootTTL)
	if err != nil {
		t.Fatalf("NewAuthority: %v", err)
	}
	serverLeaf, err := root.IssueLeaf(PluginServerIdentity("p1", "s1"), DefaultLeafTTL)
	if err != nil {
		t.Fatalf("IssueLeaf: %v", err)
	}
	cbRoot, err := NewCallbackClientRoot("p1", "s1", 1)
	if err != nil {
		t.Fatalf("NewCallbackClientRoot: %v", err)
	}

	ss, err := NewServerSession(ServerSessionConfig{
		PluginID:  "p1",
		SessionID: "s1",
	}, &commonv1.BootstrapInit{
		TransportVersion:         1,
		ServerCredential:         serverLeaf.Material(root.RootPEM()),
		SessionToken:             "tok",
		CallbackClientCredential: cbRoot.Leaf().Material(cbRoot.RootPEM()),
		CallbackEndpoint:         cb.CallbackEndpointFor(),
	})
	if err != nil {
		t.Fatalf("NewServerSession: %v", err)
	}
	defer ss.Close()

	_, rel1, err := ss.AcquireCallbackConn()
	if err != nil {
		t.Fatalf("AcquireCallbackConn 1: %v", err)
	}
	_, rel2, err := ss.AcquireCallbackConn()
	if err != nil {
		t.Fatalf("AcquireCallbackConn 2: %v", err)
	}

	// 重复调用 rel1 两次不得把 rel2 的引用计数也减掉。
	rel1()
	rel1()

	ss.callbackCliMu.Lock()
	refs := ss.callbackEntry.refs
	ss.callbackCliMu.Unlock()
	if refs != 1 {
		t.Fatalf("refs after double release of first handle = %d, want 1", refs)
	}
	rel2()
}

func TestStopVerifyListenerDoesNotHoldSessionLockDuringStalledHandshake(t *testing.T) {
	root, err := NewAuthority(1, DefaultRootTTL)
	if err != nil {
		t.Fatalf("NewAuthority: %v", err)
	}
	serverLeaf, err := root.IssueLeaf(PluginServerIdentity("p1", "s1"), DefaultLeafTTL)
	if err != nil {
		t.Fatalf("IssueLeaf: %v", err)
	}
	ss, err := NewServerSession(ServerSessionConfig{
		PluginID:  "p1",
		SessionID: "s1",
	}, &commonv1.BootstrapInit{
		TransportVersion: 1,
		ServerCredential: serverLeaf.Material(root.RootPEM()),
		SessionToken:     "tok",
	})
	if err != nil {
		t.Fatalf("NewServerSession: %v", err)
	}
	defer ss.Close()

	rot := &stagedRotation{
		id:         "r1",
		generation: 2,
		leaf:       serverLeaf,
		verifyPool: ss.activeClientPool,
	}
	if err := ss.startVerifyListener(rot); err != nil {
		t.Fatalf("startVerifyListener: %v", err)
	}

	// 建立一条只连 TCP 不做 TLS 握手的慢连接，使 grpc.Server.Stop() 阻塞等待握手结束/超时。
	rawConn, err := net.DialTimeout("tcp", rot.verifyLn.Addr().String(), time.Second)
	if err != nil {
		t.Fatalf("dial verify listener: %v", err)
	}
	defer rawConn.Close()
	time.Sleep(50 * time.Millisecond)

	stopDone := make(chan struct{})
	go func() {
		ss.stopVerifyListener(rot)
		close(stopDone)
	}()

	// 给 stopVerifyListener 一点时间进入 srv.Stop()；若它持着 s.mu 调用 Stop()，
	// 下面获取 s.mu 或调用 Status() 就会被卡住直到连接关闭。
	time.Sleep(50 * time.Millisecond)

	statusDone := make(chan struct{})
	go func() {
		_ = ss.Status()
		close(statusDone)
	}()
	select {
	case <-statusDone:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("ServerSession.Status() blocked while stopVerifyListener was stopping a stalled TLS handshake (s.mu held across Stop)")
	}

	// 主动关闭慢连接，使 stopVerifyListener 快速完成。
	_ = rawConn.Close()
	select {
	case <-stopDone:
	case <-time.After(3 * time.Second):
		t.Fatal("stopVerifyListener did not finish after stalled peer closed")
	}
	if rot.verifySrv != nil || rot.verifyLn != nil {
		t.Fatal("expected verifySrv and verifyLn to be nil after stopVerifyListener")
	}
}

func TestForceCloseAndClosePlanOldConnectionsWithRealConnsRaceFree(t *testing.T) {
	c1, err := grpc.NewClient("passthrough:///127.0.0.1:1", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("NewClient c1: %v", err)
	}
	c2, err := grpc.NewClient("passthrough:///127.0.0.1:1", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		_ = c1.Close()
		t.Fatalf("NewClient c2: %v", err)
	}

	sess := &ManagedSession{
		sessionID: "s-race",
		pendingRotation: &hostRotationPlan{
			id:             "rot-1",
			generation:     2,
			oldConn:        c1,
			oldControlConn: c2,
		},
	}
	plan := sess.pendingRotation
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = sess.ForceClose()
	}()
	go func() {
		defer wg.Done()
		sess.closePlanOldConnections(plan)
	}()
	wg.Wait()

	sess.mu.RLock()
	oldConn, oldCtrl := plan.oldConn, plan.oldControlConn
	sess.mu.RUnlock()
	if oldConn != nil || oldCtrl != nil {
		t.Fatalf("expected old connections to be cleared, got conn=%v ctrl=%v", oldConn, oldCtrl)
	}
}

type hookDescribeControl struct {
	commonv1.PluginControlServer
	onDescribe func()
}

func (h *hookDescribeControl) Describe(ctx context.Context, req *commonv1.DescribeRequest) (*commonv1.DescribeResponse, error) {
	if h.onDescribe != nil {
		h.onDescribe()
	}
	return h.PluginControlServer.Describe(ctx, req)
}

func TestRotateOnceConcurrentForceCloseClosesNewConnsAndReturnsStopped(t *testing.T) {
	root1, err := NewAuthority(1, DefaultRootTTL)
	if err != nil {
		t.Fatalf("NewAuthority 1: %v", err)
	}
	root2, err := NewAuthority(2, DefaultRootTTL)
	if err != nil {
		t.Fatalf("NewAuthority 2: %v", err)
	}
	serverID := PluginServerIdentity("p1", "s1")
	clientID := HostClientIdentity("p1", "s1")

	serverLeaf2, err := root2.IssueLeafWithGeneration(serverID, DefaultLeafTTL, 2)
	if err != nil {
		t.Fatalf("IssueLeaf server 2: %v", err)
	}
	clientLeaf2, err := root2.IssueLeafWithGeneration(clientID, DefaultLeafTTL, 2)
	if err != nil {
		t.Fatalf("IssueLeaf client 2: %v", err)
	}

	// 启动一个已处于 generation=2 ACTIVE 状态的模拟插件服务端。
	ss, err := NewServerSession(ServerSessionConfig{
		PluginID:  "p1",
		SessionID: "s1",
	}, &commonv1.BootstrapInit{
		TransportVersion: 1,
		ServerCredential: serverLeaf2.Material(root2.RootPEM()),
		SessionToken:     "tok",
	})
	if err != nil {
		t.Fatalf("NewServerSession: %v", err)
	}
	defer ss.Close()
	ss.mu.Lock()
	ss.rotations["rot-1"] = &stagedRotation{
		id:         "rot-1",
		generation: 2,
		phase:      commonv1.RotationPhase_ROTATION_PHASE_ACTIVE,
	}
	ss.mu.Unlock()

	tlsCfg, err := ss.TLSConfig()
	if err != nil {
		t.Fatalf("TLSConfig: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}

	var sess *ManagedSession
	var forceOnce sync.Once
	gs := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(tlsCfg)),
		grpc.UnaryInterceptor(UnarySessionAuth(ss)),
	)
	commonv1.RegisterPluginControlServer(gs, &hookDescribeControl{
		PluginControlServer: ss.ControlService(),
		onDescribe: func() {
			// 在 dialRotatedConnections 拨通新控制连接并核验 Describe 时并发触发 ForceClose。
			forceOnce.Do(func() {
				_ = sess.ForceClose()
			})
		},
	})
	go func() { _ = gs.Serve(ln) }()
	defer gs.Stop()

	initialCtrl, err := DialPlugin(HostDialOptions{
		Address:        ln.Addr().String(),
		ClientLeaf:     clientLeaf2,
		ServerRootsPEM: root2.RootPEM(),
		ServerIdentity: serverID,
		SessionToken:   "tok",
	})
	if err != nil {
		t.Fatalf("DialPlugin initial: %v", err)
	}

	sess = &ManagedSession{
		Request:    SessionRequest{PluginID: "p1"},
		sessionID:  "s1",
		address:    ln.Addr().String(),
		token:      "tok",
		root:       root1,
		serverID:   serverID,
		clientID:   clientID,
		controlConn: initialCtrl,
		control:    commonv1.NewPluginControlClient(initialCtrl),
		pendingRotation: &hostRotationPlan{
			id:            "rot-1",
			generation:    2,
			newRoot:       root2,
			newServerLeaf: serverLeaf2,
			newClientLeaf: clientLeaf2,
			phase:         hostRotationActivateSent,
		},
	}

	err = sess.RotateOnce(context.Background())
	if !errors.Is(err, ErrSessionStopped) {
		t.Fatalf("RotateOnce during concurrent ForceClose = %v, want ErrSessionStopped", err)
	}

	sess.mu.RLock()
	gotConn := sess.conn
	gotCtrl := sess.controlConn
	sess.mu.RUnlock()
	if gotConn != nil || gotCtrl != nil {
		t.Fatalf("closed session must not retain rotated connections: conn=%v ctrl=%v", gotConn, gotCtrl)
	}
}

func TestCallbackServerStopVerifyListenerConcurrentRaceFree(t *testing.T) {
	cb, err := NewCallbackServer(noopCallbackHandler{})
	if err != nil {
		t.Fatalf("NewCallbackServer: %v", err)
	}
	defer cb.Stop()

	newRoot, err := NewAuthorityForIdentity(2, DefaultRootTTL, pkixNameCallbackServer())
	if err != nil {
		t.Fatalf("NewAuthorityForIdentity: %v", err)
	}
	newLeaf, err := newRoot.IssueLeafWithGeneration(cb.ServerIdentity(), DefaultLeafTTL, 2)
	if err != nil {
		t.Fatalf("IssueLeaf: %v", err)
	}
	rot := &callbackServerRotation{
		id:         "cb-rot-1",
		generation: 2,
		newRoot:    newRoot,
		newLeaf:    newLeaf,
	}
	if err := cb.startServerVerifyListener(rot); err != nil {
		t.Fatalf("startServerVerifyListener: %v", err)
	}

	rawConn, err := net.DialTimeout("tcp", rot.verifyAddr, time.Second)
	if err != nil {
		t.Fatalf("dial verify listener: %v", err)
	}
	defer rawConn.Close()
	time.Sleep(50 * time.Millisecond)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		cb.stopServerVerifyListener(rot)
	}()
	go func() {
		defer wg.Done()
		cb.stopServerVerifyListener(rot)
	}()

	// 验证 stopServerVerifyListener 不在持 c.mu 锁时阻塞于 Stop()。
	time.Sleep(50 * time.Millisecond)
	addrDone := make(chan struct{})
	go func() {
		_ = cb.Address()
		close(addrDone)
	}()
	select {
	case <-addrDone:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("CallbackServer.Address() blocked while stopServerVerifyListener was running")
	}

	_ = rawConn.Close()
	wg.Wait()
}

func TestCallbackServerStartStoppedConcurrentlyResetsStarting(t *testing.T) {
	for i := 0; i < 10; i++ {
		cb, err := NewCallbackServer(noopCallbackHandler{})
		if err != nil {
			t.Fatalf("NewCallbackServer: %v", err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = cb.Start()
		}()
		go func() {
			defer wg.Done()
			cb.Stop()
		}()
		wg.Wait()

		cb.mu.RLock()
		starting := cb.starting
		closed := cb.closed
		cb.mu.RUnlock()
		if starting {
			t.Fatalf("iteration %d: starting must be false after Start/Stop race", i)
		}
		if !closed {
			t.Fatalf("iteration %d: closed must be true after Stop", i)
		}
		if err := cb.Start(); err == nil || !strings.Contains(err.Error(), "already stopped") {
			t.Fatalf("iteration %d: Start after Stop = %v, want already stopped", i, err)
		}
	}
}

type blockingPipeWriter struct {
	started chan struct{}
	once    sync.Once
	unblock chan struct{}
}

func (w *blockingPipeWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.unblock
	return 0, io.ErrClosedPipe
}

func (w *blockingPipeWriter) Close() error {
	return nil
}

type unblockJob struct {
	unblockOnce sync.Once
	unblock     chan struct{}
}

func (j *unblockJob) Prepare(*exec.Cmd)      {}
func (j *unblockJob) Assign(*exec.Cmd) error { return nil }
func (j *unblockJob) Terminate() error {
	j.unblockOnce.Do(func() { close(j.unblock) })
	return nil
}
func (j *unblockJob) Close() error { return nil }

func TestManagedProcessTerminateUnblocksBlockedSendWithoutDeadlock(t *testing.T) {
	unblock := make(chan struct{})
	bw := &blockingPipeWriter{
		started: make(chan struct{}),
		unblock: unblock,
	}
	p := &ManagedProcess{
		Job:      &unblockJob{unblock: unblock},
		writer:   NewBootstrapWriter(bw),
		waitDone: make(chan struct{}),
	}

	sendErrCh := make(chan error, 1)
	go func() {
		sendErrCh <- p.SendBootstrap(context.Background(), &commonv1.BootstrapEnvelope{
			Version:   BootstrapVersion,
			Action:    commonv1.BootstrapAction_BOOTSTRAP_ACTION_ROTATE_ABORT,
			SessionId: "s1",
			PluginId:  "p1",
			Rotation:  &commonv1.RotationDirective{RotationId: "r1"},
		})
	}()

	// 等待 SendBootstrap 持有 writer.mu 并阻塞在底层 Write 中。
	<-bw.started

	termDone := make(chan error, 1)
	go func() {
		termDone <- p.Terminate()
	}()

	select {
	case err := <-termDone:
		if err != nil {
			t.Fatalf("Terminate returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(unblock)
		t.Fatal("Terminate deadlocked waiting on blocked BootstrapWriter.Close before Job.Terminate")
	}

	if err := <-sendErrCh; err == nil {
		t.Fatal("expected blocked SendBootstrap to fail after pipe broke")
	}
}

type orderSpyJob struct {
	mu     sync.Mutex
	events []string
}

func (j *orderSpyJob) Prepare(*exec.Cmd)      {}
func (j *orderSpyJob) Assign(*exec.Cmd) error { return nil }
func (j *orderSpyJob) Terminate() error       { return nil }
func (j *orderSpyJob) Close() error           { return nil }
func (j *orderSpyJob) WaitBeforeReap() {
	j.mu.Lock()
	j.events = append(j.events, "wait_before_reap")
	j.mu.Unlock()
}
func (j *orderSpyJob) MarkReaped() {
	j.mu.Lock()
	j.events = append(j.events, "mark_reaped")
	j.mu.Unlock()
}

func TestManagedProcessWaitInvokesPreReapAndMarkReapedInOrder(t *testing.T) {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd.exe", "/c", "exit", "0")
	} else {
		cmd = exec.Command("sh", "-c", "exit 0")
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	spy := &orderSpyJob{}
	p := &ManagedProcess{
		Cmd:      cmd,
		Job:      spy,
		waitDone: make(chan struct{}),
	}
	if err := p.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	spy.mu.Lock()
	defer spy.mu.Unlock()
	if len(spy.events) != 2 || spy.events[0] != "wait_before_reap" || spy.events[1] != "mark_reaped" {
		t.Fatalf("unexpected Wait hook order: %v, want [wait_before_reap mark_reaped]", spy.events)
	}
}
