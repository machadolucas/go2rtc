package homekit

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/srtp"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"
)

func TestELDTimekeeper(t *testing.T) {
	var times []uint32
	receive := eldTimekeeper(func(p *rtp.Packet) { times = append(times, p.Timestamp) })
	// First packet close to both wraps. Simulate a burst, duplicates,
	// a late packet and twenty missing 30 ms frames.
	const start = uint32(0xffffff00)
	for i := 0; i <= 100; i++ {
		if i > 30 && i <= 50 {
			continue
		}
		p := &rtp.Packet{Header: rtp.Header{SequenceNumber: uint16(65520 + i), Timestamp: start}}
		receive(p)
		require.Equal(t, start, p.Timestamp)
		if i == 51 {
			receive(p)
			receive(&rtp.Packet{Header: rtp.Header{SequenceNumber: p.SequenceNumber - 1}})
		}
	}
	require.Len(t, times, 81)
	require.Equal(t, uint32(21*480), times[31]-times[30])
	require.Equal(t, uint32(48000), times[80]-times[0])
}

func TestMediaDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := lateClient()
		c.videoSession, c.audioSession = &srtp.Session{}, &srtp.Session{}
		deadline := time.NewTimer(core.ConnDeadline)
		defer deadline.Stop()
		c.bindMedia(deadline)
		_, err := c.GetTrack(lateAudio, &core.Codec{Name: core.CodecELD, ClockRate: 16000})
		require.NoError(t, err)
		var seq uint16
		tick := func() {
			time.Sleep(time.Second)
			select {
			case <-deadline.C:
				t.Fatal("deadline expired with active media")
			default:
			}
			seq++
			c.audioSession.OnReadRTP(&rtp.Packet{Header: rtp.Header{SequenceNumber: seq}})
		}
		for i := 0; i < 8; i++ {
			tick()
		}
		_, err = c.GetTrack(lateVideo, &core.Codec{Name: core.CodecH264, ClockRate: 90000, FmtpLine: "profile-level-id=4D0028"})
		require.NoError(t, err)
		for i := 0; i < 8; i++ {
			tick()
			c.videoSession.OnReadRTP(&rtp.Packet{Header: rtp.Header{Timestamp: uint32(i) * 90000}})
		}
		// Continued audio and repeated packets of a frozen frame cannot
		// keep a video session alive.
		for i := 0; i < 4; i++ {
			tick()
			c.videoSession.OnReadRTP(&rtp.Packet{Header: rtp.Header{Timestamp: 7 * 90000}})
		}
		time.Sleep(time.Second)
		select {
		case <-deadline.C:
		default:
			t.Fatal("audio masked stalled video")
		}
	})
}
