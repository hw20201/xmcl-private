package main

import (
	"encoding/binary"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"time"
)

// The launcher may also supply an explicit handshake port outside the hop range.
func defaultServerPort(first, last int) int {
	if first <= 39565 && 39565 <= last {
		return 39565
	}
	return first
}

// Windows wall time is a multiple of 100 ns. Do not use its low bits as
// randomness. Sample uniformly from the range with the active port removed.
func nextHopPort(base, span, current int, pick func(int) int) int {
	if base < 1 || base > 65535 || span < 2 || span > 65536-base {
		return current
	}
	if current < base || current >= base+span {
		return base + pick(span)
	}
	port := base + pick(span-1)
	if port >= current {
		port++
	}
	return port
}

type pingConfirmation struct {
	socket *net.UDPConn // nil for an ordinary heartbeat
	ready  chan struct{}
}

func (s *session) hopLoop() {
	for {
		wait := time.Duration(45+rand.IntN(30)) * time.Second
		if os.Getenv("YLTP_HOP_TEST") != "" {
			wait = 3 * time.Second
		}
		select {
		case <-time.After(wait):
			s.hopOnce(rand.IntN, 3*time.Second)
		case <-s.done:
			return
		}
	}
}

// Probe the negotiated IP (including its IPv6 zone), not a fresh DNS answer
// which might point to a different server with no state for this session.
func (s *session) hopOnce(pick func(int) int, timeout time.Duration) {
	s.muConn.Lock()
	if s.isServer || s.closed.Load() || s.peer == nil || s.udp == nil {
		s.muConn.Unlock()
		return
	}
	old, peer := s.udp, *s.peer
	s.muConn.Unlock()
	port := peer.Port
	peer.Port = nextHopPort(s.hopBase, s.hopSpan, port, pick)
	if peer.Port == port {
		return
	}
	network := "udp6"
	if peer.IP.To4() != nil {
		network = "udp4"
	}
	candidate, err := net.ListenUDP(network, nil)
	if err != nil {
		log.Printf("端口跳跃 %d -> %d 创建失败: %v", port, peer.Port, err)
		return
	}
	tuneUDP(candidate)
	if s.closed.Load() {
		candidate.Close()
		return
	}
	ready := make(chan struct{})
	s.mu.Lock()
	s.pingSeq++
	seq := s.pingSeq
	s.pingAt[seq] = time.Now()
	s.pingVia[seq] = pingConfirmation{socket: candidate, ready: ready}
	s.m.hopAttempts++
	s.mu.Unlock()
	committed := false
	defer func() {
		if !committed {
			candidate.Close()
			s.mu.Lock()
			delete(s.pingAt, seq)
			delete(s.pingVia, seq)
			s.mu.Unlock()
		}
	}()
	go s.recvLoop(candidate)
	body := binary.BigEndian.AppendUint64(nil, seq)
	if err := s.transmitVia(&frame{typ: pktPing, body: body}, candidate, &peer); err != nil {
		log.Printf("端口跳跃 %d -> %d 探测发送失败: %v", port, peer.Port, err)
		return
	}
	select {
	case <-ready:
		s.muConn.Lock()
		if s.closed.Load() || s.udp != old {
			s.muConn.Unlock()
			return
		}
		s.udp, s.peer = candidate, &peer
		committed = true
		s.muConn.Unlock()
		s.mu.Lock()
		s.m.hops++
		s.mu.Unlock()
		log.Printf("端口跳跃成功 %d -> %d", port, peer.Port)
		go func() {
			select {
			case <-time.After(2 * time.Second): // drain in-flight packets
			case <-s.done:
			}
			old.Close()
		}()
	case <-time.After(timeout):
		s.mu.Lock()
		s.m.hopTimeouts++
		s.mu.Unlock()
		log.Printf("端口跳跃 %d 确认超时, 保持 %d", peer.Port, port)
	case <-s.done:
		return
	}
	// The server follows the most recent authenticated source. Reassert the
	// chosen path even if the probe reached the server but its PONG was lost.
	s.sendPing(nil)
}
