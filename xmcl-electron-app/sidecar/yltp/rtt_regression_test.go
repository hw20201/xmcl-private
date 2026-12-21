package main

import (
	"testing"
	"time"
)

// A FEC parity can reach the receiver before a queued original DATA frame.
// The FrameSeq ACK then measures time since that later original, not a wire RTT.
func TestAckRTTSkipsAmbiguousDelivery(t *testing.T) {
	for _, tc := range []struct {
		name        string
		fec, shadow bool
		retries     int
	}{
		{"fec", true, false, 0},
		{"shadow", false, true, 0},
		{"retransmitted", false, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSession(1, 1, true, nil, nil, nil, nil, nil)
			s.srtt = 150 * time.Millisecond
			s.minRTT = 130 * time.Millisecond
			s.minRTTAt = time.Now()
			s.rttvar = 10 * time.Millisecond
			s.unacked[0] = &seg{
				seq: 0, pay: []byte("move"), inFEC: tc.fec,
				shadowSent: tc.shadow, retries: tc.retries,
				sentAt: time.Now().Add(-15 * time.Millisecond),
			}
			s.unackedByt = 4
			s.onAck(&ackBlock{base: 1})
			if s.minRTT != 130*time.Millisecond || s.srtt != 150*time.Millisecond ||
				s.rttvar != 10*time.Millisecond {
				t.Fatalf("ambiguous ACK changed RTT: min=%v srtt=%v var=%v", s.minRTT, s.srtt, s.rttvar)
			}
			if len(s.unacked) != 0 || s.unackedByt != 0 || s.maxAckBase != 1 {
				t.Fatal("ACK must still release data and advance flow control")
			}
		})
	}
}

func TestAckRTTUnprotectedDataStillSamples(t *testing.T) {
	s := newSession(1, 1, true, nil, nil, nil, nil, nil)
	s.unacked[0] = &seg{seq: 0, sentAt: time.Now().Add(-130 * time.Millisecond)}
	s.onAck(&ackBlock{base: 1})
	if s.srtt <= 0 || s.minRTT <= 0 {
		t.Fatal("unambiguous ACK did not produce a sample")
	}
}

func TestShadowDelayBounds(t *testing.T) {
	for _, tc := range []struct{ srtt, want time.Duration }{
		{0, 4 * time.Millisecond},
		{1 * time.Millisecond, 4 * time.Millisecond},
		{20 * time.Millisecond, 4 * time.Millisecond},
		{130 * time.Millisecond, 25 * time.Millisecond},
		{500 * time.Millisecond, 25 * time.Millisecond},
	} {
		if got := shadowDelayFor(tc.srtt); got != tc.want {
			t.Fatalf("srtt=%v: got %v want %v", tc.srtt, got, tc.want)
		}
	}
}
