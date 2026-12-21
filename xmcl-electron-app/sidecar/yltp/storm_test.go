package main

import (
	"bytes"
	"crypto/sha256"
	"io"
	"math/rand"
	"net"
	"testing"
	"time"
)

// 丢包+延迟代理下的双向传输: 验证重传占比合理、不再风暴.
func TestLossyTransferNoStorm(t *testing.T) {
	initPSK("testkey")
	kc, ks := deriveKeys([]byte("shared-secret"), make([]byte, 16), make([]byte, 16), 1)

	// 代理: 两个 UDP socket 背靠背转发, 4% 丢包 + 20ms 单向延迟
	proxyA, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	proxyB, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer proxyA.Close()
	defer proxyB.Close()

	cliUDP, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	srvUDP, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer cliUDP.Close()
	defer srvUDP.Close()

	// 沙箱 UDP 出站被禁时跳过(集成测改在 A1 跑编译好的测试二进制)
	cliUDP.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	cliUDP.WriteToUDP([]byte("probe"), proxyA.LocalAddr().(*net.UDPAddr))
	proxyA.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, _, err := proxyA.ReadFromUDP(make([]byte, 64)); err != nil {
		t.Skipf("UDP loopback unavailable: %v", err)
	}
	proxyA.SetReadDeadline(time.Time{})
	cliUDP.SetReadDeadline(time.Time{})

	rng := rand.New(rand.NewSource(42))
	var rngMu = make(chan struct{}, 1)
	rngMu <- struct{}{}
	drop := func() bool {
		<-rngMu
		v := rng.Float64()
		rngMu <- struct{}{}
		return v < 0.04
	}
	forward := func(from, to *net.UDPConn, dst *net.UDPAddr) {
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
				time.Sleep(20 * time.Millisecond)
				to.WriteToUDP(pkt, dst)
			}()
		}
	}
	go forward(proxyA, proxyB, srvUDP.LocalAddr().(*net.UDPAddr))
	go forward(proxyB, proxyA, cliUDP.LocalAddr().(*net.UDPAddr))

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

	// 下行(服务端->客户端) 512KB 混合大小 + 上行小包
	down := make([]byte, 512<<10)
	rand.New(rand.NewSource(7)).Read(down)
	wantDown := sha256.Sum256(down)
	go func() {
		for len(down) > 0 {
			n := 300
			if len(down) > 100<<10 {
				n = 8192
			}
			if n > len(down) {
				n = len(down)
			}
			srvApp.Write(down[:n])
			down = down[n:]
			if n == 300 {
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()
	up := bytes.Repeat([]byte("move-packet-"), 2000)
	wantUp := sha256.Sum256(up)
	go func() {
		for i := 0; i < len(up); i += 60 {
			end := i + 60
			if end > len(up) {
				end = len(up)
			}
			cliApp.Write(up[i:end])
			time.Sleep(time.Millisecond)
		}
	}()

	// net.Pipe 无缓冲: 上下行必须并发读, 否则 onData 写阻塞接收路径
	type readRes struct {
		buf []byte
		err error
	}
	upCh := make(chan readRes, 1)
	go func() {
		srvApp.SetReadDeadline(time.Now().Add(30 * time.Second))
		b := make([]byte, len(up))
		_, err := io.ReadFull(srvApp, b)
		upCh <- readRes{b, err}
	}()
	cliApp.SetReadDeadline(time.Now().Add(30 * time.Second))
	bufDown := make([]byte, 512<<10)
	if _, err := io.ReadFull(cliApp, bufDown); err != nil {
		t.Fatalf("down read: %v", err)
	}
	if sha256.Sum256(bufDown) != wantDown {
		t.Fatal("down data corrupted")
	}
	ur := <-upCh
	if ur.err != nil {
		t.Fatalf("up read: %v", ur.err)
	}
	if sha256.Sum256(ur.buf) != wantUp {
		t.Fatal("up data corrupted")
	}

	// 指标断言: 重传+影子占比不得风暴
	time.Sleep(300 * time.Millisecond)
	for _, s := range []*session{srv, cli} {
		s.mu.Lock()
		sent, shadow, fast, rto := s.m.sent, s.m.shadowSent, s.m.resentFast, s.m.resentRTO
		s.mu.Unlock()
		t.Logf("server=%v sent=%d shadow=%d fast=%d rto=%d", s.isServer, sent, shadow, fast, rto)
		// 影子对小包本就是一帧一份(受 pps 预算封顶), 风暴判据看重传占比
		if sent > 0 && float64(fast+rto)/float64(sent) > 0.25 {
			t.Fatalf("retrans storm server=%v ratio=%.2f", s.isServer, float64(fast+rto)/float64(sent))
		}
	}
}
