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

	// The last complete output frame survives a receiver replacement.
	lastFrame                        time.Time
	outputSSRC, lastTime, timeOffset uint32
	lastSeq, seqOffset               uint16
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
	if h.depay != nil && h.haveInput {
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
	if h.depay != nil {
		if h.waiting && len(p.Payload) != 0 {
			// A source may send complete, unmarked parameter sets on a
			// separate timestamp. Keep them across depacketizer resets.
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
		h.depay(p)
		return
	}

	// Passthrough after the first IDR. Offsets preserve same-frame timing,
	// input sequence gaps and ordinary RTP wraps. Other consumers share p.
	out := *p
	out.SSRC = h.outputSSRC
	out.Timestamp += h.timeOffset
	out.SequenceNumber += h.seqOffset
	h.emit(&out)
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
		if h.lastFrame.IsZero() {
			h.outputSSRC = p.SSRC
			h.lastSeq = p.SequenceNumber - 1
		} else {
			// Keep the real outage on the recorder's timeline. The camera's
			// new random RTP clock can begin anywhere, including before wrap.
			elapsed := h.now().Sub(h.lastFrame)
			ticks := max(int64(1), elapsed.Microseconds()*90/1000)
			h.timeOffset = h.lastTime + uint32(ticks) - p.Timestamp
		}
	}

	// Repacketize the complete joining frame. Subsequent frames use the
	// original camera payloads unless the client asked for a specific MTU.
	mtu := h.mtu
	if mtu <= 14 {
		mtu = 1472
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
	h.waiting = false
	seq := h.lastSeq
	for i, payload := range payloads {
		seq++
		out := rtp.Packet{Header: rtp.Header{Version: 2, SSRC: h.outputSSRC,
			SequenceNumber: seq, Timestamp: p.Timestamp + h.timeOffset, Marker: i == len(payloads)-1}, Payload: payload}
		h.emit(&out)
	}
	h.seqOffset = seq - p.SequenceNumber
	if h.mtu == 0 {
		h.depay = nil
	}
}

func (h *h264Handoff) emit(p *rtp.Packet) {
	h.write(p)
	if p.Marker {
		h.lastSeq, h.lastTime, h.lastFrame = p.SequenceNumber, p.Timestamp, h.now()
	}
}
