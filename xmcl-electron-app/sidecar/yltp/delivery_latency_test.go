package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"sort"
	"sync"
	"testing"
	"time"
)

// TestEntityDeliveryLatency measures application-visible delivery, not ACK arrival.
// It is a synthetic 20 Hz entity-update workload, NOT a Minecraft renderer test.
// All listeners bind loopback with ephemeral ports and are closed after each case.
func TestEntityDeliveryLatency(t *testing.T) {
	for _, profile := range []string{"clean", "random3pct", "burst20ms", "burst120ms"} {
		t.Run(profile, func(t *testing.T) { measureEntityDelivery(t, profile) })
	}
}

func latencyTCPPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	client, err := net.DialTimeout("tcp4", ln.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	server, err := ln.Accept()
	if err != nil {
		client.Close()
		t.Fatal(err)
	}
	for _, c := range []net.Conn{client, server} {
		tuneTCP(c)
		if err := c.SetDeadline(time.Now().Add(25 * time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	return client, server
}

func measureEntityDelivery(t *testing.T, profile string) {
	t.Helper()
	const count, size = 240, 304
	const period = 50 * time.Millisecond
	start := time.Now()
	udp := func() *net.UDPConn {
		u, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { u.Close() })
		return u
	}
	a, b, cu, su := udp(), udp(), udp(), udp()
	stop := make(chan struct{})
	var forwarding, deliveries sync.WaitGroup
	var statMu sync.Mutex
	var downPackets, downDropped, downBytes, upBytes int
	forward := func(src, out *net.UDPConn, dst *net.UDPAddr, down bool) {
		forwarding.Add(1)
		go func() {
			defer forwarding.Done()
			seed := int64(41)
			if down {
				seed = 42
			}
			rng := rand.New(rand.NewSource(seed))
			buf := make([]byte, 65536)
			for {
				n, _, err := src.ReadFromUDP(buf)
				if err != nil {
					return
				}
				elapsed := time.Since(start)
				drop := false
				if down {
					if profile == "random3pct" {
						drop = rng.Float64() < 0.03
					}
					if profile == "burst20ms" && elapsed >= time.Second {
						drop = (elapsed-time.Second)%(2*time.Second) < 20*time.Millisecond
					}
					if profile == "burst120ms" && elapsed >= time.Second {
						drop = (elapsed-time.Second)%(2*time.Second) < 120*time.Millisecond
					}
					statMu.Lock()
					downPackets++
					downBytes += n
					if drop {
						downDropped++
					}
					statMu.Unlock()
				} else {
					statMu.Lock()
					upBytes += n
					statMu.Unlock()
				}
				if drop {
					continue
				}
				packet := append([]byte(nil), buf[:n]...)
				deliveries.Add(1)
				go func() {
					defer deliveries.Done()
					timer := time.NewTimer(65 * time.Millisecond)
					defer timer.Stop()
					select {
					case <-timer.C:
						out.WriteToUDP(packet, dst)
					case <-stop:
					}
				}()
			}
		}()
	}
	forward(a, b, su.LocalAddr().(*net.UDPAddr), false)
	forward(b, a, cu.LocalAddr().(*net.UDPAddr), true)
	// Stop readers before waiting for delayed writes; no goroutine can Add after Wait.
	defer func() {
		close(stop)
		a.Close()
		b.Close()
		forwarding.Wait()
		deliveries.Wait()
	}()
	clientApp, clientTunnel := latencyTCPPair(t)
	serverApp, serverTunnel := latencyTCPPair(t)
	defer clientApp.Close()
	defer serverApp.Close()
	// Fixed test-only keys: production key files and handshake configuration untouched.
	kc, ks := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	cli := newSession(4242, 1, false, kc, ks, cu, a.LocalAddr().(*net.UDPAddr), clientTunnel)
	srv := newSession(4242, 1, true, kc, ks, su, b.LocalAddr().(*net.UDPAddr), serverTunnel)
	cli.start()
	srv.start()
	go cli.recvLoop(cu)
	go srv.recvLoop(su)
	go cli.tcpToUdp()
	go srv.tcpToUdp()
	defer cli.close()
	defer srv.close()
	type observation struct {
		latency, gap []float64
		err          error
	}
	received := make(chan observation, 1)
	go func() {
		result := observation{}
		var previous time.Time
		for i := 0; i < count; i++ {
			record := make([]byte, size)
			if _, err := io.ReadFull(clientApp, record); err != nil {
				result.err = err
				break
			}
			now := time.Now()
			if binary.BigEndian.Uint64(record[:8]) != uint64(i) ||
				!bytes.Equal(record[16:], bytes.Repeat([]byte{byte(i)}, size-16)) {
				result.err = fmt.Errorf("corrupt/out of order update %d", i)
				break
			}
			sent := time.Duration(binary.BigEndian.Uint64(record[8:16]))
			result.latency = append(result.latency, float64(now.Sub(start)-sent)/float64(time.Millisecond))
			if !previous.IsZero() {
				result.gap = append(result.gap, float64(now.Sub(previous))/float64(time.Millisecond))
			}
			previous = now
		}
		received <- result
	}()
	var sendGaps []float64
	var previousSend time.Time
	schedule := time.Now()
	for i := 0; i < count; i++ {
		time.Sleep(time.Until(schedule.Add(time.Duration(i) * period)))
		record := bytes.Repeat([]byte{byte(i)}, size)
		binary.BigEndian.PutUint64(record[:8], uint64(i))
		now := time.Now()
		binary.BigEndian.PutUint64(record[8:16], uint64(now.Sub(start)))
		if !previousSend.IsZero() {
			sendGaps = append(sendGaps, float64(now.Sub(previousSend))/float64(time.Millisecond))
		}
		previousSend = now
		if n, err := serverApp.Write(record); err != nil || n != size {
			t.Fatalf("source write %d/%d: %v", n, size, err)
		}
	}
	result := <-received
	if result.err != nil {
		t.Fatal(result.err)
	}
	summarize := func(values []float64) map[string]any {
		sorted := append([]float64(nil), values...)
		sort.Float64s(sorted)
		over := func(threshold float64) int {
			n := 0
			for _, v := range sorted {
				if v > threshold {
					n++
				}
			}
			return n
		}
		percentile := func(p float64) float64 {
			return sorted[int(float64(len(sorted)-1)*p)]
		}
		return map[string]any{"p50_ms": percentile(.5), "p95_ms": percentile(.95),
			"p99_ms": percentile(.99), "max_ms": sorted[len(sorted)-1],
			"over100": over(100), "over150": over(150), "over250": over(250)}
	}
	report := map[string]any{"profile": profile, "updates": len(result.latency),
		"latency": summarize(result.latency), "delivery_gap": summarize(result.gap),
		"source_gap": summarize(sendGaps), "base_one_way_ms": 65}
	statMu.Lock()
	report["down_packets"], report["down_dropped"] = downPackets, downDropped
	report["down_udp_bytes"], report["up_udp_bytes"] = downBytes, upBytes
	report["down_to_app_byte_ratio"] = float64(downBytes) / float64(count*size)
	report["aggregate_udp_mbps"] = float64(downBytes+upBytes) * 8 / time.Since(start).Seconds() / 1e6
	// UDP payload bytes include protocol overhead, exclude IP/UDP headers.
	statMu.Unlock()
	srv.mu.Lock()
	report["sent"], report["fast"], report["rto"] = srv.m.sent, srv.m.resentFast, srv.m.resentRTO
	report["shadow_sent"], report["fec_sent"] = srv.m.shadowSent, srv.m.fecSent
	report["srtt_ms"] = float64(srv.srtt) / float64(time.Millisecond)
	srv.mu.Unlock()
	cli.mu.Lock()
	report["fec_recovered"], report["shadow_saved"] = cli.m.fecRecovered, cli.m.shadowSaved
	cli.mu.Unlock()
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("DELIVERY_RESULT %s", encoded)
	// Only assert clean-path sanity; impaired thresholds are observations, not a
	// claim of smooth rendering or a universal Minecraft interpolation deadline.
	if profile == "clean" {
		for _, v := range result.gap {
			if v > 250 {
				t.Fatalf("clean-path delivery gap %.1fms exceeds sanity bound", v)
			}
		}
	}
}
