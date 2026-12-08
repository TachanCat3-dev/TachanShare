//go:debug tlsmlkem=0

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"math/bits"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/livekit/mediatransportutil/pkg/pacer"
	"github.com/livekit/protocol/livekit"
	lksdk "github.com/livekit/server-sdk-go/v2"
	dtlsElliptic "github.com/pion/dtls/v3/pkg/crypto/elliptic"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/cc"
	"github.com/pion/interceptor/pkg/flexfec"
	"github.com/pion/interceptor/pkg/gcc"
	"github.com/pion/interceptor/pkg/twcc"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/h264reader"
	"github.com/pion/webrtc/v4/pkg/media/h265reader"
	"github.com/pion/webrtc/v4/pkg/media/ivfreader"
)

var (
	errRoomDisconnected = errors.New("与 LiveKit 房间连接已断开")
	errFatalToken       = errors.New("fatal token error")
)

type tokenResp struct {
	Token      string `json:"token"`
	WsURL      string `json:"wsUrl"`
	Room       string `json:"room"`
	Node       string `json:"node"`
	NodeShort  string `json:"nodeShort"`
	MaxBitrate int    `json:"maxBitrate"`
	Error      string `json:"error"`
}

type ShareConfig struct {
	Server     string `json:"server"`
	Name       string `json:"name"`
	Room       string `json:"room"`
	Password   string `json:"password"`
	Node       string `json:"node"`
	TargetType string `json:"targetType"` // "monitor" (default) or "window"
	Monitor    int    `json:"monitor"`
	HMonitor   string `json:"hmonitor"`   // decimal uint64 HMONITOR string
	HWND       string `json:"hwnd"`       // decimal uint64 HWND string
	Res        string `json:"res"`        // "1080p", "1440p", "720p"
	FPS        int    `json:"fps"`        // 60 or 30
	Mbps       int    `json:"mbps"`       // 4..25
	Codec      string `json:"codec"`      // "h265" or "h264"
	Capture    string `json:"capture"`    // "auto", "gfxcapture", "ddagrab"
	Audio         bool   `json:"audio"`         // capture Windows desktop audio (WASAPI loopback)
	OwnerIdentity string `json:"ownerIdentity"` // browser participant identity owning this native publisher
	OwnerClientID string `json:"ownerClientId,omitempty"`
	Transport     string `json:"transport,omitempty"`
	Origin        string `json:"origin,omitempty"`
	FFmpeg        string `json:"ffmpeg"`
	AutoExit   bool   `json:"autoExit"`
}

type SessionState struct {
	mu            sync.Mutex
	gen           uint64
	running       bool
	status        string
	fps           int64
	kbps          int64
	codec         string
	encoder       string
	res           string
	audio         bool
	mbps          int
	lim           string
	lastError     string
	targetType    string
	targetLabel   string
	roomURL       string
	roomName      string
	node          string
	autoExit      bool
	lastHeartbeat int64
	activeCfg     ShareConfig
	updateCh      chan ShareConfig
	cancel        context.CancelFunc
	done          chan struct{}
	tray          *trayIcon
	shutdownFn    func()
}

func (s *SessionState) snapshot() map[string]any {
	_, exeHash := getSelfExeInfo()
	s.mu.Lock()
	defer s.mu.Unlock()
	regOk, regCmd := isProtocolRegistered()
	return map[string]any{
		"running":     s.running,
		"status":      s.status,
		"fps":         atomic.LoadInt64(&s.fps),
		"kbps":        atomic.LoadInt64(&s.kbps),
		"codec":       s.codec,
		"encoder":     s.encoder,
		"res":         s.res,
		"audio":       s.audio,
		"mbps":        s.mbps,
		"lim":         s.lim,
		"lastError":   s.lastError,
		"targetType":  s.targetType,
		"targetLabel": s.targetLabel,
		"room":        s.roomName,
		"node":        s.node,
		"roomUrl":     s.roomURL,
		"autoExit":    s.autoExit,
		"registered":  regOk,
		"regCommand":  regCmd,
		"exeSha256":   exeHash,
		"selfUpdate":  true,
	}
}

var (
	selfExeOnce sync.Once
	selfExePath string
	selfExeHash string
)

func getSelfExeInfo() (string, string) {
	selfExeOnce.Do(func() {
		exe, err := os.Executable()
		if err != nil {
			return
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
			exe = resolved
		}
		selfExePath = exe
		f, err := os.Open(exe)
		if err != nil {
			return
		}
		defer f.Close()
		h := sha256.New()
		if _, err := io.Copy(h, f); err == nil {
			selfExeHash = hex.EncodeToString(h.Sum(nil))
		}
	})
	return selfExePath, selfExeHash
}

func cleanupOldExe() {
	exePath, _ := getSelfExeInfo()
	if exePath == "" {
		return
	}
	oldPath := exePath + ".old"
	if _, err := os.Stat(oldPath); err != nil {
		return
	}
	go func() {
		for i := 0; i < 15; i++ {
			if err := os.Remove(oldPath); err == nil || os.IsNotExist(err) {
				return
			}
			time.Sleep(300 * time.Millisecond)
		}
	}()
}

func setupLogging() {
	logPath := filepath.Join(os.TempDir(), "TachanShare.log")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err == nil {
		log.SetOutput(f)
	}
}

func findFFmpeg(explicit string) string {
	if explicit != "" {
		if _, err := os.Stat(explicit); err == nil {
			return explicit
		}
	}
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), "ffmpeg.exe")
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	if home != "" {
		matches, _ := filepath.Glob(filepath.Join(home, "AppData", "Local", "hermes", "tools", "ffmpeg-*", "bin", "ffmpeg.exe"))
		if len(matches) > 0 {
			return matches[0]
		}
	}
	return "ffmpeg"
}

func fetchToken(cfg ShareConfig) (*tokenResp, error) {
	reqMap := map[string]string{
		"name":     cfg.Name,
		"room":     cfg.Room,
		"password": cfg.Password,
		"node":     cfg.Node,
	}
	if strings.TrimSpace(cfg.OwnerIdentity) != "" {
		reqMap["ownerIdentity"] = strings.TrimSpace(cfg.OwnerIdentity)
	}
	if strings.TrimSpace(cfg.OwnerClientID) != "" {
		reqMap["ownerClientId"] = strings.TrimSpace(cfg.OwnerClientID)
	}
	body, _ := json.Marshal(reqMap)
	url := strings.TrimRight(cfg.Server, "/") + "/api/token"
	trp := http.DefaultTransport.(*http.Transport).Clone()
	trp.TLSClientConfig = &tls.Config{
		CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384},
	}
	client := &http.Client{Timeout: 12 * time.Second, Transport: trp}
	resp, err := client.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var tr tokenResp
	if err := json.Unmarshal(raw, &tr); err != nil {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(raw))
	}
	if resp.StatusCode != 200 || tr.Token == "" {
		msg := tr.Error
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusTooManyRequests {
			return nil, fmt.Errorf("%w: %s", errFatalToken, msg)
		}
		return nil, fmt.Errorf("%s", msg)
	}
	return &tr, nil
}

func parseUint64Str(s string) uint64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func computeOutputSize(srcW, srcH int, res string) (int, int) {
	boxW, boxH := 1920, 1080
	switch strings.ToLower(res) {
	case "720p":
		boxW, boxH = 1280, 720
	case "1440p", "native":
		boxW, boxH = 2560, 1440
	default:
		boxW, boxH = 1920, 1080
	}
	if srcW <= 0 || srcH <= 0 {
		return boxW, boxH
	}
	maxW, maxH := boxW, boxH
	if srcH > srcW {
		// Portrait monitor/window: preserve orientation within the same pixel budget.
		maxW, maxH = boxH, boxW
	}
	outW, outH := srcW, srcH
	if outW > maxW || outH > maxH {
		scaleW := float64(maxW) / float64(srcW)
		scaleH := float64(maxH) / float64(srcH)
		scale := scaleW
		if scaleH < scale {
			scale = scaleH
		}
		outW = int(float64(srcW)*scale + 0.5)
		outH = int(float64(srcH)*scale + 0.5)
	}
	// NVENC requires even width/height >= 64.
	outW = outW &^ 1
	outH = outH &^ 1
	if outW < 64 {
		outW = 64
	}
	if outH < 64 {
		outH = 64
	}
	return outW, outH
}

type encoderChoice struct {
	codec   string // "av1", "h265", "h264"
	encoder string // e.g. "av1_nvenc", "hevc_amf", "libx264"
	diag    string // e.g. "原生硬编(AV1 NVENC)"
	hwZero  bool   // true for NVENC direct d3d11 input
	pixFmt  string // "" if hwZero, "nv12" for AMF/QSV, "yuv420p" for libx264
}

var (
	encProbeMu    sync.Mutex
	encProbeCache = map[string]encoderChoice{}
)

func probeOneEncoder(ffmpegPath, encoder string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	pix := "nv12"
	if encoder == "libx264" {
		pix = "yuv420p"
	}
	cmd := exec.CommandContext(ctx, ffmpegPath,
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=black:s=256x256:r=30",
		"-frames:v", "1", "-pix_fmt", pix,
		"-c:v", encoder, "-f", "null", "-",
	)
	configureHiddenCmd(cmd)
	return cmd.Run() == nil
}

func selectEncoder(ffmpegPath, reqCodec string) encoderChoice {
	req := strings.ToLower(strings.TrimSpace(reqCodec))
	switch req {
	case "h264", "h265", "av1":
	default:
		req = "av1"
	}

	cacheKey := ffmpegPath + "|" + req
	encProbeMu.Lock()
	if cached, ok := encProbeCache[cacheKey]; ok {
		encProbeMu.Unlock()
		return cached
	}
	encProbeMu.Unlock()

	av1List := []encoderChoice{
		{codec: "av1", encoder: "av1_nvenc", diag: "原生硬编(AV1 NVENC)", hwZero: true},
		{codec: "av1", encoder: "av1_amf", diag: "原生硬编(AV1 AMF)", pixFmt: "nv12"},
		{codec: "av1", encoder: "av1_qsv", diag: "原生硬编(AV1 QSV)", pixFmt: "nv12"},
	}
	h265List := []encoderChoice{
		{codec: "h265", encoder: "hevc_nvenc", diag: "原生硬编(H265 NVENC)", hwZero: true},
		{codec: "h265", encoder: "hevc_amf", diag: "原生硬编(H265 AMF)", pixFmt: "nv12"},
		{codec: "h265", encoder: "hevc_qsv", diag: "原生硬编(H265 QSV)", pixFmt: "nv12"},
	}
	h264List := []encoderChoice{
		{codec: "h264", encoder: "h264_nvenc", diag: "原生硬编(H264 NVENC)", hwZero: true},
		{codec: "h264", encoder: "h264_amf", diag: "原生硬编(H264 AMF)", pixFmt: "nv12"},
		{codec: "h264", encoder: "h264_qsv", diag: "原生硬编(H264 QSV)", pixFmt: "nv12"},
		{codec: "h264", encoder: "libx264", diag: "原生软编(H264 CPU)", pixFmt: "yuv420p"},
	}

	var candidates []encoderChoice
	switch req {
	case "h264":
		candidates = h264List
	case "h265":
		candidates = append(candidates, h265List...)
		candidates = append(candidates, h264List...)
	default:
		candidates = append(candidates, av1List...)
		candidates = append(candidates, h264List...)
	}

	chosen := h264List[len(h264List)-1]
	for _, cand := range candidates {
		if probeOneEncoder(ffmpegPath, cand.encoder) {
			chosen = cand
			log.Printf("[encoder] requested=%s -> selected=%s (%s)", req, cand.encoder, cand.codec)
			break
		}
		log.Printf("[encoder] probe failed: %s", cand.encoder)
	}

	encProbeMu.Lock()
	encProbeCache[cacheKey] = chosen
	encProbeMu.Unlock()
	return chosen
}

func buildFFmpegArgs(cfg ShareConfig, ffmpegPath string, gopMs int) ([]string, int, int, string, string, string, string) {
	fps := cfg.FPS
	if fps <= 0 {
		fps = 60
	}
	mbps := cfg.Mbps
	if mbps <= 0 {
		mbps = 8
	}

	targetType := strings.ToLower(strings.TrimSpace(cfg.TargetType))
	hwnd := parseUint64Str(cfg.HWND)
	hmon := parseUint64Str(cfg.HMonitor)
	if targetType == "" {
		if hwnd > 0 {
			targetType = "window"
		} else {
			targetType = "monitor"
		}
	}

	srcW, srcH, targetLabel := getTargetNativeSize(targetType, cfg.Monitor, hmon, hwnd)
	w, h := computeOutputSize(srcW, srcH, cfg.Res)

	capMode := strings.ToLower(cfg.Capture)
	if targetType == "window" {
		capMode = "gfxcapture"
	} else if capMode == "" || capMode == "auto" {
		capMode = "gfxcapture"
	}

	var filter string
	if capMode == "ddagrab" && targetType == "monitor" {
		filter = fmt.Sprintf("ddagrab=output_idx=%d:framerate=%d:draw_mouse=1", cfg.Monitor, fps)
		if srcW > 0 && srcH > 0 {
			w, h = srcW&^1, srcH&^1
		}
	} else {
		capMode = "gfxcapture"
		var srcSel string
		if targetType == "window" && hwnd > 0 {
			srcSel = fmt.Sprintf("hwnd=%d", hwnd)
		} else if hmon > 0 {
			srcSel = fmt.Sprintf("hmonitor=%d", hmon)
		} else {
			srcSel = fmt.Sprintf("monitor_idx=%d", cfg.Monitor)
		}
		// Give gfxcapture a small jitter margin (~8%) so 16.1ms frames from 60fps videos/games aren't dropped by a strict 16.67ms gate.
		capMaxFPS := fps + max(2, fps/12)
		// resize_mode=scale_aspect avoids top-left cropping when capturing a 2560x1440 monitor or resizable window into 1080p/720p.
		// scale_mode=bilinear keeps D3D11 scaling fast enough for steady 60fps capture without stalling on bicubic.
		filter = fmt.Sprintf("gfxcapture=%s:max_framerate=%d:width=%d:height=%d:resize_mode=scale_aspect:scale_mode=bilinear:capture_cursor=1:display_border=0", srcSel, capMaxFPS, w, h)
	}

	// Clamp inter-frame PTS gaps to <=500ms so brief static pauses aren't squashed (avoiding
	// fps dips and RTCP clock skew), while a multi-second DWM/GPU stall still won't trigger a
	// multi-second CFR frame-duplication burst when capture resumes.
	filter = filter + ",setpts='if(eq(N,0),0,PREV_OUTPTS+min(PTS-PREV_INPTS,0.5/TB))'"

	choice := selectEncoder(ffmpegPath, cfg.Codec)
	codec := choice.codec
	encName := choice.encoder
	if !choice.hwZero && choice.pixFmt != "" {
		filter = filter + ",hwdownload,format=bgra,format=" + choice.pixFmt
	}

	// Use exact target bitrate with CFR output (-r <fps> -fps_mode cfr) so CBR saturates the
	// requested Mbps even when gfxcapture runs at slightly higher max_framerate for VSync margin.
	encKbps := mbps * 1000
	br := fmt.Sprintf("%dk", encKbps)
	// Tight VBV (~3 frames) + -ldkfs 3 keeps IDR keyframes small (~30-100KB) so they drain quickly
	// over cross-border UDP links without pacer head-of-line stalls.
	buf := fmt.Sprintf("%dk", max(300, encKbps*3/fps))
	// Dynamic GOP: 2s when link is clean (low burst), tightening to 1s / 0.5s under congestion
	// so viewers recover from dropped packets in <=0.5-1s even without on-demand FFmpeg PLI.
	if gopMs <= 0 || gopMs > 2000 {
		gopMs = 2000
	}
	gopFrames := max(15, (fps*gopMs+500)/1000)
	gop := strconv.Itoa(gopFrames)

	args := []string{
		"-hide_banner", "-loglevel", "warning",
		"-init_hw_device", "d3d11va=d3d",
		"-filter_hw_device", "d3d",
		"-filter_complex", filter,
		"-r", strconv.Itoa(fps),
		"-fps_mode", "cfr",
	}

	// NOTE: Keep -spatial-aq OFF across NVENC codecs — Spatial AQ submits CUDA compute kernels
	// onto the 3D/Compute queue and stalls to single-digit FPS under DX12 games/Unity.
	switch encName {
	case "av1_nvenc":
		args = append(args,
			"-c:v", "av1_nvenc",
			"-preset", "p1", "-tune", "ull", "-zerolatency", "1",
			"-rc", "cbr", "-b:v", br, "-maxrate", br, "-bufsize", buf,
			"-g", gop, "-bf", "0", "-ldkfs", "3", "-forced-idr", "1",
			"-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709",
			"-flush_packets", "1", "-f", "ivf", "pipe:1",
		)
	case "av1_amf":
		args = append(args,
			"-c:v", "av1_amf",
			"-usage", "ultralowlatency", "-rc", "cbr", "-b:v", br, "-maxrate", br, "-bufsize", buf,
			"-g", gop, "-header_insertion_mode", "gop", "-forced_idr", "1",
			"-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709",
			"-flush_packets", "1", "-f", "ivf", "pipe:1",
		)
	case "av1_qsv":
		args = append(args,
			"-c:v", "av1_qsv",
			"-preset", "veryfast", "-b:v", br, "-maxrate", br, "-bufsize", buf,
			"-g", gop, "-bf", "0", "-forced_idr", "1",
			"-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709",
			"-flush_packets", "1", "-f", "ivf", "pipe:1",
		)
	case "hevc_nvenc":
		args = append(args,
			"-c:v", "hevc_nvenc",
			"-preset", "p1", "-tune", "ull", "-zerolatency", "1",
			"-rc", "cbr", "-b:v", br, "-maxrate", br, "-bufsize", buf,
			"-g", gop, "-bf", "0", "-ldkfs", "3", "-forced-idr", "1", "-aud", "1",
			"-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709",
			"-flush_packets", "1", "-f", "hevc", "pipe:1",
		)
	case "hevc_amf":
		args = append(args,
			"-c:v", "hevc_amf",
			"-usage", "ultralowlatency", "-rc", "cbr", "-b:v", br, "-maxrate", br, "-bufsize", buf,
			"-g", gop, "-header_insertion_mode", "idr", "-forced_idr", "1", "-aud", "1",
			"-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709",
			"-flush_packets", "1", "-f", "hevc", "pipe:1",
		)
	case "hevc_qsv":
		args = append(args,
			"-c:v", "hevc_qsv",
			"-preset", "veryfast", "-b:v", br, "-maxrate", br, "-bufsize", buf,
			"-g", gop, "-bf", "0", "-forced_idr", "1", "-aud", "1",
			"-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709",
			"-flush_packets", "1", "-f", "hevc", "pipe:1",
		)
	case "h264_nvenc":
		args = append(args,
			"-c:v", "h264_nvenc",
			"-preset", "p1", "-tune", "ull", "-zerolatency", "1",
			"-rc", "cbr", "-b:v", br, "-maxrate", br, "-bufsize", buf,
			"-g", gop, "-bf", "0", "-ldkfs", "3", "-profile:v", "baseline", "-forced-idr", "1", "-aud", "1",
			"-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709",
			"-flush_packets", "1", "-f", "h264", "pipe:1",
		)
	case "h264_amf":
		args = append(args,
			"-c:v", "h264_amf",
			"-usage", "ultralowlatency", "-rc", "cbr", "-b:v", br, "-maxrate", br, "-bufsize", buf,
			"-g", gop, "-bf", "0", "-forced_idr", "1", "-aud", "1",
			"-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709",
			"-flush_packets", "1", "-f", "h264", "pipe:1",
		)
	case "h264_qsv":
		args = append(args,
			"-c:v", "h264_qsv",
			"-preset", "veryfast", "-b:v", br, "-maxrate", br, "-bufsize", buf,
			"-g", gop, "-bf", "0", "-profile:v", "baseline", "-forced_idr", "1", "-aud", "1",
			"-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709",
			"-flush_packets", "1", "-f", "h264", "pipe:1",
		)
	default:
		encName = "libx264"
		codec = "h264"
		args = append(args,
			"-c:v", "libx264",
			"-preset", "ultrafast", "-tune", "zerolatency",
			"-b:v", br, "-maxrate", br, "-bufsize", buf,
			"-g", gop, "-bf", "0", "-profile:v", "baseline",
			"-x264-params", "aud=1:repeat-headers=1:scenecut=0",
			"-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709",
			"-flush_packets", "1", "-f", "h264", "pipe:1",
		)
	}
	return args, w, h, codec, fmt.Sprintf("%s+%s", capMode, encName), choice.diag, targetLabel
}

// rtpPllClock generates steady 90kHz RTP timestamps gently phase-locked to wall-clock time.
// This eliminates FFmpeg pipe scheduling jitter (micro-judder) and prevents server-sdk-go's
// <1ms clamping from drifting the video RTP clock ahead of real time & audio.
type rtpPllClock struct {
	fps              int
	nominalTicks     float64
	emaIntervalTicks float64
	started          bool
	startWall        time.Time
	lastWall         time.Time
	curFloat         float64
	lastUint         uint32
}

func newRTPPllClock(fps int) *rtpPllClock {
	if fps <= 0 {
		fps = 60
	}
	nom := 90000.0 / float64(fps)
	return &rtpPllClock{
		fps:              fps,
		nominalTicks:     nom,
		emaIntervalTicks: nom,
	}
}

func (c *rtpPllClock) setFPS(fps int) {
	if fps <= 0 {
		fps = 60
	}
	c.fps = fps
	c.nominalTicks = 90000.0 / float64(fps)
	c.emaIntervalTicks = c.nominalTicks
}

func (c *rtpPllClock) next(now time.Time) uint32 {
	const (
		baseRTP     = 100000.0
		minStep     = 180.0   // 2ms minimum forward step (strictly > 1ms Duration floor)
		maxGentle   = 450.0   // <=5ms/frame gentle trim around adaptive EMA interval
		snapThresh  = 2700.0  // >30ms real drift -> track wall clock smoothly instead of waiting for 250ms jump
		maxSnapStep = 90000.0 // cap single-frame jump at 1000ms
	)
	if !c.started {
		c.started = true
		c.startWall = now
		c.lastWall = now
		if c.emaIntervalTicks <= 0 {
			c.emaIntervalTicks = c.nominalTicks
		}
		c.curFloat = baseRTP
		c.lastUint = uint32(baseRTP)
		return c.lastUint
	}

	dtTicks := now.Sub(c.lastWall).Seconds() * 90000.0
	c.lastWall = now
	emaSample := dtTicks
	if emaSample < minStep {
		emaSample = minStep
	} else if emaSample > 18000.0 {
		emaSample = 18000.0
	}
	c.emaIntervalTicks = c.emaIntervalTicks*0.8 + emaSample*0.2

	wallRTP := baseRTP + now.Sub(c.startWall).Seconds()*90000.0
	expected := c.curFloat + c.emaIntervalTicks
	errTicks := wallRTP - expected

	var step float64
	if math.Abs(errTicks) > snapThresh {
		step = wallRTP - c.curFloat
		if step < minStep {
			step = minStep
		}
		if step > maxSnapStep {
			step = maxSnapStep
		}
	} else {
		adj := errTicks * 0.15
		if adj > maxGentle {
			adj = maxGentle
		} else if adj < -maxGentle {
			adj = -maxGentle
		}
		step = c.emaIntervalTicks + adj
		if step < minStep {
			step = minStep
		}
	}

	c.curFloat += step
	ts := uint32(int64(math.Round(c.curFloat)))
	delta := ts - c.lastUint
	if delta < 180 || delta > (1<<31) {
		ts = c.lastUint + 180
	}
	if ts == 0 {
		ts = 1
	}
	c.lastUint = ts
	return ts
}

func streamAV1(ctx context.Context, r io.Reader, track *lksdk.LocalTrack, pll *rtpPllClock, frameCounter, byteCounter *int64) error {
	ir, _, err := ivfreader.NewWith(r)
	if err != nil {
		return err
	}
	for {
		if ctx.Err() != nil {
			return nil
		}
		frame, _, err := ir.ParseNextFrame()
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if len(frame) == 0 {
			continue
		}
		atomic.AddInt64(frameCounter, 1)
		atomic.AddInt64(byteCounter, int64(len(frame)))
		if err := track.WriteSample(media.Sample{
			Data:            frame,
			PacketTimestamp: pll.next(time.Now()),
			Duration:        time.Millisecond,
		}, nil); err != nil {
			return err
		}
	}
}

func isH265VCL(nalType h265reader.NalUnitType) bool {
	return nalType <= 31
}

type audioBypassPacer struct {
	video pacer.Pacer
	audio pacer.Pacer
}

func (p *audioBypassPacer) Start() {
	p.video.Start()
	p.audio.Start()
}

func (p *audioBypassPacer) Stop() {
	p.video.Stop()
	p.audio.Stop()
}

func (p *audioBypassPacer) SetInterval(interval time.Duration) {
	p.video.SetInterval(interval)
	p.audio.SetInterval(interval)
}

func (p *audioBypassPacer) SetBitrate(bitrate int) {
	p.video.SetBitrate(bitrate)
	p.audio.SetBitrate(bitrate)
}

func (p *audioBypassPacer) Enqueue(pkt *pacer.Packet) {
	// Bypass video leaky bucket for Opus (PT 111) / RED (PT 63) so video keyframes never block audio.
	if pkt != nil && pkt.Header != nil && (pkt.Header.PayloadType == 111 || pkt.Header.PayloadType == 63) {
		p.audio.Enqueue(pkt)
		return
	}
	p.video.Enqueue(pkt)
}

type audioBypassPacerFactory struct {
	videoFactory pacer.Factory
	audioFactory pacer.Factory
	mu           sync.Mutex
	pacers       []*audioBypassPacer
}

func (f *audioBypassPacerFactory) NewPacer() (pacer.Pacer, error) {
	v, err := f.videoFactory.NewPacer()
	if err != nil {
		return nil, err
	}
	a, err := f.audioFactory.NewPacer()
	if err != nil {
		return nil, err
	}
	p := &audioBypassPacer{video: v, audio: a}
	f.mu.Lock()
	f.pacers = append(f.pacers, p)
	f.mu.Unlock()
	return p, nil
}

func (f *audioBypassPacerFactory) SetVideoBitrate(bitrate int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.pacers {
		p.video.SetBitrate(bitrate)
	}
}

func calcVideoPacerBitrateKbps(kbps int) int {
	if kbps < 1500 {
		kbps = 1500
	}
	// Tight Discord-style pacing spreads frame packets across the full frame interval (16.67ms @ 60fps),
	// preventing cross-ocean UDP micro-bursts and ECMP reordering while keeping headroom for keyframes.
	mult := 1.14
	extra := 500_000
	if kbps > 15000 {
		mult = 1.10
		extra = 600_000
	}
	pb := int(float64(kbps)*1000.0*mult) + extra
	if pb < 2_500_000 {
		pb = 2_500_000
	}
	return pb
}

func calcVideoPacerBitrate(mbps int) int {
	if mbps < 2 {
		mbps = 2
	}
	return calcVideoPacerBitrateKbps(mbps * 1000)
}

func formatBitrateTag(kbps int) string {
	if kbps <= 0 {
		return "0M"
	}
	if kbps%1000 == 0 {
		return fmt.Sprintf("%dM", kbps/1000)
	}
	return fmt.Sprintf("%.1fM", float64(kbps)/1000.0)
}

// rtcpCongestionMonitor tracks incoming RTCP NACK / ReceiverReport loss / PLI feedback
// from LiveKit SFU so TachanShare can detect link saturation (e.g. 50Mbps on a 30Mbps uplink)
// and automatically step down FFmpeg bitrate before an infinite retransmission storm develops.
type rtcpCongestionMonitor struct {
	nackPkts    int64
	pliCount    int64
	maxFracLost uint32
	pliMu       sync.Mutex
	onPLI       func()
	lastPLINs   int64
}

func (m *rtcpCongestionMonitor) setOnPLI(fn func()) {
	m.pliMu.Lock()
	m.onPLI = fn
	m.pliMu.Unlock()
}

func (m *rtcpCongestionMonitor) triggerPLI() {
	now := time.Now().UnixNano()
	prev := atomic.LoadInt64(&m.lastPLINs)
	if now-prev < int64(1500*time.Millisecond) {
		return
	}
	if !atomic.CompareAndSwapInt64(&m.lastPLINs, prev, now) {
		return
	}
	m.pliMu.Lock()
	fn := m.onPLI
	m.pliMu.Unlock()
	if fn != nil {
		go fn()
	}
}

func (m *rtcpCongestionMonitor) recordLoss(frac uint8) {
	v := uint32(frac)
	for {
		cur := atomic.LoadUint32(&m.maxFracLost)
		if v <= cur {
			return
		}
		if atomic.CompareAndSwapUint32(&m.maxFracLost, cur, v) {
			return
		}
	}
}

func (m *rtcpCongestionMonitor) snapshotAndReset() (nackPkts, pliCount int64, maxFracLost uint8) {
	nackPkts = atomic.SwapInt64(&m.nackPkts, 0)
	pliCount = atomic.SwapInt64(&m.pliCount, 0)
	maxFracLost = uint8(atomic.SwapUint32(&m.maxFracLost, 0))
	return
}

type rtcpCongestionInterceptor struct {
	interceptor.NoOp
	mon *rtcpCongestionMonitor
}

func (ci *rtcpCongestionInterceptor) BindRTCPReader(reader interceptor.RTCPReader) interceptor.RTCPReader {
	return interceptor.RTCPReaderFunc(func(b []byte, a interceptor.Attributes) (int, interceptor.Attributes, error) {
		n, attr, err := reader.Read(b, a)
		if err == nil && n > 0 && ci.mon != nil {
			if pkts, uerr := rtcp.Unmarshal(b[:n]); uerr == nil {
				for _, pkt := range pkts {
					switch p := pkt.(type) {
					case *rtcp.TransportLayerNack:
						var cnt int64
						for _, np := range p.Nacks {
							cnt += 1 + int64(bits.OnesCount16(uint16(np.LostPackets)))
						}
						if cnt > 0 {
							atomic.AddInt64(&ci.mon.nackPkts, cnt)
						}
					case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
						atomic.AddInt64(&ci.mon.pliCount, 1)
						ci.mon.triggerPLI()
					case *rtcp.ReceiverReport:
						for _, rep := range p.Reports {
							ci.mon.recordLoss(rep.FractionLost)
						}
					}
				}
			}
		}
		return n, attr, err
	})
}

type rtcpCongestionFactory struct {
	mon *rtcpCongestionMonitor
}

func (f *rtcpCongestionFactory) NewInterceptor(_ string) (interceptor.Interceptor, error) {
	return &rtcpCongestionInterceptor{mon: f.mon}, nil
}

type adaptiveFlexFECController struct {
	mediaPackets atomic.Int32
	fecPackets   atomic.Int32
	fecSent      atomic.Int64
	bound        atomic.Bool
	fecPT        atomic.Uint32
	fecSSRC      atomic.Uint32
}

func (c *adaptiveFlexFECController) setRatio(mediaN, fecN int) {
	if mediaN <= 0 || fecN <= 0 {
		c.mediaPackets.Store(0)
		c.fecPackets.Store(0)
		return
	}
	c.mediaPackets.Store(int32(mediaN))
	c.fecPackets.Store(int32(fecN))
}

func (c *adaptiveFlexFECController) currentPct() int {
	m := int(c.mediaPackets.Load())
	f := int(c.fecPackets.Load())
	if m <= 0 || f <= 0 {
		return 0
	}
	return int(math.Round(float64(f) * 100.0 / float64(m)))
}

func (c *adaptiveFlexFECController) snapshotSent() int64 {
	return c.fecSent.Swap(0)
}

type adaptiveFlexFECFactory struct {
	ctrl *adaptiveFlexFECController
}

func (f *adaptiveFlexFECFactory) NewInterceptor(_ string) (interceptor.Interceptor, error) {
	return &adaptiveFlexFECInterceptor{
		ctrl:    f.ctrl,
		encFac:  flexfec.FlexEncoder03Factory{},
		streams: make(map[uint32]*flexFECStreamState),
	}, nil
}

type flexFECStreamState struct {
	mu           sync.Mutex
	encoder      flexfec.FlexEncoder
	packetBuffer []rtp.Packet
	lastSeq      uint16
	hasLastSeq   bool
	errLogCount  int
}

type adaptiveFlexFECInterceptor struct {
	interceptor.NoOp
	ctrl    *adaptiveFlexFECController
	encFac  flexfec.EncoderFactory
	mu      sync.Mutex
	streams map[uint32]*flexFECStreamState
}

func (fi *adaptiveFlexFECInterceptor) BindLocalStream(
	info *interceptor.StreamInfo, writer interceptor.RTPWriter,
) interceptor.RTPWriter {
	if info == nil || info.PayloadTypeForwardErrorCorrection == 0 || info.SSRCForwardErrorCorrection == 0 {
		return writer
	}
	if !strings.HasPrefix(strings.ToLower(info.MimeType), "video/") {
		return writer
	}
	mediaSSRC := info.SSRC
	st := &flexFECStreamState{
		encoder:      fi.encFac.NewEncoder(info.PayloadTypeForwardErrorCorrection, info.SSRCForwardErrorCorrection),
		packetBuffer: make([]rtp.Packet, 0, 16),
	}
	fi.mu.Lock()
	fi.streams[mediaSSRC] = st
	fi.mu.Unlock()

	if fi.ctrl != nil {
		fi.ctrl.bound.Store(true)
		fi.ctrl.fecPT.Store(uint32(info.PayloadTypeForwardErrorCorrection))
		fi.ctrl.fecSSRC.Store(info.SSRCForwardErrorCorrection)
	}
	log.Printf("[flexfec] bound video ssrc=%d mime=%s fecPT=%d fecSSRC=%d",
		mediaSSRC, info.MimeType, info.PayloadTypeForwardErrorCorrection, info.SSRCForwardErrorCorrection)

	return interceptor.RTPWriterFunc(func(header *rtp.Header, payload []byte, attributes interceptor.Attributes) (int, error) {
		n, err := writer.Write(header, payload, attributes)
		if err != nil || fi.ctrl == nil || header == nil || header.SSRC != mediaSSRC {
			return n, err
		}
		mediaN := int(fi.ctrl.mediaPackets.Load())
		fecN := int(fi.ctrl.fecPackets.Load())
		if mediaN <= 0 || fecN <= 0 {
			st.mu.Lock()
			if len(st.packetBuffer) > 0 {
				st.packetBuffer = st.packetBuffer[:0]
			}
			st.mu.Unlock()
			return n, nil
		}

		plCopy := make([]byte, len(payload))
		copy(plCopy, payload)
		pkt := rtp.Packet{
			Header:  header.Clone(),
			Payload: plCopy,
		}

		var fecPkts []rtp.Packet
		skipPkt := false
		st.mu.Lock()
		if st.hasLastSeq {
			diff := int16(header.SequenceNumber - st.lastSeq)
			if diff <= 0 {
				skipPkt = true
			} else if diff > 1 {
				st.packetBuffer = st.packetBuffer[:0]
			}
		}
		if !skipPkt {
			st.lastSeq = header.SequenceNumber
			st.hasLastSeq = true
			st.packetBuffer = append(st.packetBuffer, pkt)
			if len(st.packetBuffer) >= mediaN {
				fecPkts = st.encoder.EncodeFec(st.packetBuffer, uint32(fecN))
				st.packetBuffer = st.packetBuffer[:0]
			}
		}
		st.mu.Unlock()
		if skipPkt {
			return n, nil
		}

		for i := range fecPkts {
			hdr := fecPkts[i].Header
			if _, ferr := writer.Write(&hdr, fecPkts[i].Payload, attributes); ferr == nil {
				fi.ctrl.fecSent.Add(1)
			} else {
				st.mu.Lock()
				st.errLogCount++
				ec := st.errLogCount
				st.mu.Unlock()
				if ec <= 3 {
					log.Printf("[flexfec] write error: %v", ferr)
				}
			}
		}
		return n, nil
	})
}

func (fi *adaptiveFlexFECInterceptor) UnbindLocalStream(info *interceptor.StreamInfo) {
	if info == nil {
		return
	}
	fi.mu.Lock()
	delete(fi.streams, info.SSRC)
	fi.mu.Unlock()
}

type viewerCongestionReport struct {
	Type        string  `json:"t"`
	Target      string  `json:"target"`
	LossPct     float64 `json:"lossPct"`
	FreezeDelta int     `json:"freezeDelta"`
	NackDelta   int     `json:"nackDelta"`
	FPS         int     `json:"fps"`
	RttMs       int     `json:"rttMs,omitempty"`
	JbMs        int     `json:"jbMs,omitempty"`
}

// viewerCongestionMonitor aggregates downstream congestion feedback sent by remote web viewers
// over LiveKit DataChannel so TachanShare reacts even when publisher->SFU uplink has 0% loss
// but SFU->viewer downlink is saturated (e.g. cross-ocean 30M VPS bottleneck).
type viewerCongestionMonitor struct {
	mu     sync.Mutex
	byPeer map[string]viewerCongestionReport
}

func (m *viewerCongestionMonitor) record(senderID string, r viewerCongestionReport) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.byPeer == nil {
		m.byPeer = make(map[string]viewerCongestionReport)
	}
	if senderID == "" {
		senderID = "_anon"
	}
	cur := m.byPeer[senderID]
	if r.LossPct > cur.LossPct {
		cur.LossPct = r.LossPct
	}
	if r.FreezeDelta > cur.FreezeDelta {
		cur.FreezeDelta = r.FreezeDelta
	}
	if r.NackDelta > cur.NackDelta {
		cur.NackDelta = r.NackDelta
	}
	m.byPeer[senderID] = cur
}

func (m *viewerCongestionMonitor) snapshotAndReset() (reports int, maxLoss float64, maxFreezes int, maxNack int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	reports = len(m.byPeer)
	for _, r := range m.byPeer {
		if r.LossPct > maxLoss {
			maxLoss = r.LossPct
		}
		if r.FreezeDelta > maxFreezes {
			maxFreezes = r.FreezeDelta
		}
		if r.NackDelta > maxNack {
			maxNack = r.NackDelta
		}
	}
	clear(m.byPeer)
	return
}

func streamH265(ctx context.Context, r io.Reader, track *lksdk.LocalTrack, pll *rtpPllClock, frameCounter, byteCounter *int64) error {
	hr, err := h265reader.NewReader(r)
	if err != nil {
		return err
	}
	var au bytes.Buffer
	hasVCL := false
	var frameTS time.Time

	flush := func() error {
		if au.Len() == 0 {
			return nil
		}
		ts := frameTS
		if ts.IsZero() {
			ts = time.Now()
		}
		data := append([]byte(nil), au.Bytes()...)
		au.Reset()
		hasVCL = false
		frameTS = time.Time{}
		atomic.AddInt64(frameCounter, 1)
		atomic.AddInt64(byteCounter, int64(len(data)))
		return track.WriteSample(media.Sample{
			Data:            data,
			PacketTimestamp: pll.next(ts),
			Duration:        time.Millisecond,
		}, nil)
	}

	for {
		if ctx.Err() != nil {
			return nil
		}
		nal, err := hr.NextNAL()
		if err != nil {
			if err == io.EOF {
				_ = flush()
				return nil
			}
			return err
		}
		nt := uint8(nal.NalUnitType)
		if hasVCL && (nt == 35 || nt == 32 || nt == 33 || nt <= 31) {
			if err := flush(); err != nil {
				return err
			}
		}
		au.Write([]byte{0, 0, 0, 1})
		au.Write(nal.Data)
		if nt <= 31 {
			if !hasVCL {
				frameTS = time.Now()
			}
			hasVCL = true
		}
	}
}

func streamH264(ctx context.Context, r io.Reader, track *lksdk.LocalTrack, pll *rtpPllClock, frameCounter, byteCounter *int64) error {
	hr, err := h264reader.NewReader(r)
	if err != nil {
		return err
	}
	var au bytes.Buffer
	hasVCL := false
	var frameTS time.Time

	flush := func() error {
		if au.Len() == 0 {
			return nil
		}
		ts := frameTS
		if ts.IsZero() {
			ts = time.Now()
		}
		data := append([]byte(nil), au.Bytes()...)
		au.Reset()
		hasVCL = false
		frameTS = time.Time{}
		atomic.AddInt64(frameCounter, 1)
		atomic.AddInt64(byteCounter, int64(len(data)))
		return track.WriteSample(media.Sample{
			Data:            data,
			PacketTimestamp: pll.next(ts),
			Duration:        time.Millisecond,
		}, nil)
	}

	for {
		if ctx.Err() != nil {
			return nil
		}
		nal, err := hr.NextNAL()
		if err != nil {
			if err == io.EOF {
				_ = flush()
				return nil
			}
			return err
		}
		nt := nal.UnitType
		isVCL := nt == h264reader.NalUnitTypeCodedSliceNonIdr || nt == h264reader.NalUnitTypeCodedSliceIdr
		if hasVCL && (nt == h264reader.NalUnitTypeAUD || nt == h264reader.NalUnitTypeSPS || isVCL) {
			if err := flush(); err != nil {
				return err
			}
		}
		au.Write([]byte{0, 0, 0, 1})
		au.Write(nal.Data)
		if isVCL {
			if !hasVCL {
				frameTS = time.Now()
			}
			hasVCL = true
		}
	}
}

func videoConfigEqual(a, b ShareConfig) bool {
	return videoConfigEqualExceptBitrate(a, b) && a.Mbps == b.Mbps
}

func videoConfigEqualExceptBitrate(a, b ShareConfig) bool {
	return strings.EqualFold(strings.TrimSpace(a.Res), strings.TrimSpace(b.Res)) &&
		a.FPS == b.FPS &&
		strings.EqualFold(strings.TrimSpace(a.Codec), strings.TrimSpace(b.Codec)) &&
		strings.EqualFold(strings.TrimSpace(a.TargetType), strings.TrimSpace(b.TargetType)) &&
		a.Monitor == b.Monitor &&
		strings.TrimSpace(a.HMonitor) == strings.TrimSpace(b.HMonitor) &&
		strings.TrimSpace(a.HWND) == strings.TrimSpace(b.HWND) &&
		strings.EqualFold(strings.TrimSpace(a.Capture), strings.TrimSpace(b.Capture))
}

func runShare(ctx context.Context, cfg ShareConfig, state *SessionState) error {
	if cfg.Server == "" {
		cfg.Server = "https://share.example.com"
	}
	if cfg.FPS <= 0 {
		cfg.FPS = 60
	}
	if cfg.Mbps <= 0 {
		cfg.Mbps = 8
	}
	state.mu.Lock()
	state.status = "正在获取房间凭据..."
	state.roomName = cfg.Room
	state.node = cfg.Node
	state.lim = ""
	state.mu.Unlock()

	tr, err := fetchToken(cfg)
	if err != nil {
		return fmt.Errorf("获取 token 失败: %w", err)
	}
	clampMbps := func(m int) int {
		if m <= 0 {
			m = 8
		}
		if tr.MaxBitrate > 0 && m*1_000_000 > tr.MaxBitrate {
			m = tr.MaxBitrate / 1_000_000
		}
		if m < 4 {
			m = 4
		}
		return m
	}
	cfg.Mbps = clampMbps(cfg.Mbps)
	cfg.Node = tr.Node
	cfg.Room = tr.Room

	ffmpegPath := findFFmpeg(cfg.FFmpeg)

	state.mu.Lock()
	state.status = fmt.Sprintf("正在连接 %s 节点 (%s)...", tr.NodeShort, tr.Room)
	state.roomURL = fmt.Sprintf("%s/?room=%s&node=%s", strings.TrimRight(cfg.Server, "/"), tr.Room, tr.Node)
	state.node = tr.Node
	state.roomName = tr.Room
	state.mu.Unlock()

	stopTimer := enableHighResTimer()
	defer stopTimer()
	stopPrio := boostProcessPriority()
	defer stopPrio()

	// Gentle slow-start: begin native streams at <=10 Mbps when user target > 10 Mbps
	// so GCC TWCC can probe cross-border headroom without starving initial quality.
	slowStartKbps := cfg.Mbps * 1000
	if slowStartKbps > 10000 {
		slowStartKbps = 10000
	}
	maxNodeBps := cfg.Mbps * 1_000_000
	if tr.MaxBitrate > maxNodeBps {
		maxNodeBps = tr.MaxBitrate
	}
	if maxNodeBps < 4_000_000 {
		maxNodeBps = 4_000_000
	}
	if maxNodeBps > 60_000_000 {
		maxNodeBps = 60_000_000
	}

	pacerFactory := &audioBypassPacerFactory{
		videoFactory: pacer.NewPacerFactory(
			pacer.LeakyBucketPacer,
			pacer.WithSendInterval(2*time.Millisecond),
			pacer.WithBitrate(calcVideoPacerBitrateKbps(slowStartKbps)),
			pacer.WithMaxLatency(220*time.Millisecond),
		),
		audioFactory: pacer.NewPacerFactory(pacer.PassThroughPacer),
	}
	congMon := &rtcpCongestionMonitor{}
	rxMon := &viewerCongestionMonitor{}
	fecCtrl := &adaptiveFlexFECController{}
	// Warm up with 10% FlexFEC-03 for first 6s to protect initial IDR, then drop to 0% on clean links.
	fecCtrl.setRatio(10, 1)
	fecHoldUntil := time.Now().Add(6 * time.Second)
	var (
		gccTargetKbps   atomic.Int64
		gccSmoothKbps   atomic.Int64
		gccActive       atomic.Bool
		gccLastUpdateNs atomic.Int64
	)
	gccTargetKbps.Store(int64(slowStartKbps))
	gccSmoothKbps.Store(int64(slowStartKbps))

	interceptors := []interceptor.Factory{&rtcpCongestionFactory{mon: congMon}}
	ccFactory, ccErr := cc.NewInterceptor(func() (cc.BandwidthEstimator, error) {
		return gcc.NewSendSideBWE(
			gcc.SendSideBWEPacer(gcc.NewNoOpPacer()),
			gcc.SendSideBWEInitialBitrate(slowStartKbps*1000),
			gcc.SendSideBWEMinBitrate(2_500_000),
			gcc.SendSideBWEMaxBitrate(maxNodeBps),
		)
	})
	twccHdrFactory, twccErr := twcc.NewHeaderExtensionInterceptor()
	if ccErr == nil && twccErr == nil {
		ccFactory.OnNewPeerConnection(func(id string, estimator cc.BandwidthEstimator) {
			estimator.OnTargetBitrateChange(func(bps int) {
				if bps <= 0 {
					return
				}
				k := int64(bps / 1000)
				if k < 2500 {
					k = 2500
				}
				gccTargetKbps.Store(k)
				prev := gccSmoothKbps.Load()
				if prev <= 0 {
					gccSmoothKbps.Store(k)
				} else {
					// Smooth out transient cross-ocean delay-gradient spikes (EWMA)
					smoothed := int64(math.Round(float64(prev)*0.78 + float64(k)*0.22))
					if smoothed < 2500 {
						smoothed = 2500
					}
					gccSmoothKbps.Store(smoothed)
				}
				gccActive.Store(true)
				gccLastUpdateNs.Store(time.Now().UnixNano())
			})
		})
		// Register flexfec BEFORE cc and twccHdr so Pion Chain.BindLocalStream builds:
		// nackResp -> pacer -> twccHdr (stamps TWCC seq#) -> cc (OnSent on mediaSSRC) -> flexfec (XORs final wire RTP & writes media + fecSSRC directly to SRTP) -> rtcpCongestion -> socket.
		interceptors = append(interceptors, &adaptiveFlexFECFactory{ctrl: fecCtrl}, ccFactory, twccHdrFactory)
		log.Printf("[gcc] TWCC SendSideBWE enabled (init=%dkbps min=2500kbps max=%dkbps, adaptive FlexFEC-03 ready)", slowStartKbps, maxNodeBps/1000)
	} else {
		interceptors = append(interceptors, &adaptiveFlexFECFactory{ctrl: fecCtrl})
		log.Printf("[gcc] disabled (ccErr=%v twccErr=%v)", ccErr, twccErr)
	}

	roomCtx, roomCancel := context.WithCancel(ctx)
	defer roomCancel()

	var localIdentity atomic.Value
	roomCb := &lksdk.RoomCallback{
		OnDisconnected: func() {
			log.Printf("[livekit] disconnected from room %s (%s)", tr.Room, tr.NodeShort)
			roomCancel()
		},
		ParticipantCallback: lksdk.ParticipantCallback{
			OnDataPacket: func(data lksdk.DataPacket, params lksdk.DataReceiveParams) {
				udp, ok := data.(*lksdk.UserDataPacket)
				if !ok || len(udp.Payload) == 0 {
					return
				}
				if udp.Topic != "" && udp.Topic != "p2p-sig" {
					return
				}
				var msg viewerCongestionReport
				if err := json.Unmarshal(udp.Payload, &msg); err != nil || msg.Type != "rx-cong" {
					return
				}
				myID, _ := localIdentity.Load().(string)
				if msg.Target != "" && myID != "" && msg.Target != myID {
					return
				}
				if params.SenderIdentity != "" && myID != "" && params.SenderIdentity == myID {
					return
				}
				rxMon.record(params.SenderIdentity, msg)
			},
		},
	}
	var room *lksdk.Room
	connectOpts := []lksdk.ConnectOption{
		lksdk.WithAutoSubscribe(false),
		lksdk.WithConnectTimeout(15 * time.Second),
		lksdk.WithDTLSEllipticCurves(dtlsElliptic.X25519, dtlsElliptic.P256),
		lksdk.WithRetransmitBufferSize(8192),
		lksdk.WithCodecs([]livekit.Codec{
			{Mime: webrtc.MimeTypeOpus},
			{Mime: webrtc.MimeTypeAV1},
			{Mime: webrtc.MimeTypeH264, FmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640032"},
			{Mime: webrtc.MimeTypeH264, FmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"},
			{Mime: webrtc.MimeTypeH265},
			{Mime: webrtc.MimeTypeVP8},
			{Mime: webrtc.MimeTypeVP9, FmtpLine: "profile-id=0"},
			{Mime: webrtc.MimeTypeFlexFEC03, FmtpLine: "repair-window=10000000"},
		}),
		lksdk.WithPacer(pacerFactory),
		lksdk.WithIncludeDefaultInterceptors(true),
		lksdk.WithInterceptors(interceptors),
	}
	if strings.EqualFold(strings.TrimSpace(cfg.Transport), "relay") {
		connectOpts = append(connectOpts, lksdk.WithICETransportPolicy(webrtc.ICETransportPolicyRelay))
	}
	for attempt := 1; attempt <= 2; attempt++ {
		room, err = lksdk.ConnectToRoomWithToken(
			tr.WsURL,
			tr.Token,
			roomCb,
			connectOpts...,
		)
		if err == nil || ctx.Err() != nil || attempt == 2 {
			break
		}
		log.Printf("[livekit] connect attempt %d failed (%v), retrying in 1s...", attempt, err)
		state.mu.Lock()
		state.status = fmt.Sprintf("连接 %s 超时，正在重试...", tr.NodeShort)
		state.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(1 * time.Second):
		}
	}
	if err != nil {
		return fmt.Errorf("连接 LiveKit 失败: %w", err)
	}
	defer room.Disconnect()
	if room.LocalParticipant != nil {
		localIdentity.Store(room.LocalParticipant.Identity())
	}

	updateCh := make(chan ShareConfig, 1)
	state.mu.Lock()
	state.updateCh = updateCh
	state.activeCfg = cfg
	state.mu.Unlock()
	defer func() {
		state.mu.Lock()
		if state.updateCh == updateCh {
			state.updateCh = nil
		}
		state.mu.Unlock()
	}()

	var (
		track          *lksdk.LocalTrack
		pub            *lksdk.LocalTrackPublication
		publishedCodec string
		pll            *rtpPllClock
		ffCancel       context.CancelFunc
		ffCmd          *exec.Cmd
		ffDone         chan error
		activeNative   *nativeCaptureSession
		curWidth       int
		curHeight      int
		curCodec       string
		curEncLabel    string
		curEncDiag     string
		frames         int64
		nbytes         int64
		stopAudio      func()
		audioHWND      uint64
	)

	stopVideo := func() {
		congMon.setOnPLI(nil)
		if ffCancel != nil {
			ffCancel()
			ffCancel = nil
		}
		if activeNative != nil {
			activeNative.Close()
			activeNative = nil
		}
		if ffCmd != nil && ffCmd.Process != nil {
			_ = ffCmd.Process.Kill()
		}
		if ffDone != nil {
			<-ffDone
			ffDone = nil
		}
		ffCmd = nil
	}
	defer func() {
		stopVideo()
		if stopAudio != nil {
			stopAudio()
			stopAudio = nil
		}
		if pub != nil {
			_ = room.LocalParticipant.UnpublishTrack(pub.SID())
			pub = nil
		}
	}()

	syncAudio := func(want bool, hwnd uint64) {
		if want && stopAudio != nil && audioHWND != hwnd {
			stopAudio()
			stopAudio = nil
			audioHWND = 0
		}
		if want && stopAudio == nil {
			sa, audioErr := startDesktopAudio(ctx, room, ffmpegPath, hwnd)
			if audioErr != nil {
				log.Printf("[audio] failed to start desktop audio capture: %v", audioErr)
				state.mu.Lock()
				state.audio = false
				state.mu.Unlock()
			} else if sa != nil {
				stopAudio = sa
				audioHWND = hwnd
				state.mu.Lock()
				state.audio = true
				state.mu.Unlock()
			}
		} else if !want && stopAudio != nil {
			stopAudio()
			stopAudio = nil
			audioHWND = 0
			state.mu.Lock()
			state.audio = false
			state.mu.Unlock()
			log.Printf("[audio] desktop audio stopped via live update")
		}
	}

	ensurePublishedTrack := func(codec string, width, height, fps int) error {
		if track == nil || publishedCodec != codec {
			if pub != nil {
				_ = room.LocalParticipant.UnpublishTrack(pub.SID())
				pub = nil
				track = nil
				publishedCodec = ""
			}
			mime := webrtc.MimeTypeAV1
			switch codec {
			case "h265":
				mime = webrtc.MimeTypeH265
			case "h264":
				mime = webrtc.MimeTypeH264
			}
			t, err := lksdk.NewLocalTrack(webrtc.RTPCodecCapability{
				MimeType:  mime,
				ClockRate: 90000,
			})
			if err != nil {
				return fmt.Errorf("创建视频轨失败: %w", err)
			}
			p, err := room.LocalParticipant.PublishTrack(t, &lksdk.TrackPublicationOptions{
				Name:        "screen_video",
				Source:      livekit.TrackSource_SCREEN_SHARE,
				VideoWidth:  width,
				VideoHeight: height,
			})
			if err != nil {
				return fmt.Errorf("发布屏幕轨失败: %w", err)
			}
			track = t
			pub = p
			publishedCodec = codec
			pll = newRTPPllClock(fps)
		} else {
			pll.setFPS(fps)
		}
		return nil
	}

	applyLiveBitrateKbps := func(nextKbps int, limNote string) bool {
		if activeNative == nil {
			return false
		}
		if nextKbps < 2500 {
			nextKbps = 2500
		}
		if err := activeNative.SetBitrate(int32(nextKbps)); err != nil {
			log.Printf("[native-dll] SetBitrate(%dkbps) failed: %v", nextKbps, err)
			return false
		}
		pacerFactory.SetVideoBitrate(calcVideoPacerBitrateKbps(nextKbps))
		roundedMbps := int(math.Round(float64(nextKbps) / 1000.0))
		if roundedMbps < 2 {
			roundedMbps = 2
		}
		state.mu.Lock()
		state.mbps = roundedMbps
		state.lim = limNote
		state.activeCfg.Mbps = roundedMbps
		state.mu.Unlock()
		log.Printf("[native-dll] 0ms live bitrate -> %.2f Mbps (zero restart, lim=%q)", float64(nextKbps)/1000.0, limNote)
		return true
	}

	startVideo := func(vcfg ShareConfig, initKbps int, gopMs int, limNote string) error {
		stopVideo()

		if initKbps <= 0 {
			initKbps = vcfg.Mbps * 1000
		}
		pacerFactory.SetVideoBitrate(calcVideoPacerBitrateKbps(initKbps))

		// Prefer embedded zero-copy WGC -> D3D11 NV12 -> Media Foundation MFT DLL (Discord-style)
		capMode := strings.ToLower(strings.TrimSpace(vcfg.Capture))
		if capMode != "ffmpeg" && capMode != "ddagrab" {
			tType, tHandle, tTypeStr, tLabel := resolveNativeTarget(vcfg)
			maxW, maxH := resolveNativeMaxDims(vcfg.Res)
			gopSec := int32((gopMs + 999) / 1000)
			if gopSec < 1 {
				gopSec = 2
			}
			var (
				sess         *nativeCaptureSession
				chosenCodec  string
				lastStartErr error
			)
			for _, candCodec := range chooseNativeCodecOrder(vcfg.Codec) {
				ncfg := tcConfig{
					TargetType:    tType,
					TargetHandle:  tHandle,
					Width:         maxW,
					Height:        maxH,
					FPS:           int32(vcfg.FPS),
					BitrateKbps:   int32(initKbps),
					Codec:         codecStringToTC(candCodec),
					GopSec:        gopSec,
					CaptureCursor: 1,
					HideBorder:    1,
				}
				s, serr := startNativeCapture(ncfg)
				if serr == nil {
					sess = s
					chosenCodec = candCodec
					break
				}
				lastStartErr = serr
				log.Printf("[native-dll] codec=%s init failed: %v", candCodec, serr)
			}

			if sess != nil {
				sinfo, _ := sess.Info()
				width := sinfo.Width
				height := sinfo.Height
				if width <= 0 {
					width = int(maxW)
					if width <= 0 {
						width = 1920
					}
				}
				if height <= 0 {
					height = int(maxH)
					if height <= 0 {
						height = 1080
					}
				}
				if err := ensurePublishedTrack(chosenCodec, width, height, vcfg.FPS); err != nil {
					sess.Close()
					return err
				}

				natCtx, cancel := context.WithCancel(ctx)
				doneCh := make(chan error, 1)
				localTrack := track
				localPLL := pll
				localSess := sess

				// Instant 1-frame IDR response to RTCP PLI/FIR from LiveKit SFU
				congMon.setOnPLI(func() {
					if err := localSess.ForceIDR(); err == nil {
						log.Printf("[native-dll] RTCP PLI -> instant ForceIDR triggered")
					}
				})

				go func() {
					buf := make([]byte, 4*1024*1024)
					for {
						if natCtx.Err() != nil {
							doneCh <- nil
							return
						}
						n, info, _ := localSess.ReadPacket(buf, 100)
						if n == tcReadTimeout {
							continue
						}
						if n == tcReadTooBig && info.Size > 0 {
							buf = make([]byte, info.Size+65536)
							continue
						}
						if n == tcReadClosed {
							doneCh <- nil
							return
						}
						if n < 0 {
							doneCh <- fmt.Errorf("native capture read error (%d)", n)
							return
						}
						pkt := make([]byte, n)
						copy(pkt, buf[:n])
						atomic.AddInt64(&frames, 1)
						atomic.AddInt64(&nbytes, int64(n))
						if err := localTrack.WriteSample(media.Sample{
							Data:            pkt,
							PacketTimestamp: localPLL.next(time.Now()),
							Duration:        time.Millisecond,
						}, nil); err != nil {
							doneCh <- err
							return
						}
					}
				}()

				encName := sinfo.Encoder
				if encName == "" {
					encName = "Media Foundation MFT"
				}
				encLabel := fmt.Sprintf("WGC→%s", encName)
				encDiag := "wgc-mft-hw"
				if !sinfo.Hardware {
					encDiag = "wgc-mft-sw"
				}
				log.Printf("[native-dll] started %dx%d@%dfps %s %dMbps (%s, hw=%v, async=%v, zero-FFmpeg)",
					width, height, vcfg.FPS, strings.ToUpper(chosenCodec), vcfg.Mbps, encName, sinfo.Hardware, sinfo.AsyncMft)

				ffCancel = cancel
				activeNative = sess
				ffDone = doneCh
				curWidth = width
				curHeight = height
				curCodec = chosenCodec
				curEncLabel = encLabel
				curEncDiag = encDiag

				resStr := fmt.Sprintf("%dx%d@%dfps", width, height, vcfg.FPS)
				state.mu.Lock()
				state.codec = strings.ToUpper(chosenCodec)
				state.encoder = encLabel
				state.res = resStr
				state.mbps = vcfg.Mbps
				state.lim = limNote
				state.targetType = tTypeStr
				state.targetLabel = tLabel
				state.activeCfg = vcfg
				state.status = fmt.Sprintf("极速直编中 · %s · %s · %s", tr.NodeShort, resStr, encLabel)
				tray := state.tray
				state.mu.Unlock()
				if tray != nil {
					tray.updateTooltip(fmt.Sprintf("TachanShare 推流中 (%s · %s)", tr.Room, tr.NodeShort))
				}
				return nil
			}
			log.Printf("[native-dll] unavailable (%v), falling back to FFmpeg", lastStartErr)
		}

		if ffmpegPath == "" {
			return fmt.Errorf("内置硬件采集引擎启动失败且未找到 ffmpeg.exe")
		}

		ffArgs, width, height, codec, encLabel, encDiag, targetLabel := buildFFmpegArgs(vcfg, ffmpegPath, gopMs)
		targetType := strings.ToLower(strings.TrimSpace(vcfg.TargetType))
		if targetType == "" {
			if parseUint64Str(vcfg.HWND) > 0 {
				targetType = "window"
			} else {
				targetType = "monitor"
			}
		}

		if err := ensurePublishedTrack(codec, width, height, vcfg.FPS); err != nil {
			return err
		}

		ffCtx, cancel := context.WithCancel(ctx)
		cmd := exec.CommandContext(ffCtx, ffmpegPath, ffArgs...)
		configureHighPriorityHiddenCmd(cmd)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			cancel()
			return err
		}
		stderr, _ := cmd.StderrPipe()
		if err := cmd.Start(); err != nil {
			cancel()
			return fmt.Errorf("启动 FFmpeg (%s) 失败: %w", ffmpegPath, err)
		}

		go func() {
			sc := bufio.NewScanner(stderr)
			for sc.Scan() {
				log.Printf("[ffmpeg] %s", sc.Text())
			}
		}()

		doneCh := make(chan error, 1)
		localTrack := track
		localPLL := pll
		localCodec := codec
		go func() {
			var sErr error
			switch localCodec {
			case "av1":
				sErr = streamAV1(ffCtx, stdout, localTrack, localPLL, &frames, &nbytes)
			case "h265":
				sErr = streamH265(ffCtx, stdout, localTrack, localPLL, &frames, &nbytes)
			default:
				sErr = streamH264(ffCtx, stdout, localTrack, localPLL, &frames, &nbytes)
			}
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			_ = cmd.Wait()
			doneCh <- sErr
		}()

		ffCancel = cancel
		ffCmd = cmd
		ffDone = doneCh
		curWidth = width
		curHeight = height
		curCodec = codec
		curEncLabel = encLabel
		curEncDiag = encDiag

		resStr := fmt.Sprintf("%dx%d@%dfps", width, height, vcfg.FPS)
		state.mu.Lock()
		state.codec = strings.ToUpper(codec)
		state.encoder = encLabel
		state.res = resStr
		state.mbps = vcfg.Mbps
		state.lim = limNote
		state.targetType = targetType
		state.targetLabel = targetLabel
		state.activeCfg = vcfg
		state.status = fmt.Sprintf("原生推流中 · %s · %s · %s", tr.NodeShort, resStr, encLabel)
		tray := state.tray
		state.mu.Unlock()
		if tray != nil {
			tray.updateTooltip(fmt.Sprintf("TachanShare 推流中 (%s · %s)", tr.Room, tr.NodeShort))
		}
		return nil
	}

	curCfg := cfg
	userTargetMbps := curCfg.Mbps
	userTargetKbps := curCfg.Mbps * 1000
	rxCapKbps := userTargetKbps
	appliedKbps := slowStartKbps
	effectiveMbps := curCfg.Mbps
	gopMs := 10000
	limText := ""
	if appliedKbps < userTargetKbps {
		limText = fmt.Sprintf("慢启动→%s", formatBitrateTag(appliedKbps))
	}
	congStreak := 0
	quietStreak := 0
	cleanStreak := 0
	recentUpLossPct := 0.0
	recentUpNackPct := 0.0
	cooldownUntil := time.Now().Add(4 * time.Second)
	sessionStartAt := time.Now()
	lastGccApplyAt := time.Now()
	ceilingKbps := 0
	ceilingExpiresAt := time.Time{}
	activeNativeFPS := curCfg.FPS
	if activeNativeFPS <= 0 {
		activeNativeFPS = 60
	}
	fpsThrottledAt := time.Time{}
	nativeCrashCount := 0
	lastNativeCrashAt := time.Time{}

	if err := startVideo(curCfg, appliedKbps, gopMs, limText); err != nil {
		return err
	}
	if activeNative == nil {
		// FFmpeg fallback starts directly at curCfg.Mbps (no 0ms slow-start)
		appliedKbps = userTargetKbps
		limText = ""
	}
	syncAudio(curCfg.Audio, parseUint64Str(curCfg.HWND))

	nativeFloorKbps := func() int {
		if userTargetKbps < 2500 {
			return userTargetKbps
		}
		return 2500
	}

	isUplinkCongested := func() bool {
		// Ignore single-tick ~2% RTCP RR loss noise when NACK stays < 1.5%;
		// require sustained NACK (>=2.5%), heavy loss (>=2.5%), or corroborated loss+NACK (>=1.5% each).
		return recentUpNackPct >= 2.5 ||
			recentUpLossPct >= 2.5 ||
			(recentUpLossPct >= 1.5 && recentUpNackPct >= 1.5)
	}
	isUplinkClean := func() bool {
		return !isUplinkCongested() && recentUpLossPct < 1.2 && recentUpNackPct < 2.0
	}

	computeDesiredNativeKbps := func(now time.Time) (int, string) {
		floorKbps := nativeFloorKbps()
		desired := userTargetKbps
		reason := ""
		if rxCapKbps < desired {
			desired = rxCapKbps
			reason = fmt.Sprintf("拥塞保护→%s", formatBitrateTag(desired))
		}
		// Only let Pion GCC throttle below userTarget when sustained/corroborated uplink loss/NACK exists;
		// zero-loss cross-ocean delay jitter or single-tick 2% RR noise should not unlock misestimated uplink GCC.
		if gccActive.Load() && isUplinkCongested() {
			age := time.Duration(now.UnixNano() - gccLastUpdateNs.Load())
			if age < 6*time.Second {
				// Leave 8% headroom for RTP/SRTP + NACK overhead so wire rate stays under GCC capacity.
				gEff := int(float64(gccSmoothKbps.Load()) * 0.92)
				if recentUpLossPct < 2.5 && recentUpNackPct < 3.5 {
					zeroLossFloor := max(floorKbps, userTargetKbps/2)
					if gEff < zeroLossFloor {
						gEff = zeroLossFloor
					}
				}
				if gEff < floorKbps {
					gEff = floorKbps
				}
				if gEff < desired {
					desired = gEff
					reason = fmt.Sprintf("GCC→%s", formatBitrateTag(desired))
				}
			}
		}
		if appliedKbps < desired {
			// After a GCC or congestion drop, ramp back gently (+1 Mbps per 3s) instead of
			// snapping straight back to userTargetKbps (which causes VBV sawtooth freezes).
			maxStep := 1000
			labelPrefix := "恢复→"
			if rxCapKbps >= userTargetKbps && now.Sub(sessionStartAt) < 12*time.Second {
				maxStep = 2500
				labelPrefix = "慢启动→"
			}
			step := appliedKbps + maxStep
			if step < desired {
				desired = step
				reason = fmt.Sprintf("%s%s", labelPrefix, formatBitrateTag(step))
			}
		}
		if desired < floorKbps {
			desired = floorKbps
		}
		if desired > userTargetKbps {
			desired = userTargetKbps
		}
		if desired >= userTargetKbps-200 {
			desired = userTargetKbps
			reason = ""
		}
		return desired, reason
	}

	fecHoldUntil = time.Now().Add(6 * time.Second)
	gccTk := time.NewTicker(500 * time.Millisecond)
	defer gccTk.Stop()
	tk := time.NewTicker(2 * time.Second)
	defer tk.Stop()
	var prevFrames, prevBytes int64

	for {
		select {
		case <-roomCtx.Done():
			if ctx.Err() != nil {
				return nil
			}
			return errRoomDisconnected

		case err := <-ffDone:
			ffDone = nil
			ffCmd = nil
			if ffCancel != nil {
				ffCancel()
				ffCancel = nil
			}
			if ctx.Err() != nil {
				return nil
			}
			if err != nil && activeNative != nil {
				now := time.Now()
				if now.Sub(lastNativeCrashAt) > 60*time.Second {
					nativeCrashCount = 0
				}
				if nativeCrashCount < 3 {
					nativeCrashCount++
					lastNativeCrashAt = now
					log.Printf("[native-dll] recoverable capture/encoder error (%v), rebuilding pipeline (%d/3)", err, nativeCrashCount)
					stopVideo()
					if nativeCrashCount >= 2 && (strings.EqualFold(curCfg.Codec, "av1") || strings.EqualFold(curCfg.Codec, "h265")) {
						curCfg.Codec = "h264"
					}
					select {
					case <-roomCtx.Done():
						if ctx.Err() != nil {
							return nil
						}
						return errRoomDisconnected
					case <-time.After(500 * time.Millisecond):
					}
					if rerr := startVideo(curCfg, appliedKbps, gopMs, "采集恢复重连"); rerr == nil {
						activeNativeFPS = curCfg.FPS
						if activeNativeFPS <= 0 {
							activeNativeFPS = 60
						}
						fpsThrottledAt = time.Time{}
						continue
					} else {
						return rerr
					}
				}
			}
			return err

		case newCfg := <-updateCh:
			merged := curCfg
			if strings.TrimSpace(newCfg.Res) != "" {
				merged.Res = newCfg.Res
			}
			if newCfg.FPS > 0 {
				merged.FPS = newCfg.FPS
			}
			if newCfg.Mbps > 0 {
				merged.Mbps = clampMbps(newCfg.Mbps)
			}
			if strings.TrimSpace(newCfg.Codec) != "" {
				merged.Codec = newCfg.Codec
			}
			if strings.TrimSpace(newCfg.TargetType) != "" {
				merged.TargetType = newCfg.TargetType
				merged.Monitor = newCfg.Monitor
				merged.HMonitor = newCfg.HMonitor
				merged.HWND = newCfg.HWND
			}
			if strings.TrimSpace(newCfg.Capture) != "" {
				merged.Capture = newCfg.Capture
			}
			if strings.TrimSpace(newCfg.OwnerIdentity) != "" {
				merged.OwnerIdentity = strings.TrimSpace(newCfg.OwnerIdentity)
			}
			if strings.TrimSpace(newCfg.OwnerClientID) != "" {
				merged.OwnerClientID = strings.TrimSpace(newCfg.OwnerClientID)
			}
			merged.Audio = newCfg.Audio

			syncAudio(merged.Audio, parseUint64Str(merged.HWND))

			userChangedVideo := !videoConfigEqual(curCfg, merged) || merged.Mbps != userTargetMbps
			onlyBitrateChanged := activeNative != nil && videoConfigEqualExceptBitrate(curCfg, merged)
			curCfg = merged
			state.mu.Lock()
			state.activeCfg = curCfg
			state.mu.Unlock()
			if userChangedVideo {
				userTargetMbps = merged.Mbps
				userTargetKbps = merged.Mbps * 1000
				rxCapKbps = userTargetKbps
				effectiveMbps = merged.Mbps
				gopMs = 10000
				limText = ""
				congStreak = 0
				quietStreak = 0
				cleanStreak = 0
				ceilingKbps = 0
				ceilingExpiresAt = time.Time{}
				cooldownUntil = time.Now().Add(4 * time.Second)
				congMon.snapshotAndReset()
				rxMon.snapshotAndReset()
				if onlyBitrateChanged && applyLiveBitrateKbps(userTargetKbps, "") {
					appliedKbps = userTargetKbps
					lastGccApplyAt = time.Now()
					// 0ms seamless bitrate reconfiguration without restarting capture/encoder
				} else {
					appliedKbps = userTargetKbps
					activeNativeFPS = curCfg.FPS
					if activeNativeFPS <= 0 {
						activeNativeFPS = 60
					}
					fpsThrottledAt = time.Time{}
					log.Printf("[update] live reconfigure -> res=%s fps=%d mbps=%d codec=%s audio=%v",
						curCfg.Res, curCfg.FPS, curCfg.Mbps, curCfg.Codec, curCfg.Audio)
					if err := startVideo(curCfg, appliedKbps, gopMs, ""); err != nil {
						return err
					}
				}
			}

		case <-gccTk.C:
			// Fast 500ms Discord-style GCC closed-loop control for 0ms native MFT encoder
			if activeNative == nil {
				continue
			}
			now := time.Now()
			upClean := isUplinkClean()
			inSlowStart := rxCapKbps >= userTargetKbps && now.Sub(sessionStartAt) < 12*time.Second
			rampingUp := appliedKbps < min(rxCapKbps, userTargetKbps) && upClean
			if upClean {
				minWait := 3 * time.Second
				if inSlowStart && rampingUp {
					minWait = 2 * time.Second
				}
				if !lastGccApplyAt.IsZero() && now.Sub(lastGccApplyAt) < minWait {
					continue
				}
			}
			desiredKbps, nextLim := computeDesiredNativeKbps(now)
			diff := desiredKbps - appliedKbps
			if diff > 0 {
				rampWait := 3 * time.Second
				if inSlowStart {
					rampWait = 2 * time.Second
				}
				if !upClean || (!lastGccApplyAt.IsZero() && now.Sub(lastGccApplyAt) < rampWait) {
					continue
				}
			}
			dropThresh := max(250, appliedKbps*8/100)
			riseThresh := max(400, appliedKbps*10/100)
			if rampingUp {
				riseThresh = 800
			} else if upClean {
				dropThresh = max(600, appliedKbps*15/100)
				riseThresh = max(800, appliedKbps*15/100)
			}
			shouldApply := (diff <= -dropThresh) ||
				(diff >= riseThresh) ||
				(desiredKbps == userTargetKbps && appliedKbps != userTargetKbps)
			if shouldApply {
				if applyLiveBitrateKbps(desiredKbps, nextLim) {
					appliedKbps = desiredKbps
					limText = nextLim
					lastGccApplyAt = now
				}
			}

		case <-tk.C:
			curF := atomic.LoadInt64(&frames)
			curB := atomic.LoadInt64(&nbytes)
			df := (curF - prevFrames) / 2
			deltaBytes := curB - prevBytes
			if deltaBytes < 0 {
				deltaBytes = 0
			}
			db := deltaBytes * 8 / 2 / 1000
			prevFrames, prevBytes = curF, curB
			atomic.StoreInt64(&state.fps, df)
			atomic.StoreInt64(&state.kbps, db)

			nackPkts, pliCount, maxFracLost := congMon.snapshotAndReset()
			rxReports, rxMaxLoss, rxFreezes, rxMaxNack := rxMon.snapshotAndReset()
			fecSentPkts := fecCtrl.snapshotSent()
			sentPkts := deltaBytes / 1150
			if sentPkts < 1 {
				sentPkts = 1
			}
			lossPct := float64(maxFracLost) * 100.0 / 255.0
			nackPct := float64(nackPkts) * 100.0 / float64(sentPkts)
			recentUpLossPct = recentUpLossPct*0.4 + lossPct*0.6
			recentUpNackPct = recentUpNackPct*0.4 + nackPct*0.6

			now := time.Now()
			if lossPct >= 4.0 || recentUpLossPct >= 3.5 || recentUpNackPct >= 6.0 {
				fecCtrl.setRatio(8, 2)
				fecHoldUntil = now.Add(30 * time.Second)
			} else if lossPct >= 1.5 || recentUpLossPct >= 1.2 || recentUpNackPct >= 2.5 {
				fecCtrl.setRatio(10, 2)
				fecHoldUntil = now.Add(35 * time.Second)
			} else if lossPct >= 0.3 || nackPkts >= 5 || recentUpLossPct >= 0.3 || recentUpNackPct >= 0.8 {
				fecCtrl.setRatio(10, 1)
				fecHoldUntil = now.Add(45 * time.Second)
			} else if now.After(fecHoldUntil) {
				fecCtrl.setRatio(0, 0)
			}
			if now.After(cooldownUntil) {
				upSevere := (lossPct >= 3.5 && sentPkts >= 60) ||
					(nackPkts >= 50 && nackPct >= 5.0) ||
					(pliCount >= 3 && nackPkts >= 30 && nackPct >= 3.0)
				rxNetEvidence := rxMaxLoss >= 0.5 || rxMaxNack >= 8 || nackPct >= 2.0 || lossPct >= 1.0
				rxNetFreezes := 0
				if rxNetEvidence {
					rxNetFreezes = rxFreezes
				}
				downSevere := rxMaxLoss >= 3.5 ||
					rxNetFreezes >= 2 ||
					(rxNetFreezes >= 1 && (rxMaxLoss >= 1.5 || rxMaxNack >= 35)) ||
					pliCount >= 4
				severe := upSevere || downSevere

				if activeNative != nil {
					floorKbps := nativeFloorKbps()
					// Native 0ms MFT co-controller: smooth proportional step-down down to 2.5 Mbps floor
					// without cliff-dropping from GCC dips or getting permanently locked by benign ECMP NACKs.
					if severe && rxCapKbps > floorKbps {
						congStreak++
						quietStreak = 0
						cleanStreak = 0
						instantDrop := rxNetFreezes >= 2 || rxMaxLoss >= 6.0 || lossPct >= 6.0
						if congStreak >= 2 || instantDrop {
							factor := 0.75
							if rxMaxLoss >= 10.0 || lossPct >= 10.0 || rxNetFreezes >= 2 {
								factor = 0.62
							}
							nextCap := int(math.Round(float64(rxCapKbps)*factor/100.0)) * 100
							if nextCap >= rxCapKbps {
								nextCap = rxCapKbps - 400
							}
							if nextCap < floorKbps {
								nextCap = floorKbps
							}
							if nextCap != rxCapKbps {
								log.Printf("[congestion] up(loss=%.1f%% nack=%d/%.1f%% pli=%d) rx(rep=%d loss=%.1f%% frz=%d nack=%d) -> rxCap %s->%s",
									lossPct, nackPkts, nackPct, pliCount, rxReports, rxMaxLoss, rxFreezes, rxMaxNack,
									formatBitrateTag(rxCapKbps), formatBitrateTag(nextCap))
								rxCapKbps = nextCap
								ceilingKbps = nextCap
								ceilingExpiresAt = now.Add(5 * time.Minute)
								congStreak = 0
								quietStreak = 0
								cleanStreak = 0
								cooldownUntil = now.Add(4 * time.Second)
								desiredKbps, nextLim := computeDesiredNativeKbps(now)
								if applyLiveBitrateKbps(desiredKbps, nextLim) {
									appliedKbps = desiredKbps
									limText = nextLim
									lastGccApplyAt = now
								}
							}
						}
					} else if !severe && lossPct < 1.8 && nackPct < 4.0 && pliCount <= 1 && rxMaxLoss < 1.5 && rxNetFreezes == 0 {
						quietStreak++
						if quietStreak >= 2 {
							congStreak = 0
						}
						if rxCapKbps < userTargetKbps {
							cleanStreak++
							needClean := 12 // 24s without severe loss/freeze -> probe viewer cap gently upward
							if ceilingKbps > 0 && now.Before(ceilingExpiresAt) && rxCapKbps >= ceilingKbps {
								needClean = 18 // 36s clean before probing above recent congestion ceiling
							}
							if cleanStreak >= needClean {
								var nextCap int
								if ceilingKbps > 0 && now.Before(ceilingExpiresAt) {
									nextCap = int(math.Round(float64(rxCapKbps)*1.08/100.0)) * 100
									if nextCap > rxCapKbps+500 {
										nextCap = rxCapKbps + 500
									}
									if nextCap < rxCapKbps+300 {
										nextCap = rxCapKbps + 300
									}
								} else {
									nextCap = int(math.Round(float64(rxCapKbps)*1.20/100.0)) * 100
									if nextCap < rxCapKbps+600 {
										nextCap = rxCapKbps + 600
									}
								}
								if nextCap > userTargetKbps {
									nextCap = userTargetKbps
								}
								log.Printf("[congestion] link clean 24s -> probing rxCap %s->%s (target=%s)",
									formatBitrateTag(rxCapKbps), formatBitrateTag(nextCap), formatBitrateTag(userTargetKbps))
								rxCapKbps = nextCap
								cleanStreak = 0
								cooldownUntil = now.Add(5 * time.Second)
								desiredKbps, nextLim := computeDesiredNativeKbps(now)
								if applyLiveBitrateKbps(desiredKbps, nextLim) {
									appliedKbps = desiredKbps
									limText = nextLim
									lastGccApplyAt = now
								}
							}
						}
					} else {
						quietStreak++
						if quietStreak >= 2 {
							congStreak = 0
						}
					}

					// Dynamic 0ms FPS throttle (60fps -> 30fps under severe low-bitrate congestion, restore after 30s clean)
					if curCfg.FPS >= 45 && activeNativeFPS > 30 && rxCapKbps <= 4500 && (severe || rxNetFreezes >= 1) {
						if err := activeNative.SetFPS(30); err == nil {
							if pll != nil {
								pll.setFPS(30)
							}
							activeNativeFPS = 30
							fpsThrottledAt = now
							limText = fmt.Sprintf("稳帧30fps→%s", formatBitrateTag(appliedKbps))
							log.Printf("[congestion] throttle FPS -> 30fps at %s to stabilize playback", formatBitrateTag(appliedKbps))
						}
					} else if activeNativeFPS < curCfg.FPS && !severe && rxNetFreezes == 0 && lossPct < 1.0 && nackPct < 2.0 && rxCapKbps >= 6000 && !fpsThrottledAt.IsZero() && now.Sub(fpsThrottledAt) >= 30*time.Second {
						if err := activeNative.SetFPS(curCfg.FPS); err == nil {
							if pll != nil {
								pll.setFPS(curCfg.FPS)
							}
							activeNativeFPS = curCfg.FPS
							fpsThrottledAt = time.Time{}
							_, limText = computeDesiredNativeKbps(now)
							log.Printf("[congestion] link recovered -> restore %dfps", curCfg.FPS)
						}
					}
				} else {
					// FFmpeg fallback: integer Mbps step-down (down to 2 Mbps) + dynamic GOP tightening
					if severe && (effectiveMbps > 2 || gopMs > 500) {
						congStreak++
						quietStreak = 0
						cleanStreak = 0
						if congStreak >= 2 {
							factor := 0.72
							if rxMaxLoss >= 10.0 || lossPct >= 10.0 {
								factor = 0.60
							}
							nextMbps := effectiveMbps
							if effectiveMbps > 2 {
								nextMbps = int(math.Round(float64(effectiveMbps) * factor))
								if nextMbps >= effectiveMbps {
									if effectiveMbps > 8 {
										nextMbps = effectiveMbps - 2
									} else {
										nextMbps = effectiveMbps - 1
									}
								}
								if nextMbps < 2 {
									nextMbps = 2
								}
							}
							nextGopMs := gopMs
							if rxFreezes >= 2 || rxMaxLoss >= 6.0 || lossPct >= 6.0 || pliCount >= 4 || gopMs <= 1000 {
								nextGopMs = 500
							} else {
								nextGopMs = 1000
							}

							if nextMbps != effectiveMbps || nextGopMs != gopMs {
								log.Printf("[congestion] up(loss=%.1f%% nack=%d/%.1f%% pli=%d) rx(rep=%d loss=%.1f%% frz=%d nack=%d) -> step-down %dM->%dM gop=%dms->%dms",
									lossPct, nackPkts, nackPct, pliCount, rxReports, rxMaxLoss, rxFreezes, rxMaxNack,
									effectiveMbps, nextMbps, gopMs, nextGopMs)
								effectiveMbps = nextMbps
								appliedKbps = effectiveMbps * 1000
								gopMs = nextGopMs
								if effectiveMbps < userTargetMbps {
									limText = fmt.Sprintf("拥塞保护→%dM", effectiveMbps)
								} else {
									limText = "抗丢包模式"
								}
								congStreak = 0
								quietStreak = 0
								cleanStreak = 0
								cooldownUntil = now.Add(8 * time.Second)
								adjCfg := curCfg
								adjCfg.Mbps = effectiveMbps
								if err := startVideo(adjCfg, appliedKbps, gopMs, limText); err != nil {
									return err
								}
							}
						}
					} else if lossPct < 0.8 && nackPct < 0.8 && pliCount == 0 && rxReports == 0 {
						quietStreak++
						if quietStreak >= 2 {
							congStreak = 0
						}
						if effectiveMbps < userTargetMbps || gopMs < 2000 {
							cleanStreak++
							if cleanStreak >= 15 {
								nextMbps := effectiveMbps
								if effectiveMbps < userTargetMbps {
									nextMbps = int(math.Round(float64(effectiveMbps) * 1.2))
									if nextMbps <= effectiveMbps {
										if effectiveMbps >= 8 {
											nextMbps = effectiveMbps + 2
										} else {
											nextMbps = effectiveMbps + 1
										}
									}
									if nextMbps > userTargetMbps {
										nextMbps = userTargetMbps
									}
								}
								nextGopMs := gopMs
								if nextMbps >= userTargetMbps {
									nextGopMs = 2000
								} else if gopMs < 1000 {
									nextGopMs = 1000
								}
								log.Printf("[congestion] link clean 30s -> probing up %dM->%dM gop=%dms->%dms (target=%dM)",
									effectiveMbps, nextMbps, gopMs, nextGopMs, userTargetMbps)
								effectiveMbps = nextMbps
								appliedKbps = effectiveMbps * 1000
								gopMs = nextGopMs
								if effectiveMbps >= userTargetMbps && gopMs >= 2000 {
									limText = ""
								} else {
									limText = fmt.Sprintf("拥塞恢复→%dM", effectiveMbps)
								}
								cleanStreak = 0
								cooldownUntil = now.Add(10 * time.Second)
								adjCfg := curCfg
								adjCfg.Mbps = effectiveMbps
								if err := startVideo(adjCfg, appliedKbps, gopMs, limText); err != nil {
									return err
								}
							}
						}
					} else {
						quietStreak++
						if quietStreak >= 2 {
							congStreak = 0
						}
					}

					// Dynamic 0ms FPS throttle (60fps -> 30fps under severe low-bitrate congestion, restore after 30s clean)
					if curCfg.FPS >= 45 && activeNativeFPS > 30 && rxCapKbps <= 4500 && (severe || rxNetFreezes >= 1) {
						if err := activeNative.SetFPS(30); err == nil {
							if pll != nil {
								pll.setFPS(30)
							}
							activeNativeFPS = 30
							fpsThrottledAt = now
							limText = fmt.Sprintf("稳帧30fps→%s", formatBitrateTag(appliedKbps))
							log.Printf("[congestion] throttle FPS -> 30fps at %s to stabilize playback", formatBitrateTag(appliedKbps))
						}
					} else if activeNativeFPS < curCfg.FPS && !severe && rxNetFreezes == 0 && lossPct < 1.0 && nackPct < 2.0 && rxCapKbps >= 6000 && !fpsThrottledAt.IsZero() && now.Sub(fpsThrottledAt) >= 30*time.Second {
						if err := activeNative.SetFPS(curCfg.FPS); err == nil {
							if pll != nil {
								pll.setFPS(curCfg.FPS)
							}
							activeNativeFPS = curCfg.FPS
							fpsThrottledAt = time.Time{}
							_, limText = computeDesiredNativeKbps(now)
							log.Printf("[congestion] link recovered -> restore %dfps", curCfg.FPS)
						}
					}
				}
			}

			state.mu.Lock()
			state.lim = limText
			tray := state.tray
			state.mu.Unlock()

			diag, _ := json.Marshal(map[string]any{
				"t":       "enc-diag",
				"capFps":  df,
				"encType": curEncDiag,
				"lim":     limText,
			})
			_ = room.LocalParticipant.PublishDataPacket(
				lksdk.UserData(diag),
				lksdk.WithDataPublishReliable(false),
				lksdk.WithDataPublishTopic("p2p-sig"),
			)
			if tray != nil {
				tray.updateTooltip(fmt.Sprintf("TachanShare · %dfps · %.1fMbps (右键退出)", df, float64(db)/1000.0))
			}
			gccTag := "-"
			if gccActive.Load() {
				gccTag = formatBitrateTag(int(gccSmoothKbps.Load()))
			}
			fecTag := ""
			if fecCtrl.bound.Load() {
				pct := fecCtrl.currentPct()
				if fecSentPkts > 0 {
					fecTag = fmt.Sprintf(" fec=%d%%(+%dp)", pct, fecSentPkts)
				} else {
					fecTag = fmt.Sprintf(" fec=%d%%", pct)
				}
			}
			if nackPkts > 0 || maxFracLost > 0 || pliCount > 0 || rxReports > 0 || gccActive.Load() || fecTag != "" {
				log.Printf("[LIVE] %dx%d %s | %d fps | %.2f Mbps (cap=%s gcc=%s rxCap=%s gop=%dms%s) | nack=%d(%.1f%%) loss=%.1f%% pli=%d rx(rep=%d loss=%.1f%% frz=%d) | %s",
					curWidth, curHeight, strings.ToUpper(curCodec), df, float64(db)/1000.0,
					formatBitrateTag(appliedKbps), gccTag, formatBitrateTag(rxCapKbps), gopMs, fecTag,
					nackPkts, nackPct, lossPct, pliCount, rxReports, rxMaxLoss, rxFreezes, curEncLabel)
			} else {
				log.Printf("[LIVE] %dx%d %s | %d fps | %.2f Mbps | %s",
					curWidth, curHeight, strings.ToUpper(curCodec), df, float64(db)/1000.0, curEncLabel)
			}
		}
	}
}

// runShareWithReconnect retries transient room disconnects with backoff while failing fast on startup/auth errors.
func runShareWithReconnect(ctx context.Context, cfg ShareConfig, state *SessionState) error {
	backoffs := []time.Duration{
		2 * time.Second,
		4 * time.Second,
		6 * time.Second,
		10 * time.Second,
		15 * time.Second,
	}
	curCfg := cfg
	consecutiveDrops := 0

	for {
		attemptStart := time.Now()
		err := runShare(ctx, curCfg, state)
		if err == nil || ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, errFatalToken) {
			return err
		}
		if time.Since(attemptStart) > 45*time.Second {
			consecutiveDrops = 0
		}
		if !errors.Is(err, errRoomDisconnected) && consecutiveDrops == 0 {
			return err
		}
		consecutiveDrops++
		if consecutiveDrops > len(backoffs) {
			return err
		}

		delay := backoffs[consecutiveDrops-1]
		atomic.StoreInt64(&state.fps, 0)
		atomic.StoreInt64(&state.kbps, 0)
		state.mu.Lock()
		if state.activeCfg.Room != "" {
			curCfg = state.activeCfg
		}
		state.lim = "重连中"
		state.status = fmt.Sprintf("连接中断，%ds 后自动重连 (%d/%d)...", int(delay.Seconds()), consecutiveDrops, len(backoffs))
		tray := state.tray
		state.mu.Unlock()
		if tray != nil {
			tray.updateTooltip(fmt.Sprintf("TachanShare · 自动重连中 (%d/%d)", consecutiveDrops, len(backoffs)))
		}
		log.Printf("[livekit] unexpected disconnect (%v), auto-reconnecting in %v (%d/%d)...", err, delay, consecutiveDrops, len(backoffs))

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
	}
}

func parseProtocolURI(raw string) (string, ShareConfig, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", ShareConfig{}, err
	}
	action := strings.ToLower(u.Host)
	if action == "" {
		action = strings.ToLower(strings.Trim(u.Path, "/"))
	}
	q := u.Query()
	parseInt := func(k string, def int) int {
		if v, err := strconv.Atoi(q.Get(k)); err == nil {
			return v
		}
		return def
	}
	cfg := ShareConfig{
		Server:     q.Get("server"),
		Name:       q.Get("name"),
		Room:       q.Get("room"),
		Password:   q.Get("pw"),
		Node:       q.Get("node"),
		TargetType: q.Get("targetType"),
		Monitor:    parseInt("monitor", 0),
		HMonitor:   q.Get("hmonitor"),
		HWND:       q.Get("hwnd"),
		Res:        q.Get("res"),
		FPS:        parseInt("fps", 60),
		Mbps:       parseInt("mbps", 8),
		Codec:      q.Get("codec"),
		Capture:    q.Get("capture"),
		Audio:      q.Get("audio") == "1" || strings.EqualFold(q.Get("audio"), "true"),
		Origin:     q.Get("origin"),
		AutoExit:   q.Get("autoExit") != "0",
	}
	if cfg.Origin == "" && cfg.Server != "" {
		cfg.Origin = cfg.Server
	}
	if cfg.Server == "" {
		if norm := normalizeOrigin(cfg.Origin); norm != "" {
			cfg.Server = norm
		} else {
			cfg.Server = "https://share.example.com"
		}
	}
	if cfg.Name == "" {
		cfg.Name = "Host"
	}
	if cfg.Node == "" {
		cfg.Node = "kr"
	}
	if cfg.Res == "" {
		cfg.Res = "1080p"
	}
	if cfg.Codec == "" {
		cfg.Codec = "av1"
	}
	return action, cfg, nil
}

func normalizeOrigin(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

func ipcKeyPath(port int) string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("TachanShare.%d.key", port))
}

func generateIPCKey() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

type originGuard struct {
	port    int
	ipcKey  string
	keyFile string
	mu      sync.RWMutex
	allowed map[string]bool
}

func newOriginGuard(port int, initialOrigins ...string) *originGuard {
	g := &originGuard{
		port:    port,
		ipcKey:  generateIPCKey(),
		keyFile: ipcKeyPath(port),
		allowed: make(map[string]bool),
	}
	_ = os.WriteFile(g.keyFile, []byte(g.ipcKey), 0600)
	for _, raw := range initialOrigins {
		g.allow(raw)
	}
	return g
}

func (g *originGuard) cleanup() {
	if g == nil || g.keyFile == "" {
		return
	}
	if raw, err := os.ReadFile(g.keyFile); err == nil && strings.TrimSpace(string(raw)) == g.ipcKey {
		_ = os.Remove(g.keyFile)
	}
}

func (g *originGuard) allow(raw string) bool {
	norm := normalizeOrigin(raw)
	if norm == "" {
		return false
	}
	g.mu.Lock()
	g.allowed[norm] = true
	g.mu.Unlock()
	return true
}

func (g *originGuard) isLocalOrigin(norm string) bool {
	return norm == fmt.Sprintf("http://127.0.0.1:%d", g.port) ||
		norm == fmt.Sprintf("http://localhost:%d", g.port)
}

func (g *originGuard) isAllowedOrigin(raw string) bool {
	norm := normalizeOrigin(raw)
	if norm == "" {
		return false
	}
	if g.isLocalOrigin(norm) {
		return true
	}
	g.mu.RLock()
	ok := g.allowed[norm]
	g.mu.RUnlock()
	return ok
}

func (g *originGuard) listOrigins() []string {
	if g == nil {
		return nil
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]string, 0, len(g.allowed))
	for k, ok := range g.allowed {
		if ok && k != "" {
			out = append(out, k)
		}
	}
	return out
}

func (g *originGuard) verifyIPCKey(key string) bool {
	if g == nil || g.ipcKey == "" || key == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(key), []byte(g.ipcKey)) == 1
}

// writeCORS enforces an Origin allowlist for browser requests to localhost:17885.
// Non-browser local callers (no Origin header) are permitted without CORS headers.
// Unauthorized browser origins receive 403 without Access-Control-Allow-Origin.
func (g *originGuard) writeCORS(w http.ResponseWriter, r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	norm := normalizeOrigin(origin)
	if !g.isAllowedOrigin(norm) {
		if r.Body != nil {
			_, _ = io.CopyN(io.Discard, r.Body, 4096)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"ok":false,"error":"origin not allowed"}`))
		return false
	}
	w.Header().Set("Access-Control-Allow-Origin", origin)
	w.Header().Set("Vary", "Origin")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
	w.Header().Set("Access-Control-Allow-Private-Network", "true")
	return true
}

func (g *originGuard) enforceServerMatchesOrigin(w http.ResponseWriter, r *http.Request, cfg *ShareConfig) bool {
	origin := normalizeOrigin(r.Header.Get("Origin"))
	if origin == "" || g.isLocalOrigin(origin) {
		return true
	}
	if strings.TrimSpace(cfg.Server) == "" {
		cfg.Server = origin
		return true
	}
	if normalizeOrigin(cfg.Server) != origin {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"ok":false,"error":"server origin mismatch"}`))
		return false
	}
	return true
}

func forwardToRunning(port int, path string, payload any) bool {
	return forwardToRunningWithKey(port, path, payload, false)
}

func forwardToRunningWithKey(port int, path string, payload any, withIPCKey bool) bool {
	client := &http.Client{Timeout: 1500 * time.Millisecond}
	var body io.Reader
	if payload != nil {
		b, _ := json.Marshal(payload)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), body)
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	if withIPCKey {
		if raw, err := os.ReadFile(ipcKeyPath(port)); err == nil {
			req.Header.Set("X-Tachan-IPC-Key", strings.TrimSpace(string(raw)))
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

const uiHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8"/>
<title>TachanShare 原生 60fps 推流器</title>
<style>
body{margin:0;padding:20px;background:#0b0e14;color:#e6edf7;font-family:-apple-system,Segoe UI,Microsoft YaHei,sans-serif;display:flex;justify-content:center}
.card{width:440px;background:#131823;border:1px solid #273145;border-radius:14px;padding:22px}
h1{margin:0 0 6px;font-size:18px}
p.sub{margin:0 0 14px;font-size:12px;color:#8b98b1;line-height:1.55}
.pill{padding:8px 10px;border-radius:10px;background:rgba(63,185,80,.12);border:1px solid rgba(63,185,80,.35);color:#7ee787;font-size:12px;margin-bottom:14px;line-height:1.5}
.row{margin-bottom:10px}
label{display:block;font-size:12px;color:#8b98b1;margin-bottom:4px}
input,select{width:100%;box-sizing:border-box;padding:8px 10px;border-radius:8px;border:1px solid #273145;background:#0b0e14;color:#e6edf7;font-size:13px}
.grid2{display:grid;grid-template-columns:1fr 1fr;gap:10px}
.btns{display:flex;gap:8px;margin-top:12px}
button{flex:1;padding:10px;border-radius:10px;border:1px solid #273145;background:#1a2130;color:#fff;font-size:13px;font-weight:600;cursor:pointer}
button.primary{background:#4c8dff;border-color:#4c8dff}
button.danger{background:rgba(229,83,75,.2);border-color:rgba(229,83,75,.5);color:#ff8e87}
button.ghost{font-size:12px;padding:7px 10px;font-weight:500;color:#b8c7e0}
button:disabled{opacity:.5;cursor:not-allowed}
.status{margin-top:14px;padding:10px 12px;border-radius:10px;background:#0b0e14;border:1px solid #273145;font-size:12px;line-height:1.6}
.ok{color:#56d364}
.muted{color:#8b98b1}
</style>
</head>
<body>
<div class="card">
  <h1>TachanShare · 原生 60fps 推流器</h1>
  <p class="sub">无黑框窗口 · GPU 零拷贝硬编 · 观众继续在网页端观看。</p>
  <div class="pill" id="regInfo">✓ 已自动注册网页一键拉起（tachanshare://），现在可直接去你的共享网页点「⚡ 极速共享」。</div>
  <div class="row"><label>服务器地址</label><input id="server" value="https://share.example.com" placeholder="https://share.example.com"/></div>
  <div class="grid2">
    <div class="row"><label>昵称</label><input id="name" value="Host" placeholder="输入昵称"/></div>
    <div class="row"><label>房间名</label><input id="room" value="TeamA"/></div>
  </div>
  <div class="grid2">
    <div class="row"><label>房间口令</label><input id="pw" type="password" value="" placeholder="输入房间访问密码"/></div>
    <div class="row"><label>SFU 节点</label>
      <select id="node"><option value="kr">节点 A (kr)</option><option value="us">节点 B (us)</option><option value="uk" selected>节点 C (uk)</option></select>
    </div>
  </div>
  <div class="grid2">
    <div class="row"><label>屏幕编号 (0=主屏)</label><input id="monitor" type="number" value="0" min="0" max="4"/></div>
    <div class="row"><label>分辨率</label>
      <select id="res"><option value="1080p" selected>1080p 60fps</option><option value="1440p">2K 原始 60fps (DXGI)</option><option value="720p">720p 60fps</option></select>
    </div>
  </div>
  <div class="grid2">
    <div class="row"><label>编码</label>
      <select id="codec"><option value="av1" selected>AV1 (NVENC 硬编省码率)</option><option value="h265">H.265 (NVENC)</option><option value="h264">H.264 (NVENC)</option></select>
    </div>
    <div class="row"><label>码率上限 (Mbps)</label><input id="mbps" type="number" value="12" min="4" max="60"/></div>
  </div>
  <div class="btns">
    <button class="primary" id="btnStart" onclick="startShare()">开始原生共享</button>
    <button class="danger" id="btnStop" onclick="stopShare()" disabled>停止共享</button>
  </div>
  <div class="btns">
    <button class="ghost" onclick="unregisterProto()">移除协议注册</button>
    <button class="ghost" onclick="exitApp()">彻底退出程序</button>
  </div>
  <div class="status" id="st">就绪</div>
</div>
<script>
const $=id=>document.getElementById(id);
["server","name","room","pw","node","monitor","res","codec","mbps"].forEach(k=>{
  const v=localStorage.getItem("ts_"+k); if(v!==null) $(k).value=v;
});
async function startShare(){
  const cfg={server:$("server").value.trim(),name:$("name").value.trim(),room:$("room").value.trim(),password:$("pw").value,node:$("node").value,monitor:+$("monitor").value,res:$("res").value,fps:60,mbps:+$("mbps").value,codec:$("codec").value,capture:"auto",autoExit:false};
  Object.entries({server:cfg.server,name:cfg.name,room:cfg.room,pw:cfg.password,node:cfg.node,monitor:cfg.monitor,res:cfg.res,codec:cfg.codec,mbps:cfg.mbps}).forEach(([k,v])=>localStorage.setItem("ts_"+k,v));
  const r=await fetch("/api/start",{method:"POST",headers:{"Content-Type":"application/json"},body:JSON.stringify(cfg)});
  const d=await r.json(); if(!r.ok) $("st").textContent="错误: "+(d.error||r.status);
  poll();
}
async function stopShare(){ await fetch("/api/stop",{method:"POST"}); poll(); }
async function unregisterProto(){
  await fetch("/api/unregister",{method:"POST"});
  $("regInfo").textContent="已移除 tachanshare:// 注册表项（再次双击本程序会重新注册）。";
}
async function exitApp(){
  await fetch("/api/exit",{method:"POST"}).catch(()=>{});
  $("st").textContent="程序已彻底退出，可以关闭此标签页。";
}
async function poll(){
  try{
    const d=await (await fetch("/api/status")).json();
    $("btnStart").disabled=d.running; $("btnStop").disabled=!d.running;
    if(d.running){
      $("st").innerHTML='<span class="ok">● '+d.status+'</span><br/>实时输出: <b>'+d.fps+' fps</b> · '+(d.kbps/1000).toFixed(2)+' Mbps · '+d.codec+'<br/><span class="muted">观众链接: '+d.roomUrl+'</span>';
    }else{
      $("st").textContent=d.status||"就绪";
    }
  }catch{
    $("st").textContent="程序已退出。";
  }
}
setInterval(poll,1500); poll();
</script>
</body></html>`

func openBrowser(u string) {
	if runtime.GOOS == "windows" {
		cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
		configureHiddenCmd(cmd)
		_ = cmd.Start()
	}
}

func main() {
	enableDPIAwareness()
	setupLogging()
	cleanupOldExe()

	server := flag.String("server", "https://share.example.com", "share web origin")
	name := flag.String("name", "Host", "display name")
	room := flag.String("room", "", "room name (CLI mode)")
	pw := flag.String("pw", "", "room password")
	node := flag.String("node", "kr", "node: kr | us | uk")
	monitor := flag.Int("monitor", 0, "monitor index")
	hwndFlag := flag.String("hwnd", "", "target window HWND (decimal)")
	res := flag.String("res", "1080p", "resolution: 1080p | 1440p | 720p")
	fps := flag.Int("fps", 60, "target fps")
	mbps := flag.Int("mbps", 8, "bitrate Mbps")
	codec := flag.String("codec", "av1", "codec: av1 | h265 | h264")
	capture := flag.String("capture", "auto", "capture: auto | ddagrab | gfxcapture")
	audioFlag := flag.Bool("audio", false, "capture Windows desktop audio (WASAPI loopback)")
	ffmpeg := flag.String("ffmpeg", "", "path to ffmpeg.exe")
	duration := flag.Int("duration", 0, "auto-stop after N seconds")
	uiPort := flag.Int("ui-port", 17885, "local API/UI port")
	allowOriginFlag := flag.String("allow-origin", "", "comma-separated allowed web origins for local API")
	registerOnly := flag.Bool("register-only", false, "register tachanshare:// protocol and exit")
	unregisterOnly := flag.Bool("unregister", false, "remove tachanshare:// protocol and exit")
	relaunch := flag.Bool("relaunch", false, "internal: relaunched after self-update")
	autoExitFlag := flag.Bool("auto-exit", false, "internal: preserve auto-exit after relaunch")
	flag.Parse()

	if *unregisterOnly {
		_ = unregisterProtocol()
		return
	}
	if *registerOnly {
		if _, err := registerProtocol(); err != nil {
			log.Fatalf("register failed: %v", err)
		}
		return
	}

	var protoAction string
	var protoCfg ShareConfig
	if flag.NArg() > 0 && strings.HasPrefix(strings.ToLower(flag.Arg(0)), "tachanshare:") {
		act, cfg, err := parseProtocolURI(flag.Arg(0))
		if err != nil {
			log.Fatalf("invalid protocol uri: %v", err)
		}
		protoAction = act
		protoCfg = cfg
	}

	if exe, err := registerProtocol(); err == nil {
		log.Printf("protocol tachanshare:// registered -> %s", exe)
	}

	if protoAction == "stop" {
		_ = forwardToRunning(*uiPort, "/api/exit", nil)
		return
	}

	if *room != "" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if *duration > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, time.Duration(*duration)*time.Second)
			defer cancel()
		}
		state := &SessionState{status: "CLI 模式"}
		targetType := "monitor"
		if strings.TrimSpace(*hwndFlag) != "" {
			targetType = "window"
		}
		cfg := ShareConfig{
			Server: *server, Name: *name, Room: *room, Password: *pw, Node: *node,
			TargetType: targetType, Monitor: *monitor, HWND: *hwndFlag,
			Res: *res, FPS: *fps, Mbps: *mbps, Codec: *codec, Capture: *capture,
			Audio: *audioFlag, FFmpeg: *ffmpeg,
		}
		if err := runShareWithReconnect(ctx, cfg, state); err != nil {
			log.Fatalf("share failed: %v", err)
		}
		return
	}

	if !*relaunch {
		if protoAction == "start" {
			if protoCfg.Origin != "" {
				_ = forwardToRunningWithKey(*uiPort, "/api/allow-origin", map[string]string{"origin": protoCfg.Origin}, true)
			}
			if forwardToRunning(*uiPort, "/api/start", protoCfg) {
				return
			}
		} else if protoAction == "picker" {
			if protoCfg.Origin != "" {
				if forwardToRunningWithKey(*uiPort, "/api/allow-origin", map[string]string{"origin": protoCfg.Origin}, true) {
					return
				}
			}
			if forwardToRunning(*uiPort, "/api/ping", nil) {
				return
			}
		} else {
			if forwardToRunning(*uiPort, "/api/ping", nil) {
				openBrowser(fmt.Sprintf("http://127.0.0.1:%d", *uiPort))
				return
			}
		}
	}

	addr := fmt.Sprintf("127.0.0.1:%d", *uiPort)
	var ln net.Listener
	var err error
	maxListenAttempts := 1
	if *relaunch {
		maxListenAttempts = 20
	}
	for attempt := 0; attempt < maxListenAttempts; attempt++ {
		ln, err = net.Listen("tcp", addr)
		if err == nil {
			break
		}
		if attempt+1 < maxListenAttempts {
			time.Sleep(150 * time.Millisecond)
		}
	}
	if err != nil {
		log.Fatalf("listen %s failed: %v", addr, err)
	}

	var initOrigins []string
	if protoCfg.Origin != "" {
		initOrigins = append(initOrigins, protoCfg.Origin)
	}
	for _, part := range strings.Split(*allowOriginFlag, ",") {
		if p := strings.TrimSpace(part); p != "" {
			initOrigins = append(initOrigins, p)
		}
	}
	guard := newOriginGuard(*uiPort, initOrigins...)
	defer guard.cleanup()

	state := &SessionState{
		status:        "就绪",
		autoExit:      (protoAction == "picker" && protoCfg.AutoExit) || (*relaunch && *autoExitFlag),
		lastHeartbeat: time.Now().Unix(),
	}

	var whipMgr *whipManager
	stopCurrent := func() {
		if whipMgr != nil {
			whipMgr.stopAll()
		}
		state.mu.Lock()
		cancel := state.cancel
		done := state.done
		state.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if done != nil {
			<-done
		}
	}
	whipMgr = newWhipManager(state, guard, func() {
		state.mu.Lock()
		cancel := state.cancel
		done := state.done
		state.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if done != nil {
			<-done
		}
	})

	var srv *http.Server
	var exitOnce sync.Once
	shutdownApp := func() {
		exitOnce.Do(func() {
			stopCurrent()
			guard.cleanup()
			if state.tray != nil {
				state.tray.remove()
			}
			if srv != nil {
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				_ = srv.Shutdown(ctx)
				cancel()
			}
			os.Exit(0)
		})
	}
	state.shutdownFn = shutdownApp

	startSession := func(cfg ShareConfig) error {
		// Increment generation BEFORE cancelling the prior session so the exiting goroutine
		// knows it was superseded and never triggers autoExit / shutdownApp().
		state.mu.Lock()
		state.gen++
		myGen := state.gen
		prevCancel := state.cancel
		prevDone := state.done
		state.cancel = nil
		state.done = nil
		state.mu.Unlock()

		if whipMgr != nil {
			whipMgr.stopAll()
		}
		if prevCancel != nil {
			prevCancel()
		}
		if prevDone != nil {
			<-prevDone
		}

		state.mu.Lock()
		if state.gen != myGen {
			state.mu.Unlock()
			return nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		state.running = true
		state.lastError = ""
		state.autoExit = cfg.AutoExit
		state.cancel = cancel
		state.done = done
		atomic.StoreInt64(&state.lastHeartbeat, time.Now().Unix())
		state.mu.Unlock()

		go func() {
			defer close(done)
			err := runShareWithReconnect(ctx, cfg, state)
			state.mu.Lock()
			if state.gen != myGen {
				state.mu.Unlock()
				return
			}
			state.running = false
			state.cancel = nil
			shouldExit := state.autoExit
			hasErr := err != nil && ctx.Err() == nil
			if hasErr {
				state.lastError = err.Error()
				state.status = "已停止: " + err.Error()
				log.Printf("runShare error: %v", err)
			} else {
				state.status = "已停止"
			}
			state.mu.Unlock()
			if shouldExit {
				if hasErr {
					// Give browser heartbeat time to read lastError before auto-exiting.
					go func() {
						time.Sleep(6 * time.Second)
						state.mu.Lock()
						stillDead := state.gen == myGen && !state.running
						state.mu.Unlock()
						if stillDead {
							shutdownApp()
						}
					}()
				} else {
					go shutdownApp()
				}
			}
		}()
		return nil
	}

	state.tray = startTray(
		"TachanShare 原生 60fps 推流器 (右键退出)",
		func() { openBrowser("http://" + addr) },
		shutdownApp,
	)

	var selfUpdating int32
	relaunchDone := make(chan struct{})

	go func() {
		tk := time.NewTicker(5 * time.Second)
		defer tk.Stop()
		for range tk.C {
			if atomic.LoadInt32(&selfUpdating) == 1 {
				continue
			}
			state.mu.Lock()
			ae := state.autoExit
			running := state.running
			state.mu.Unlock()
			if ae {
				last := atomic.LoadInt64(&state.lastHeartbeat)
				limit := int64(45)
				if running {
					limit = 35
				}
				if time.Now().Unix()-last > limit {
					log.Printf("heartbeat expired (>%ds, running=%v), auto-exiting cleanly", limit, running)
					shutdownApp()
				}
			}
		}
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(uiHTML))
	})
	mux.HandleFunc("/api/allow-origin", func(w http.ResponseWriter, r *http.Request) {
		// Strictly local-process IPC only: never allow browser requests (which always carry Origin)
		// and require the per-instance random IPC key from %TEMP%/TachanShare.<port>.key.
		if r.Header.Get("Origin") != "" || !guard.verifyIPCKey(strings.TrimSpace(r.Header.Get("X-Tachan-IPC-Key"))) {
			if r.Body != nil {
				_, _ = io.CopyN(io.Discard, r.Body, 4096)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"ok":false,"error":"forbidden"}`))
			return
		}
		var body struct {
			Origin string `json:"origin"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !guard.allow(body.Origin) {
			http.Error(w, `{"ok":false,"error":"invalid origin"}`, http.StatusBadRequest)
			return
		}
		atomic.StoreInt64(&state.lastHeartbeat, time.Now().Unix())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/api/sources", func(w http.ResponseWriter, r *http.Request) {
		if !guard.writeCORS(w, r) {
			return
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		atomic.StoreInt64(&state.lastHeartbeat, time.Now().Unix())
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(listCaptureSources())
	})
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		if !guard.writeCORS(w, r) {
			return
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		atomic.StoreInt64(&state.lastHeartbeat, time.Now().Unix())
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(state.snapshot())
	})
	mux.HandleFunc("/api/ping", func(w http.ResponseWriter, r *http.Request) {
		if !guard.writeCORS(w, r) {
			return
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		atomic.StoreInt64(&state.lastHeartbeat, time.Now().Unix())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/api/start", func(w http.ResponseWriter, r *http.Request) {
		if !guard.writeCORS(w, r) {
			return
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var cfg ShareConfig
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			http.Error(w, `{"error":"invalid json"}`, 400)
			return
		}
		if !guard.enforceServerMatchesOrigin(w, r, &cfg) {
			return
		}
		_ = startSession(cfg)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/api/update", func(w http.ResponseWriter, r *http.Request) {
		if !guard.writeCORS(w, r) {
			return
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		atomic.StoreInt64(&state.lastHeartbeat, time.Now().Unix())
		var cfg ShareConfig
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			http.Error(w, `{"ok":false,"error":"invalid json"}`, 400)
			return
		}
		if !guard.enforceServerMatchesOrigin(w, r, &cfg) {
			return
		}
		state.mu.Lock()
		running := state.running
		uch := state.updateCh
		curRoom := state.roomName
		curNode := state.node
		state.mu.Unlock()

		if !running {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"ok":false,"error":"not running"}`))
			return
		}
		sameRoom := cfg.Room == "" || strings.EqualFold(strings.TrimSpace(cfg.Room), strings.TrimSpace(curRoom))
		sameNode := cfg.Node == "" || strings.EqualFold(strings.TrimSpace(cfg.Node), strings.TrimSpace(curNode))
		if uch != nil && sameRoom && sameNode {
			// Replace any queued stale update with the latest requested settings.
			select {
			case <-uch:
			default:
			}
			select {
			case uch <- cfg:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true,"mode":"live-update"}`))
				return
			default:
			}
		}
		_ = startSession(cfg)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"mode":"restart"}`))
	})
	mux.HandleFunc("/api/stop", func(w http.ResponseWriter, r *http.Request) {
		if !guard.writeCORS(w, r) {
			return
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		state.mu.Lock()
		state.autoExit = false
		state.mu.Unlock()
		stopCurrent()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/api/exit", func(w http.ResponseWriter, r *http.Request) {
		if !guard.writeCORS(w, r) {
			return
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		go func() {
			time.Sleep(120 * time.Millisecond)
			shutdownApp()
		}()
	})
	mux.HandleFunc("/api/self-update", func(w http.ResponseWriter, r *http.Request) {
		if !guard.writeCORS(w, r) {
			return
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusMethodNotAllowed)
			_, _ = w.Write([]byte(`{"ok":false,"error":"method not allowed"}`))
			return
		}
		atomic.StoreInt64(&state.lastHeartbeat, time.Now().Unix())
		if !atomic.CompareAndSwapInt32(&selfUpdating, 0, 1) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"ok":false,"error":"update already in progress"}`))
			return
		}
		writeErr := func(code int, msg string) {
			atomic.StoreInt32(&selfUpdating, 0)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": msg})
		}

		var req struct {
			Server string `json:"server"`
			URL    string `json:"url"`
			Sha256 string `json:"sha256"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&req); err != nil {
			writeErr(http.StatusBadRequest, "invalid json")
			return
		}

		reqOrigin := normalizeOrigin(r.Header.Get("Origin"))
		serverBase := strings.TrimSpace(req.Server)
		if reqOrigin != "" && !guard.isLocalOrigin(reqOrigin) {
			if serverBase == "" {
				serverBase = reqOrigin
			} else if normalizeOrigin(serverBase) != reqOrigin {
				writeErr(http.StatusForbidden, "server origin mismatch")
				return
			}
		} else if serverBase == "" {
			writeErr(http.StatusBadRequest, "missing server origin")
			return
		}
		normServer := normalizeOrigin(serverBase)
		if normServer == "" {
			writeErr(http.StatusBadRequest, "invalid server origin")
			return
		}

		relPath := strings.TrimSpace(req.URL)
		if relPath == "" {
			relPath = "/downloads/TachanShare.exe"
		}
		if !strings.HasPrefix(relPath, "/downloads/") ||
			!strings.HasSuffix(strings.ToLower(relPath), ".exe") ||
			strings.Contains(relPath, "..") ||
			strings.Contains(relPath, "\\") ||
			strings.Contains(relPath, "://") {
			writeErr(http.StatusBadRequest, "invalid download path")
			return
		}
		dlURL := normServer + relPath
		if normalizeOrigin(dlURL) != normServer {
			writeErr(http.StatusForbidden, "download origin mismatch")
			return
		}

		expectedHash := strings.ToLower(strings.TrimSpace(req.Sha256))
		if len(expectedHash) != 64 {
			writeErr(http.StatusBadRequest, "invalid sha256")
			return
		}
		if _, err := hex.DecodeString(expectedHash); err != nil {
			writeErr(http.StatusBadRequest, "invalid sha256")
			return
		}

		exePath, _ := getSelfExeInfo()
		if exePath == "" {
			writeErr(http.StatusInternalServerError, "cannot resolve executable path")
			return
		}

		trp := http.DefaultTransport.(*http.Transport).Clone()
		trp.TLSClientConfig = &tls.Config{
			CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384},
		}
		dlClient := &http.Client{Timeout: 90 * time.Second, Transport: trp}
		resp, err := dlClient.Get(dlURL)
		if err != nil {
			writeErr(http.StatusBadGateway, "download failed: "+err.Error())
			return
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			writeErr(http.StatusBadGateway, fmt.Sprintf("download HTTP %d", resp.StatusCode))
			return
		}

		newPath := exePath + ".new"
		outFile, err := os.OpenFile(newPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			_ = resp.Body.Close()
			writeErr(http.StatusInternalServerError, "create temp exe failed: "+err.Error())
			return
		}
		hasher := sha256.New()
		written, copyErr := io.Copy(io.MultiWriter(outFile, hasher), io.LimitReader(resp.Body, 100<<20))
		_ = resp.Body.Close()
		closeErr := outFile.Close()
		if copyErr != nil || closeErr != nil {
			_ = os.Remove(newPath)
			if copyErr != nil {
				writeErr(http.StatusBadGateway, "write update failed: "+copyErr.Error())
			} else {
				writeErr(http.StatusInternalServerError, "flush update failed: "+closeErr.Error())
			}
			return
		}
		if written < 1<<20 {
			_ = os.Remove(newPath)
			writeErr(http.StatusBadGateway, "downloaded file too small")
			return
		}
		var mz [2]byte
		if fChk, err := os.Open(newPath); err == nil {
			_, _ = io.ReadFull(fChk, mz[:])
			_ = fChk.Close()
		}
		if mz[0] != 'M' || mz[1] != 'Z' {
			_ = os.Remove(newPath)
			writeErr(http.StatusBadGateway, "downloaded file is not a valid PE executable")
			return
		}
		actualHash := hex.EncodeToString(hasher.Sum(nil))
		if actualHash != expectedHash {
			_ = os.Remove(newPath)
			writeErr(http.StatusBadGateway, "sha256 mismatch")
			return
		}

		stopCurrent()
		oldPath := exePath + ".old"
		_ = os.Remove(oldPath)
		if err := os.Rename(exePath, oldPath); err != nil {
			_ = os.Remove(newPath)
			writeErr(http.StatusInternalServerError, "rename running exe failed: "+err.Error())
			return
		}
		if err := os.Rename(newPath, exePath); err != nil {
			_ = os.Rename(oldPath, exePath)
			_ = os.Remove(newPath)
			writeErr(http.StatusInternalServerError, "activate new exe failed: "+err.Error())
			return
		}

		origins := guard.listOrigins()
		state.mu.Lock()
		wasAutoExit := state.autoExit
		state.mu.Unlock()

		respBytes, _ := json.Marshal(map[string]any{
			"ok":         true,
			"restarting": true,
			"sha256":     expectedHash,
		})
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(respBytes)))
		w.Header().Set("Connection", "close")
		_, _ = w.Write(respBytes)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}

		go func() {
			defer close(relaunchDone)
			time.Sleep(250 * time.Millisecond)
			guard.cleanup()
			if state.tray != nil {
				state.tray.remove()
			}
			if srv != nil {
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				_ = srv.Shutdown(ctx)
				cancel()
			}
			_ = ln.Close()

			relaunchArgs := []string{"-relaunch", "-ui-port", strconv.Itoa(*uiPort)}
			if wasAutoExit {
				relaunchArgs = append(relaunchArgs, "-auto-exit")
			}
			if len(origins) > 0 {
				relaunchArgs = append(relaunchArgs, "-allow-origin", strings.Join(origins, ","))
			}
			cmd := exec.Command(exePath, relaunchArgs...)
			configureHiddenCmd(cmd)
			if err := cmd.Start(); err != nil {
				log.Printf("[self-update] relaunch failed: %v", err)
			}
			os.Exit(0)
		}()
	})
	mux.HandleFunc("/whip", whipMgr.handleHTTP)
	mux.HandleFunc("/whip/", whipMgr.handleHTTP)
	mux.HandleFunc("/api/unregister", func(w http.ResponseWriter, r *http.Request) {
		if !guard.writeCORS(w, r) {
			return
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_ = unregisterProtocol()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	srv = &http.Server{Handler: mux}

	if protoAction == "start" {
		_ = startSession(protoCfg)
	} else if protoAction == "picker" || *relaunch {
		// Silent wake for web UI Screen/Window picker or post-update relaunch; do not open control panel tab.
	} else {
		go func() {
			time.Sleep(250 * time.Millisecond)
			openBrowser("http://" + addr)
		}()
	}

	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Fatalf("http serve error: %v", err)
	}
	if atomic.LoadInt32(&selfUpdating) == 1 {
		select {
		case <-relaunchDone:
		case <-time.After(5 * time.Second):
		}
	}
}
