package wrapper

import (
	"encoding/binary"
	"errors"
	"fmt"
	"lumichera_media_ffmpeg/internal/ffmpeg/astiav"
	"lumichera_media_ffmpeg/internal/ffmpeg/utils"
	"math/bits"
	"sort"
	"strings"
)

const maxPendingHeaderPackets = 64

var ErrorSeekEnd error = errors.New("seek to time reached")

type CodecWraper struct {
	cutStart bool
	cutEnd   bool

	lastPts     int64
	useHardware bool

	mediaType    astiav.MediaType
	stream       *astiav.Stream
	codec        *astiav.Codec
	codecContext *astiav.CodecContext

	firstTime int64
	lastTime  int64
}

type CodecContextParams interface {
	MediaType() astiav.MediaType
}

type VideoCodecContextParams struct {
	UseHardware bool

	Fps           int
	MaxBFrames    int
	GopSize       int
	Width, Height int
	BitRate       int64

	Qmin int
	Qmax int

	PixelFormat astiav.PixelFormat

	HardwareDeviceContext *HardwareDeviceContext
	HardwareFramesContext *astiav.HardwareFramesContext

	OutputStream        *astiav.Stream
	DecoderCodecContext *astiav.CodecContext

	EncoderOptions map[string]string
	EncoderFlags   []astiav.CodecContextFlag
}

type AudioCodecContextParams struct {
	Fps        int
	SampleRate int
	BitRate    int

	SampleFormat  *astiav.SampleFormat
	ChannelLayout *astiav.ChannelLayout

	OutputStream        *astiav.Stream
	DecoderCodecContext *astiav.CodecContext
	EncoderOptions      map[string]string

	EncoderFlags []astiav.CodecContextFlag
}

func (params *VideoCodecContextParams) MediaType() astiav.MediaType {
	return astiav.MediaTypeVideo
}

func (params *AudioCodecContextParams) MediaType() astiav.MediaType {
	return astiav.MediaTypeAudio
}

func (codecContext *CodecWraper) NewContext(params CodecContextParams) (err error) {
	switch params.MediaType() {
	case astiav.MediaTypeVideo:
		err = codecContext.newVideoContext(params.(*VideoCodecContextParams))
	case astiav.MediaTypeAudio:
		err = codecContext.newAudioContext(params.(*AudioCodecContextParams))
	default:
		err = errors.New("main: notsupport media type")
	}
	return
}

func (codecContext *CodecWraper) newAudioContext(params *AudioCodecContextParams) (err error) {

	if codecContext.codec == nil {
		err = errors.New("main: codec is nil")
		return
	}

	enCodecContext := astiav.AllocCodecContext(codecContext.codec)
	if enCodecContext == nil {
		err = errors.New("main: codec context is nil")
		return
	}
	defer func() {
		if err != nil {
			enCodecContext.Free()
			codecContext.codecContext = nil
		}
	}()
	// Set codec context
	codecContext.codecContext = enCodecContext

	var framerate, timebase astiav.Rational

	// 音频编码器时间基固定为 1/sample_rate，与重采样器按采样数累加 PTS 的单位一致。
	if params.SampleRate > 0 {
		timebase = astiav.NewRational(1, params.SampleRate)
	} else if params.DecoderCodecContext != nil {
		timebase = params.DecoderCodecContext.TimeBase()
	}
	if params.DecoderCodecContext != nil {
		framerate = params.DecoderCodecContext.Framerate()
	}

	if params.SampleFormat != nil {
		enCodecContext.SetSampleFormat(*params.SampleFormat)
	} else {
		var sampleFormat astiav.SampleFormat
		if v := codecContext.codec.SampleFormats(); len(v) > 0 {
			sampleFormat = v[0]
		}
		enCodecContext.SetSampleFormat(sampleFormat)
	}

	if params.ChannelLayout != nil {
		enCodecContext.SetChannelLayout(*params.ChannelLayout)
	} else {
		var channelLayout astiav.ChannelLayout
		if v := codecContext.codec.ChannelLayouts(); len(v) > 0 {
			channelLayout = v[0]
		}
		enCodecContext.SetChannelLayout(channelLayout)
	}

	enCodecContext.SetSampleRate(params.SampleRate)
	enCodecContext.SetFramerate(framerate)
	enCodecContext.SetTimeBase(timebase)
	if params.BitRate > 0 {
		enCodecContext.SetBitRate(int64(params.BitRate))
		enCodecContext.SetRateControlMaxRate(int64(params.BitRate * 2))
		enCodecContext.SetRateControlMinRate(int64(params.BitRate))
		enCodecContext.SetRateControlBufferSize(int(float64(params.BitRate) * 2.5))
	} else if params.BitRate == 0 {
		enCodecContext.SetBitRate(0)
	}

	if params.EncoderFlags != nil {
		flags := enCodecContext.Flags()
		for _, flag := range params.EncoderFlags {
			flags = flags.Add(flag)
		}
		enCodecContext.SetFlags(flags)
	}

	var encoderOptions *astiav.Dictionary = nil
	if params.EncoderOptions != nil {
		encoderOptions = astiav.NewDictionary()
		defer encoderOptions.Free()
		for k, v := range params.EncoderOptions {
			encoderOptions.Set(k, v, astiav.DictionaryFlags(0))
		}
	}

	if err = enCodecContext.Open(codecContext.codec, encoderOptions); err != nil {
		return fmt.Errorf("main: opening audio encoder context failed: %w", err)
	}

	err = params.OutputStream.CodecParameters().FromCodecContext(enCodecContext)
	if err != nil {
		return fmt.Errorf("main: copy audio codec parameters failed: %w", err)
	}

	params.OutputStream.SetTimeBase(enCodecContext.TimeBase())

	return
}

func (codecContext *CodecWraper) newVideoContext(params *VideoCodecContextParams) (err error) {

	if codecContext.codec == nil {
		err = errors.New("main: codec is nil")
		return
	}

	enCodecContext := astiav.AllocCodecContext(codecContext.codec)
	if enCodecContext == nil {
		err = errors.New("main: codec context is nil")
		return
	}
	defer func() {
		if err != nil {
			enCodecContext.Free()
			codecContext.codecContext = nil
		}
	}()
	// Set codec context
	codecContext.codecContext = enCodecContext

	if params.UseHardware {
		hardwareDeviceContext := params.HardwareDeviceContext.hardwareDeviceContext
		if hardwareDeviceContext == nil {
			err = errors.New("main: hardware device context is nil")
			return
		}

		hardwareFramesContext := params.HardwareFramesContext
		var allocatedFramesContext *astiav.HardwareFramesContext
		defer func() {
			// av_hwframe_ctx_alloc 的引用必须由这边 unref。
			// 交给编码器之后编码器会再持有一份 ref，这里只丢掉 Alloc 那一份。
			if allocatedFramesContext != nil {
				allocatedFramesContext.Free()
			}
		}()
		if hardwareFramesContext == nil {
			hardwareFramesContext = astiav.AllocHardwareFramesContext(hardwareDeviceContext)
			if hardwareFramesContext == nil {
				err = errors.New("main: hardware frames context is nil")
				return
			}
			allocatedFramesContext = hardwareFramesContext

			poolSize := 5
			decHardwareFramesContext := params.DecoderCodecContext.HardwareFramesContext()

			if decHardwareFramesContext == nil {
				hfConstraints := hardwareDeviceContext.HardwareFramesConstraints()

				if hfConstraints == nil {
					err = errors.New("main: hardware frames constraints is nil")
					return
				} else {
					defer hfConstraints.Free()
				}

				validHardwarePixelFormats := hfConstraints.ValidHardwarePixelFormats()
				validSoftwarePixelFormats := hfConstraints.ValidSoftwarePixelFormats()

				if len(validHardwarePixelFormats) == 0 || len(validSoftwarePixelFormats) == 0 {
					err = errors.New("main: hardware frames constraints have no valid pixel format")
					return
				}

				hardwareFramesContext.SetHardwarePixelFormat(validHardwarePixelFormats[0])
				hardwareFramesContext.SetSoftwarePixelFormat(validSoftwarePixelFormats[0])
			} else {
				hardwareFramesContext.SetHardwarePixelFormat(decHardwareFramesContext.HardwarePixelFormat())
				hardwareFramesContext.SetSoftwarePixelFormat(decHardwareFramesContext.SoftwarePixelFormat())
				poolSize = decHardwareFramesContext.PoolSize()
			}

			hardwareFramesContext.SetWidth(params.Width)
			hardwareFramesContext.SetHeight(params.Height)
			hardwareFramesContext.SetInitialPoolSize(poolSize)

			if err = hardwareFramesContext.Initialize(); err != nil {
				return fmt.Errorf("main: initializing hardware frame context failed: %w", err)
			}
		}

		params.PixelFormat = hardwareFramesContext.HardwarePixelFormat()
		enCodecContext.SetHardwareFramesContext(hardwareFramesContext)
		if allocatedFramesContext != nil {
			allocatedFramesContext.Free()
			allocatedFramesContext = nil
		}
	}

	var framerate, timebase astiav.Rational

	if params.Fps > 0 {
		framerate = astiav.NewRational(params.Fps, 1)
		timebase = astiav.NewRational(1, params.Fps)
	} else {
		framerate = params.DecoderCodecContext.Framerate()
		if framerate.Num() > 0 && framerate.Den() > 0 {
			timebase = astiav.NewRational(framerate.Den(), framerate.Num())
		} else {
			timebase = params.DecoderCodecContext.TimeBase()
		}
	}

	if params.PixelFormat == astiav.PixelFormatNone {
		getPixelFormat := func() astiav.PixelFormat {
			pfs := codecContext.codec.PixelFormats()
			for _, pf := range pfs {
				if pf == astiav.PixelFormatYuv420P || pf == astiav.PixelFormatNv12 {
					return pf
				}
			}
			if len(pfs) > 0 {
				return pfs[0]
			}
			return astiav.PixelFormatYuv420P
		}
		params.PixelFormat = getPixelFormat()
	}

	enCodecContext.SetWidth(params.Width)
	enCodecContext.SetHeight(params.Height)
	enCodecContext.SetPixelFormat(params.PixelFormat)
	enCodecContext.SetFramerate(framerate)
	enCodecContext.SetTimeBase(timebase)
	if params.MaxBFrames >= 0 {
		enCodecContext.SetMaxBFrames(params.MaxBFrames)
	}
	if params.GopSize > 0 {
		enCodecContext.SetGopSize(params.GopSize)
	} else if params.GopSize == 0 && framerate.Num() > 0 && framerate.Den() > 0 {
		gop := framerate.Num() / framerate.Den()
		if gop < 1 {
			gop = 1
		}
		enCodecContext.SetGopSize(gop)
	}
	if params.BitRate > 0 {
		bitRate := params.BitRate
		maxBitRate := bitRate * 2

		enCodecContext.SetBitRate(bitRate)
		enCodecContext.SetRateControlMaxRate(maxBitRate)
		enCodecContext.SetRateControlMinRate(bitRate)
		enCodecContext.SetRateControlBufferSize(int(float64(maxBitRate) * 2))
	} else if params.BitRate == 0 {
		enCodecContext.SetBitRate(0)
	}

	if params.Qmin > 0 {
		enCodecContext.SetQmin(params.Qmin)
	}
	if params.Qmax > 0 {
		enCodecContext.SetQmax(params.Qmax)
	}

	if params.EncoderFlags != nil {
		flags := enCodecContext.Flags()
		for _, flag := range params.EncoderFlags {
			flags = flags.Add(flag)
		}
		enCodecContext.SetFlags(flags)
	}

	var encoderOptions *astiav.Dictionary = nil
	if params.EncoderOptions != nil {
		encoderOptions = astiav.NewDictionary()
		defer encoderOptions.Free()
		for k, v := range params.EncoderOptions {
			encoderOptions.Set(k, v, astiav.DictionaryFlags(0))
		}
	}

	if err = enCodecContext.Open(codecContext.codec, encoderOptions); err != nil {
		return fmt.Errorf("main: opening video encoder context failed: %w", err)
	}

	params.OutputStream.SetTimeBase(enCodecContext.TimeBase())

	err = params.OutputStream.CodecParameters().FromCodecContext(enCodecContext)
	if err != nil {
		return fmt.Errorf("main: copy video codec parameters failed: %w", err)
	}

	return
}

func (codecContext *CodecWraper) LastPts(spac int64) int64 {
	if codecContext.lastPts < 0 {
		codecContext.lastPts = 0
	}
	pts := codecContext.lastPts
	codecContext.lastPts += spac
	return pts
}

func (codecContext *CodecWraper) ResetPts() {
	codecContext.lastPts = 0
}

func (s *CodecWraper) UseHardware() bool {
	return s.useHardware
}

func (s *CodecWraper) SetFirstTime(firstTime int64) {
	if s.firstTime == -1 || firstTime < s.firstTime {
		s.firstTime = firstTime
	}
}

func (s *CodecWraper) SetLastTime(lastTime int64) {
	if s.lastTime == -1 || lastTime > s.lastTime {
		s.lastTime = lastTime
	}
}

func (s *CodecWraper) GetFirstTime() int64 {
	return s.firstTime
}

func (s *CodecWraper) GetLastTime() int64 {
	return s.lastTime
}

func (s *CodecWraper) MediaType() astiav.MediaType {
	return s.mediaType
}
func (c *CodecWraper) Codec() *astiav.Codec {
	return c.codec
}
func (c *CodecWraper) CodecContext() *astiav.CodecContext {
	return c.codecContext
}

func (c *CodecWraper) Stream() *astiav.Stream {
	return c.stream
}

type StreamContext struct {
	isEnd        bool
	isStringPath bool

	startTimeZero bool

	outputDuration int64 //基于：astiav.TimeBase

	inited              bool
	cache               *packetSet
	onForceInitEncoders func() error

	context      *astiav.FormatContext
	codecWarpers map[int]*CodecWraper

	options map[string]string
}

func (s *StreamContext) SetForceInitEncoders(fn func() error) {
	s.onForceInitEncoders = fn
}

func (s *StreamContext) IsEnd() bool {
	return s.isEnd
}

func (s *StreamContext) Count() int {
	if s.codecWarpers == nil {
		return 0
	}
	return len(s.codecWarpers)
}

// 输出时长，单位：微秒
func (s *StreamContext) OutputDuration() int64 {
	return s.outputDuration
}

func (s *StreamContext) Iterator() func(yield func(index int, c *CodecWraper) bool) {
	return func(yield func(index int, c *CodecWraper) bool) {
		for index, c := range s.codecWarpers {
			if !yield(index, c) {
				break
			}
		}
	}
}

func (s *StreamContext) Context() *astiav.FormatContext {
	return s.context
}

func (s *StreamContext) FindCodecContext(mediaType astiav.MediaType) *CodecWraper {
	if s.codecWarpers == nil {
		return nil
	}
	for _, codec := range s.codecWarpers {
		if codec.mediaType == mediaType {
			return codec
		}
	}
	return nil
}

func (s *StreamContext) Rotation() (rotationAngle float64, err error) {
	rotationAngle = float64(0)
	videoContext := s.FindCodecContext(astiav.MediaTypeVideo)

	if videoContext == nil {
		err = errors.New("main: video context is nil")
		return
	}

	sideData := videoContext.Stream().CodecParameters().SideData()
	if sideData != nil {
		dm, ok := sideData.DisplayMatrix().Get()
		if ok {
			rotationAngle = dm.Rotation()
		}
	}
	return
}

func (s *StreamContext) Codecs() map[int]*CodecWraper {
	return s.codecWarpers
}

func (s *StreamContext) CodecsSize() int {
	return len(s.codecWarpers)
}

func (s *StreamContext) HtmlCodecs() (string, string) {

	var videoHtmlSymbol string = ""
	var audioHtmlSymbol string = ""

	for _, codecWarper := range s.codecWarpers {
		codecContext := codecWarper.codecContext

		mediaType := codecContext.MediaType()

		if mediaType != astiav.MediaTypeVideo && mediaType != astiav.MediaTypeAudio {
			continue
		}

		if mediaType == astiav.MediaTypeVideo {

			extradata := codecContext.ExtraData()

			switch codecContext.CodecID() {
			case astiav.CodecIDH264:
				videoHtmlSymbol = formatH264CodecString(int(codecContext.Profile()), int(codecContext.Level()), extradata)
			case astiav.CodecIDHevc:
				videoHtmlSymbol = formatHEVCCodecString(extradata)
			case astiav.CodecIDAv1:
				videoHtmlSymbol = formatAV1CodecString(extradata)
			case astiav.CodecIDVp9:
				videoHtmlSymbol = "vp9"
			case astiav.CodecIDVp8:
				videoHtmlSymbol = "vp8"
			}

		} else {

			switch codecContext.CodecID() {
			case astiav.CodecIDAac:
				extradata := codecContext.ExtraData()
				if len(extradata) >= 2 {
					aot := (extradata[0] >> 3) & 0x1F
					if aot == 31 {
						aot = 32 + ((extradata[0]&0x07)<<3 | (extradata[1] >> 5))
					}
					audioHtmlSymbol = fmt.Sprintf("mp4a.40.%d", aot)
				} else {
					audioHtmlSymbol = "mp4a.40.2"
				}
			case astiav.CodecIDMp3:
				audioHtmlSymbol = "mp3"
			case astiav.CodecIDOpus:
				audioHtmlSymbol = "opus"
			case astiav.CodecIDVorbis:
				audioHtmlSymbol = "vorbis"
			case astiav.CodecIDFlac:
				audioHtmlSymbol = "flac"
			case astiav.CodecIDAc3:
				audioHtmlSymbol = "ac-3"
			case astiav.CodecIDPcmS16Le:
				audioHtmlSymbol = "pcm_s16le"
			}
		}
	}

	return videoHtmlSymbol, audioHtmlSymbol
}

func formatH264CodecString(profile, level int, extradata []byte) string {
	// 标准 ISO/IEC 14496-15 avcC 格式直接携带 profile / constraint_flags / level。
	if len(extradata) >= 4 && extradata[0] == 1 {
		return fmt.Sprintf("avc1.%02X%02X%02X", extradata[1], extradata[2], extradata[3])
	}
	profileIDC := profile & 0xFF
	constraints := byte(0)
	// FF_PROFILE_H264_CONSTRAINED = 1 << 9 (例如 Constrained Baseline = 578 = 66 | 512)
	if profile&(1<<9) != 0 {
		if profileIDC == 66 {
			constraints = 0xE0
		} else {
			constraints = 0x40
		}
	}
	levelIDC := level & 0xFF
	if level < 0 {
		levelIDC = 0
	}
	return fmt.Sprintf("avc1.%02X%02X%02X", profileIDC, constraints, levelIDC)
}

func formatHEVCCodecString(extradata []byte) string {
	if len(extradata) < 23 {
		return ""
	}
	profileSpaceVal := (extradata[1] >> 6) & 0x03
	var profileSpace string
	switch profileSpaceVal {
	case 1:
		profileSpace = "A"
	case 2:
		profileSpace = "B"
	case 3:
		profileSpace = "C"
	}
	tier := "L"
	if (extradata[1]>>5)&0x01 == 1 {
		tier = "H"
	}
	profileIDC := extradata[1] & 0x1F
	compatFlags := binary.BigEndian.Uint32(extradata[2:6])
	compatRev := bits.Reverse32(compatFlags)
	levelIDC := extradata[12]

	// constraint indicator flags: 6 字节，省略尾部全 0 字节，全 0 时保留 1 字节 "0"。
	constraints := extradata[6:12]
	lastNonZero := -1
	for i := len(constraints) - 1; i >= 0; i-- {
		if constraints[i] != 0 {
			lastNonZero = i
			break
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "hev1.%s%d.%X.%s%d", profileSpace, profileIDC, compatRev, tier, levelIDC)
	if lastNonZero < 0 {
		b.WriteString(".0")
	} else {
		for i := 0; i <= lastNonZero; i++ {
			fmt.Fprintf(&b, ".%X", constraints[i])
		}
	}
	return b.String()
}

func formatAV1CodecString(extradata []byte) string {
	if len(extradata) < 4 {
		return ""
	}
	// ISO BMFF av1C:
	// byte 0: marker (1) | version (7)
	// byte 1: seq_profile (3) | seq_level_idx_0 (5)
	// byte 2: seq_tier_0 (1) | high_bitdepth (1) | twelve_bit (1) | ...
	seqProfile := (extradata[1] >> 5) & 0x07
	seqLevelIdx0 := extradata[1] & 0x1F
	seqTier0 := (extradata[2] >> 7) & 0x01
	highBitdepth := (extradata[2] >> 6) & 0x01
	twelveBit := (extradata[2] >> 5) & 0x01

	seqTierStr := "M"
	if seqTier0 == 1 {
		seqTierStr = "H"
	}

	bitDepth := 8
	if highBitdepth == 1 {
		if twelveBit == 1 {
			bitDepth = 12
		} else {
			bitDepth = 10
		}
	}
	return fmt.Sprintf("av01.%d.%02d%s.%02d", seqProfile, seqLevelIdx0, seqTierStr, bitDepth)
}

func (s *StreamContext) CloseInput() {
	s.free()
	if s.context != nil {
		var customPB *astiav.IOContext
		if !s.isStringPath {
			customPB = s.context.Pb()
		}
		// 先关闭 AVFormatContext（其内部仍会读取 fc.Pb() 的 class），再释放自定义 AVIOContext。
		s.context.CloseInput()
		if customPB != nil {
			customPB.Free()
		}
		s.context.Free()
		s.context = nil
	}
}

func (s *StreamContext) CloseOutput() {
	if s.cache != nil {
		s.cache.RemoveAll()
		s.cache = nil
	}
	s.free()
	if s.context != nil {
		pb := s.context.Pb()
		s.context.Free()
		s.context = nil
		if pb != nil {
			if s.isStringPath {
				_ = pb.Close()
			} else {
				pb.Free()
			}
		}
	}
}

func (s *StreamContext) free() {
	if s.codecWarpers == nil {
		return
	}
	for _, codec := range s.codecWarpers {
		if codec.codecContext != nil {
			codec.codecContext.Free()
		}
	}
	s.codecWarpers = nil
}

func (s *StreamContext) HasOutputFormatFlag(f astiav.IOFormatFlag) bool {
	return s.context.OutputFormat().Flags().Has(f)
}

func (s *StreamContext) WriteHeader(d *astiav.Dictionary) error {
	return s.context.WriteHeader(d)
}

func (s *StreamContext) ReadFrame(p *astiav.Packet) error {
	return s.context.ReadFrame(p)
}

func (s *StreamContext) writeFrame(packet *packetWrapper) error {

	defer packet.Free()

	if !packet.IsConfiged() {
		streamIndex := packet.StreamIndex()
		codecContext := s.codecWarpers[streamIndex]

		if codecContext == nil {
			return errors.New("main: codec context is nil")
		}
		if err := packet.Config(codecContext); err != nil {
			return err
		}
	}

	// 交由 muxer 做最终交织：本地排序只能保证各流内部有序，
	// 跨流的音视频交织仍需 muxer 按各自 stream time base 处理。
	if err := s.context.WriteInterleavedFrame(packet.Packet); err != nil {
		s.cache.RemoveAll()
		return err
	}

	return nil
}

// packetSortKey 把包的 dts 折算到统一时间基（AV_TIME_BASE）后作为排序键。
// 各流的编码器时间基互不相同（视频常为 1/fps，音频为 1/sample_rate），
// 直接拿原始 dts 跨流比较得到的顺序是没有意义的。
func (s *StreamContext) packetSortKey(pkt *astiav.Packet) int64 {
	ts := pkt.Dts()
	if ts == astiav.NoPtsValue {
		ts = pkt.Pts()
	}
	if ts == astiav.NoPtsValue {
		return 0
	}

	codec := s.codecWarpers[pkt.StreamIndex()]
	if codec == nil || codec.codecContext == nil {
		return ts
	}

	return astiav.RescaleQ(ts, codec.codecContext.TimeBase(), astiav.NewRational(1, astiav.TimeBase))
}

func (s *StreamContext) writeCacheFrame(pkt *astiav.Packet) error {

	if s.cache == nil {
		s.cache = newSortedPacketSetCache()
	}

	cache := s.cache
	if pkt != nil {
		if cache.HasSorted() {
			cache.Add(s.packetSortKey(pkt), pkt)
		} else {
			cache.AddCache(pkt)
		}
	}

	if s.inited && !cache.HasSorted() {
		cache.CacheToSet(s.packetSortKey)
	}

	if !s.inited {
		return nil
	}

	maxLength := cache.Len()
	if (maxLength > 20 && s.inited) || pkt == nil {
		length := maxLength
		if pkt != nil {
			length >>= 1
		}

		startRemove := 0
		endRemove := 0

		defer func() {
			if endRemove > 0 {
				s.cache.removeIndexes(startRemove, endRemove)
			}

			if pkt == nil && length > 0 {
				s.isEnd = true
			}
		}()

		for i := range length {
			key := cache.Key(i)
			packets := cache.Packet(key)
			for _, packet := range packets {
				if err := s.writeFrame(packet); err != nil {
					return err
				}
			}
			endRemove = i + 1
		}
	}

	return nil
}

func (s *StreamContext) supportsFaststart() bool {
	if !s.isStringPath || s.context == nil {
		return false
	}
	of := s.context.OutputFormat()
	if of == nil {
		return false
	}
	name := strings.ToLower(of.Name())
	for _, token := range strings.Split(name, ",") {
		switch strings.TrimSpace(token) {
		case "mp4", "mov", "m4a", "3gp", "3g2", "ismv", "ipod", "f4v":
			return true
		}
	}
	return false
}

func (s *StreamContext) initOutputHeader(force bool) error {
	if s.inited {
		return nil
	}

	allInited := func() bool {
		if len(s.codecWarpers) == 0 {
			return false
		}
		for _, codec := range s.codecWarpers {
			if codec.codecContext == nil {
				return false
			}
		}
		return true
	}

	if !allInited() {
		if !force || s.onForceInitEncoders == nil {
			return nil
		}
		if err := s.onForceInitEncoders(); err != nil {
			return err
		}
		if !allInited() {
			return nil
		}
	}

	outputOptions := astiav.NewDictionary()
	if outputOptions != nil {
		defer outputOptions.Free()

		if s.supportsFaststart() {
			if err := outputOptions.Set("movflags", "faststart", astiav.DictionaryFlags(0)); err != nil {
				return err
			}
		}

		if s.options != nil {
			for key, value := range s.options {
				outputOptions.Set(key, value, astiav.DictionaryFlags(0))
			}
		}
	}

	if err := s.WriteHeader(outputOptions); err != nil {
		return fmt.Errorf("main: writing header failed: %w", err)
	}
	s.inited = true
	return nil
}

func (s *StreamContext) writeNilFrame() error {
	return s.writeCacheFrame(nil)
}

func (s *StreamContext) WriteInterleavedFrame(p *astiav.Packet) error {

	if p == nil {
		return s.writeNilFrame()
	}

	force := s.cache != nil && s.cache.CacheLen() >= maxPendingHeaderPackets
	if err := s.initOutputHeader(force); err != nil {
		return err
	}
	newPkt := p.Clone()
	if newPkt == nil {
		return errors.New("main: clone packet failed")
	}

	return s.writeCacheFrame(newPkt)
}

func (s *StreamContext) WriteTrailer() error {
	if !s.inited {
		hasPending := s.cache != nil && (s.cache.CacheLen() > 0 || s.cache.Len() > 0)
		if hasPending {
			if err := s.initOutputHeader(true); err != nil {
				if s.cache != nil {
					s.cache.RemoveAll()
				}
				return err
			}
		}
		if !s.inited {
			if s.cache != nil {
				s.cache.RemoveAll()
			}
			return nil
		}
	}

	if err := s.writeNilFrame(); err != nil {
		return err
	}

	maxDuration := int64(0)
	for _, codec := range s.codecWarpers {
		if codec.firstTime >= 0 && codec.lastTime > codec.firstTime {
			duration := codec.lastTime - codec.firstTime
			if duration > maxDuration {
				maxDuration = duration
			}
		}
	}

	if maxDuration > 0 {
		s.outputDuration = maxDuration
		s.context.SetDuration(maxDuration)
	}

	return s.context.WriteTrailer()
}

type packetWrapper struct {
	*astiav.Packet
	configed bool
}

func (p *packetWrapper) Free() {
	if p != nil && p.Packet != nil {
		p.Packet.Free()
		p.Packet = nil
	}
}

func (p *packetWrapper) IsConfiged() bool {
	return p.configed
}

func (p *packetWrapper) Config(codecContext *CodecWraper) error {

	// 带 B 帧的编码器（h264_nvenc、h264_qsv 等）输出的 dts 会小于 pts 且起始为负，
	// 这是正常的重排序延迟。把负 dts 钳制成乱序的 pts 会让 dts 失去单调性，
	// muxer 会直接以 EINVAL 拒收整个包。负时间戳交给 avoid_negative_ts 整体平移即可。
	if p.Dts() == astiav.NoPtsValue {
		p.SetDts(p.Pts())
	}

	p.RescaleTs(codecContext.codecContext.TimeBase(), codecContext.stream.TimeBase())
	if p.Duration() < 0 || p.Duration() == astiav.NoPtsValue {

		avgFramerate := codecContext.stream.AvgFrameRate()
		outStreamTimeBase := codecContext.stream.TimeBase()
		codecFramerate := codecContext.codecContext.Framerate()
		duration := utils.ParseDuration(codecFramerate, avgFramerate, outStreamTimeBase)

		p.SetDuration(duration)
	}
	p.configed = true
	return nil
}

// packetSet 结构体，它维护一个有序的整数集合
type packetSet struct {
	length int
	keys   []int64                    // 有序的键列表
	set    map[int64][]*packetWrapper // 用于快速查找键是否存在
	cache  []*packetWrapper
}

// newSortedPacketSet 创建一个新的 SortedPacketSet
func newSortedPacketSetCache() *packetSet {
	return &packetSet{
		length: 0,
		cache:  make([]*packetWrapper, 0),
	}
}

func (s *packetSet) AddCache(pkt *astiav.Packet) {
	s.cache = append(s.cache, &packetWrapper{Packet: pkt, configed: false})
}

func (s *packetSet) Cache(i int) *packetWrapper {
	return s.cache[i]
}

func (s *packetSet) CachePriveDataSize() int {
	size := 0
	for _, pkt := range s.cache {
		size += pkt.Size()
	}
	return size
}

func (s *packetSet) CacheToSet(sortKey func(*astiav.Packet) int64) {

	s.length = 0
	s.keys = make([]int64, 0, len(s.cache))
	s.set = make(map[int64][]*packetWrapper, len(s.cache))

	for _, pkt := range s.cache {
		s._add(sortKey(pkt.Packet), pkt)
	}
	s.cache = nil
}

func (s *packetSet) CacheLen() int {
	return len(s.cache)
}

func (s *packetSet) HasSorted() bool {
	return s.cache == nil
}

// Add 方法使用二分查找来插入一个键和关联的 Packet，保持 keys 切片的有效部分有序
// 返回 true 如果添加成功，false 如果键已存在 (可以选择更新或忽略)
func (s *packetSet) Add(key int64, pkt *astiav.Packet) bool {
	return s._add(key, &packetWrapper{Packet: pkt, configed: false})
}

// Add 方法使用二分查找来插入一个键和关联的 Packet，保持 keys 切片的有效部分有序
// 返回 true 如果添加成功，false 如果键已存在 (可以选择更新或忽略)
func (s *packetSet) _add(key int64, pkt *packetWrapper) bool {

	if s.keys == nil {
		return false
	}

	// 1. 检查元素是否已存在于 map 中
	// 折算到统一时间基后不同帧可能落到同一个键上，此时按插入顺序追加，
	// 这样同一条流内部的先后关系（以及 dts 单调性）不会被破坏。
	if _, exists := s.set[key]; exists {
		s.set[key] = append(s.set[key], pkt)
		return true
	}

	// 2. 在 keys 的有效部分 (sps.keys[:sps.length]) 中找到 key 应该插入的位置
	// sort.Search 使用一个自定义的比较函数，这里用 SearchInts 更方便
	index := sort.Search(s.length, func(i int) bool { return s.keys[i] >= key })
	// 或者使用 sort.SearchInts，但需要注意它操作的是整个切片，
	// 我们只关心 [:sps.length] 部分。
	// index := sort.SearchInts(sps.keys[:sps.length], key)

	// 3. 扩展 keys 切片（如果需要）并移动元素为新键腾出空间
	// 如果当前有效元素数量等于 keys 切片的Go长度，意味着我们需要追加
	if s.length == len(s.keys) {
		s.keys = append(s.keys, 0) // 追加一个占位符，增加 len(sps.keys)
	}
	// else {
	//  如果 sps.length < len(sps.keys)，意味着 keys 切片末尾有"未使用"的空间
	//  我们仍然需要移动元素
	// }

	// 将 index 及之后的有效元素向后移动一位
	// copy(destination, source)
	if index < s.length { // 只有当插入位置不是末尾时才需要移动
		copy(s.keys[index+1:s.length+1], s.keys[index:s.length])
	}

	// 4. 在 index 处插入 key
	s.keys[index] = key

	// 5. 将键和 Packet 添加到 map 中
	s.set[key] = append(s.set[key], pkt)

	// 6. 增加有效元素数量
	s.length++

	return true // 添加成功
}

// Contains 检查集合中是否包含某个整数
func (s *packetSet) Contains(key int64) bool {
	_, exists := s.set[key]
	return exists
}

// GetSortedKeys 返回有序的键列表
func (s *packetSet) GetSortedKeys() []int64 {
	// 返回一个副本，防止外部修改
	result := make([]int64, s.length)
	copy(result, s.keys[:s.length])
	return result
}

func (s *packetSet) Len() int {
	return s.length
}

// Capacity 返回内部 keys 切片的当前物理容量
func (s *packetSet) Capacity() int {
	return cap(s.keys)
}

func (s *packetSet) Last() []*packetWrapper {
	return s.set[s.keys[s.length-1]]
}

func (s *packetSet) First() []*packetWrapper {
	return s.set[s.keys[0]]
}

func (s *packetSet) RemoveFirst() []*packetWrapper {
	index := s.keys[0]
	pkt := s.set[index]
	s.removeIndex(0)
	return pkt
}

func (s *packetSet) RemoveLast() []*packetWrapper {
	index := s.length - 1
	pkt := s.set[s.keys[index]]
	s.removeIndex(index)
	return pkt
}

func (s *packetSet) Key(index int) int64 {
	return s.keys[index]
}

func (s *packetSet) Packet(key int64) []*packetWrapper {
	return s.set[key]
}

// Remove 方法从集合中移除一个元素 (可选功能)
func (s *packetSet) RemoveKey(key int64) bool {
	// 1. 检查元素是否存在
	if _, exists := s.set[key]; !exists {
		return false // 键不存在
	}
	return s.removeKey(key)
}

// Remove 方法从集合中移除一个元素 (可选功能)
func (s *packetSet) RemoveIndex(index int) bool {
	// 1. 验证索引有效性
	if index < 0 || index >= s.length {
		return false // 索引越界
	}
	return s.removeIndex(index)
}

// Remove 方法从集合中移除一个键及其关联的 Packet
// 删除时，只移动key的位置而不改变keys数组的 Go 长度 (len(sps.keys))
// 返回 true 如果删除成功，false 如果键不存在
func (s *packetSet) removeKey(key int64) bool {

	// 2. 从 map 中删除
	delete(s.set, key)

	// 3. 在 keys 的有效部分找到要删除的 key 的索引
	// 由于 keys 是有序的，并且我们知道 key 存在，所以 SearchInts 会找到它
	index := sort.Search(s.length, func(i int) bool { return s.keys[i] >= key })
	// index := sort.SearchInts(sps.keys[:sps.length], key)

	// 确保找到的是正确的key (理论上 SearchInts 在已排序且存在的元素上会精确找到)
	if index >= s.length || s.keys[index] != key {
		// 这不应该发生，如果发生了说明逻辑有误或 keys 未保持有序
		// 或者 SearchInts 的用法需要调整，确保只在 [:sps.length] 范围搜索
		// 如果使用 sort.Search，则 index < sps.length 且 sps.keys[index] == key 是找到的条件
		// 对于上面的 sort.Search, 这个检查是必须的
		// fmt.Printf("Error: key %d not found at expected index %d in keys[:%d]\n", key, index, sps.length)
		return false // 安全起见，如果找不到精确匹配（这通常不应该发生）
	}

	// 4. 将 index 之后的有效元素向前移动一位，覆盖被删除的元素
	// copy(destination, source)
	// sps.keys[index:] = sps.keys[index+1 : sps.length] // 这种方式会改变切片长度
	// 我们需要的是:
	if index < s.length-1 { // 如果删除的不是最后一个有效元素
		copy(s.keys[index:s.length-1], s.keys[index+1:s.length])
	}
	// 注意：sps.keys[sps.length-1] 现在包含一个重复的/无效的值，
	// 但由于 sps.length 会减少，这个位置将不再被视为有效数据。
	// len(sps.keys) 保持不变。

	// 5. 减少有效元素数量
	s.length--

	// 可选：如果希望物理清理 keys 切片末尾的"垃圾"数据，可以这样做，但这会改变 len(sps.keys)
	// if sps.length < len(sps.keys) / 2 && len(sps.keys) > someThreshold {
	// sps.keys = sps.keys[:sps.length] // 这会缩容，与题目要求不符
	// }
	// 或者，可以将最后一个有效元素之后的位置设置为一个哨兵值（如果适用）
	// sps.keys[sps.length] = someSentinelValue // 比如 0 或 math.MinInt64

	return true
}

// RemoveIndex 方法根据有效键列表中的索引移除元素
// index 是 sps.keys[:sps.length] 中的索引
// 返回 true 如果删除成功，false 如果索引无效
func (sps *packetSet) removeIndex(index int) bool {

	// 2. 获取要删除的键
	keyToRemove := sps.keys[index]

	// 3. 从 map 中删除
	if _, exists := sps.set[keyToRemove]; !exists {
		// 这理论上不应该发生，如果 keys 和 set 同步的话
		// 但作为健壮性检查，可以保留
		// fmt.Printf("Inconsistency: key %d at index %d not found in set\n", keyToRemove, index)
		return false // 或者仅从 keys 中移除，但数据会不一致
	}
	delete(sps.set, keyToRemove)

	// 4. 将 index 之后的有效元素向前移动一位，覆盖被删除的元素
	// copy(destination, source)
	// sps.keys[index:sps.length-1] 是目标区域
	// sps.keys[index+1:sps.length] 是源区域
	if index < sps.length-1 { // 如果删除的不是最后一个有效元素
		copy(sps.keys[index:sps.length-1], sps.keys[index+1:sps.length])
	}
	// sps.keys[sps.length-1] (旧的) 包含一个现在无效/重复的值，
	// 但由于 sps.length 会减少，这个位置将不再被视为有效数据。
	// len(sps.keys) 保持不变。

	// 5. 减少有效元素数量
	sps.length--

	return true
}

func (sps *packetSet) RemoveIndexes(startIndex int, count int) bool {
	// 1. 参数有效性检查
	if count < 0 {
		return false // count 不能为负
	}
	if count == 0 {
		return true // 移除0个元素，操作成功（无操作）
	}
	// startIndex 必须在 [0, sps.length - 1] 范围内 (如果 sps.length > 0)
	// 并且移除的范围 [startIndex, startIndex + count - 1] 不能超出 sps.length
	if startIndex < 0 || startIndex >= sps.length || (startIndex+count) > sps.length {
		// 如果 sps.length is 0, startIndex >= sps.length (0 >= 0) 会触发，这是正确的
		// 如果 startIndex + count 溢出 int，这里不会捕捉，但 Go 切片操作会 panic。
		// 假设 count 不会大到导致 startIndex+count 溢出。
		return false // 无效的起始索引或移除范围过大
	}
	return sps.removeIndexes(startIndex, count)
}

func (sps *packetSet) RemoveAll() {
	for _, pkt := range sps.cache {
		pkt.Free()
	}
	for _, pkts := range sps.set {
		for _, pkt := range pkts {
			pkt.Free()
		}
	}
	sps.cache = nil
	sps.length = 0
	sps.keys = nil
	sps.set = nil
}

// RemoveIndexes 方法移除从 startIndex 开始的 count 个元素
// startIndex 是 sps.keys[:sps.length] 中的索引
// count 是要移除的元素数量
// 返回 true 如果删除成功，false 如果参数无效或范围超出
func (sps *packetSet) removeIndexes(startIndex int, count int) bool {

	// writeFrame 失败时会调用 RemoveAll 清空集合，此时调用方 defer 中记录的
	// 索引已经失效，必须先校验范围，否则会对 nil 的 keys 越界访问。
	if startIndex < 0 || count <= 0 || startIndex+count > sps.length {
		return false
	}

	// 2. 获取并从 map 中删除将要移除的键
	// 必须在移动 keys 数组中的元素之前执行此操作
	endIndexToRemove := startIndex + count // 第一个不被移除的元素的索引（如果存在的话）
	for i := startIndex; i < endIndexToRemove; i++ {
		keyToRemove := sps.keys[i]
		delete(sps.set, keyToRemove)
		// else: 数据不一致，可以考虑记录错误或 panic
	}

	// 3. 移动 keys 数组中的元素以填补空白
	// 需要将 sps.keys[startIndex+count : sps.length] 的元素
	// 移动到 sps.keys[startIndex : sps.length-count]
	// 移动的元素数量是 sps.length - (startIndex + count)
	numElementsToShift := sps.length - (startIndex + count)

	if numElementsToShift > 0 {
		// copy(destination, source)
		// destination: sps.keys[startIndex : startIndex + numElementsToShift]
		// source:      sps.keys[startIndex + count : startIndex + count + numElementsToShift] (即 sps.keys[startIndex+count : sps.length])
		copy(sps.keys[startIndex:startIndex+numElementsToShift], sps.keys[startIndex+count:sps.length])
	}
	// 如果 numElementsToShift == 0,意味着我们移除了末尾的元素，不需要copy

	// 4. 更新有效元素数量
	sps.length -= count

	return true
}

func (s *packetSet) IndexIterator() func(yield func(index int, pkt []*packetWrapper) bool) {
	return func(yield func(index int, pkt []*packetWrapper) bool) {
		for i := 0; i < s.length; i++ {
			key := s.keys[i]
			pkt := s.set[key]
			if !yield(i, pkt) {
				break
			}
		}
	}
}

func (s *packetSet) KeyIterator() func(yield func(key int64, pkt []*packetWrapper) bool) {
	return func(yield func(key int64, pkt []*packetWrapper) bool) {
		for i := 0; i < s.length; i++ {
			key := s.keys[i]
			pkt := s.set[key]
			if !yield(key, pkt) {
				break
			}
		}
	}
}

func (s *packetSet) Clear() {
	s.RemoveAll()
}
