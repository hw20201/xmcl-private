package main

import (
	"bytes"
	"crypto/sha256"
	"io"
	"math/rand"
	"net"
	"sync"
	"testing"
	"time"
)

func TestRepro130(t *testing.T) {
	initPSK("testkey")
	kc, ks := deriveKeys([]byte("shared-secret"), make([]byte, 16), make([]byte, 16), 1)
	proxyA, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	proxyB, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer proxyA.Close()
	defer proxyB.Close()
	cliUDP, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	srvUDP, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer cliUDP.Close()
	defer srvUDP.Close()
	cliUDP.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	cliUDP.WriteToUDP([]byte("probe"), proxyA.LocalAddr().(*net.UDPAddr))
	proxyA.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, _, err := proxyA.ReadFromUDP(make([]byte, 64)); err != nil {
		t.Skipf("UDP loopback unavailable: %v", err)
	}
	proxyA.SetReadDeadline(time.Time{})
	cliUDP.SetReadDeadline(time.Time{})
	rng := rand.New(rand.NewSource(42))
	var mu sync.Mutex
	drop := func() bool { mu.Lock(); defer mu.Unlock(); return rng.Float64() < 0.04 }
	fwd := func(from, to *net.UDPConn, dst *net.UDPAddr) {
		buf := make([]byte, 65536)
		for {
			n, _, err := from.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if drop() {
				continue
			}
			pkt := append([]byte{}, buf[:n]...)
			go func() {
				mu.Lock()
				j := rng.Intn(50)
				mu.Unlock()
				time.Sleep(time.Duration(45+j) * time.Millisecond)
				to.WriteToUDP(pkt, dst)
			}()
		}
	}
	go fwd(proxyA, proxyB, srvUDP.LocalAddr().(*net.UDPAddr))
	go fwd(proxyB, proxyA, cliUDP.LocalAddr().(*net.UDPAddr))
	cliApp, cliTun := net.Pipe()
	srvApp, srvTun := net.Pipe()
	cli := newSession(777, 1, false, kc, ks, cliUDP, proxyA.LocalAddr().(*net.UDPAddr), cliTun)
	srv := newSession(777, 1, true, kc, ks, srvUDP, proxyB.LocalAddr().(*net.UDPAddr), srvTun)
	cli.start()
	srv.start()
	go cli.recvLoop(cliUDP)
	go srv.recvLoop(srvUDP)
	go cli.tcpToUdp()
	go srv.tcpToUdp()
	defer cli.close()
	defer srv.close()
	// down: 60s? use 20s: chunk burst 256KB at start, then 300B/15ms
	var down []byte
	down = append(down, bytes.Repeat([]byte("chunkdata-"), 26000)...)
	small := bytes.Repeat([]byte("mobmove-"), 38) //304
	for i := 0; i < 1300; i++ {
		down = append(down, small...)
	}
	want := sha256.Sum256(down)
	go func() {
		srvApp.Write(down[:260000])
		rest := down[260000:]
		for len(rest) > 0 {
			n := 304
			if n > len(rest) {
				n = len(rest)
			}
			srvApp.Write(rest[:n])
			rest = rest[n:]
			time.Sleep(15 * time.Millisecond)
		}
	}()
	up := bytes.Repeat([]byte("move-"), 4000)
	wantUp := sha256.Sum256(up)
	go func() {
		for i := 0; i < len(up); i += 60 {
			e := i + 60
			if e > len(up) {
				e = len(up)
			}
			cliApp.Write(up[i:e])
			time.Sleep(50 * time.Millisecond)
		}
	}()
	upCh := make(chan []byte, 1)
	go func() {
		b := make([]byte, len(up))
		srvApp.SetReadDeadline(time.Now().Add(60 * time.Second))
		io.ReadFull(srvApp, b)
		upCh <- b
	}()
	bufDown := make([]byte, len(down))
	cliApp.SetReadDeadline(time.Now().Add(60 * time.Second))
	if _, err := io.ReadFull(cliApp, bufDown); err != nil {
		t.Fatalf("down %v", err)
	}
	if sha256.Sum256(bufDown) != want {
		t.Fatal("down corrupt")
	}
	if sha256.Sum256(<-upCh) != wantUp {
		t.Fatal("up corrupt")
	}
	time.Sleep(500 * time.Millisecond)
	for _, s := range []*session{srv, cli} {
		s.mu.Lock()
		t.Logf("server=%v sent=%d shadow=%d saved=%d fast=%d rto=%d dup=%d ackSent=%d recv=%d srtt=%v rttvar=%v fuse=%v unacked=%d", s.isServer, s.m.sent, s.m.shadowSent, s.m.shadowSaved, s.m.resentFast, s.m.resentRTO, s.m.dup, s.m.ackSent, s.m.recv, s.srtt, s.rttvar, s.rescueFuse, len(s.unacked))
		s.mu.Unlock()
	}
}
