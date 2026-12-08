//go:build windows

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/pion/webrtc/v4/pkg/media"
)

const (
	tcCodecH264 = 0
	tcCodecHEVC = 1
	tcCodecAV1  = 2

	tcTargetMonitor = 0
	tcTargetWindow  = 1

	tcPktFlagKeyframe  = 1 << 0
	tcPktFlagHasConfig = 1 << 1

	tcReadTimeout = 0
	tcReadClosed  = -1
	tcReadErr     = -2
	tcReadTooBig  = -3
)

type tcConfig struct {
	TargetType    int32
	_pad0         int32
	TargetHandle  uint64
	Width         int32
	Height        int32
	FPS           int32
	BitrateKbps   int32
	Codec         int32
	GopSec        int32
	CaptureCursor int32
	HideBorder    int32
}

type tcPacketInfo struct {
	PtsUs    uint64
	Size     uint32
	Flags    uint32
	Width    int32
	Height   int32
	EncodeMs float32
	_pad0    int32
}

type tcEncoderEntry struct {
	Name     string `json:"name"`
	Hardware bool   `json:"hardware"`
}

type tcProbeResult struct {
	Codecs map[string][]tcEncoderEntry `json:"codecs"`
}

type tcSessionInfo struct {
	Codec            string `json:"codec"`
	Encoder          string `json:"encoder"`
	Hardware         bool   `json:"hardware"`
	AsyncMft         bool   `json:"asyncMft"`
	Width            int    `json:"width"`
	Height           int    `json:"height"`
	FPS              int    `json:"fps"`
	BitrateKbps      int    `json:"bitrateKbps"`
	FramesSubmitted  uint64 `json:"framesSubmitted"`
	PacketsEmitted   uint64 `json:"packetsEmitted"`
	KeyframesEmitted uint64 `json:"keyframesEmitted"`
	BitrateUpdates   uint64 `json:"bitrateUpdates"`
	ForceIdrCalls    uint64 `json:"forceIdrCalls"`
}

type nativeCaptureDLL struct {
	dll             *syscall.LazyDLL
	procProbe       *syscall.LazyProc
	procStart       *syscall.LazyProc
	procReadPacket  *syscall.LazyProc
	procSetBitrate  *syscall.LazyProc
	procSetFPS      *syscall.LazyProc
	procForceIDR    *syscall.LazyProc
	procGetInfo     *syscall.LazyProc
	procStop        *syscall.LazyProc
	procOpusCreate  *syscall.LazyProc
	procOpusEncode  *syscall.LazyProc
	procOpusDestroy *syscall.LazyProc
	path            string
}

var (
	ncDLLOnce sync.Once
	ncDLL     *nativeCaptureDLL
	ncDLLErr  error

	ncProbeOnce sync.Once
	ncProbeRes  tcProbeResult
	ncProbeErr  error
)

func loadNativeCaptureDLL() (*nativeCaptureDLL, error) {
	ncDLLOnce.Do(func() {
		var dllPath string
		// 1. Prefer side-by-side DLL next to TachanShare.exe if present
		if exe, err := os.Executable(); err == nil {
			cand := filepath.Join(filepath.Dir(exe), "tachan_capture.dll")
			if st, err := os.Stat(cand); err == nil && !st.IsDir() && st.Size() > 0 {
				dllPath = cand
			}
		}
		// 2. Otherwise extract embedded DLL into a content-hashed local cache path
		if dllPath == "" && len(embeddedCaptureDLL) > 0 {
			sum := sha256.Sum256(embeddedCaptureDLL)
			tag := hex.EncodeToString(sum[:6])
			baseDir := os.Getenv("LOCALAPPDATA")
			if baseDir == "" {
				baseDir = os.TempDir()
			}
			cacheDir := filepath.Join(baseDir, "TachanShare", "bin")
			if err := os.MkdirAll(cacheDir, 0o755); err != nil {
				cacheDir = filepath.Join(os.TempDir(), "TachanShare")
				_ = os.MkdirAll(cacheDir, 0o755)
			}
			target := filepath.Join(cacheDir, fmt.Sprintf("tachan_capture_%s.dll", tag))
			needWrite := true
			if st, err := os.Stat(target); err == nil && st.Size() == int64(len(embeddedCaptureDLL)) {
				needWrite = false
			}
			if needWrite {
				tmp := fmt.Sprintf("%s.tmp.%d", target, os.Getpid())
				if err := os.WriteFile(tmp, embeddedCaptureDLL, 0o755); err != nil {
					ncDLLErr = fmt.Errorf("extract tachan_capture.dll failed: %w", err)
					return
				}
				if err := os.Rename(tmp, target); err != nil {
					_ = os.Remove(tmp)
					if st, serr := os.Stat(target); serr != nil || st.Size() != int64(len(embeddedCaptureDLL)) {
						ncDLLErr = fmt.Errorf("install tachan_capture.dll failed: %w", err)
						return
					}
				}
			}
			dllPath = target
		}
		if dllPath == "" {
			ncDLLErr = fmt.Errorf("tachan_capture.dll not found")
			return
		}

		d := syscall.NewLazyDLL(dllPath)
		if err := d.Load(); err != nil {
			ncDLLErr = fmt.Errorf("load %s failed: %w", dllPath, err)
			return
		}
		inst := &nativeCaptureDLL{
			dll:             d,
			procProbe:       d.NewProc("tc_probe_encoders"),
			procStart:       d.NewProc("tc_start"),
			procReadPacket:  d.NewProc("tc_read_packet"),
			procSetBitrate:  d.NewProc("tc_set_bitrate"),
			procSetFPS:      d.NewProc("tc_set_fps"),
			procForceIDR:    d.NewProc("tc_force_idr"),
			procGetInfo:     d.NewProc("tc_get_info"),
			procStop:        d.NewProc("tc_stop"),
			procOpusCreate:  d.NewProc("tc_opus_create"),
			procOpusEncode:  d.NewProc("tc_opus_encode_float"),
			procOpusDestroy: d.NewProc("tc_opus_destroy"),
			path:            dllPath,
		}
		for _, p := range []*syscall.LazyProc{
			inst.procProbe, inst.procStart, inst.procReadPacket,
			inst.procSetBitrate, inst.procForceIDR, inst.procGetInfo, inst.procStop,
		} {
			if err := p.Find(); err != nil {
				ncDLLErr = fmt.Errorf("missing symbol in %s: %w", dllPath, err)
				return
			}
		}
		ncDLL = inst
		log.Printf("[native-dll] loaded %s (zero-copy WGC+D3D11+MFT+Opus)", dllPath)
	})
	return ncDLL, ncDLLErr
}

func probeNativeEncoders() (tcProbeResult, error) {
	ncProbeOnce.Do(func() {
		d, err := loadNativeCaptureDLL()
		if err != nil {
			ncProbeErr = err
			return
		}
		buf := make([]byte, 16384)
		r, _, _ := d.procProbe.Call(
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(buf)),
		)
		n := int32(r)
		if n <= 0 {
			ncProbeErr = fmt.Errorf("tc_probe_encoders returned %d", n)
			return
		}
		if err := json.Unmarshal(buf[:n], &ncProbeRes); err != nil {
			ncProbeErr = err
			return
		}
	})
	return ncProbeRes, ncProbeErr
}

type nativeCaptureSession struct {
	dll    *nativeCaptureDLL
	mu     sync.Mutex
	handle uintptr
	closed bool
}

func startNativeCapture(cfg tcConfig) (*nativeCaptureSession, error) {
	d, err := loadNativeCaptureDLL()
	if err != nil {
		return nil, err
	}
	errBuf := make([]byte, 512)
	h, _, _ := d.procStart.Call(
		uintptr(unsafe.Pointer(&cfg)),
		uintptr(unsafe.Pointer(&errBuf[0])),
		uintptr(len(errBuf)),
	)
	if h == 0 {
		msg := strings.TrimSpace(string(bytes.TrimRight(errBuf, "\x00")))
		if msg == "" {
			msg = "unknown tc_start error"
		}
		return nil, fmt.Errorf("tc_start: %s", msg)
	}
	return &nativeCaptureSession{dll: d, handle: h}, nil
}

func (s *nativeCaptureSession) ReadPacket(dst []byte, timeoutMs int32) (int, tcPacketInfo, error) {
	var info tcPacketInfo
	s.mu.Lock()
	h := s.handle
	closed := s.closed
	s.mu.Unlock()
	if closed || h == 0 {
		return tcReadClosed, info, nil
	}
	r, _, _ := s.dll.procReadPacket.Call(
		h,
		uintptr(unsafe.Pointer(&dst[0])),
		uintptr(len(dst)),
		uintptr(unsafe.Pointer(&info)),
		uintptr(uint32(timeoutMs)),
	)
	return int(int32(r)), info, nil
}

func (s *nativeCaptureSession) SetBitrate(kbps int32) error {
	s.mu.Lock()
	h := s.handle
	closed := s.closed
	s.mu.Unlock()
	if closed || h == 0 {
		return fmt.Errorf("native capture closed")
	}
	r, _, _ := s.dll.procSetBitrate.Call(h, uintptr(uint32(kbps)))
	if int32(r) != 0 {
		return fmt.Errorf("tc_set_bitrate returned %d", int32(r))
	}
	return nil
}

func (s *nativeCaptureSession) SetFPS(fps int) error {
	s.mu.Lock()
	h := s.handle
	closed := s.closed
	s.mu.Unlock()
	if closed || h == 0 {
		return fmt.Errorf("native capture closed")
	}
	if s.dll == nil || s.dll.procSetFPS == nil || s.dll.procSetFPS.Find() != nil {
		return fmt.Errorf("tc_set_fps unavailable")
	}
	r, _, _ := s.dll.procSetFPS.Call(h, uintptr(int32(fps)))
	if int32(r) != 0 {
		return fmt.Errorf("tc_set_fps returned %d", int32(r))
	}
	return nil
}

func (s *nativeCaptureSession) ForceIDR() error {
	s.mu.Lock()
	h := s.handle
	closed := s.closed
	s.mu.Unlock()
	if closed || h == 0 {
		return fmt.Errorf("native capture closed")
	}
	r, _, _ := s.dll.procForceIDR.Call(h)
	if int32(r) != 0 {
		return fmt.Errorf("tc_force_idr returned %d", int32(r))
	}
	return nil
}

func (s *nativeCaptureSession) Info() (tcSessionInfo, error) {
	var out tcSessionInfo
	s.mu.Lock()
	h := s.handle
	closed := s.closed
	s.mu.Unlock()
	if closed || h == 0 {
		return out, fmt.Errorf("native capture closed")
	}
	buf := make([]byte, 2048)
	r, _, _ := s.dll.procGetInfo.Call(
		h,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
	)
	n := int32(r)
	if n <= 0 {
		return out, fmt.Errorf("tc_get_info returned %d", n)
	}
	if err := json.Unmarshal(buf[:n], &out); err != nil {
		return out, err
	}
	return out, nil
}

func (s *nativeCaptureSession) Close() {
	s.mu.Lock()
	if s.closed || s.handle == 0 {
		s.mu.Unlock()
		return
	}
	h := s.handle
	s.closed = true
	s.handle = 0
	s.mu.Unlock()
	_, _, _ = s.dll.procStop.Call(h)
}

func resolveNativeTarget(vcfg ShareConfig) (targetType int32, targetHandle uint64, targetTypeStr string, targetLabel string) {
	tt := strings.ToLower(strings.TrimSpace(vcfg.TargetType))
	hwnd := parseUint64Str(vcfg.HWND)
	hmon := parseUint64Str(vcfg.HMonitor)
	if tt == "" {
		if hwnd > 0 {
			tt = "window"
		} else {
			tt = "monitor"
		}
	}
	if tt == "window" && hwnd > 0 {
		_, _, lbl := getTargetNativeSize("window", 0, 0, hwnd)
		if lbl == "" {
			lbl = fmt.Sprintf("窗口 %d", hwnd)
		}
		return tcTargetWindow, hwnd, "window", lbl
	}
	monitors := enumerateMonitors(false)
	if hmon == 0 && len(monitors) > 0 {
		idx := vcfg.Monitor
		if idx < 0 || idx >= len(monitors) {
			idx = 0
		}
		hmon = parseUint64Str(monitors[idx].HMonitor)
		targetLabel = monitors[idx].Name
	} else if hmon > 0 {
		want := fmt.Sprintf("%d", hmon)
		for _, m := range monitors {
			if m.HMonitor == want {
				targetLabel = m.Name
				break
			}
		}
	}
	if targetLabel == "" {
		targetLabel = fmt.Sprintf("屏幕 %d", vcfg.Monitor+1)
	}
	return tcTargetMonitor, hmon, "monitor", targetLabel
}

func resolveNativeMaxDims(res string) (int32, int32) {
	switch strings.ToLower(strings.TrimSpace(res)) {
	case "720p":
		return 1280, 720
	case "1440p", "2k":
		return 2560, 1440
	case "2160p", "4k":
		return 3840, 2160
	case "source", "native", "orig", "original":
		return 0, 0
	case "1080p", "":
		return 1920, 1080
	default:
		return 1920, 1080
	}
}

func chooseNativeCodecOrder(requested string) []string {
	req := strings.ToLower(strings.TrimSpace(requested))
	if req == "hevc" {
		req = "h265"
	}
	var order []string
	add := func(c string) {
		for _, existing := range order {
			if existing == c {
				return
			}
		}
		order = append(order, c)
	}
	switch req {
	case "h264", "avc":
		add("h264")
		add("h265")
		add("av1")
	case "h265":
		add("h265")
		add("h264")
		add("av1")
	default: // av1 / auto
		add("av1")
		add("h264")
	}

	probe, err := probeNativeEncoders()
	if err != nil || len(probe.Codecs) == 0 {
		return order
	}
	hasHW := func(c string) bool {
		key := c
		if key == "h265" {
			key = "hevc"
		}
		for _, e := range probe.Codecs[key] {
			if e.Hardware {
				return true
			}
		}
		return false
	}
	var hwFirst, rest []string
	for _, c := range order {
		if hasHW(c) {
			hwFirst = append(hwFirst, c)
		} else {
			rest = append(rest, c)
		}
	}
	var swOrder []string
	for _, c := range rest {
		if c == "h264" {
			swOrder = append(swOrder, c)
		}
	}
	for _, c := range rest {
		if c != "h264" {
			swOrder = append(swOrder, c)
		}
	}
	return append(hwFirst, swOrder...)
}

func codecStringToTC(c string) int32 {
	switch strings.ToLower(strings.TrimSpace(c)) {
	case "av1":
		return tcCodecAV1
	case "h265", "hevc":
		return tcCodecHEVC
	default:
		return tcCodecH264
	}
}

// =========================================================================
// Embedded libopus audio encoder (zero ffmpeg.exe needed for desktop audio)
// =========================================================================

type nativeOpusEncoder struct {
	dll    *nativeCaptureDLL
	mu     sync.Mutex
	handle uintptr
}

func newNativeOpusEncoder(sampleRate, channels, bitrateBps int) (*nativeOpusEncoder, error) {
	d, err := loadNativeCaptureDLL()
	if err != nil {
		return nil, err
	}
	if err := d.procOpusCreate.Find(); err != nil {
		return nil, err
	}
	if err := d.procOpusEncode.Find(); err != nil {
		return nil, err
	}
	if err := d.procOpusDestroy.Find(); err != nil {
		return nil, err
	}
	h, _, _ := d.procOpusCreate.Call(
		uintptr(uint32(sampleRate)),
		uintptr(uint32(channels)),
		uintptr(uint32(bitrateBps)),
	)
	if h == 0 {
		return nil, fmt.Errorf("tc_opus_create failed")
	}
	return &nativeOpusEncoder{dll: d, handle: h}, nil
}

func (e *nativeOpusEncoder) EncodeFloat(pcm []float32, frameSize int, out []byte) (int, error) {
	e.mu.Lock()
	h := e.handle
	e.mu.Unlock()
	if h == 0 {
		return 0, fmt.Errorf("opus encoder closed")
	}
	r, _, _ := e.dll.procOpusEncode.Call(
		h,
		uintptr(unsafe.Pointer(&pcm[0])),
		uintptr(uint32(frameSize)),
		uintptr(unsafe.Pointer(&out[0])),
		uintptr(uint32(len(out))),
	)
	n := int(int32(r))
	if n < 0 {
		return 0, fmt.Errorf("tc_opus_encode_float returned %d", n)
	}
	return n, nil
}

func (e *nativeOpusEncoder) Close() {
	e.mu.Lock()
	h := e.handle
	e.handle = 0
	e.mu.Unlock()
	if h != 0 {
		_, _, _ = e.dll.procOpusDestroy.Call(h)
	}
}

// nativeOpusAudioWriter implements io.Writer for runWASAPILoopback: converts any
// WASAPI PCM format into 48 kHz stereo float32, encodes 20 ms (960-frame) Opus
// packets in-process via embedded libopus, and publishes directly to LiveKit.
type nativeOpusAudioWriter struct {
	mu      sync.Mutex
	closed  bool
	format  wasapiAudioFormat
	enc     *nativeOpusEncoder
	track   *lksdk.LocalTrack
	rem     []byte
	ring    []float32 // interleaved 48 kHz stereo float32
	outBuf  []byte
	resPos  float64
	prevL   float32
	prevR   float32
	hasPrev bool
}

func newNativeOpusAudioWriter(format wasapiAudioFormat, track *lksdk.LocalTrack) (*nativeOpusAudioWriter, error) {
	enc, err := newNativeOpusEncoder(48000, 2, 128000)
	if err != nil {
		return nil, err
	}
	return &nativeOpusAudioWriter{
		format: format,
		enc:    enc,
		track:  track,
		ring:   make([]float32, 0, 960*2*4),
		outBuf: make([]byte, 4000),
	}, nil
}

func (w *nativeOpusAudioWriter) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	enc := w.enc
	w.enc = nil
	w.mu.Unlock()
	if enc != nil {
		enc.Close()
	}
	return nil
}

func (w *nativeOpusAudioWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.enc == nil {
		return 0, fmt.Errorf("opus writer closed")
	}
	if len(p) == 0 {
		return 0, nil
	}

	var raw []byte
	if len(w.rem) > 0 {
		w.rem = append(w.rem, p...)
		raw = w.rem
	} else {
		raw = p
	}

	fb := w.format.frameBytes
	if fb <= 0 {
		return len(p), nil
	}
	nFrames := len(raw) / fb
	used := nFrames * fb
	if nFrames == 0 {
		if len(w.rem) == 0 {
			w.rem = append(w.rem[:0], p...)
		}
		return len(p), nil
	}

	// Fast path: 48 kHz stereo float32 (100% of Process Loopback / Multi-App Mixer sessions)
	if w.format.sampleRate == 48000 && w.format.channels == 2 && w.format.ffmpegFmt == "f32le" {
		for off := 0; off+8 <= used; off += 8 {
			l := math.Float32frombits(binary.LittleEndian.Uint32(raw[off : off+4]))
			r := math.Float32frombits(binary.LittleEndian.Uint32(raw[off+4 : off+8]))
			w.ring = append(w.ring, l, r)
		}
	} else {
		// General path: decode any PCM format/channels to stereo float32 + linear resample to 48 kHz
		inCh := w.format.channels
		if inCh < 1 {
			inCh = 2
		}
		bps := fb / inCh
		readSample := func(base int) float32 {
			switch w.format.ffmpegFmt {
			case "f32le":
				return math.Float32frombits(binary.LittleEndian.Uint32(raw[base : base+4]))
			case "s16le":
				return float32(int16(binary.LittleEndian.Uint16(raw[base:base+2]))) / 32768.0
			case "s24le":
				v := int32(raw[base]) | int32(raw[base+1])<<8 | int32(int8(raw[base+2]))<<16
				return float32(v) / 8388608.0
			case "s32le":
				return float32(int32(binary.LittleEndian.Uint32(raw[base:base+4]))) / 2147483648.0
			default:
				return 0
			}
		}
		step := float64(w.format.sampleRate) / 48000.0
		if step <= 0 {
			step = 1.0
		}
		stereo := make([]float32, nFrames*2)
		for i := 0; i < nFrames; i++ {
			base := i * fb
			l := readSample(base)
			r := l
			if inCh >= 2 {
				r = readSample(base + bps)
			}
			stereo[i*2] = l
			stereo[i*2+1] = r
		}
		if w.format.sampleRate == 48000 {
			w.ring = append(w.ring, stereo...)
		} else {
			for w.resPos < float64(nFrames) {
				idx := int(w.resPos)
				frac := float32(w.resPos - float64(idx))
				var l0, r0, l1, r1 float32
				if idx == 0 {
					if w.hasPrev {
						l0, r0 = w.prevL, w.prevR
					} else {
						l0, r0 = stereo[0], stereo[1]
					}
					l1, r1 = stereo[0], stereo[1]
				} else {
					l0, r0 = stereo[(idx-1)*2], stereo[(idx-1)*2+1]
					l1, r1 = stereo[idx*2], stereo[idx*2+1]
				}
				w.ring = append(w.ring, l0+(l1-l0)*frac, r0+(r1-r0)*frac)
				w.resPos += step
			}
			w.resPos -= float64(nFrames)
			w.prevL = stereo[(nFrames-1)*2]
			w.prevR = stereo[(nFrames-1)*2+1]
			w.hasPrev = true
		}
	}

	// Preserve leftover partial frame bytes
	if used < len(raw) {
		remCopy := make([]byte, len(raw)-used)
		copy(remCopy, raw[used:])
		w.rem = remCopy
	} else {
		w.rem = w.rem[:0]
	}

	// Encode and emit every complete 20ms (960-frame = 1920-float) stereo Opus packet
	const chunkFloats = 960 * 2
	for len(w.ring) >= chunkFloats {
		nBytes, err := w.enc.EncodeFloat(w.ring[:chunkFloats], 960, w.outBuf)
		copy(w.ring, w.ring[chunkFloats:])
		w.ring = w.ring[:len(w.ring)-chunkFloats]
		if err != nil {
			return 0, err
		}
		if nBytes > 0 {
			pkt := make([]byte, nBytes)
			copy(pkt, w.outBuf[:nBytes])
			if err := w.track.WriteSample(media.Sample{
				Data:     pkt,
				Duration: 20 * time.Millisecond,
			}, nil); err != nil {
				return 0, err
			}
		}
	}

	return len(p), nil
}
