package main

import (
	"encoding/binary"
	"testing"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
)

func TestFlexFECIsRTPKeyframePacket(t *testing.T) {
	// AV1: N bit (0x08) marks new coded video sequence
	if !isRTPKeyframePacket("video/AV1", []byte{0x08, 0x10}) {
		t.Fatal("expected AV1 N-bit packet to be keyframe")
	}
	if isRTPKeyframePacket("video/AV1", []byte{0x80, 0x10}) {
		t.Fatal("expected AV1 non-N packet not to be keyframe")
	}

	// H.264: IDR (5), SPS (7), STAP-A (24) containing SPS/IDR, FU-A (28) start+IDR, non-IDR (1)
	if !isRTPKeyframePacket("video/H264", []byte{0x65, 0x88}) {
		t.Fatal("expected H264 IDR to be keyframe")
	}
	if !isRTPKeyframePacket("video/H264", []byte{0x67, 0x64}) {
		t.Fatal("expected H264 SPS to be keyframe")
	}
	stapA := make([]byte, 1+2+2+2+3)
	stapA[0] = 24
	binary.BigEndian.PutUint16(stapA[1:3], 2)
	stapA[3], stapA[4] = 0x67, 0x64
	binary.BigEndian.PutUint16(stapA[5:7], 3)
	stapA[7], stapA[8], stapA[9] = 0x65, 0x01, 0x02
	if !isRTPKeyframePacket("video/H264", stapA) {
		t.Fatal("expected H264 STAP-A with SPS+IDR to be keyframe")
	}
	if !isRTPKeyframePacket("video/H264", []byte{0x7C, 0x85, 0x00}) {
		t.Fatal("expected H264 FU-A start IDR to be keyframe")
	}
	if isRTPKeyframePacket("video/H264", []byte{0x7C, 0x05, 0x00}) {
		t.Fatal("expected H264 FU-A non-start fragment not to trigger new keyframe")
	}
	if isRTPKeyframePacket("video/H264", []byte{0x41, 0x9A}) {
		t.Fatal("expected H264 P-slice not to be keyframe")
	}

	// H.265: IDR_W_RADL (19), FU (49) start+IDR, non-IDR TRAIL_R (1)
	if !isRTPKeyframePacket("video/H265", []byte{19 << 1, 0x01, 0xAA}) {
		t.Fatal("expected H265 IDR to be keyframe")
	}
	if !isRTPKeyframePacket("video/H265", []byte{49 << 1, 0x01, 0x80 | 19, 0xAA}) {
		t.Fatal("expected H265 FU start IDR to be keyframe")
	}
	if isRTPKeyframePacket("video/H265", []byte{1 << 1, 0x01, 0xAA}) {
		t.Fatal("expected H265 P-slice not to be keyframe")
	}
}

func TestFlexFECIntraFrameBoundaryAndKeyframeOnly(t *testing.T) {
	ctrl := &adaptiveFlexFECController{}
	ctrl.setKeyRatio(10, 2)
	ctrl.setDeltaRatio(0, 0)

	fac := &adaptiveFlexFECFactory{ctrl: ctrl}
	ic, err := fac.NewInterceptor("")
	if err != nil {
		t.Fatalf("NewInterceptor failed: %v", err)
	}

	var sent []rtp.Packet
	writer := interceptor.RTPWriterFunc(func(header *rtp.Header, payload []byte, _ interceptor.Attributes) (int, error) {
		pl := make([]byte, len(payload))
		copy(pl, payload)
		sent = append(sent, rtp.Packet{Header: header.Clone(), Payload: pl})
		return len(payload), nil
	})

	const mediaSSRC = 1111
	const fecSSRC = 2222
	wrapped := ic.BindLocalStream(&interceptor.StreamInfo{
		SSRC:                              mediaSSRC,
		MimeType:                          "video/AV1",
		PayloadType:                       35,
		PayloadTypeForwardErrorCorrection: 115,
		SSRCForwardErrorCorrection:        fecSSRC,
	}, writer)

	// Send 14 packets for Keyframe (ts=90000): first 10 -> 2 FEC pkts; remaining 4 tail -> 1 FEC pkt
	seq := uint16(100)
	for i := 0; i < 14; i++ {
		pl := []byte{0x00, byte(i)}
		if i == 0 {
			pl[0] = 0x08 // AV1 N-bit
		}
		_, err := wrapped.Write(&rtp.Header{
			Version:        2,
			PayloadType:    35,
			SequenceNumber: seq,
			Timestamp:      90000,
			SSRC:           mediaSSRC,
			Marker:         i == 13,
		}, pl, nil)
		if err != nil {
			t.Fatalf("write keyframe pkt %d: %v", i, err)
		}
		seq++
	}

	// Send 12 packets for Delta frame (ts=91500): deltaRatio is 0/0 -> MUST emit 0 FEC pkts
	for i := 0; i < 12; i++ {
		_, err := wrapped.Write(&rtp.Header{
			Version:        2,
			PayloadType:    35,
			SequenceNumber: seq,
			Timestamp:      91500,
			SSRC:           mediaSSRC,
			Marker:         i == 11,
		}, []byte{0x00, byte(i)}, nil)
		if err != nil {
			t.Fatalf("write delta pkt %d: %v", i, err)
		}
		seq++
	}

	total, keySent, deltaSent := ctrl.snapshotSent()
	if total != 3 || keySent != 3 || deltaSent != 0 {
		t.Fatalf("unexpected FEC counts: total=%d key=%d delta=%d", total, keySent, deltaSent)
	}

	// Verify every FlexFEC packet uses the compact 20-byte mask0-only header (bit 7 of byte 18 == 1)
	fecCount := 0
	for _, p := range sent {
		if p.SSRC == fecSSRC {
			fecCount++
			if len(p.Payload) < 20 {
				t.Fatalf("FEC packet too short: %d", len(p.Payload))
			}
			if (p.Payload[18] & 0x80) == 0 {
				t.Fatalf("expected compact 20-byte mask0-only FlexFEC header, got k-bit=0")
			}
		}
	}
	if fecCount != 3 {
		t.Fatalf("expected 3 FEC packets on wire, got %d", fecCount)
	}

	// Verify timestamp change discards partial un-marked previous frame without mixing timestamps:
	// Send 5 packets of keyframe ts=93000 (no Marker), then jump to delta ts=94500 with deltaRatio=10:1
	ctrl.setDeltaRatio(10, 1)
	for i := 0; i < 5; i++ {
		pl := []byte{0x00, byte(i)}
		if i == 0 {
			pl[0] = 0x08
		}
		_, _ = wrapped.Write(&rtp.Header{
			Version: 2, PayloadType: 35, SequenceNumber: seq, Timestamp: 93000, SSRC: mediaSSRC, Marker: false,
		}, pl, nil)
		seq++
	}
	for i := 0; i < 10; i++ {
		_, _ = wrapped.Write(&rtp.Header{
			Version: 2, PayloadType: 35, SequenceNumber: seq, Timestamp: 94500, SSRC: mediaSSRC, Marker: i == 9,
		}, []byte{0x00, byte(i)}, nil)
		seq++
	}
	total2, keySent2, deltaSent2 := ctrl.snapshotSent()
	if total2 != 1 || keySent2 != 0 || deltaSent2 != 1 {
		t.Fatalf("expected clean frame switch with 1 delta FEC pkt, got total=%d key=%d delta=%d", total2, keySent2, deltaSent2)
	}
}

func TestViewerCongestionOutlierIsolation(t *testing.T) {
	m := &viewerCongestionMonitor{}

	// Case 1: 1-of-1 viewer -> triggers normally
	m.record("v1", viewerCongestionReport{LossPct: 12.0, FreezeDelta: 2, NackDelta: 40})
	rep, loss, frz, nack, outlier := m.snapshotAndReset(1)
	if rep != 1 || loss != 12.0 || frz != 2 || nack != 40 || outlier {
		t.Fatalf("1-of-1 mismatch: rep=%d loss=%.1f frz=%d nack=%d outlier=%v", rep, loss, frz, nack, outlier)
	}

	// Case 2: 1-of-2 viewers -> isolated as outlier
	m.record("lord", viewerCongestionReport{LossPct: 65.0, FreezeDelta: 3, NackDelta: 200})
	rep, loss, frz, nack, outlier = m.snapshotAndReset(2)
	if rep != 1 || loss != 0 || frz != 0 || nack != 0 || !outlier {
		t.Fatalf("1-of-2 outlier mismatch: rep=%d loss=%.1f frz=%d nack=%d outlier=%v", rep, loss, frz, nack, outlier)
	}

	// Case 3: 2-of-3 viewers -> uses 2nd-highest value (blocks extreme 65% outlier from dictating factor)
	m.record("lord", viewerCongestionReport{LossPct: 65.0, FreezeDelta: 4, NackDelta: 300})
	m.record("viewer2", viewerCongestionReport{LossPct: 4.5, FreezeDelta: 1, NackDelta: 25})
	rep, loss, frz, nack, outlier = m.snapshotAndReset(3)
	if rep != 2 || loss != 4.5 || frz != 1 || nack != 25 || outlier {
		t.Fatalf("2-of-3 mismatch: rep=%d loss=%.1f frz=%d nack=%d outlier=%v", rep, loss, frz, nack, outlier)
	}
}
