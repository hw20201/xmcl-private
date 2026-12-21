package main

import (
	"testing"
	"time"
)

func TestSparseFECFlushDeadline(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sizes []int
		age   time.Duration
		due   bool
	}{
		{"empty", nil, time.Second, false},
		{"small_at_old_deadline", []int{304}, 15 * time.Millisecond, false},
		{"small_before_next_tick", []int{304}, 49 * time.Millisecond, false},
		{"small_bounded_wait", []int{304}, 60 * time.Millisecond, true},
		{"threshold_inclusive", []int{smallThresh}, 20 * time.Millisecond, false},
		{"large_unchanged", []int{smallThresh + 1}, 15 * time.Millisecond, true},
		{"pair_early", []int{304, 304}, 14 * time.Millisecond, false},
		{"pair_ready", []int{304, 304}, 50 * time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			s := newSession(1, 1, true, nil, nil, nil, nil, nil)
			s.fecGroupAt = now.Add(-tc.age)
			for i, n := range tc.sizes {
				s.fecGroup = append(s.fecGroup, fecMember{seq: uint64(i), pay: make([]byte, n)})
			}
			if got := s.fecFlushDueLocked(now); got != tc.due {
				t.Fatalf("due=%v want=%v", got, tc.due)
			}
		})
	}
}

func TestSparseFECTwoTicksProduceParity(t *testing.T) {
	s := newSession(1, 1, true, nil, nil, nil, nil, nil)
	now := time.Now()
	s.fecAdd(&seg{seq: 0, pay: make([]byte, 304), small: true})
	s.fecGroupAt = now.Add(-20 * time.Millisecond)
	if s.fecFlushDueLocked(now) {
		t.Fatal("first tick prematurely flushed")
	}
	s.fecAdd(&seg{seq: 1, pay: make([]byte, 304), small: true})
	s.fecGroupAt = now.Add(-50 * time.Millisecond)
	if !s.fecFlushDueLocked(now) {
		t.Fatal("second tick did not make parity ready")
	}
	s.fecFlush()
	if s.m.fecSent != 1 || len(s.fecGroup) != 0 {
		t.Fatal("parity not emitted")
	}
	it := <-s.queue
	f := it.build()
	seqs, _, ok := decodeFECBody(f.body)
	if f.typ != pktFEC || !ok || len(seqs) != 2 || seqs[0] != 0 || seqs[1] != 1 {
		t.Fatal("incorrect sparse parity")
	}
}

func TestSparseFECDoesNotHoldOriginal(t *testing.T) {
	s := newSession(1, 1, true, nil, nil, nil, nil, nil)
	defer s.close()
	s.enqueueSeg(make([]byte, 304), true)
	select {
	case it := <-s.queue:
		if it.build().typ != pktData {
			t.Fatal("original DATA was not queued immediately")
		}
	default:
		t.Fatal("original held waiting for next tick")
	}
}
