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

// 真实条件复现: TCP回环 + 65ms单向延迟抖动 + 下行限速丢包(运营商policing模拟)
// + 2%随机丢包 + 登录突发480帧 + 周期区块突发 + tick小包 + 接收端停顿
func TestRepro213(t *testing.T) {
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

	rng := rand.New(rand.NewSource(7))
	var mu sync.Mutex
	// 下行 policer: 令牌桶 7Mbps, 突发桶 32KB, 超限丢弃
	tokens := 32768.0
	lastTok := time.Now()
	police := func(n int) bool {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		tokens += now.Sub(lastTok).Seconds() * 7e6 / 8
		if tokens > 32768 {
			tokens = 32768
		}
		lastTok = now
		if tokens >= float64(n) {
			tokens -= float64(n)
			return false
		}
		return true
	}
	randDrop := func(p float64) bool {
		mu.Lock()
		defer mu.Unlock()
		return rng.Float64() < p
	}
	jitter := func() time.Duration {
		mu.Lock()
		defer mu.Unlock()
		return time.Duration(55+rng.Intn(25)) * time.Millisecond
	}
	// proxyA: client->server (上行, 2%丢包)
	// proxyB: server->client (下行, policer + 1%丢包)
	fwd := func(from, to *net.UDPConn, dst *net.UDPAddr, down bool) {
		buf := make([]byte, 65536)
		for {
			n, _, err := from.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if down {
				if police(n) || randDrop(0.01) {
					continue
				}
			} else if randDrop(0.02) {
				continue
			}
			pkt := append([]byte{}, buf[:n]...)
			go func() {
				time.Sleep(jitter())
				to.WriteToUDP(pkt, dst)
			}()
		}
	}
	go fwd(proxyA, proxyB, srvUDP.LocalAddr().(*net.UDPAddr), false)
	go fwd(proxyB, proxyA, cliUDP.LocalAddr().(*net.UDPAddr), true)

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
	cli := newSession(888, 1, false, kc, ks, cliUDP, proxyA.LocalAddr().(*net.UDPAddr), cliTun)
	srv := newSession(888, 1, true, kc, ks, srvUDP, proxyB.LocalAddr().(*net.UDPAddr), srvTun)
	cli.start()
	srv.start()
	go cli.recvLoop(cliUDP)
	go srv.recvLoop(srvUDP)
	go cli.tcpToUdp()
	go srv.tcpToUdp()
	defer cli.close()
	defer srv.close()

	// 下行数据: 登录突发 537KB + tick小包与区块突发交替
	var down []byte
	down = append(down, bytes.Repeat([]byte("login-chunk-"), 45000)...) // ~540KB
	chunk := bytes.Repeat([]byte("chunkdata-"), 20000)                  // 200KB
	small := bytes.Repeat([]byte("mobmove-"), 38)                       // 304B
	type segWrite struct {
		b     []byte
		pause time.Duration
	}
	var writes []segWrite
	writes = append(writes, segWrite{down, 0})
	total := len(down)
	for r := 0; r < 4; r++ {
		for i := 0; i < 40; i++ {
			writes = append(writes, segWrite{small, 15 * time.Millisecond})
			total += len(small)
		}
		writes = append(writes, segWrite{chunk, 0})
		total += len(chunk)
	}
	// 构造期望字节流
	var want bytes.Buffer
	for _, w := range writes {
		want.Write(w.b)
	}
	wantHash := sha256.Sum256(want.Bytes())
	go func() {
		for _, w := range writes {
			srvApp.Write(w.b)
			if w.pause > 0 {
				time.Sleep(w.pause)
			}
		}
	}()
	// 上行小包
	up := bytes.Repeat([]byte("move-"), 2000)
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
	go func() {
		b := make([]byte, len(up))
		srvApp.SetReadDeadline(time.Now().Add(90 * time.Second))
		io.ReadFull(srvApp, b)
	}()
	// 接收端停顿: 先不读 1.5s (模拟 MC 客户端加载区块卡顿)
	time.Sleep(1500 * time.Millisecond)
	bufDown := make([]byte, total)
	cliApp.SetReadDeadline(time.Now().Add(90 * time.Second))
	start := time.Now()
	if _, err := io.ReadFull(cliApp, bufDown); err != nil {
		t.Fatalf("down %v after %v", err, time.Since(start))
	}
	if sha256.Sum256(bufDown) != wantHash {
		t.Fatal("down corrupt")
	}
	time.Sleep(700 * time.Millisecond)
	for _, s := range []*session{srv, cli} {
		s.mu.Lock()
		ratio := 0.0
		if s.m.sent > 0 {
			ratio = float64(s.m.resentRTO) / float64(s.m.sent)
		}
		t.Logf("server=%v sent=%d shadow=%d saved=%d fast=%d rto=%d rto_ratio=%.3f dup=%d dupShadow=%d fecSent=%d fecRec=%d ackRecv=%d recv=%d srtt=%v minRTT=%v fuse=%v unacked=%d pacer=%.2fMbps",
			s.isServer, s.m.sent, s.m.shadowSent, s.m.shadowSaved, s.m.resentFast, s.m.resentRTO, ratio, s.m.dup, s.m.dupShadow, s.m.fecSent, s.m.fecRecovered, s.m.ackRecv, s.m.recv, s.srtt, s.minRTT, s.rescueFuse, len(s.unacked), s.rateBps*8/1e6)
		s.mu.Unlock()
	}
}
