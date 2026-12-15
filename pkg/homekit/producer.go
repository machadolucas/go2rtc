package homekit

import (
	"errors"
	"fmt"
	"math/rand"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/hap"
	"github.com/AlexxIT/go2rtc/pkg/hap/camera"
	"github.com/AlexxIT/go2rtc/pkg/shell"
	"github.com/AlexxIT/go2rtc/pkg/srtp"
	"github.com/pion/rtp"
)

// Deprecated: rename to Producer
type Client struct {
	core.Connection

	hap  *hap.Client
	srtp *srtp.Server

	videoConfig camera.SupportedVideoStreamConfiguration
	audioConfig camera.SupportedAudioStreamConfiguration

	videoSession *srtp.Session
	audioSession *srtp.Session

	stream *camera.Stream

	// TalkCommand is an external AAC-ELD encoder, see backchannel.go
	TalkCommand string `json:"-"`

	talkMu  sync.Mutex
	talkCmd *shell.Command

	// state of the started stream, see late.go
	lateMu     sync.Mutex
	started    bool
	selVideo   string // negotiated H264 profile-level-id, ex. 4D0028
	selAudio   string // negotiated audio codec, ex. ELD/16000
	videoTrack atomic.Pointer[core.Receiver]
	audioTrack atomic.Pointer[core.Receiver]
	restart    chan struct{}
	restartOne sync.Once

	MaxWidth  int `json:"-"`
	MaxHeight int `json:"-"`
	Bitrate   int `json:"-"` // in bits/s
}

func Dial(rawURL string, server *srtp.Server) (*Client, error) {
	conn, err := hap.Dial(rawURL)
	if err != nil {
		return nil, err
	}

	client := &Client{
		Connection: core.Connection{
			ID:         core.NewID(),
			FormatName: "homekit",
			Protocol:   "udp",
			RemoteAddr: conn.Conn.RemoteAddr().String(),
			Source:     rawURL,
			Transport:  conn,
		},
		hap:     conn,
		srtp:    server,
		restart: make(chan struct{}),
	}

	return client, nil
}

func (c *Client) Conn() net.Conn {
	return c.hap.Conn
}

func (c *Client) GetMedias() []*core.Media {
	if c.Medias != nil {
		return c.Medias
	}

	acc, err := c.hap.GetFirstAccessory()
	if err != nil {
		return nil
	}

	// Some cameras (ex. Logitech Circle 2) expose several RTP stream
	// services and the first one is a stub: streaming status "unavailable"
	// and a video config carrying no VideoAttrs. acc.GetCharacter() scans
	// the whole accessory and returns that one. Pick the richest service
	// that actually parses, like GetFreeStream() does on the stream side.
	found := false
	for _, srv := range acc.Services {
		charVideo := srv.GetCharacter(camera.TypeSupportedVideoStreamConfiguration)
		charAudio := srv.GetCharacter(camera.TypeSupportedAudioStreamConfiguration)
		if charVideo == nil || charAudio == nil {
			continue
		}

		var videoConfig camera.SupportedVideoStreamConfiguration
		if charVideo.ReadTLV8(&videoConfig) != nil || len(videoConfig.Codecs) == 0 ||
			len(videoConfig.Codecs[0].CodecParams) == 0 {
			continue
		}

		var audioConfig camera.SupportedAudioStreamConfiguration
		if charAudio.ReadTLV8(&audioConfig) != nil || len(audioConfig.Codecs) == 0 ||
			len(audioConfig.Codecs[0].CodecParams) == 0 {
			continue
		}

		if !found || len(videoConfig.Codecs[0].VideoAttrs) > len(c.videoConfig.Codecs[0].VideoAttrs) {
			c.videoConfig = videoConfig
			c.audioConfig = audioConfig
			found = true
		}
	}
	if !found {
		return nil
	}

	c.SDP = fmt.Sprintf("%+v\n%+v", c.videoConfig, c.audioConfig)

	c.Medias = []*core.Media{
		videoToMedia(c.videoConfig.Codecs),
		audioToMedia(c.audioConfig.Codecs),
		{
			Kind:      core.KindVideo,
			Direction: core.DirectionRecvonly,
			Codecs: []*core.Codec{
				{
					Name:        core.CodecJPEG,
					ClockRate:   90000,
					PayloadType: core.PayloadTypeRAW,
				},
			},
		},
	}

	c.Medias = append(c.Medias, talkMedia(c.TalkCommand != ""))

	return c.Medias
}

func (c *Client) Start() error {
	c.lateMu.Lock()
	if len(c.Receivers) == 0 {
		c.lateMu.Unlock()
		return errors.New("producer without tracks")
	}
	if c.Receivers[0].Codec.Name == core.CodecJPEG {
		receiver := c.Receivers[0]
		c.lateMu.Unlock()
		return c.startMJPEG(receiver)
	}
	videoTrack := c.trackByKind(core.KindVideo)
	audioTrack := c.trackByKind(core.KindAudio)
	c.lateMu.Unlock()

	videoCodec := trackToVideo(videoTrack, &c.videoConfig.Codecs[0], c.MaxWidth, c.MaxHeight)

	audioCodec := trackToAudio(audioTrack, &c.audioConfig.Codecs[0])

	videoSession := &srtp.Session{Local: c.srtpEndpoint()}
	audioSession := &srtp.Session{
		Local: c.srtpEndpoint(),
		// for the talkback
		PayloadType:  talkPayloadType,
		RTCPInterval: 5 * time.Second,
	}

	c.talkMu.Lock()
	c.videoSession = videoSession
	c.audioSession = audioSession
	c.talkMu.Unlock()

	var err error
	c.stream, err = camera.NewStream(c.hap, videoCodec, audioCodec, c.videoSession, c.audioSession, c.Bitrate)
	if err != nil {
		return err
	}

	// The camera always sends video and audio with the codecs selected above.
	// A track that a consumer asks for later is attached only if it has the
	// same codec, otherwise the producer restarts (see late.go).
	c.lateMu.Lock()
	c.selVideo = videoSelection(videoCodec)
	c.selAudio = audioSelection(audioCodec)
	c.videoTrack.Store(videoTrack)
	c.audioTrack.Store(audioTrack)
	c.started = true
	// tracks added while the stream was starting
	for _, receiver := range c.Receivers {
		if receiver != videoTrack && receiver != audioTrack {
			c.attachLate(receiver)
		}
	}
	restart := c.restart
	c.lateMu.Unlock()

	// Install callbacks before the SRTP listener can dispatch packets.
	deadline := time.NewTimer(core.ConnDeadline)
	defer deadline.Stop()
	c.bindMedia(deadline)
	c.srtp.AddSession(videoSession)
	c.srtp.AddSession(audioSession)
	select {
	case <-deadline.C:
	case <-restart:
	}

	// A camera still sending audio may keep its only stream slot occupied.
	// Bound the end-session request even when the network is down.
	_ = c.hap.Conn.SetDeadline(time.Now().Add(time.Second))
	_ = c.stream.Close()
	_ = c.hap.Close()
	return nil
}

// Video takes over the deadline as soon as a video track is requested,
// including when the stream started for an audio-only transcoder.
func (c *Client) bindMedia(deadline *time.Timer) {
	var haveVideo bool
	var videoTime uint32
	c.videoSession.OnReadRTP = func(packet *rtp.Packet) {
		if track := c.videoTrack.Load(); track != nil {
			if !haveVideo || videoTime != packet.Timestamp {
				deadline.Reset(core.ConnDeadline)
				haveVideo, videoTime = true, packet.Timestamp
			}
			track.WriteRTP(packet)
			c.Recv += len(packet.Payload)
		}
	}
	c.audioSession.OnReadRTP = func(packet *rtp.Packet) {
		if track := c.audioTrack.Load(); track != nil {
			if c.videoTrack.Load() == nil {
				deadline.Reset(core.ConnDeadline)
			}
			track.WriteRTP(packet)
			c.Recv += len(packet.Payload)
		}
	}
	if c.selAudio == "ELD/16000" {
		c.audioSession.OnReadRTP = eldTimekeeper(c.audioSession.OnReadRTP)
	}
}

func (c *Client) Stop() error {
	c.stopTalk()

	if c.videoSession != nil && c.videoSession.Remote != nil {
		c.srtp.DelSession(c.videoSession)
	}
	if c.audioSession != nil && c.audioSession.Remote != nil {
		c.srtp.DelSession(c.audioSession)
	}

	return c.Connection.Stop()
}

func (c *Client) trackByKind(kind string) *core.Receiver {
	for _, receiver := range c.Receivers {
		if receiver.Codec.Kind() == kind {
			return receiver
		}
	}
	return nil
}

func (c *Client) startMJPEG(receiver *core.Receiver) error {

	for {
		b, err := c.hap.GetImage(1920, 1080)
		if err != nil {
			return err
		}

		c.Recv += len(b)

		packet := &rtp.Packet{
			Header:  rtp.Header{Timestamp: core.Now90000()},
			Payload: b,
		}
		receiver.WriteRTP(packet)
	}
}

func (c *Client) srtpEndpoint() *srtp.Endpoint {
	return &srtp.Endpoint{
		Addr:       c.hap.LocalIP(),
		Port:       uint16(c.srtp.Port()),
		MasterKey:  []byte(core.RandString(16, 0)),
		MasterSalt: []byte(core.RandString(14, 0)),
		SSRC:       rand.Uint32(),
	}
}

// A 16 kHz HomeKit AAC-ELD frame holds 480 samples. Sequence distance
// includes missing frames, even when multiple packets arrive in a burst.
// Other negotiated codecs keep their native timestamps.
func eldTimekeeper(handler core.HandlerFunc) core.HandlerFunc {
	var started bool
	var last uint16
	var timestamp uint32
	return func(packet *rtp.Packet) {
		if !started {
			started = true
			timestamp = packet.Timestamp
		} else {
			delta := int16(packet.SequenceNumber - last)
			if delta <= 0 {
				return // late or duplicate
			}
			timestamp += uint32(delta) * talkFrameSamples
		}
		last = packet.SequenceNumber
		out := *packet
		out.Timestamp = timestamp
		handler(&out)
	}
}
