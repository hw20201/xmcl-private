package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"testing"
	"time"
)

// These fixtures intentionally retain the original 8b29f67 transfer behavior.
// They compare local copy allocation and small-packet round-trip overhead; they
// do not measure a real tailnet, DERP route, or Minecraft server latency.
func baselineBridge(local, remote net.Conn) {
	defer local.Close()
	defer remote.Close()
	copied := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(remote, local)
		if halfCloser, ok := remote.(interface{ CloseWrite() error }); ok {
			_ = halfCloser.CloseWrite()
		} else {
			_ = remote.Close()
		}
		copied <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(local, remote)
		if halfCloser, ok := local.(interface{ CloseWrite() error }); ok {
			_ = halfCloser.CloseWrite()
		} else {
			_ = local.Close()
		}
		copied <- struct{}{}
	}()
	<-copied
	<-copied
}

func BenchmarkRelayCopyFallback(b *testing.B) {
	for _, size := range []int{128, 32 * 1024, 1024 * 1024} {
		for _, implementation := range []struct {
			name string
			copy func(io.Writer, io.Reader) (int64, error)
		}{
			{name: "baseline", copy: io.Copy},
			{name: "pooled", copy: copyRelay},
		} {
			b.Run(fmt.Sprintf("%dB/%s", size, implementation.name), func(b *testing.B) {
				payload := bytes.Repeat([]byte{0x2a}, size)
				reader := bytes.NewReader(payload)
				source := &readerOnly{Reader: reader}
				destination := &writerOnly{Writer: io.Discard}
				b.ReportAllocs()
				b.SetBytes(int64(size))
				for b.Loop() {
					reader.Reset(payload)
					n, err := implementation.copy(destination, source)
					if err != nil || n != int64(size) {
						b.Fatalf("copy returned %d bytes, %v", n, err)
					}
				}
			})
		}
	}
}

// memoryReadConn exposes the same copy-relevant interfaces as a userspace
// tsnet connection: net.Conn and Read, with no kernel raw socket or WriterTo.
// The embedded pipe supplies the remaining net.Conn methods without a tailnet.
type memoryReadConn struct {
	net.Conn
	reader *bytes.Reader
}

func (connection *memoryReadConn) Read(buffer []byte) (int, error) {
	return connection.reader.Read(buffer)
}

// Exercise TCPConn.ReadFrom's real generic fallback using a reused loopback
// socket. Each iteration copies a fresh userspace stream; socket setup is
// excluded so the allocation cost of that fallback remains visible.
func BenchmarkRelayTCPFallback(b *testing.B) {
	for _, implementation := range []struct {
		name string
		copy func(io.Writer, io.Reader) (int64, error)
	}{
		{name: "baseline", copy: io.Copy},
		{name: "pooled", copy: copyRelay},
	} {
		b.Run(implementation.name, func(b *testing.B) {
			const size = 128
			payload := bytes.Repeat([]byte{0x2a}, size)
			destination, sink := tcpPair(b)
			for _, connection := range []*net.TCPConn{destination, sink} {
				if err := connection.SetDeadline(time.Time{}); err != nil {
					b.Fatal(err)
				}
			}
			left, right := net.Pipe()
			defer left.Close()
			defer right.Close()
			source := &memoryReadConn{Conn: left, reader: bytes.NewReader(payload)}
			type sinkResult struct {
				count int64
				err   error
			}
			drained := make(chan sinkResult, 1)
			go func() {
				n, err := io.Copy(io.Discard, sink)
				drained <- sinkResult{count: n, err: err}
			}()
			defer destination.Close()
			defer sink.Close()
			b.ReportAllocs()
			b.SetBytes(size)
			for b.Loop() {
				source.reader.Reset(payload)
				if n, err := implementation.copy(destination, source); n != size || err != nil {
					b.Fatalf("TCP fallback copied %d bytes, %v", n, err)
				}
			}
			if err := destination.CloseWrite(); err != nil {
				b.Fatal(err)
			}
			result := <-drained
			if result.err != nil || result.count != int64(b.N*size) {
				b.Fatalf("TCP sink received %d bytes, %v; want %d", result.count, result.err, b.N*size)
			}
		})
	}
}

func BenchmarkRelayRoundTrip(b *testing.B) {
	for _, size := range []int{32, 128, 1024} {
		for _, baseline := range []bool{true, false} {
			name := "optimized"
			if baseline {
				name = "baseline"
			}
			b.Run(fmt.Sprintf("%dB/%s", size, name), func(b *testing.B) {
				client, local := tcpPair(b)
				if err := client.SetDeadline(time.Time{}); err != nil {
					b.Fatal(err)
				}
				if err := local.SetDeadline(time.Time{}); err != nil {
					b.Fatal(err)
				}
				remote, server := net.Pipe()
				ctx, cancel := context.WithCancel(context.Background())
				bridgeDone := make(chan struct{})
				go func() {
					defer close(bridgeDone)
					if baseline {
						baselineBridge(local, remote)
					} else {
						_ = bridge(ctx, local, remote)
					}
				}()
				serverDone := make(chan struct{})
				go func() {
					defer close(serverDone)
					buffer := make([]byte, size)
					for {
						if _, err := io.ReadFull(server, buffer); err != nil {
							return
						}
						if _, err := server.Write(buffer); err != nil {
							return
						}
					}
				}()
				defer func() {
					_ = client.Close()
					_ = server.Close()
					cancel()
					<-bridgeDone
					<-serverDone
				}()
				payload := bytes.Repeat([]byte{0x2a}, size)
				response := make([]byte, size)
				b.ReportAllocs()
				b.SetBytes(int64(size * 2))
				for b.Loop() {
					if _, err := client.Write(payload); err != nil {
						b.Fatal(err)
					}
					if _, err := io.ReadFull(client, response); err != nil {
						b.Fatal(err)
					}
					if !bytes.Equal(payload, response) {
						b.Fatal("round-trip payload changed")
					}
				}
			})
		}
	}
}
