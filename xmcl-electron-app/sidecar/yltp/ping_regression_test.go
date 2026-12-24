package main

import (
	"testing"
	"time"
)

func TestPingTimestampStartsAtDispatch(t *testing.T) {
	s := newSession(1, 1, true, nil, nil, nil, nil, nil)
	via := make(chan struct{})
	seq := s.sendPing(via)
	if _, ok := s.pingAt[seq]; ok {
		t.Fatal("queued PING already has a send timestamp")
	}
	it := <-s.queue
	before := time.Now()
	f := it.build()
	after := time.Now()
	if f.typ != pktPing || s.pingAt[seq].Before(before) || s.pingAt[seq].After(after) {
		t.Fatal("PING timestamp is not dispatch time")
	}
	if s.pingVia[seq].ready != via || s.pingVia[seq].socket != nil {
		t.Fatal("confirmation channel lost")
	}
}

func TestPingRejectedQueueLeavesNoTracking(t *testing.T) {
	s := newSession(1, 1, true, nil, nil, nil, nil, nil)
	s.queue = make(chan sendItem)
	s.sendPing(make(chan struct{}))
	if len(s.pingAt) != 0 || len(s.pingVia) != 0 {
		t.Fatal("rejected PING leaked tracking state")
	}
}

func TestPingStartupRetryAndSteadyCadence(t *testing.T) {
	s := newSession(1, 1, true, nil, nil, nil, nil, nil)
	stopped := make(chan struct{})
	go func() { defer close(stopped); s.ticker() }()
	defer func() { s.close(); <-stopped }()
	receive := func(timeout time.Duration) {
		t.Helper()
		select {
		case it := <-s.queue:
			if it.build().typ != pktPing {
				t.Fatal("expected PING")
			}
		case <-time.After(timeout):
			t.Fatal("PING did not arrive on schedule")
		}
	}
	receive(500 * time.Millisecond)
	receive(750 * time.Millisecond) // no RTT yet: retry promptly after a lost probe
	s.mu.Lock()
	s.srtt = 130 * time.Millisecond
	s.mu.Unlock()
	start := time.Now()
	receive(2 * time.Second)
	if time.Since(start) < 700*time.Millisecond {
		t.Fatal("steady probe cadence is too aggressive")
	}
}

func TestPingExpiredTrackingIsPruned(t *testing.T) {
	s := newSession(1, 1, true, nil, nil, nil, nil, nil)
	s.pingSeq = 2
	s.pingAt[1] = time.Now().Add(-11 * time.Second)
	s.pingVia[1] = pingConfirmation{ready: make(chan struct{})}
	s.pingAt[2] = time.Now()
	stopped := make(chan struct{})
	go func() { defer close(stopped); s.ticker() }()
	defer func() { s.close(); <-stopped }()
	select {
	case <-s.queue:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("no startup probe")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.pingAt[1]; ok {
		t.Fatal("expired timestamp retained")
	}
	if _, ok := s.pingVia[1]; ok {
		t.Fatal("expired confirmation retained")
	}
	if _, ok := s.pingAt[2]; !ok {
		t.Fatal("live probe removed")
	}
}
