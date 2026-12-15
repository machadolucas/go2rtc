package rtsp

import (
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/pion/rtp"
)

// mediaClock disciplines one sender's media time against Go's monotonic clock.
// Use one timestamp per video access unit or AAC frame, never per fragment.
// RTP counters are modular. Only differences of nearby timestamps are signed.
type mediaClock struct {
	start, last, window       time.Time
	origin, input, output     uint32
	minError, slew, remainder int64
}

func clockTicks(elapsed time.Duration, rate int64) int64 {
	// Split seconds out before multiplying, even on multi-day sessions.
	return int64(elapsed/time.Second)*rate + int64(elapsed%time.Second)*rate/int64(time.Second)
}

func (c *mediaClock) stamp(now time.Time, input uint32, rate int64, replaced bool) uint32 {
	if c.start.IsZero() {
		*c = mediaClock{start: now, last: now, window: now, origin: input, input: input, output: input}
		return input
	}

	step := int64(int32(input - c.input))
	elapsed := clockTicks(now.Sub(c.last), rate)
	// Preserve real downtime on a replacement and recover from source clock
	// resets. ADTS has no timestamps, so also account for long encoder outages.
	if replaced || step <= 0 || step-elapsed > rate/2 || elapsed-step > rate/2 {
		step = max(1, elapsed)
		c.window, c.minError, c.slew, c.remainder = now, 0, 0, 0
	} else {
		// Spread correction over a second. Carry sub-tick corrections so even
		// a small crystal frequency error cannot accumulate across days.
		c.remainder += step * c.slew
		step = max(1, step+c.remainder/rate)
		c.remainder %= rate
	}
	c.input, c.output, c.last = input, c.output+uint32(step), now
	wall := c.origin + uint32(clockTicks(now.Sub(c.start), rate))
	err := int64(int32(wall - c.output))
	// A burst can delay many packets. The least delayed sample in each
	// window is the best estimate of skew. Bound the rate change to 2%.
	c.minError = min(c.minError, err)
	if now.Sub(c.window) >= time.Second {
		c.slew = min(rate/50, max(-rate/50, c.minError/2))
		c.window, c.minError = now, err
	}
	return c.output
}

// The AAC payloader counts encoded samples, even if the encoder stopped
// receiving audio. Correct the outgoing clock without changing other clients.
func timedAAC(rate uint32, now func() time.Time, write core.HandlerFunc) core.HandlerFunc {
	var clock mediaClock
	return func(p *rtp.Packet) {
		out := *p
		out.Timestamp = clock.stamp(now(), p.Timestamp, int64(rate), false)
		write(&out)
	}
}
