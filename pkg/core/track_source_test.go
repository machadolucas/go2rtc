package core

import (
	"slices"
	"testing"
)

func TestSenderSourceChangeFullQueue(t *testing.T) {
	codec := &Codec{Name: CodecH264}
	first, second, third := NewReceiver(nil, codec), NewReceiver(nil, codec), NewReceiver(nil, codec.Clone())
	s := NewSender(nil, codec)
	s.buf = make(chan *Packet, 2)
	var received []int
	s.Handler = func(p *Packet) { received = append(received, int(p.SequenceNumber)) }
	s.OnSourceChange(func(c *Codec) {
		if c == third.Codec {
			received = append(received, -3)
		} else {
			received = append(received, -2)
		}
	})
	s.Bind(first)
	first.Replace(second)
	second.WriteRTP(&Packet{}) // fills queue; a real empty packet is not a boundary
	second.Replace(third)
	p := &Packet{}
	p.SequenceNumber = 3
	third.WriteRTP(p)
	s.Start()
	s.Close()
	s.Wait()
	if !slices.Equal(received, []int{-3, 3}) {
		t.Fatalf("unexpected events from superseded queue: %v", received)
	}
}
