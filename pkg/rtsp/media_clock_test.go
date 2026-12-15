package rtsp

import (
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/pion/rtp"
)

func TestMediaClockDrift(t *testing.T) {
	// Six simulated days, spanning many 90 kHz and 16 kHz wraps. Compare
	// against elapsed time, not an already wrapped input timestamp.
	for _, tc := range []struct{ rate, frame, ppm int64 }{
		{90000, 3750, 80}, {90000, 3750, -80}, {16000, 1024, -12000},
	} {
		var clock mediaClock
		start := time.Unix(1000, 0)
		const origin = uint32(0xfffffe00)
		var prev uint32
		var maxError int64
		for i := int64(0); i < 6*86400*tc.rate/tc.frame; i++ {
			ticks := i * tc.frame
			elapsed := time.Duration(ticks/tc.rate)*time.Second + time.Duration(ticks%tc.rate)*time.Second/time.Duration(tc.rate)
			// A periodic burst delays up to four frames. They arrive together.
			if phase := i % 113; phase > 0 && phase <= 4 {
				elapsed += time.Duration((5-phase)*tc.frame) * time.Second / time.Duration(tc.rate)
			}
			in := origin + uint32(ticks*(1000000+tc.ppm)/1000000)
			out := clock.stamp(start.Add(elapsed), in, tc.rate, false)
			if i > 0 {
				delta := int64(int32(out - prev))
				if delta < tc.frame*96/100 || delta > tc.frame*104/100 {
					t.Fatalf("rate %d, step %d at %d", tc.rate, delta, i)
				}
			}
			prev = out
			err := int64(int32(out - origin - uint32(ticks)))
			maxError = max(maxError, err, -err)
		}
		t.Logf("rate=%d drift=%d ppm largest clock error %.3f ms", tc.rate, tc.ppm, 1000*float64(maxError)/float64(tc.rate))
		if maxError > tc.rate/20 || (tc.rate == 90000 && maxError > tc.rate/500) {
			t.Fatalf("clock drift: %d ticks", maxError)
		}
	}
}

func TestMediaClockReset(t *testing.T) {
	now := time.Unix(1000, 0)
	var c mediaClock
	last := c.stamp(now, 50000, 90000, false)
	for _, input := range []uint32{1, 0xdeadbeef, 0xdeadbeef, 0xdeadbeef + 3600} {
		now = now.Add(40 * time.Millisecond)
		out := c.stamp(now, input, 90000, false)
		if out-last != 3600 {
			t.Fatalf("reset added discontinuity: %d", out-last)
		}
		last = out
	}
}

func TestTimedAACOutage(t *testing.T) {
	now := time.Unix(1000, 0)
	var times []uint32
	send := timedAAC(16000, func() time.Time { return now }, func(p *rtp.Packet) { times = append(times, p.Timestamp) })
	for i, wait := range []time.Duration{0, 64 * time.Millisecond, 3 * time.Second, 64 * time.Millisecond} {
		now = now.Add(wait)
		p := &rtp.Packet{Header: rtp.Header{Timestamp: uint32(i * 1024)}}
		send(p)
		if p.Timestamp != uint32(i*1024) {
			t.Fatal("mutated shared packet")
		}
	}
	if times[1]-times[0] != 1024 || times[2]-times[1] != 48000 || times[3]-times[2] != 1024 {
		t.Fatalf("audio timeline %v", times)
	}
}

func TestH264HandoffLossAfterStart(t *testing.T) {
	var got []rtp.Packet
	h := h264Handoff{now: time.Now, newWriter: func() core.HandlerFunc {
		return func(p *rtp.Packet) { got = append(got, *p) }
	}}
	h.reset(&core.Codec{FmtpLine: "sprop-parameter-sets=Z0IAH5WoFAFuQA==,aM4G4g=="})
	h.handle(handoffPacket(8, 10, 1000, true, 0x65, 1))
	h.handle(handoffPacket(8, 11, 4750, false, 0x7c, 0x81, 2))
	h.handle(handoffPacket(8, 13, 4750, true, 0x7c, 0x41, 4))
	if len(got) != 3 {
		t.Fatalf("sent incomplete fragments: %v", got)
	}
	h.handle(handoffPacket(8, 14, 8500, false, 0x7c, 0x81, 5))
	h.handle(handoffPacket(8, 15, 8500, true, 0x7c, 0x41, 6))
	if len(got) != 4 || got[3].SequenceNumber != got[2].SequenceNumber+1 || got[3].Timestamp-got[2].Timestamp != 7500 ||
		!got[3].Marker || string(got[3].Payload) != "\x61\x05\x06" {
		t.Fatalf("damaged recovery: %v", got)
	}
}
