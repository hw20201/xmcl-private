package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

const testTimeout = 3 * time.Second

func waitResult(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(testTimeout):
		t.Fatal("relay did not finish; a copy or dial may still be blocked")
		return nil
	}
}

func waitSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(testTimeout):
		t.Fatal("relay did not reach the expected lifecycle state")
	}
}

func pipePair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	left, right := net.Pipe()
	t.Cleanup(func() {
		_ = left.Close()
		_ = right.Close()
	})
	return left, right
}

func tcpPair(t testing.TB) (*net.TCPConn, *net.TCPConn) {
	t.Helper()
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err := net.DialTCP("tcp4", nil, listener.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	server, err := listener.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	for _, connection := range []*net.TCPConn{client, server} {
		if err := connection.SetDeadline(time.Now().Add(testTimeout)); err != nil {
			t.Fatal(err)
		}
	}
	return client, server
}

func assertPeerClosed(t *testing.T, peer net.Conn) {
	t.Helper()
	if err := peer.SetReadDeadline(time.Now().Add(testTimeout)); err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
	var buffer [1]byte
	if n, err := peer.Read(buffer[:]); n != 0 || err != io.EOF {
		t.Fatalf("closed relay peer read = (%d, %v), want (0, EOF)", n, err)
	}
}

func noConnectionEvents(t *testing.T) func(event) {
	t.Helper()
	return func(value event) { t.Errorf("unexpected connection event: %+v", value) }
}

func TestProxyDialFailureIsNonFatalAndSanitized(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "failure", err: errors.New("private server address and auth token must not be reported")},
		{name: "timeout", err: context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			local, client := pipePair(t)
			var values []event
			var observedContext context.Context
			dial := func(ctx context.Context, network, target string) (net.Conn, error) {
				observedContext = ctx
				if network != "tcp" || target != "100.64.0.1:25565" {
					t.Fatalf("unexpected dial arguments: %q %q", network, target)
				}
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > targetDialTimeout {
					t.Fatal("dial must retain its bounded establishment timeout")
				}
				return nil, test.err
			}
			proxy(context.Background(), dial, local, "100.64.0.1:25565", func(value event) { values = append(values, value) })
			if len(values) != 1 || values[0].Type != "connection_error" || values[0].Message == "" {
				t.Fatalf("dial events = %+v, want one non-fatal connection_error", values)
			}
			if strings.Contains(values[0].Message, test.err.Error()) {
				t.Fatalf("underlying dial error was exposed: %+v", values[0])
			}
			if observedContext.Err() != context.Canceled {
				t.Fatalf("dial context retained after failure: %v", observedContext.Err())
			}
			assertPeerClosed(t, client)
		})
	}
}

func TestProxyCancellationStopsPendingDial(t *testing.T) {
	local, client := pipePair(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	done := make(chan error, 1)
	go func() {
		proxy(ctx, dial, local, "unused", noConnectionEvents(t))
		done <- nil
	}()
	waitSignal(t, started)
	cancel()
	if err := waitResult(t, done); err != nil {
		t.Fatal(err)
	}
	assertPeerClosed(t, client)
}

func TestProxyReleasesDialTimerWhileForwarding(t *testing.T) {
	client, local := tcpPair(t)
	remote, server := pipePair(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	observedContext := make(chan context.Context, 1)
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		observedContext <- ctx
		return remote, nil
	}
	var events []event
	done := make(chan error, 1)
	go func() {
		proxy(ctx, dial, local, "unused", func(value event) { events = append(events, value) })
		done <- nil
	}()
	var dialContext context.Context
	select {
	case dialContext = <-observedContext:
	case <-time.After(testTimeout):
		t.Fatal("target was not dialed")
	}
	waitSignal(t, dialContext.Done())
	if dialContext.Err() != context.Canceled {
		t.Fatalf("dial timer was not released: %v", dialContext.Err())
	}

	// Canceling the dial context must not cancel the established stream.
	for _, peer := range []net.Conn{client, server} {
		if err := peer.SetDeadline(time.Now().Add(testTimeout)); err != nil {
			t.Fatal(err)
		}
	}
	echoDone := make(chan error, 1)
	go func() {
		var request [4]byte
		if _, err := io.ReadFull(server, request[:]); err != nil {
			echoDone <- err
			return
		}
		_, err := server.Write(request[:])
		echoDone <- err
	}()
	if _, err := client.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	var response [4]byte
	if _, err := io.ReadFull(client, response[:]); err != nil || string(response[:]) != "ping" {
		t.Fatalf("forwarded response = %q, %v", response, err)
	}
	if err := waitResult(t, echoDone); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := waitResult(t, done); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Type != "connection_opened" {
		t.Fatalf("successful dial events = %+v, want one connection_opened", events)
	}
}

func TestBridgeCancellationClosesBothBlockedDirections(t *testing.T) {
	local, client := pipePair(t)
	remote, server := pipePair(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- bridge(ctx, local, remote) }()
	cancel()
	if err := waitResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("bridge result = %v, want context.Canceled", err)
	}
	assertPeerClosed(t, client)
	assertPeerClosed(t, server)
}

type readErrorConn struct {
	net.Conn
	err error
}

func (connection readErrorConn) Read([]byte) (int, error) { return 0, connection.err }

type closeWriteErrorConn struct {
	net.Conn
	err error
}

func (connection closeWriteErrorConn) CloseWrite() error { return connection.err }

func TestBridgeCopyFailureClosesOtherDirection(t *testing.T) {
	for _, side := range []string{"local", "remote"} {
		t.Run(side, func(t *testing.T) {
			local, client := pipePair(t)
			remote, server := pipePair(t)
			failure := errors.New("injected copy failure")
			if side == "local" {
				local = readErrorConn{Conn: local, err: failure}
			} else {
				remote = readErrorConn{Conn: remote, err: failure}
			}
			done := make(chan error, 1)
			go func() { done <- bridge(context.Background(), local, remote) }()
			if err := waitResult(t, done); !errors.Is(err, failure) {
				t.Fatalf("bridge result = %v, want injected failure", err)
			}
			assertPeerClosed(t, client)
			assertPeerClosed(t, server)
		})
	}
}

func TestProxyCopyFailureReportsOnceWithoutExposingCause(t *testing.T) {
	local, client := pipePair(t)
	remote, server := pipePair(t)
	failure := errors.New("private stream failure details")
	local = readErrorConn{Conn: local, err: failure}
	var values []event
	dial := func(context.Context, string, string) (net.Conn, error) { return remote, nil }
	proxy(context.Background(), dial, local, "unused", func(value event) { values = append(values, value) })
	if len(values) != 2 || values[0].Type != "connection_opened" || values[1].Type != "connection_error" || strings.Contains(values[1].Message, failure.Error()) {
		t.Fatalf("copy events = %+v, want connection_opened then one sanitized connection_error", values)
	}
	assertPeerClosed(t, client)
	assertPeerClosed(t, server)
}

func TestBridgeHalfClosePreservesReply(t *testing.T) {
	for _, first := range []string{"client", "server"} {
		t.Run(first, func(t *testing.T) {
			client, local := tcpPair(t)
			remote, server := tcpPair(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- bridge(ctx, local, remote) }()
			source, destination := client, server
			if first == "server" {
				source, destination = server, client
			}
			if _, err := source.Write([]byte("request")); err != nil {
				t.Fatal(err)
			}
			if err := source.CloseWrite(); err != nil {
				t.Fatal(err)
			}
			request, err := io.ReadAll(destination)
			if err != nil || string(request) != "request" {
				t.Fatalf("request after half-close = %q, %v", request, err)
			}
			if _, err := destination.Write([]byte("reply after EOF")); err != nil {
				t.Fatal(err)
			}
			if err := destination.CloseWrite(); err != nil {
				t.Fatal(err)
			}
			response, err := io.ReadAll(source)
			if err != nil || string(response) != "reply after EOF" {
				t.Fatalf("response after half-close = %q, %v", response, err)
			}
			if err := waitResult(t, done); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestBridgeHalfCloseFailureUnblocksReverse(t *testing.T) {
	local, client := pipePair(t)
	remote, server := pipePair(t)
	failure := errors.New("injected half-close failure")
	local = readErrorConn{Conn: local, err: io.EOF}
	remote = closeWriteErrorConn{Conn: remote, err: failure}
	done := make(chan error, 1)
	go func() { done <- bridge(context.Background(), local, remote) }()
	if err := waitResult(t, done); !errors.Is(err, failure) {
		t.Fatalf("bridge result = %v, want half-close failure", err)
	}
	assertPeerClosed(t, client)
	assertPeerClosed(t, server)
}

func TestBridgeWithoutHalfCloseDoesNotLeak(t *testing.T) {
	local, client := pipePair(t)
	remote, server := pipePair(t)
	done := make(chan error, 1)
	go func() { done <- bridge(context.Background(), local, remote) }()
	_ = client.Close()
	if err := waitResult(t, done); err != nil {
		t.Fatal(err)
	}
	assertPeerClosed(t, server)
}

type singleConnectionListener struct {
	connection net.Conn
	next       <-chan struct{}
	failure    error
	accepted   bool
	closed     chan struct{}
	closeOnce  sync.Once
}

func (listener *singleConnectionListener) Accept() (net.Conn, error) {
	if !listener.accepted {
		listener.accepted = true
		return listener.connection, nil
	}
	select {
	case <-listener.next:
		return nil, listener.failure
	case <-listener.closed:
		return nil, net.ErrClosed
	}
}

func (listener *singleConnectionListener) Close() error {
	listener.closeOnce.Do(func() { close(listener.closed) })
	return nil
}

func (listener *singleConnectionListener) Addr() net.Addr { return &net.TCPAddr{} }

func TestServeExitWaitsForActiveConnections(t *testing.T) {
	for _, cause := range []string{"cancellation", "accept failure"} {
		t.Run(cause, func(t *testing.T) {
			local, client := pipePair(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			dialStarted := make(chan struct{})
			dialFinished := make(chan struct{})
			acceptNext := make(chan struct{})
			failure := errors.New("injected accept failure")
			listener := &singleConnectionListener{
				connection: local,
				next:       acceptNext,
				failure:    failure,
				closed:     make(chan struct{}),
			}
			t.Cleanup(func() { _ = listener.Close() })
			dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
				close(dialStarted)
				<-ctx.Done()
				close(dialFinished)
				return nil, ctx.Err()
			}
			done := make(chan error, 1)
			go func() { done <- serve(ctx, listener, dial, "unused", noConnectionEvents(t)) }()
			waitSignal(t, dialStarted)
			if cause == "cancellation" {
				cancel()
			} else {
				close(acceptNext)
			}
			err := waitResult(t, done)
			if cause == "accept failure" && !errors.Is(err, failure) {
				t.Fatalf("serve result = %v, want accept failure", err)
			}
			if cause == "cancellation" && err != nil {
				t.Fatal(err)
			}
			select {
			case <-dialFinished:
			default:
				t.Fatal("serve returned before its active dial finished")
			}
			assertPeerClosed(t, client)
		})
	}
}

type readerOnly struct{ io.Reader }
type writerOnly struct{ io.Writer }

type writerToProbe struct{ called bool }

func (probe *writerToProbe) Read([]byte) (int, error) {
	return 0, errors.New("Read must not bypass WriterTo")
}

func (probe *writerToProbe) WriteTo(writer io.Writer) (int64, error) {
	probe.called = true
	n, err := io.WriteString(writer, "fast path")
	return int64(n), err
}

type readerFromProbe struct {
	bytes.Buffer
	called bool
}

func (probe *readerFromProbe) ReadFrom(reader io.Reader) (int64, error) {
	probe.called = true
	return probe.Buffer.ReadFrom(reader)
}

func TestCopyRelayPreservesFastPaths(t *testing.T) {
	writer := &writerToProbe{}
	reader := &readerFromProbe{}
	if _, err := copyRelay(reader, writer); err != nil {
		t.Fatal(err)
	}
	if !writer.called || reader.called || reader.String() != "fast path" {
		t.Fatal("WriterTo must take precedence over ReaderFrom")
	}
	reader.Reset()
	if _, err := copyRelay(reader, readerOnly{Reader: strings.NewReader("read from")}); err != nil {
		t.Fatal(err)
	}
	if !reader.called || reader.String() != "read from" {
		t.Fatal("ReaderFrom fast path was bypassed")
	}
}

func TestCopyRelayFallbackPreservesStream(t *testing.T) {
	payload := bytes.Repeat([]byte("Minecraft"), 10000)
	var output bytes.Buffer
	n, err := copyRelay(writerOnly{Writer: &output}, readerOnly{Reader: bytes.NewReader(payload)})
	if err != nil || n != int64(len(payload)) || !bytes.Equal(payload, output.Bytes()) {
		t.Fatalf("fallback stream = %d bytes, %v; want %d unchanged bytes", n, err, len(payload))
	}
}
