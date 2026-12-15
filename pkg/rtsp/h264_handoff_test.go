package rtsp

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/pion/rtp"
)

func handoffPacket(ssrc uint32, seq uint16, ts uint32, marker bool, payload ...byte) *rtp.Packet {
	return &rtp.Packet{Header: rtp.Header{Version: 2, SSRC: ssrc, SequenceNumber: seq, Timestamp: ts, Marker: marker}, Payload: payload}
}

func TestH264HandoffReplace(t *testing.T) {
	server, client := net.Pipe()
	c := &Conn{mode: core.ModePassiveConsumer, conn: server, H264Continuity: true}
	c.state.Store(StatePlay)
	c.playOK.Store(true)
	media := &core.Media{Kind: core.KindVideo}
	codec := &core.Codec{Name: core.CodecH264, ClockRate: 90000, PayloadType: 99,
		FmtpLine: "packetization-mode=1;sprop-parameter-sets=Z0IAH5WoFAFuQA==,aM4G4g=="}
	first := core.NewReceiver(media, codec)
	if err := c.AddTrack(media, codec, first); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = client.Close()
		_ = server.Close()
		c.Senders[0].Close()
		c.Senders[0].Wait()
	}()

	read := func() rtp.Packet {
		t.Helper()
		_ = client.SetReadDeadline(time.Now().Add(time.Second))
		var hdr [4]byte
		if _, err := io.ReadFull(client, hdr[:]); err != nil {
			t.Fatal(err)
		}
		if hdr[0] != '$' || hdr[1] != 0 {
			t.Fatalf("interleaved header %x", hdr)
		}
		data := make([]byte, binary.BigEndian.Uint16(hdr[2:]))
		if _, err := io.ReadFull(client, data); err != nil {
			t.Fatal(err)
		}
		var p rtp.Packet
		if err := p.Unmarshal(data); err != nil {
			t.Fatal(err)
		}
		return p
	}

	first.WriteRTP(handoffPacket(77, 45000, 800000, true, 0x65, 1))
	sps, pps, idr := read(), read(), read()
	if sps.Payload[0]&31 != 7 || pps.Payload[0]&31 != 8 || idr.Payload[0]&31 != 5 || !idr.Marker {
		t.Fatalf("initial access unit %x %x %x", sps.Payload, pps.Payload, idr.Payload)
	}

	// Leave an unfinished old frame in the transport writer. The replacement
	// uses the very same SSRC, resets both counters, and has no SDP sets.
	first.WriteRTP(handoffPacket(77, 45001, 803000, false, 0x7c, 0x81, 3))
	nextCodec := codec.Clone()
	nextCodec.FmtpLine = ""
	next := core.NewReceiver(media, nextCodec)
	first.Replace(next)
	next.WriteRTP(handoffPacket(77, 1, 1000, true, 0x41, 4))
	next.WriteRTP(handoffPacket(77, 2, 2000, true, 0x65, 5)) // no parameter sets
	next.WriteRTP(handoffPacket(77, 3, 3000, false, 0x7c, 0x85, 6))
	next.WriteRTP(handoffPacket(77, 5, 3000, true, 0x7c, 0x45, 7)) // lost middle fragment
	sets := []byte{0x78, 0, 2, 0x67, 8, 0, 2, 0x68, 9}
	next.WriteRTP(handoffPacket(77, 6, 4000, false, sets...))
	next.WriteRTP(handoffPacket(77, 7, 4000, false, 0x7c, 0x85, 10))
	next.WriteRTP(handoffPacket(77, 8, 4000, true, 0x7c, 0x45, 11))

	restartSPS, restartPPS, restartIDR := read(), read(), read()
	if !bytes.Equal(restartSPS.Payload, sets[3:5]) || !bytes.Equal(restartPPS.Payload, sets[7:]) || !bytes.Equal(restartIDR.Payload, []byte{0x65, 10, 11}) {
		t.Fatalf("restart access unit %x %x %x", restartSPS.Payload, restartPPS.Payload, restartIDR.Payload)
	}
	if restartSPS.SequenceNumber != idr.SequenceNumber+1 || restartPPS.SequenceNumber != restartSPS.SequenceNumber+1 || restartIDR.SequenceNumber != restartPPS.SequenceNumber+1 ||
		restartSPS.Timestamp != restartIDR.Timestamp || restartPPS.Timestamp != restartIDR.Timestamp || int32(restartSPS.Timestamp-idr.Timestamp) <= 0 ||
		restartSPS.Marker || restartPPS.Marker || !restartIDR.Marker || restartIDR.SSRC != 77 || restartIDR.PayloadType != 96 {
		t.Fatalf("discontinuous restart: previous=%+v next=%+v %+v", idr.Header, restartSPS.Header, restartIDR.Header)
	}

	ordinary := handoffPacket(77, 9, 7000, true, 0x41, 12)
	next.WriteRTP(ordinary)
	out := read()
	if out.SequenceNumber != restartIDR.SequenceNumber+1 || out.Timestamp-restartIDR.Timestamp != 3000 ||
		!bytes.Equal(ordinary.Payload, out.Payload) || ordinary.SequenceNumber != 9 || ordinary.Timestamp != 7000 {
		t.Fatalf("reassembled: input=%+v output=%+v", ordinary, out)
	}
}

func TestH264HandoffClockAndWrap(t *testing.T) {
	now := time.Unix(1000, 0)
	var packets []rtp.Packet
	h := &h264Handoff{now: func() time.Time { return now }, newWriter: func() core.HandlerFunc {
		return func(p *rtp.Packet) { packets = append(packets, *p) }
	}}
	codec := &core.Codec{FmtpLine: "sprop-parameter-sets=Z0IAH5WoFAFuQA==,aM4G4g=="}
	h.reset(codec)
	h.handle(handoffPacket(101, 65534, 0xffffff00, true, 0x65, 1))
	h.handle(handoffPacket(101, 65535, 0x100, true, 0x41, 2))
	h.handle(handoffPacket(101, 0, 0x200, true, 0x41, 3))
	if len(packets) != 5 || packets[3].SequenceNumber != 1 || packets[4].SequenceNumber != 2 || packets[4].Timestamp != 0x200 {
		t.Fatalf("ordinary wrap changed packet timing: %+v", packets)
	}
	now = now.Add(40 * time.Second)
	// Some sources roll the SSRC on an existing receiver.
	h.handle(handoffPacket(202, 12, 0xabc00000, true, 0x41, 4))
	h.handle(handoffPacket(202, 13, 0xabc00300, true, 0x65, 5))
	h.handle(handoffPacket(202, 15, 0xabc00600, true, 0x41, 6)) // real packet loss after resync
	if len(packets) != 8 {
		t.Fatalf("published a frame with a sequence hole: %d packets", len(packets))
	}
	h.handle(handoffPacket(202, 16, 0xabc00900, true, 0x41, 7))
	if len(packets) != 9 || packets[5].SSRC != 101 || packets[5].SequenceNumber != 3 ||
		packets[5].Timestamp-packets[4].Timestamp != 3600000 || packets[7].Timestamp != packets[5].Timestamp ||
		packets[8].SequenceNumber != 6 || packets[8].Timestamp-packets[7].Timestamp != 0x600 {
		t.Fatalf("source switch timeline: %+v", packets)
	}
}

func TestH264HandoffIncompleteAccessUnit(t *testing.T) {
	var packets []rtp.Packet
	h := &h264Handoff{mtu: 16, now: time.Now, newWriter: func() core.HandlerFunc {
		return func(p *rtp.Packet) { packets = append(packets, *p) }
	}}
	h.reset(&core.Codec{})
	// Separate unmarked SPS and PPS; their aggregate exceeds the 4-byte
	// payload budget. An unfinished IDR must not be joined to the next P.
	h.handle(handoffPacket(1, 0, 0, false, 0x67, 1, 2))
	h.handle(handoffPacket(1, 1, 1, false, 0x68, 3, 4))
	h.handle(handoffPacket(1, 2, 2, false, 0x65, 5))
	h.handle(handoffPacket(1, 3, 3, true, 0x41, 6))
	// Even a contiguous FU end cannot finish a fragment from another timestamp.
	h.handle(handoffPacket(1, 4, 4, false, 0x7c, 0x85, 7))
	h.handle(handoffPacket(1, 5, 5, true, 0x7c, 0x45, 8))
	if len(packets) != 0 {
		t.Fatalf("published incomplete IDR: %+v", packets)
	}
	h.handle(handoffPacket(1, 6, 6, true, 0x65, 9))
	if len(packets) != 3 || !bytes.Equal(packets[0].Payload, []byte{0x67, 1, 2}) ||
		!bytes.Equal(packets[1].Payload, []byte{0x68, 3, 4}) || !bytes.Equal(packets[2].Payload, []byte{0x65, 9}) ||
		!packets[2].Marker {
		t.Fatalf("lost standalone parameter sets: %+v", packets)
	}
}
