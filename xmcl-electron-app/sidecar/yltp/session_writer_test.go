package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

type writeAttempt struct {
	n   int
	err error
}

type scriptedWriteConn struct {
	attempts []writeAttempt
	calls    int
	written  bytes.Buffer
}

type writeStartConn struct {
	net.Conn
	started chan struct{}
	once    sync.Once
}

func (c *writeStartConn) Write(p []byte) (int, error) {
	c.once.Do(func() { close(c.started) })
	return c.Conn.Write(p)
}

func (c *scriptedWriteConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (c *scriptedWriteConn) Close() error                     { return nil }
func (c *scriptedWriteConn) LocalAddr() net.Addr              { return nil }
func (c *scriptedWriteConn) RemoteAddr() net.Addr             { return nil }
func (c *scriptedWriteConn) SetDeadline(time.Time) error      { return nil }
func (c *scriptedWriteConn) SetReadDeadline(time.Time) error  { return nil }
func (c *scriptedWriteConn) SetWriteDeadline(time.Time) error { return nil }

func (c *scriptedWriteConn) Write(p []byte) (int, error) {
	c.calls++
	if c.calls > len(c.attempts) {
		n, err := c.written.Write(p)
		return n, err
	}
	attempt := c.attempts[c.calls-1]
	if attempt.n < 0 || attempt.n > len(p) {
		return attempt.n, attempt.err
	}
	if attempt.n > 0 {
		_, _ = c.written.Write(p[:attempt.n])
	}
	return attempt.n, attempt.err
}

func TestWriteFullRetriesShortWrites(t *testing.T) {
	want := []byte("ordered stream data")
	conn := &scriptedWriteConn{attempts: []writeAttempt{{n: 3}, {n: 2}}}

	if err := writeFull(conn, want); err != nil {
		t.Fatalf("writeFull returned error: %v", err)
	}
	if got := conn.written.Bytes(); !bytes.Equal(got, want) {
		t.Fatalf("written bytes = %q, want %q", got, want)
	}
	if conn.calls != 3 {
		t.Fatalf("Write calls = %d, want 3", conn.calls)
	}
}

func TestWriteFullReturnsPartialWriteError(t *testing.T) {
	want := []byte("stream data")
	writeErr := errors.New("connection failed")
	conn := &scriptedWriteConn{attempts: []writeAttempt{{n: 4, err: writeErr}}}

	err := writeFull(conn, want)
	if !errors.Is(err, writeErr) {
		t.Fatalf("writeFull error = %v, want %v", err, writeErr)
	}
	if got := conn.written.Bytes(); !bytes.Equal(got, want[:4]) {
		t.Fatalf("written prefix = %q, want %q", got, want[:4])
	}
	if conn.calls != 1 {
		t.Fatalf("Write calls = %d, want 1 after error", conn.calls)
	}
}

func TestWriteFullRejectsZeroProgress(t *testing.T) {
	conn := &scriptedWriteConn{attempts: []writeAttempt{{n: 0}}}

	if err := writeFull(conn, []byte("stream data")); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("writeFull error = %v, want %v", err, io.ErrShortWrite)
	}
	if conn.calls != 1 {
		t.Fatalf("Write calls = %d, want 1 without progress", conn.calls)
	}
}

func TestQueueWriteRejectsOverLimitBatchAtomically(t *testing.T) {
	s := newSession(1, 1, true, nil, nil, nil, nil, nil)
	s.writeQueueLimit = 4
	s.writeQueue = [][]byte{[]byte("abc")}
	s.writeBytes = 3

	if s.queueWrite([][]byte{[]byte("DE")}) {
		t.Fatal("queueWrite accepted a batch larger than remaining capacity")
	}
	s.writeMu.Lock()
	if len(s.writeQueue) != 1 || string(s.writeQueue[0]) != "abc" || s.writeBytes != 3 {
		s.writeMu.Unlock()
		t.Fatalf("rejected batch changed queue: queue=%q bytes=%d", s.writeQueue, s.writeBytes)
	}
	s.writeMu.Unlock()

	if !s.queueWrite([][]byte{[]byte("D")}) {
		t.Fatal("queueWrite rejected a batch that exactly fits")
	}
	if s.queueWrite([][]byte{[]byte("E")}) {
		t.Fatal("queueWrite accepted bytes after reaching the limit")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var got []byte
	for _, part := range s.writeQueue {
		got = append(got, part...)
	}
	if string(got) != "abcD" || s.writeBytes != 4 {
		t.Fatalf("queued stream = %q bytes=%d, want %q bytes=4", got, s.writeBytes, "abcD")
	}
}

func TestQueueWriteRejectsAfterClose(t *testing.T) {
	s := newSession(1, 1, true, nil, nil, nil, nil, nil)
	s.writeQueueLimit = 4
	s.writeQueue = [][]byte{[]byte("old")}
	s.writeBytes = 3
	s.close()

	if s.queueWrite([][]byte{[]byte("new")}) {
		t.Fatal("queueWrite accepted bytes after session close")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if len(s.writeQueue) != 1 || string(s.writeQueue[0]) != "old" || s.writeBytes != 3 {
		t.Fatalf("closed queue changed: queue=%q bytes=%d", s.writeQueue, s.writeBytes)
	}
}

func TestConcurrentOnDataQueuesTCPBytesInSequenceOrder(t *testing.T) {
	s := newSession(1, 1, true, nil, nil, nil, nil, nil)
	start := make(chan struct{})
	done := make(chan struct{}, 2)
	go func() {
		<-start
		s.onData(1, []byte("one"), false)
		done <- struct{}{}
	}()
	go func() {
		<-start
		s.onData(0, []byte("zero"), false)
		done <- struct{}{}
	}()
	close(start)
	<-done
	<-done

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var got []byte
	for _, part := range s.writeQueue {
		got = append(got, part...)
	}
	if string(got) != "zeroone" {
		t.Fatalf("TCP queue order = %q, want %q", got, "zeroone")
	}
}

func TestFECQueueOverflowClosesSession(t *testing.T) {
	s := newSession(1, 1, true, nil, nil, nil, nil, nil)
	s.writeQueueLimit = 1
	s.writeQueue = [][]byte{[]byte("x")}
	s.writeBytes = 1
	members := []fecMember{{seq: 0, pay: []byte("a")}, {seq: 1, pay: []byte("b")}}
	seqs := []uint64{0, 1}
	s.recvBuf[1] = []byte("b")
	s.fecBuckets[fecKey(seqs)] = &fecBucket{
		seqs: seqs, parity: fecParity(members), created: time.Now(),
	}

	s.tryFECBuckets()
	if !s.closed.Load() {
		t.Fatal("FEC recovery overflow left the session open")
	}
	if s.recvNext != 2 {
		t.Fatalf("recvNext = %d, want 2 before session teardown", s.recvNext)
	}
	if len(s.queue) != 0 {
		t.Fatalf("FEC overflow queued %d control frames before teardown", len(s.queue))
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if len(s.writeQueue) != 1 || string(s.writeQueue[0]) != "x" || s.writeBytes != 1 {
		t.Fatalf("overflow partially queued FEC stream: queue=%q bytes=%d", s.writeQueue, s.writeBytes)
	}
}

func TestOnDataQueueOverflowClosesSession(t *testing.T) {
	s := newSession(1, 1, true, nil, nil, nil, nil, nil)
	s.writeQueueLimit = 1
	s.writeQueue = [][]byte{[]byte("x")}
	s.writeBytes = 1

	s.onData(0, []byte("payload"), false)
	if !s.closed.Load() {
		t.Fatal("queue overflow left the session open")
	}
	if len(s.queue) != 0 {
		t.Fatalf("queue overflow queued %d ACK/control frames before teardown", len(s.queue))
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if len(s.writeQueue) != 1 || string(s.writeQueue[0]) != "x" || s.writeBytes != 1 {
		t.Fatalf("overflow partially queued stream: queue=%q bytes=%d", s.writeQueue, s.writeBytes)
	}
}

func TestClientCloseUnblocksUDPRecvLoop(t *testing.T) {
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	s := newSession(1, 1, false, nil, nil, udp, udp.LocalAddr().(*net.UDPAddr), nil)
	done := make(chan struct{})
	go func() {
		s.recvLoop(udp)
		close(done)
	}()
	s.close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("client recvLoop did not exit after session close")
	}
}

func TestServerCloseKeepsSharedUDPSocketOpen(t *testing.T) {
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	s := newSession(1, 1, true, nil, nil, udp, udp.LocalAddr().(*net.UDPAddr), nil)
	s.close()

	if err := udp.SetReadDeadline(time.Now().Add(10 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := udp.ReadFromUDP(make([]byte, 1)); err == nil {
		t.Fatal("expected a timeout while shared server socket remains open")
	} else if netErr, ok := err.(net.Error); !ok || !netErr.Timeout() {
		t.Fatalf("shared server socket was closed: %v", err)
	}
}

func TestTCPWriterStopsWhenIdleSessionCloses(t *testing.T) {
	writerConn, peerConn := net.Pipe()
	defer peerConn.Close()
	s := newSession(1, 1, true, nil, nil, nil, nil, writerConn)
	done := make(chan struct{})
	go func() {
		s.tcpWriter()
		close(done)
	}()
	s.close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("idle tcpWriter did not exit after close")
	}
}

func TestTCPWriterCloseInterruptsBlockedWrite(t *testing.T) {
	writerConn, peerConn := net.Pipe()
	defer peerConn.Close()
	conn := &writeStartConn{Conn: writerConn, started: make(chan struct{})}
	s := newSession(1, 1, true, nil, nil, nil, nil, conn)
	s.writeQueue = [][]byte{[]byte("blocked")}
	s.writeBytes = len("blocked")
	done := make(chan struct{})
	go func() {
		s.tcpWriter()
		close(done)
	}()
	select {
	case <-conn.started:
	case <-time.After(time.Second):
		t.Fatal("tcpWriter did not reach the blocked Write")
	}
	s.close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("tcpWriter did not exit after close interrupted Write")
	}
}

func TestQueueWriteRacesCloseAtomically(t *testing.T) {
	for i := 0; i < 32; i++ {
		s := newSession(uint64(i+1), 1, true, nil, nil, nil, nil, nil)
		s.writeQueueLimit = 4
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			s.queueWrite([][]byte{[]byte("data")})
		}()
		go func() {
			defer wg.Done()
			<-start
			s.close()
		}()
		close(start)
		wg.Wait()
		if !s.closed.Load() {
			t.Fatalf("session %d remained open", s.sid)
		}
		s.writeMu.Lock()
		if s.writeBytes != 0 && s.writeBytes != 4 {
			s.writeMu.Unlock()
			t.Fatalf("session %d admitted a partial batch: %d bytes", s.sid, s.writeBytes)
		}
		s.writeMu.Unlock()
	}
}
