package media

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"lumichera_media_ffmpeg/internal/sdk/core/plugintransport"
	commonv1 "lumichera_media_ffmpeg/internal/sdk/proto/plugin/common/v1"
	gpuv1 "lumichera_media_ffmpeg/internal/sdk/proto/plugin/gpu/v1"
	mediav1 "lumichera_media_ffmpeg/internal/sdk/proto/plugin/media/v1"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

const bootstrapFrameTimeout = 30 * time.Second

// ManagedPluginConfig 配置独立托管媒体插件进程的启动参数。
type ManagedPluginConfig struct {
	PluginID string
	Version  string
}

type sessionCallbackProvider struct {
	session *plugintransport.ServerSession
}

func (p *sessionCallbackProvider) MediaSourceClient() (mediav1.MediaSourceClient, func(), error) {
	conn, release, err := p.session.AcquireCallbackConn()
	if err != nil {
		return nil, nil, err
	}
	return mediav1.NewMediaSourceClient(conn), release, nil
}

func (p *sessionCallbackProvider) HostGPUClient() (gpuv1.HostGPUClient, func(), error) {
	conn, release, err := p.session.AcquireCallbackConn()
	if err != nil {
		return nil, nil, err
	}
	return gpuv1.NewHostGPUClient(conn), release, nil
}

// RunManagedPlugin 是托管媒体处理插件的进程主入口，支持 --check 预检与 --port / --bootstrap-stdin 运行模式。
func RunManagedPlugin(cfg ManagedPluginConfig) int {
	fs := flag.NewFlagSet(cfg.PluginID, flag.ContinueOnError)
	port := fs.String("port", "", "loopback listen port")
	bootstrapStdin := fs.Bool("bootstrap-stdin", false, "read bootstrap frame from stdin")
	check := fs.Bool("check", false, "run preflight self-check and exit")
	if err := fs.Parse(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "%s: parse flags: %v\n", cfg.PluginID, err)
		return 2
	}

	if *check {
		if strings.TrimSpace(cfg.PluginID) == "" {
			fmt.Fprintf(os.Stderr, "media plugin: invalid plugin_id\n")
			return 1
		}
		fmt.Printf("ok plugin=%s version=%s media_protocol=%s transport=grpc/1/mtls\n",
			cfg.PluginID, cfg.Version, MediaProtocolVersion)
		return 0
	}

	p := strings.TrimSpace(*port)
	if p == "" {
		fmt.Fprintf(os.Stderr, "%s: --port is required\n", cfg.PluginID)
		return 2
	}
	if !*bootstrapStdin {
		fmt.Fprintf(os.Stderr, "%s: --bootstrap-stdin is required\n", cfg.PluginID)
		return 2
	}

	initEnv, err := readInitialBootstrapFrame(cfg.PluginID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: read bootstrap frame: %v\n", cfg.PluginID, err)
		return 1
	}

	shutdownCh := make(chan bool, 1)
	markNotServing := func() {}
	requestShutdown := func(force bool) {
		select {
		case shutdownCh <- force:
		default:
		}
	}

	session, err := plugintransport.NewServerSession(plugintransport.ServerSessionConfig{
		PluginID:        cfg.PluginID,
		SessionID:       initEnv.GetSessionId(),
		PluginType:      "MediaProcessing",
		PackageVersion:  cfg.Version,
		ProtocolVersion: "1",
		Services: []string{
			"lumichera.plugin.media.v1.MediaProcessor",
			"lumichera.plugin.common.v1.PluginControl",
			"grpc.health.v1.Health",
		},
		TransportProtocol: "grpc",
		TransportVersion:  "1",
		TransportSecurity: "mtls",
		InitSequence:      initEnv.GetSequence(),
		OnShutdown: func(force bool) {
			markNotServing()
			requestShutdown(force)
		},
	}, initEnv.GetInit())
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: initialize session: %v\n", cfg.PluginID, err)
		return 1
	}
	defer session.Close()

	tlsCfg, err := session.TLSConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: build tls config: %v\n", cfg.PluginID, err)
		return 1
	}

	opts := []grpc.ServerOption{
		grpc.Creds(credentials.NewTLS(tlsCfg)),
		grpc.MaxRecvMsgSize(plugintransport.MaxMessageSize),
		grpc.MaxSendMsgSize(plugintransport.MaxMessageSize),
		grpc.ChainUnaryInterceptor(recoverUnaryInterceptor, plugintransport.UnarySessionAuth(session)),
		grpc.ChainStreamInterceptor(recoverStreamInterceptor, plugintransport.StreamSessionAuth(session)),
	}
	opts = append(opts, plugintransport.ServerKeepaliveOptions()...)

	gs := grpc.NewServer(opts...)
	healthSrv := health.NewServer()
	healthSrv.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	healthSrv.SetServingStatus("lumichera.plugin.media.v1.MediaProcessor", healthpb.HealthCheckResponse_SERVING)

	mediaSrv := NewMediaServer(cfg.PluginID, cfg.Version, &sessionCallbackProvider{session: session})
	mediav1.RegisterMediaProcessorServer(gs, mediaSrv)
	commonv1.RegisterPluginControlServer(gs, session.ControlService())
	healthpb.RegisterHealthServer(gs, healthSrv)

	markNotServing = func() {
		healthSrv.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
		healthSrv.SetServingStatus("lumichera.plugin.media.v1.MediaProcessor", healthpb.HealthCheckResponse_NOT_SERVING)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:"+p)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: listen 127.0.0.1:%s failed: %v\n", cfg.PluginID, p, err)
		return 1
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	serveErr := make(chan error, 1)
	go func() {
		err := gs.Serve(ln)
		if err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			serveErr <- err
			return
		}
		serveErr <- nil
	}()

	go applyBootstrapFrames(session, requestShutdown)

	log.Printf("%s v%s serving media grpc on %s", cfg.PluginID, cfg.Version, ln.Addr().String())

	select {
	case err := <-serveErr:
		if err != nil {
			log.Printf("%s serve error: %v", cfg.PluginID, err)
			return 1
		}
		return 0
	case force := <-shutdownCh:
		markNotServing()
		if force {
			stopBounded(gs, 200*time.Millisecond)
			<-serveErr
			return 0
		}
	case <-sigCh:
	}

	markNotServing()
	stopBounded(gs, 5*time.Second)
	<-serveErr
	return 0
}

func recoverUnaryInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("grpc unary panic in %s: %v\n%s", info.FullMethod, r, debug.Stack())
			err = status.Errorf(codes.Internal, "internal panic: %v", r)
		}
	}()
	return handler(ctx, req)
}

func recoverStreamInterceptor(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("grpc stream panic in %s: %v\n%s", info.FullMethod, r, debug.Stack())
			err = status.Errorf(codes.Internal, "internal panic: %v", r)
		}
	}()
	return handler(srv, ss)
}

func stopBounded(gs *grpc.Server, grace time.Duration) {
	done := make(chan struct{})
	go func() {
		gs.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(grace):
		gs.Stop()
		<-done
	}
}

func readInitialBootstrapFrame(pluginID string) (*commonv1.BootstrapEnvelope, error) {
	type result struct {
		env *commonv1.BootstrapEnvelope
		err error
	}
	done := make(chan result, 1)
	go func() {
		env, err := plugintransport.ReadBootstrapFrame(os.Stdin)
		done <- result{env: env, err: err}
	}()
	select {
	case res := <-done:
		if res.err != nil {
			return nil, res.err
		}
		env := res.env
		if env.GetAction() != commonv1.BootstrapAction_BOOTSTRAP_ACTION_INIT {
			return nil, fmt.Errorf("%w: first frame must be init", plugintransport.ErrInvalidEnvelope)
		}
		if env.GetPluginId() != pluginID {
			return nil, fmt.Errorf("%w: plugin_id %q does not match %q", plugintransport.ErrIdentityMismatch, env.GetPluginId(), pluginID)
		}
		if strings.TrimSpace(env.GetSessionId()) == "" {
			return nil, fmt.Errorf("%w: session_id is required", plugintransport.ErrInvalidEnvelope)
		}
		return env, nil
	case <-time.After(bootstrapFrameTimeout):
		return nil, fmt.Errorf("timed out after %s waiting for bootstrap frame", bootstrapFrameTimeout)
	}
}

func applyBootstrapFrames(session *plugintransport.ServerSession, requestShutdown func(force bool)) {
	for {
		env, err := plugintransport.ReadBootstrapFrame(os.Stdin)
		if err != nil {
			if !errors.Is(err, plugintransport.ErrFrameTruncated) {
				log.Printf("%s: bootstrap pipe failure: %v", session.PluginID(), err)
			}
			requestShutdown(false)
			return
		}
		if err := session.ApplyEnvelope(env); err != nil {
			log.Printf("%s: apply bootstrap action %s failed: %v", session.PluginID(), env.GetAction(), err)
			continue
		}
		verifyCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		switch env.GetAction() {
		case commonv1.BootstrapAction_BOOTSTRAP_ACTION_ROTATE_PREPARE:
			if err := session.PerformStagedCallbackVerification(verifyCtx, env.GetRotation().GetRotationId()); err != nil {
				log.Printf("%s: staged callback rotation verify failed: %v", session.PluginID(), err)
			}
		case commonv1.BootstrapAction_BOOTSTRAP_ACTION_UPDATE_CALLBACK_TRUST:
			upd := env.GetCallbackTrust()
			if upd != nil && (upd.GetPhase() == commonv1.CallbackTrustPhase_CALLBACK_TRUST_PHASE_PREPARE ||
				upd.GetPhase() == commonv1.CallbackTrustPhase_CALLBACK_TRUST_PHASE_ACTIVATE) {
				if err := session.PerformCallbackTrustVerification(verifyCtx, upd.GetRotationId(), upd.GetGeneration()); err != nil {
					log.Printf("%s: callback trust verify failed: %v", session.PluginID(), err)
				}
			}
		}
		cancel()
	}
}
