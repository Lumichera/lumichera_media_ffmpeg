package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"lumichera_media_ffmpeg/internal/ffmpeg/wrapper"
	mediav1 "lumichera_media_ffmpeg/internal/sdk/proto/plugin/media/v1"
)

const (
	defaultReadChunkBytes = 256 * 1024
	defaultFFmpegBufSize  = 64 * 1024
	streamChunkBytes      = 64 * 1024

	// FFmpeg avio.h 中定义的特殊 whence 标志。
	avSeekSize  = 0x10000
	avSeekForce = 0x20000
)

// RemoteSourceReader 通过反向 mTLS MediaSource.ReadAt 为 FFmpeg 自定义 IO 提供可 Seek 的受限源读取器。
type RemoteSourceReader struct {
	ctx        context.Context
	client     mediav1.MediaSourceClient
	handle     string
	totalSize  int64
	maxChunk   int64
	formatName string

	mu       sync.Mutex
	pos      int64
	bufStart int64
	buf      []byte
	closed   bool
}

var _ wrapper.IOHandler = (*RemoteSourceReader)(nil)

// NewRemoteSourceReader 根据宿主下发的 SourceDescriptor 构造远程源读取器。
func NewRemoteSourceReader(ctx context.Context, client mediav1.MediaSourceClient, desc *mediav1.SourceDescriptor) (*RemoteSourceReader, error) {
	if client == nil {
		return nil, errors.New("media source client is nil")
	}
	if desc == nil || desc.GetSourceHandle() == "" {
		return nil, errors.New("source descriptor handle is empty")
	}
	maxChunk := desc.GetMaxReadChunkBytes()
	if maxChunk <= 0 || maxChunk > defaultReadChunkBytes {
		maxChunk = defaultReadChunkBytes
	}
	return &RemoteSourceReader{
		ctx:       ctx,
		client:    client,
		handle:    desc.GetSourceHandle(),
		totalSize: desc.GetSizeBytes(),
		maxChunk:  maxChunk,
	}, nil
}

func (r *RemoteSourceReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, io.ErrClosedPipe
	}
	if r.totalSize > 0 && r.pos >= r.totalSize {
		return 0, io.EOF
	}

	// 命中内存读缓冲直接拷贝，降低 ReadAt RPC 次数。
	if len(r.buf) > 0 && r.pos >= r.bufStart && r.pos < r.bufStart+int64(len(r.buf)) {
		offsetInBuf := r.pos - r.bufStart
		n := copy(p, r.buf[offsetInBuf:])
		r.pos += int64(n)
		return n, nil
	}

	want := int64(len(p))
	if want < r.maxChunk {
		want = r.maxChunk
	}
	if want > r.maxChunk {
		want = r.maxChunk
	}
	if r.totalSize > 0 && r.pos+want > r.totalSize {
		want = r.totalSize - r.pos
	}
	if want <= 0 {
		return 0, io.EOF
	}

	resp, err := r.client.ReadAt(r.ctx, &mediav1.ReadAtRequest{
		SourceHandle: r.handle,
		Offset:       r.pos,
		Length:       int32(want),
	})
	if err != nil {
		return 0, err
	}
	if resp.GetTotalSize() > 0 && r.totalSize <= 0 {
		r.totalSize = resp.GetTotalSize()
	}
	data := resp.GetData()
	if len(data) == 0 {
		if resp.GetEof() || (r.totalSize > 0 && r.pos >= r.totalSize) {
			return 0, io.EOF
		}
		return 0, io.ErrUnexpectedEOF
	}

	r.bufStart = r.pos
	r.buf = data
	n := copy(p, data)
	r.pos += int64(n)
	return n, nil
}

func (r *RemoteSourceReader) Write([]byte) (int, error) {
	return 0, errors.New("remote source reader is read-only")
}

func (r *RemoteSourceReader) Seek(offset int64, whence int) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, io.ErrClosedPipe
	}
	if whence&avSeekSize != 0 {
		if r.totalSize > 0 {
			return r.totalSize, nil
		}
		return 0, errors.New("unknown total size for AVSEEK_SIZE")
	}
	var target int64
	switch whence &^ avSeekForce {
	case io.SeekStart:
		target = offset
	case io.SeekCurrent:
		target = r.pos + offset
	case io.SeekEnd:
		if r.totalSize <= 0 {
			return 0, errors.New("unknown total size for SeekEnd")
		}
		target = r.totalSize + offset
	default:
		return 0, fmt.Errorf("invalid whence %d", whence)
	}
	if target < 0 {
		return 0, fmt.Errorf("negative seek position %d", target)
	}
	r.pos = target
	return r.pos, nil
}

func (r *RemoteSourceReader) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	r.buf = nil
	r.mu.Unlock()
	return nil
}

func (r *RemoteSourceReader) GetBufferSize() int {
	return defaultFFmpegBufSize
}

func (r *RemoteSourceReader) GetFormatName() string {
	return r.formatName
}

// SegmentStreamWriter 将 FFmpeg muxer 输出的字节按块写入 gRPC 流；
// 在首次非空字节写出前不会向流发送 Header，从而保证失败前 0 字节输出时可无损回退软件路径重试。
type SegmentStreamWriter struct {
	formatName string
	onFirst    func() error
	onChunk    func([]byte) error

	mu           sync.Mutex
	headerSent   bool
	bytesWritten int64
	pos          int64
	closed       bool
}

var (
	_ wrapper.IOHandler         = (*SegmentStreamWriter)(nil)
	_ wrapper.SeekableIOHandler = (*SegmentStreamWriter)(nil)
)

func NewSegmentStreamWriter(formatName string, onFirst func() error, onChunk func([]byte) error) *SegmentStreamWriter {
	if formatName == "" {
		formatName = "mpegts"
	}
	return &SegmentStreamWriter{
		formatName: formatName,
		onFirst:    onFirst,
		onChunk:    onChunk,
	}
}

func (w *SegmentStreamWriter) Read([]byte) (int, error) {
	return 0, errors.New("segment stream writer is write-only")
}

func (w *SegmentStreamWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, io.ErrClosedPipe
	}
	if !w.headerSent {
		if w.onFirst != nil {
			if err := w.onFirst(); err != nil {
				return 0, err
			}
		}
		w.headerSent = true
	}

	written := 0
	for len(p) > 0 {
		n := len(p)
		if n > streamChunkBytes {
			n = streamChunkBytes
		}
		chunk := make([]byte, n)
		copy(chunk, p[:n])
		if err := w.onChunk(chunk); err != nil {
			return written, err
		}
		w.bytesWritten += int64(n)
		w.pos += int64(n)
		written += n
		p = p[n:]
	}
	return written, nil
}

// Seekable 报告流式输出不支持随机回写，避免 FFmpeg 封装器误以为可以回写文件头。
func (w *SegmentStreamWriter) Seekable() bool {
	return false
}

func (w *SegmentStreamWriter) Seek(offset int64, whence int) (int64, error) {
	return 0, errors.New("segment stream writer is not seekable")
}

func (w *SegmentStreamWriter) Close() error {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	return nil
}

func (w *SegmentStreamWriter) GetBufferSize() int {
	return defaultFFmpegBufSize
}

func (w *SegmentStreamWriter) GetFormatName() string {
	return w.formatName
}

// CanRollback 报告是否尚未向调用方发出任何字节（允许安全回退软件路径整段重跑）。
func (w *SegmentStreamWriter) CanRollback() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.bytesWritten == 0 && !w.headerSent
}

// BytesWritten 返回累计写出字节数。
func (w *SegmentStreamWriter) BytesWritten() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.bytesWritten
}
