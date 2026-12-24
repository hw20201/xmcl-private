package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"
)

func TestHopWindowsDefaultRange(t *testing.T) {
	// Windows timestamps are multiples of 100 ns. All 99 alternatives must be
	// reachable for every active port, independent of the clock's low bits.
	for current := 39500; current <= 39599; current++ {
		seen := map[int]bool{current: true}
		for i := 0; i < 99; i++ {
			port := nextHopPort(39500, 100, current, func(n int) int {
				if n != 99 {
					t.Fatalf("sample space = %d", n)
				}
				return i
			})
			if port < 39500 || port > 39599 || seen[port] {
				t.Fatalf("invalid or duplicate port %d from %d", port, current)
			}
			seen[port] = true
		}
	}
}

func TestHopCustomRange(t *testing.T) {
	if defaultServerPort(39561, 39567) != 39565 || defaultServerPort(40000, 40010) != 40000 {
		t.Fatal("handshake port escaped custom range")
	}
	last := func(n int) int { return n - 1 }
	for _, tc := range []struct{ base, span, active, want int }{
		{0, 0, 39565, 39565}, {39565, 1, 39565, 39565}, {65535, 2, 9, 9},
		{65534, 2, 65534, 65535}, {65534, 2, 65535, 65534}, {40000, 2, 39565, 40001},
	} {
		if v := nextHopPort(tc.base, tc.span, tc.active, last); v != tc.want {
			t.Fatalf("%+v: got %d", tc, v)
		}
	}
}

func hopUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// Select an actual ephemeral loopback endpoint, never an external destination.
func hopTo(s *session, peer *net.UDPConn, timeout time.Duration) {
	want := peer.LocalAddr().(*net.UDPAddr).Port
	s.muConn.Lock()
	active := s.peer.Port
	s.muConn.Unlock()
	s.hopBase, s.hopSpan = 1, 65535
	s.hopOnce(func(n int) int {
		if want > active {
			return want - 2
		}
		return want - 1
	}, timeout)
}

func TestHopRepeatedSwitchKeepsBothStreams(t *testing.T) {
	a, b, c := hopUDP(t), hopUDP(t), hopUDP(t)
	client, ct := net.Pipe()
	server, st := net.Pipe()
	defer client.Close()
	defer server.Close()
	client.SetDeadline(time.Now().Add(5 * time.Second))
	server.SetDeadline(time.Now().Add(5 * time.Second))
	kc, ks := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	cli := newSession(11, 1, false, kc, ks, c, a.LocalAddr().(*net.UDPAddr), ct)
	srv := newSession(11, 1, true, kc, ks, a, c.LocalAddr().(*net.UDPAddr), st)
	defer cli.close()
	defer srv.close()
	// Two ingress ports share one server session, as with the production redirect.
	for _, s := range []*session{cli, srv} {
		go s.senderLoop()
		go s.tcpWriter()
	}
	go srv.recvLoop(a)
	go srv.recvLoop(b)
	go cli.recvLoop(c)
	for i, endpoint := range []*net.UDPConn{b, a, b, a} {
		hopTo(cli, endpoint, time.Second)
		cli.muConn.Lock()
		port := cli.peer.Port
		cli.muConn.Unlock()
		if port != endpoint.LocalAddr().(*net.UDPAddr).Port {
			t.Fatalf("hop %d did not switch", i)
		}
		for _, flow := range []struct {
			src *session
			dst net.Conn
		}{{cli, server}, {srv, client}} {
			payload := bytes.Repeat([]byte{byte(i + 1)}, 304)
			flow.src.enqueueSeg(payload, false)
			buf := make([]byte, len(payload))
			if _, err := io.ReadFull(flow.dst, buf); err != nil || !bytes.Equal(payload, buf) {
				t.Fatalf("hop %d stream: %v", i, err)
			}
		}
	}
	cli.mu.Lock()
	defer cli.mu.Unlock()
	if cli.m.hops != 4 || cli.m.hopAttempts != 4 || cli.m.hopTimeouts != 0 || len(cli.pingVia) != 0 {
		t.Fatalf("counters: %+v", cli.m)
	}
}

func TestHopWrongSocketTimeoutAndClose(t *testing.T) {
	for _, closeDuring := range []bool{false, true} {
		old, target, silent := hopUDP(t), hopUDP(t), hopUDP(t)
		kc, ks := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
		cli := newSession(1, 1, false, kc, ks, old, target.LocalAddr().(*net.UDPAddr), nil)
		defer cli.close()
		finished := make(chan struct{})
		timeout := 250 * time.Millisecond
		if closeDuring {
			timeout = 5 * time.Second
		}
		go func() { defer close(finished); hopTo(cli, silent, timeout) }()
		silent.SetReadDeadline(time.Now().Add(time.Second))
		buf := make([]byte, 1500)
		n, _, err := silent.ReadFromUDP(buf)
		if err != nil {
			t.Fatal(err)
		}
		ping, ok := parseHeader(buf[:n])
		if !ok || !openWithKey(kc, dirC2S, buf[:n], ping) || ping.typ != pktPing {
			t.Fatal("missing path probe")
		}
		seq := binary.BigEndian.Uint64(ping.body)
		if closeDuring {
			cli.close()
		} else {
			pong, err := sealFrame(ks, dirS2C, &frame{sid: 1, epoch: 1, pktNum: 7, typ: pktPong, body: ping.body})
			if err != nil {
				t.Fatal(err)
			}
			cli.onPacket(pong, target.LocalAddr().(*net.UDPAddr), old)
		}
		select {
		case <-finished:
		case <-time.After(2 * time.Second):
			t.Fatal("probe did not finish")
		}
		if cli.m.hops != 0 || len(cli.pingVia) != 0 || !cli.pingAt[seq].IsZero() {
			t.Fatal("failed probe committed or leaked tracking")
		}
		if closeDuring {
			if cli.udp != nil || cli.m.hopTimeouts != 0 {
				t.Fatal("closed session was reactivated")
			}
		} else {
			if cli.udp != old || cli.peer.Port != target.LocalAddr().(*net.UDPAddr).Port || cli.m.hopTimeouts != 1 {
				t.Fatal("timeout did not preserve old path")
			}
			if _, err := old.WriteToUDP([]byte{1}, target.LocalAddr().(*net.UDPAddr)); err != nil {
				t.Fatal(err)
			}
		}
	}
}
