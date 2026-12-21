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

// v2.1.6 稳态 tick 小帧: 20tps 每 tick 2x300B, 130ms RTT, 下行3%丢包.
// 验证 FEC 稳态持续发送(旧版小帧不进 FEC 分组, fec_sent 稳态为 0).
func TestSteadyTickFEC(t *testing.T) {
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

	rng := rand.New(rand.NewSource(11))
	var mu sync.Mutex
	drop := func(p float64) bool {
		mu.Lock()
		defer mu.Unlock()
		return rng.Float64() < p
	}
	jitter := func() time.Duration {
		mu.Lock()
		defer mu.Unlock()
		return time.Duration(60+rng.Intn(15)) * time.Millisecond
	}
	fwd := func(from, to *net.UDPConn, dst *net.UDPAddr, p float64) {
		buf := make([]byte, 65536)
		for {
			n, _, err := from.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if drop(p) {
				continue
			}
			pkt := append([]byte{}, buf[:n]...)
			go func() {
				time.Sleep(jitter())
				to.WriteToUDP(pkt, dst)
			}()
		}
	}
	go fwd(proxyA, proxyB, srvUDP.LocalAddr().(*net.UDPAddr), 0.01)
	go fwd(proxyB, proxyA, cliUDP.LocalAddr().(*net.UDPAddr), 0.03)

	mkTCP := func() (net.Conn, net.Conn) {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		type acceptResult struct {
			conn net.Conn
			err  error
		}
		accepted := make(chan acceptResult, 1)
		go func() {
			c, err := ln.Accept()
			accepted <- acceptResult{conn: c, err: err}
		}()
		app, err := net.DialTimeout("tcp4", ln.Addr().String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		result := <-accepted
		if result.err != nil {
			app.Close()
			t.Fatal(result.err)
		}
		return app, result.conn
	}
	cliApp, cliTun := mkTCP()
	srvApp, srvTun := mkTCP()
	cli := newSession(999, 1, false, kc, ks, cliUDP, proxyA.LocalAddr().(*net.UDPAddr), cliTun)
	srv := newSession(999, 1, true, kc, ks, srvUDP, proxyB.LocalAddr().(*net.UDPAddr), srvTun)
	cli.start()
	srv.start()
	go cli.recvLoop(cliUDP)
	go srv.recvLoop(srvUDP)
	go cli.tcpToUdp()
	go srv.tcpToUdp()
	defer cli.close()
	defer srv.close()

	frame := bytes.Repeat([]byte("mobmove-"), 38) // 304B
	const ticks = 240                             // 12 秒
	total := len(frame) * 2 * ticks
	done := make(chan []byte, 1)
	go func() {
		buf := make([]byte, total)
		cliApp.SetReadDeadline(time.Now().Add(30 * time.Second))
		n, _ := io.ReadFull(cliApp, buf)
		done <- buf[:n]
	}()
	for i := 0; i < ticks; i++ {
		srvApp.Write(frame)
		time.Sleep(5 * time.Millisecond)
		srvApp.Write(frame)
		time.Sleep(45 * time.Millisecond)
	}
	got := <-done
	want := bytes.Repeat(frame, 2*ticks)
	if sha256.Sum256(got) != sha256.Sum256(want) {
		t.Fatalf("data mismatch got=%d want=%d", len(got), len(want))
	}
	time.Sleep(500 * time.Millisecond)
	for _, s := range []*session{srv, cli} {
		s.mu.Lock()
		t.Logf("server=%v sent=%d shadow=%d saved=%d fast=%d rto=%d dup=%d dupShadow=%d fecSent=%d fecRec=%d fuseEvents=%d srtt=%v pacer=%.2fMbps",
			s.isServer, s.m.sent, s.m.shadowSent, s.m.shadowSaved, s.m.resentFast, s.m.resentRTO,
			s.m.dup, s.m.dupShadow, s.m.fecSent, s.m.fecRecovered, s.m.fuseEvents, s.srtt, s.rateBps*8/1e6)
		s.mu.Unlock()
	}
	srv.mu.Lock()
	fecSent, _, rto, sent := srv.m.fecSent, srv.m.resentFast, srv.m.resentRTO, srv.m.sent
	srv.mu.Unlock()
	if fecSent < 100 {
		t.Fatalf("steady-state FEC not sending: fecSent=%d sent=%d", fecSent, sent)
	}
	if sent > 0 && float64(rto)/float64(sent) > 0.05 {
		t.Fatalf("rto ratio too high: %d/%d", rto, sent)
	}
}
