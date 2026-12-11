package main

import (
	"encoding/binary"
	"log"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/flexfec"
	"github.com/pion/rtp"
)

const maxFlexFECMediaBlock = 12

// adaptiveFlexFECController separates keyframe and delta-frame FlexFEC-03 targets
// so keyframes always stay protected while delta frames pay 0% overhead on clean links.
type adaptiveFlexFECController struct {
	keyMediaN    atomic.Int32
	keyFecN      atomic.Int32
	deltaMediaN  atomic.Int32
	deltaFecN    atomic.Int32
	fecSent      atomic.Int64
	keyFecSent   atomic.Int64
	deltaFecSent atomic.Int64
	bound        atomic.Bool
	fecPT        atomic.Uint32
	fecSSRC      atomic.Uint32
}

func (c *adaptiveFlexFECController) setKeyRatio(mediaN, fecN int) {
	if mediaN <= 0 || fecN <= 0 {
		c.keyMediaN.Store(0)
		c.keyFecN.Store(0)
		return
	}
	if mediaN > maxFlexFECMediaBlock {
		mediaN = maxFlexFECMediaBlock
	}
	c.keyMediaN.Store(int32(mediaN))
	c.keyFecN.Store(int32(fecN))
}

func (c *adaptiveFlexFECController) setDeltaRatio(mediaN, fecN int) {
	if mediaN <= 0 || fecN <= 0 {
		c.deltaMediaN.Store(0)
		c.deltaFecN.Store(0)
		return
	}
	if mediaN > maxFlexFECMediaBlock {
		mediaN = maxFlexFECMediaBlock
	}
	c.deltaMediaN.Store(int32(mediaN))
	c.deltaFecN.Store(int32(fecN))
}

func ratioPct(mediaN, fecN int32) int {
	if mediaN <= 0 || fecN <= 0 {
		return 0
	}
	return int(math.Round(float64(fecN) * 100.0 / float64(mediaN)))
}

func (c *adaptiveFlexFECController) keyPct() int {
	return ratioPct(c.keyMediaN.Load(), c.keyFecN.Load())
}

func (c *adaptiveFlexFECController) deltaPct() int {
	return ratioPct(c.deltaMediaN.Load(), c.deltaFecN.Load())
}

func (c *adaptiveFlexFECController) snapshotSent() (total, keyPkts, deltaPkts int64) {
	total = c.fecSent.Swap(0)
	keyPkts = c.keyFecSent.Swap(0)
	deltaPkts = c.deltaFecSent.Swap(0)
	return
}

// isRTPKeyframePacket detects whether an RTP payload initiates or carries a keyframe / parameter set
// directly from the RTP payloadization headers (codec-native, zero cross-goroutine race).
func isRTPKeyframePacket(mime string, payload []byte) bool {
	m := strings.ToLower(strings.TrimSpace(mime))
	switch {
	case strings.Contains(m, "av1"):
		// AV1 RTP aggregation header bit 0x08 (N): new coded video sequence (SequenceHeader OBU)
		return len(payload) >= 1 && (payload[0]&0x08) != 0
	case strings.Contains(m, "h264"):
		if len(payload) < 1 {
			return false
		}
		nalType := payload[0] & 0x1F
		if nalType == 5 || nalType == 7 {
			return true
		}
		if nalType == 24 { // STAP-A
			off := 1
			for off+2 <= len(payload) {
				nLen := int(binary.BigEndian.Uint16(payload[off : off+2]))
				off += 2
				if nLen <= 0 || off+nLen > len(payload) {
					break
				}
				nt := payload[off] & 0x1F
				if nt == 5 || nt == 7 {
					return true
				}
				off += nLen
			}
			return false
		}
		if nalType == 28 && len(payload) >= 2 { // FU-A
			startBit := (payload[1] & 0x80) != 0
			fragType := payload[1] & 0x1F
			return startBit && fragType == 5
		}
		return false
	case strings.Contains(m, "h265"), strings.Contains(m, "hevc"):
		if len(payload) < 2 {
			return false
		}
		nalType := (payload[0] >> 1) & 0x3F
		if (nalType >= 16 && nalType <= 21) || nalType == 32 || nalType == 33 {
			return true
		}
		if nalType == 48 { // AP
			off := 2
			for off+2 <= len(payload) {
				nLen := int(binary.BigEndian.Uint16(payload[off : off+2]))
				off += 2
				if nLen <= 0 || off+nLen > len(payload) {
					break
				}
				nt := (payload[off] >> 1) & 0x3F
				if (nt >= 16 && nt <= 21) || nt == 32 || nt == 33 {
					return true
				}
				off += nLen
			}
			return false
		}
		if nalType == 49 && len(payload) >= 3 { // FU
			startBit := (payload[2] & 0x80) != 0
			fragType := payload[2] & 0x3F
			return startBit && fragType >= 16 && fragType <= 21
		}
		return false
	default:
		return false
	}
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
	mu             sync.Mutex
	mime           string
	encoder        flexfec.FlexEncoder
	packetBuffer   []rtp.Packet
	lastSeq        uint16
	hasLastSeq     bool
	curTS          uint32
	hasCurTS       bool
	curFrameIsKey  bool
	seenFirstFrame bool
	errLogCount    int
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
		mime:         strings.ToLower(info.MimeType),
		encoder:      fi.encFac.NewEncoder(info.PayloadTypeForwardErrorCorrection, info.SSRCForwardErrorCorrection),
		packetBuffer: make([]rtp.Packet, 0, maxFlexFECMediaBlock),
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

		var fecPkts []rtp.Packet
		var isKeyBlock bool
		skipPkt := false

		st.mu.Lock()
		if st.hasLastSeq {
			diff := int16(header.SequenceNumber - st.lastSeq)
			if diff <= 0 {
				// Ignore NACK retransmits or out-of-order packets
				skipPkt = true
			}
		}
		if !skipPkt {
			// Strict intra-frame boundary: never mix packets from different RTP timestamps in one FEC block.
			if !st.hasCurTS || header.Timestamp != st.curTS {
				st.packetBuffer = st.packetBuffer[:0]
				st.curTS = header.Timestamp
				st.hasCurTS = true
				st.curFrameIsKey = !st.seenFirstFrame || isRTPKeyframePacket(st.mime, payload)
				st.seenFirstFrame = true
			} else if st.hasLastSeq && int16(header.SequenceNumber-st.lastSeq) > 1 {
				st.packetBuffer = st.packetBuffer[:0]
			}
			if !st.curFrameIsKey && isRTPKeyframePacket(st.mime, payload) {
				st.curFrameIsKey = true
			}
			st.lastSeq = header.SequenceNumber
			st.hasLastSeq = true
			isKeyBlock = st.curFrameIsKey

			var mediaN, fecN int
			if isKeyBlock {
				mediaN = int(fi.ctrl.keyMediaN.Load())
				fecN = int(fi.ctrl.keyFecN.Load())
			} else {
				mediaN = int(fi.ctrl.deltaMediaN.Load())
				fecN = int(fi.ctrl.deltaFecN.Load())
			}
			if mediaN > maxFlexFECMediaBlock {
				mediaN = maxFlexFECMediaBlock
			}

			if mediaN <= 0 || fecN <= 0 {
				if len(st.packetBuffer) > 0 {
					st.packetBuffer = st.packetBuffer[:0]
				}
			} else {
				plCopy := make([]byte, len(payload))
				copy(plCopy, payload)
				pkt := rtp.Packet{
					Header:  header.Clone(),
					Payload: plCopy,
				}
				st.packetBuffer = append(st.packetBuffer, pkt)
				if len(st.packetBuffer) >= mediaN {
					fecPkts = st.encoder.EncodeFec(st.packetBuffer, uint32(fecN))
					st.packetBuffer = st.packetBuffer[:0]
				} else if header.Marker {
					if isKeyBlock && len(st.packetBuffer) >= 4 {
						tailFec := int(math.Round(float64(len(st.packetBuffer)) * float64(fecN) / float64(mediaN)))
						maxTail := min(2, len(st.packetBuffer)/2)
						if tailFec < 1 {
							tailFec = 1
						}
						if tailFec > maxTail {
							tailFec = maxTail
						}
						fecPkts = st.encoder.EncodeFec(st.packetBuffer, uint32(tailFec))
					} else if !isKeyBlock && len(st.packetBuffer) >= 6 {
						fecPkts = st.encoder.EncodeFec(st.packetBuffer, 1)
					}
					st.packetBuffer = st.packetBuffer[:0]
				}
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
				if isKeyBlock {
					fi.ctrl.keyFecSent.Add(1)
				} else {
					fi.ctrl.deltaFecSent.Add(1)
				}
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
// over LiveKit DataChannel and isolates single-viewer outliers when multiple viewers are watching.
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

func (m *viewerCongestionMonitor) snapshotAndReset(totalViewers int) (reports int, effLoss float64, effFreezes int, effNack int, outlierIgnored bool) {
	m.mu.Lock()
	reports = len(m.byPeer)
	if reports == 0 {
		m.mu.Unlock()
		return
	}
	entries := make([]viewerCongestionReport, 0, reports)
	for _, r := range m.byPeer {
		entries = append(entries, r)
	}
	clear(m.byPeer)
	m.mu.Unlock()

	if totalViewers <= 1 {
		for _, r := range entries {
			if r.LossPct > effLoss {
				effLoss = r.LossPct
			}
			if r.FreezeDelta > effFreezes {
				effFreezes = r.FreezeDelta
			}
			if r.NackDelta > effNack {
				effNack = r.NackDelta
			}
		}
		return
	}

	// Multi-viewer room: 1 congested outlier out of >=2 viewers must not throttle everyone else.
	if reports == 1 {
		return reports, 0, 0, 0, true
	}

	losses := make([]float64, reports)
	freezes := make([]int, reports)
	nacks := make([]int, reports)
	for i, r := range entries {
		losses[i] = r.LossPct
		freezes[i] = r.FreezeDelta
		nacks[i] = r.NackDelta
	}
	sort.Slice(losses, func(i, j int) bool { return losses[i] > losses[j] })
	sort.Slice(freezes, func(i, j int) bool { return freezes[i] > freezes[j] })
	sort.Slice(nacks, func(i, j int) bool { return nacks[i] > nacks[j] })
	return reports, losses[1], freezes[1], nacks[1], false
}

func countRemoteViewers(room *lksdk.Room, ownerIdentity string) int {
	if room == nil {
		return 0
	}
	cnt := 0
	for _, p := range room.GetRemoteParticipants() {
		if p == nil {
			continue
		}
		if ownerIdentity != "" && p.Identity() == ownerIdentity {
			continue
		}
		if strings.Contains(p.Metadata(), "\"nativeOf\"") {
			continue
		}
		cnt++
	}
	return cnt
}
