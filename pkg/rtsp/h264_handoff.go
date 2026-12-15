package rtsp

import (
	"bytes"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/h264"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
)

// All methods run on the RTSP sender goroutine after initial setup.
type h264Handoff struct {
	mtu          uint16
	now          func() time.Time
	playing      func() bool
	newWriter    func() core.HandlerFunc
	write, depay core.HandlerFunc
	codec        *core.Codec
	sps, pps     []byte

	haveInput, waiting, skipFrame bool
	inputSSRC                     uint32
	inputSeq                      uint16
	inputTime                     uint32
	inputMarker                   bool

	// The output clock, SSRC and sequence survive receiver replacement.
	clock      mediaClock
	outputSSRC uint32
	lastSeq    uint16
}

func (h *h264Handoff) reset(codec *core.Codec) {
	h.codec = codec
	h.sps, h.pps = h264.GetParameterSet(codec.FmtpLine)
	h.haveInput, h.waiting, h.skipFrame = false, true, false
	h.resetDepay()
	// The old writer may contain an unmarked, incomplete access unit.
	h.write = h.newWriter()
}

func (h *h264Handoff) resetDepay() {
	// Parameter sets are taken from the newly negotiated SDP and updated by
	// in-band NALUs below. Don't have the depacketizer inject its own copy.
	h.depay = h264.RTPDepay(&core.Codec{}, h.frame)
}

func (h *h264Handoff) handle(p *rtp.Packet) {
	if h.haveInput && p.SSRC != h.inputSSRC {
		h.reset(h.codec)
	}
	if h.haveInput {
		newTime := h.inputTime != p.Timestamp
		if newTime {
			h.skipFrame = false
		}
		if gap := p.SequenceNumber != h.inputSeq+1; gap || (newTime && !h.inputMarker) {
			// A missing packet or end marker can leave an incomplete slice in
			// the depacketizer. Wait for a complete access unit after the loss.
			h.resetDepay()
			h.skipFrame = gap
		}
	}
	h.haveInput, h.inputSSRC, h.inputSeq, h.inputTime, h.inputMarker = true, p.SSRC, p.SequenceNumber, p.Timestamp, p.Marker
	if h.skipFrame {
		return
	}
	// A source can send unmarked parameter sets on a separate timestamp.
	// Retain them even if the following access unit needs a fresh depayloader.
	if h.waiting && len(p.Payload) != 0 {
		switch p.Payload[0] & 31 {
		case h264.NALUTypeSPS, h264.NALUTypePPS:
			h.cacheSet(p.Payload)
		case 24: // STAP-A
			unpack := codecs.H264Packet{IsAVC: true}
			if data, err := unpack.Unmarshal(p.Payload); err == nil {
				h264.EmitNalus(data, true, h.cacheSet)
			}
		}
	}
	// Continue assembling complete frames after startup. Passing an input
	// sequence hole through TCP can stall the recorder's jitter buffer.
	h.depay(p)
}

func (h *h264Handoff) cacheSet(nal []byte) {
	if len(nal) == 0 {
		return
	}
	switch nal[0] & 31 {
	case h264.NALUTypeSPS:
		h.sps = bytes.Clone(nal)
	case h264.NALUTypePPS:
		h.pps = bytes.Clone(nal)
	}
}

func (h *h264Handoff) frame(p *rtp.Packet) {
	frame := p.Payload
	if h.waiting {
		h264.EmitNalus(frame, true, h.cacheSet)
		if (h.playing != nil && !h.playing()) || !h264.IsKeyframe(frame) || len(h.sps) == 0 || len(h.pps) == 0 {
			return
		}
		if h.clock.start.IsZero() {
			h.outputSSRC = p.SSRC
			h.lastSeq = p.SequenceNumber - 1
		}
	}

	mtu := h.mtu
	if mtu <= 14 {
		mtu = 1400
	}
	// Send sets as individual NALUs. An aggregate SPS/PPS may exceed the
	// requested MTU even when each set fits; the payloader also fragments
	// an individual set or IDR if needed.
	pay := codecs.H264Payloader{DisableStapA: true}
	var payloads [][]byte
	if h.waiting {
		payloads = append(payloads, pay.Payload(mtu-12, h.sps)...)
		payloads = append(payloads, pay.Payload(mtu-12, h.pps)...)
	}
	h264.EmitNalus(frame, true, func(nal []byte) {
		if h.waiting && (bytes.Equal(nal, h.sps) || bytes.Equal(nal, h.pps)) {
			return
		}
		payloads = append(payloads, pay.Payload(mtu-12, nal)...)
	})
	if len(payloads) == 0 {
		return
	}
	ts := h.clock.stamp(h.now(), p.Timestamp, 90000, h.waiting)
	h.waiting = false
	for i, payload := range payloads {
		h.lastSeq++
		out := rtp.Packet{Header: rtp.Header{Version: 2, SSRC: h.outputSSRC,
			SequenceNumber: h.lastSeq, Timestamp: ts, Marker: i == len(payloads)-1}, Payload: payload}
		h.write(&out)
	}
}
