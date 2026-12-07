//go:build windows

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/livekit/mediatransportutil/pkg/pacer"
	"github.com/livekit/protocol/livekit"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
)

// pliForwardInterceptor listens for RTCP PLI/FIR coming back from LiveKit SFU
// and triggers onPLI so the local OBS WHIP peer emits an immediate IDR keyframe.
type pliForwardInterceptor struct {
	interceptor.NoOp
	onPLI func()
}

func (p *pliForwardInterceptor) BindRTCPReader(reader interceptor.RTCPReader) interceptor.RTCPReader {
	return interceptor.RTCPReaderFunc(func(b []byte, a interceptor.Attributes) (int, interceptor.Attributes, error) {
		n, attr, err := reader.Read(b, a)
		if err == nil && n > 0 && p.onPLI != nil {
			if pkts, uerr := rtcp.Unmarshal(b[:n]); uerr == nil {
				for _, pkt := range pkts {
					switch pkt.(type) {
					case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
						p.onPLI()
					}
				}
			}
		}
		return n, attr, err
	})
}

type pliForwardFactory struct {
	onPLI func()
}

func (f *pliForwardFactory) NewInterceptor(_ string) (interceptor.Interceptor, error) {
	return &pliForwardInterceptor{onPLI: f.onPLI}, nil
}

type whipSession struct {
	id         string
	cfg        ShareConfig
	pc         *webrtc.PeerConnection
	room       *lksdk.Room
	ctx        context.Context
	cancel     context.CancelFunc
	stopTimer  func()
	stopPrio   func()
	closeOnce  sync.Once
	videoSSRC  uint32
	lastPLINs  int64
	videoCodec string
	frames     int64
	nbytes     int64
}

func (s *whipSession) sendPLI() {
	ssrc := atomic.LoadUint32(&s.videoSSRC)
	if ssrc == 0 || s.pc == nil {
		return
	}
	now := time.Now().UnixNano()
	prev := atomic.LoadInt64(&s.lastPLINs)
	if now-prev < int64(250*time.Millisecond) {
		return
	}
	if !atomic.CompareAndSwapInt64(&s.lastPLINs, prev, now) {
		return
	}
	_ = s.pc.WriteRTCP([]rtcp.Packet{
		&rtcp.PictureLossIndication{MediaSSRC: ssrc},
	})
}

func (s *whipSession) close(state *SessionState) {
	s.closeOnce.Do(func() {
		s.cancel()
		if s.pc != nil {
			_ = s.pc.Close()
		}
		if s.room != nil {
			s.room.Disconnect()
		}
		if s.stopPrio != nil {
			s.stopPrio()
		}
		if s.stopTimer != nil {
			s.stopTimer()
		}
		if state != nil {
			state.mu.Lock()
			state.running = false
			state.status = "OBS WHIP 已停止"
			if state.tray != nil {
				state.tray.updateTooltip("TachanShare 原生 60fps 推流器 (右键退出)")
			}
			state.mu.Unlock()
		}
		log.Printf("[whip] session %s closed", s.id)
	})
}

type whipManager struct {
	mu          sync.Mutex
	sessions    map[string]*whipSession
	state       *SessionState
	guard       *originGuard
	stopNative  func()
}

func newWhipManager(state *SessionState, guard *originGuard, stopNative func()) *whipManager {
	return &whipManager{
		sessions:   map[string]*whipSession{},
		state:      state,
		guard:      guard,
		stopNative: stopNative,
	}
}

func (m *whipManager) stopAll() {
	m.mu.Lock()
	list := make([]*whipSession, 0, len(m.sessions))
	for _, s := range m.sessions {
		list = append(list, s)
	}
	m.sessions = map[string]*whipSession{}
	m.mu.Unlock()
	for _, s := range list {
		s.close(m.state)
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func newWHIPAPI() (*webrtc.API, error) {
	me := &webrtc.MediaEngine{}
	if err := me.RegisterDefaultCodecs(); err != nil {
		return nil, err
	}
	// Also accept HEVC/H.265 from OBS WHIP alongside AV1, H.264, VP9, VP8, Opus.
	_ = me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeH265,
			ClockRate:   90000,
			SDPFmtpLine: "",
			RTCPFeedback: []webrtc.RTCPFeedback{
				{Type: "goog-remb"},
				{Type: "transport-cc"},
				{Type: "ccm", Parameter: "fir"},
				{Type: "nack"},
				{Type: "nack", Parameter: "pli"},
			},
		},
		PayloadType: 106,
	}, webrtc.RTPCodecTypeVideo)

	ir := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(me, ir); err != nil {
		return nil, err
	}
	se := webrtc.SettingEngine{}
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	return webrtc.NewAPI(
		webrtc.WithMediaEngine(me),
		webrtc.WithInterceptorRegistry(ir),
		webrtc.WithSettingEngine(se),
	), nil
}

func (m *whipManager) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if m.guard != nil && !m.guard.writeCORS(w, r) {
		return
	}
	if r.Header.Get("Origin") != "" {
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		w.Header().Set("Access-Control-Allow-Methods", "POST, DELETE, PATCH, OPTIONS")
		w.Header().Set("Access-Control-Expose-Headers", "Location, Link, Accept-Patch")
	}

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// DELETE /whip/session/<id>
	if r.Method == http.MethodDelete {
		prefix := "/whip/session/"
		if strings.HasPrefix(r.URL.Path, prefix) {
			id := strings.TrimPrefix(r.URL.Path, prefix)
			m.mu.Lock()
			sess := m.sessions[id]
			delete(m.sessions, id)
			m.mu.Unlock()
			if sess != nil {
				sess.close(m.state)
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	// RFC 9725 trickle ICE PATCH (accept as no-op since we gather full candidates in answer)
	if r.Method == http.MethodPatch {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	offerBytes, err := io.ReadAll(io.LimitReader(r.Body, 256*1024))
	if err != nil || len(offerBytes) == 0 {
		http.Error(w, "empty SDP offer", http.StatusBadRequest)
		return
	}

	q := r.URL.Query()
	roomName := strings.TrimSpace(q.Get("room"))
	// Also support /whip/<roomName>
	if roomName == "" && strings.HasPrefix(r.URL.Path, "/whip/") {
		seg := strings.Trim(strings.TrimPrefix(r.URL.Path, "/whip/"), "/")
		if seg != "" && !strings.HasPrefix(seg, "session/") {
			roomName = seg
		}
	}
	pw := strings.TrimSpace(q.Get("pw"))
	if pw == "" {
		pw = strings.TrimSpace(q.Get("password"))
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		tok := strings.TrimSpace(auth[7:])
		// Support either "Bearer <password>" or "Bearer <room>:<password>"
		if roomName == "" && strings.Contains(tok, ":") {
			parts := strings.SplitN(tok, ":", 2)
			roomName = strings.TrimSpace(parts[0])
			pw = strings.TrimSpace(parts[1])
		} else if pw == "" {
			pw = tok
		}
	}
	if roomName == "" {
		roomName = "TeamA"
	}
	if pw == "" {
		http.Error(w, "missing room password (pass as OBS Bearer Token or ?pw=...)", http.StatusUnauthorized)
		return
	}

	node := strings.TrimSpace(q.Get("node"))
	if node == "" {
		node = "auto"
	}
	name := strings.TrimSpace(q.Get("name"))
	if name == "" {
		name = "OBS"
	}
	server := strings.TrimSpace(q.Get("server"))
	if server == "" {
		server = "https://share.example.com"
	}
	ownerID := strings.TrimSpace(q.Get("ownerIdentity"))

	cfg := ShareConfig{
		Server:        server,
		Name:          name,
		Room:          roomName,
		Password:      pw,
		Node:          node,
		OwnerIdentity: ownerID,
		Mbps:          20,
	}

	tr, err := fetchToken(cfg)
	if err != nil {
		log.Printf("[whip] fetchToken failed: %v", err)
		http.Error(w, "LiveKit token error: "+err.Error(), http.StatusUnauthorized)
		return
	}

	// Stop any prior native FFmpeg or WHIP stream before starting the new OBS stream.
	if m.stopNative != nil {
		m.stopNative()
	}
	m.stopAll()

	api, err := newWHIPAPI()
	if err != nil {
		http.Error(w, "webrtc api init failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		http.Error(w, "peerconnection init failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	sess := &whipSession{
		id:        randomHex(8),
		cfg:       cfg,
		pc:        pc,
		ctx:       ctx,
		cancel:    cancel,
		stopTimer: enableHighResTimer(),
		stopPrio:  boostProcessPriority(),
	}

	pacerFactory := &audioBypassPacerFactory{
		videoFactory: pacer.NewPacerFactory(
			pacer.LeakyBucketPacer,
			pacer.WithSendInterval(2*time.Millisecond),
			pacer.WithBitrate(28_000_000),
			pacer.WithMaxLatency(60*time.Millisecond),
		),
		audioFactory: pacer.NewPacerFactory(pacer.PassThroughPacer),
	}

	lkRoom, err := lksdk.ConnectToRoomWithToken(
		tr.WsURL,
		tr.Token,
		&lksdk.RoomCallback{},
		lksdk.WithAutoSubscribe(false),
		lksdk.WithRetransmitBufferSize(8192),
		lksdk.WithPacer(pacerFactory),
		lksdk.WithIncludeDefaultInterceptors(true),
		lksdk.WithInterceptors([]interceptor.Factory{&pliForwardFactory{onPLI: sess.sendPLI}}),
	)
	if err != nil {
		sess.close(m.state)
		http.Error(w, "connect LiveKit failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	sess.room = lkRoom

	pc.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		cap := remote.Codec().RTPCodecCapability
		isVideo := remote.Kind() == webrtc.RTPCodecTypeVideo
		trackID := "obs_video"
		streamID := "obs_screen"
		source := livekit.TrackSource_SCREEN_SHARE
		pubName := "screen_video"
		if !isVideo {
			trackID = "obs_audio"
			source = livekit.TrackSource_SCREEN_SHARE_AUDIO
			pubName = "screen_audio"
		}

		localTrack, err := webrtc.NewTrackLocalStaticRTP(cap, trackID, streamID)
		if err != nil {
			log.Printf("[whip] NewTrackLocalStaticRTP (%s) failed: %v", cap.MimeType, err)
			return
		}

		opts := &lksdk.TrackPublicationOptions{
			Name:   pubName,
			Source: source,
		}
		if isVideo {
			opts.VideoWidth = 1920
			opts.VideoHeight = 1080
		} else {
			opts.DisableDTX = true
			opts.Stereo = true
		}

		pub, err := lkRoom.LocalParticipant.PublishTrack(localTrack, opts)
		if err != nil {
			log.Printf("[whip] PublishTrack (%s) failed: %v", cap.MimeType, err)
			return
		}
		defer lkRoom.LocalParticipant.UnpublishTrack(pub.SID())

		codecShort := strings.ToUpper(strings.TrimPrefix(strings.ToLower(cap.MimeType), "video/"))
		codecShort = strings.TrimPrefix(codecShort, "AUDIO/")
		log.Printf("[whip] forwarding %s (%s) -> LiveKit room=%s node=%s", pubName, cap.MimeType, tr.Room, tr.NodeShort)

		if isVideo {
			atomic.StoreUint32(&sess.videoSSRC, uint32(remote.SSRC()))
			sess.videoCodec = codecShort
			m.state.mu.Lock()
			m.state.codec = codecShort
			m.state.encoder = "OBS WHIP+" + codecShort
			m.state.status = fmt.Sprintf("OBS WHIP 推流中 · %s · %s", tr.NodeShort, codecShort)
			m.state.mu.Unlock()
			// Request an initial keyframe from OBS right after binding
			go func() {
				time.Sleep(250 * time.Millisecond)
				sess.sendPLI()
			}()
		}

		for {
			if ctx.Err() != nil {
				return
			}
			pkt, _, rerr := remote.ReadRTP()
			if rerr != nil {
				if ctx.Err() == nil && rerr != io.EOF {
					log.Printf("[whip] ReadRTP (%s) ended: %v", pubName, rerr)
				}
				return
			}
			if isVideo {
				atomic.AddInt64(&sess.nbytes, int64(len(pkt.Payload)))
				if pkt.Marker {
					atomic.AddInt64(&sess.frames, 1)
				}
			}
			if werr := localTrack.WriteRTP(pkt); werr != nil && ctx.Err() == nil {
				log.Printf("[whip] WriteRTP (%s) error: %v", pubName, werr)
				return
			}
		}
	})

	pc.OnICEConnectionStateChange(func(st webrtc.ICEConnectionState) {
		log.Printf("[whip] session %s ICE state -> %s", sess.id, st.String())
		if st == webrtc.ICEConnectionStateFailed || st == webrtc.ICEConnectionStateClosed || st == webrtc.ICEConnectionStateDisconnected {
			go func() {
				if st == webrtc.ICEConnectionStateDisconnected {
					time.Sleep(2 * time.Second)
					if pc.ICEConnectionState() == webrtc.ICEConnectionStateConnected {
						return
					}
				}
				m.mu.Lock()
				delete(m.sessions, sess.id)
				m.mu.Unlock()
				sess.close(m.state)
			}()
		}
	})

	if err := pc.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer,
		SDP:  string(offerBytes),
	}); err != nil {
		sess.close(m.state)
		http.Error(w, "SetRemoteDescription failed: "+err.Error(), http.StatusBadRequest)
		return
	}

	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		sess.close(m.state)
		http.Error(w, "CreateAnswer failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	gatherComplete := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		sess.close(m.state)
		http.Error(w, "SetLocalDescription failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	select {
	case <-gatherComplete:
	case <-time.After(3 * time.Second):
	}

	m.mu.Lock()
	m.sessions[sess.id] = sess
	m.mu.Unlock()

	m.state.mu.Lock()
	m.state.running = true
	m.state.autoExit = false
	m.state.roomName = tr.Room
	m.state.node = tr.Node
	m.state.status = fmt.Sprintf("OBS WHIP 已接入 · %s · %s", tr.NodeShort, tr.Room)
	m.state.roomURL = fmt.Sprintf("%s/?room=%s&node=%s", strings.TrimRight(cfg.Server, "/"), tr.Room, tr.Node)
	tray := m.state.tray
	m.state.mu.Unlock()
	if tray != nil {
		tray.updateTooltip(fmt.Sprintf("TachanShare OBS WHIP (%s · %s)", tr.Room, tr.NodeShort))
	}

	// Telemetry loop pushing live FPS/codec diagnostics to viewers
	go func() {
		tk := time.NewTicker(2 * time.Second)
		defer tk.Stop()
		var prevF, prevB int64
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				curF := atomic.LoadInt64(&sess.frames)
				curB := atomic.LoadInt64(&sess.nbytes)
				df := (curF - prevF) / 2
				db := (curB - prevB) * 8 / 2 / 1000
				prevF, prevB = curF, curB
				atomic.StoreInt64(&m.state.fps, df)
				atomic.StoreInt64(&m.state.kbps, db)
				c := sess.videoCodec
				if c == "" {
					c = "WHIP"
				}
				diag, _ := json.Marshal(map[string]any{
					"t":       "enc-diag",
					"capFps":  df,
					"encType": fmt.Sprintf("OBS WHIP(%s)", c),
					"lim":     "",
				})
				_ = lkRoom.LocalParticipant.PublishDataPacket(
					lksdk.UserData(diag),
					lksdk.WithDataPublishReliable(false),
					lksdk.WithDataPublishTopic("p2p-sig"),
				)
				log.Printf("[WHIP-LIVE] %s (%s) | %d fps | %.2f Mbps | %s", tr.Room, tr.NodeShort, df, float64(db)/1000.0, c)
			}
		}
	}()

	w.Header().Set("Content-Type", "application/sdp")
	w.Header().Set("Location", "/whip/session/"+sess.id)
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write([]byte(pc.LocalDescription().SDP))
	log.Printf("[whip] session %s established -> room=%s node=%s", sess.id, tr.Room, tr.Node)
}
