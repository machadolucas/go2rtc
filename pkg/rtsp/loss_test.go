package rtsp

import (
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"
)

func TestH264HandoffLostKeyframe(t *testing.T) {
	var out []rtp.Packet
	h := h264Handoff{now: time.Now, newWriter: func() core.HandlerFunc {
		return func(p *rtp.Packet) { out = append(out, *p) }
	}}
	codec := &core.Codec{FmtpLine: "sprop-parameter-sets=Z0IAH5WoFAFuQA==,aM4G4g=="}
	h.reset(codec)
	send := func(seq uint16, ts uint32, mark bool, b ...byte) { h.handle(handoffPacket(8, seq, ts, mark, b...)) }
	send(65533, 1000, true, 0x65, 0x80)
	// Reordered across the sequence wrap, including a duplicate.
	send(65534, 4750, false, 0x7c, 0x85, 0x80)
	send(0, 4750, true, 0x7c, 0x45, 3)
	send(0, 4750, true, 0x7c, 0x45, 3)
	send(65535, 4750, false, 0x7c, 0x05, 2)
	require.Len(t, out, 4)
	require.Equal(t, []byte{0x65, 0x80, 2, 3}, out[3].Payload)
	// A genuinely lost IDR fragment invalidates the dependent pictures.
	send(1, 8500, false, 0x7c, 0x85, 0x80)
	send(3, 8500, true, 0x7c, 0x45, 6)
	send(4, 12250, true, 0x41, 7)
	send(5, 16000, true, 0x41, 8)
	require.Len(t, out, 4)
	send(6, 19750, true, 0x65, 0x80, 9)
	require.Len(t, out, 7)
	require.Equal(t, uint32(15000), out[6].Timestamp-out[3].Timestamp)
	require.Equal(t, out[3].SequenceNumber+1, out[4].SequenceNumber)
	require.Equal(t, byte(7), out[4].Payload[0]&31)
	require.Equal(t, byte(8), out[5].Payload[0]&31)
	require.Equal(t, byte(5), out[6].Payload[0]&31)
	// A lost tail on the preceding frame must not cost us a new IDR.
	send(7, 23500, false, 0x7c, 0x81, 1)
	send(9, 27250, false, 0x7c, 0x85, 0x80)
	send(10, 27250, true, 0x7c, 0x45, 11)
	send(11, 31000, true, 0x41, 12)
	require.Len(t, out, 9)
	require.Equal(t, []byte{0x65, 0x80, 11}, out[7].Payload)
	// A queued fragment must not leak into a new source.
	send(13, 34750, true, 0x7c, 0x45, 13)
	h.reset(codec)
	require.Empty(t, h.pending)
	send(14, 38500, true, 0x65, 0x80, 14)
	require.Len(t, out, 12)
}
func TestH264HandoffReorderMultiple(t *testing.T) {
	var out []rtp.Packet
	h := h264Handoff{now: time.Now, newWriter: func() core.HandlerFunc {
		return func(p *rtp.Packet) { out = append(out, *p) }
	}}
	h.reset(&core.Codec{FmtpLine: "sprop-parameter-sets=Z0IAH5WoFAFuQA==,aM4G4g=="})
	h.handle(handoffPacket(8, 0, 1000, true, 0x65, 0x80))
	h.handle(handoffPacket(8, 1, 4750, false, 0x7c, 0x81, 0x80))
	h.handle(handoffPacket(8, 5, 4750, true, 0x7c, 0x41, 5))
	for _, seq := range []uint16{2, 4, 3} {
		h.handle(handoffPacket(8, seq, 4750, false, 0x7c, 0x01, byte(seq)))
	}
	require.Len(t, out, 4)
	require.Equal(t, []byte{0x61, 0x80, 2, 3, 4, 5}, out[3].Payload)
	// Start a new timestamp with a verifiable first slice after a whole lost frame.
	h.handle(handoffPacket(8, 7, 12250, true, 0x41, 0x80))
	h.handle(handoffPacket(8, 8, 16000, true, 0x41, 0x80))
	require.Len(t, out, 6)
	require.Equal(t, uint32(7500), out[4].Timestamp-out[3].Timestamp)
}
