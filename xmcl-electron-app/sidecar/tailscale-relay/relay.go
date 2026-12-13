package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"syscall"
	"time"
)

type relayDialer func(context.Context, string, string) (net.Conn, error)

const targetDialTimeout = 20 * time.Second

// Match io.Copy's fallback buffer size without allocating it for every new
// connection. WriterTo/ReaderFrom still take priority, including TCP fast paths.
var relayBuffers = sync.Pool{
	New: func() any { return new([32 * 1024]byte) },
}

type relayReader struct{ io.Reader }
type relayWriter struct{ io.Writer }

func copyRelay(dst io.Writer, src io.Reader) (int64, error) {
	// An OS TCP socket cannot splice to/from a userspace connection such as
	// tsnet's gonet.TCPConn. Its WriterTo/ReaderFrom would allocate another
	// io.Copy fallback buffer internally, bypassing our pool. Hide only that
	// known fallback; retain the interfaces for kernel-backed socket pairs.
	if tcp, ok := src.(*net.TCPConn); ok {
		if peer, ok := dst.(net.Conn); ok {
			if _, kernelBacked := peer.(syscall.Conn); !kernelBacked {
				src = relayReader{Reader: tcp}
			}
		}
	}
	if tcp, ok := dst.(*net.TCPConn); ok {
		if peer, ok := src.(net.Conn); ok {
			if _, kernelBacked := peer.(syscall.Conn); !kernelBacked {
				dst = relayWriter{Writer: tcp}
			}
		}
	}
	if writer, ok := src.(io.WriterTo); ok {
		return writer.WriteTo(dst)
	}
	if reader, ok := dst.(io.ReaderFrom); ok {
		return reader.ReadFrom(src)
	}
	buffer := relayBuffers.Get().(*[32 * 1024]byte)
	defer relayBuffers.Put(buffer)
	return io.CopyBuffer(dst, src, buffer[:])
}

// serve owns its listener and waits for every accepted connection to finish
// before returning, including when Accept fails independently of cancellation.
func serve(ctx context.Context, listener net.Listener, dial relayDialer, target string, report func(event)) error {
	ctx, cancel := context.WithCancel(ctx)
	var active sync.WaitGroup
	stopListening := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer func() {
		cancel()
		stopListening()
		_ = listener.Close()
		active.Wait()
	}()

	for {
		local, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("accept loopback connection: %w", err)
		}
		if ctx.Err() != nil {
			_ = local.Close()
			return nil
		}
		active.Add(1)
		go func() {
			defer active.Done()
			proxy(ctx, dial, local, target, report)
		}()
	}
}

func proxy(ctx context.Context, dial relayDialer, local net.Conn, target string, report func(event)) {
	defer local.Close()
	if ctx.Err() != nil {
		return
	}
	dialCtx, cancel := context.WithTimeout(ctx, targetDialTimeout)
	remote, err := dial(dialCtx, "tcp", target)
	// The deadline applies only to establishing the connection. Release its
	// timer now, rather than retaining it for the lifetime of the game session.
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			message := "Could not connect to the Minecraft server over Tailscale. Check that the server is running and this device has access."
			var networkError net.Error
			if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &networkError) && networkError.Timeout()) {
				message = "The connection to the Minecraft server over Tailscale timed out."
			}
			report(event{Type: "connection_error", Message: message})
		}
		return
	}
	// A later successful connection clears any earlier failure shown by the
	// launcher; without this event the last error would remain on screen.
	report(event{Type: "connection_opened"})
	if err := bridge(ctx, local, remote); err != nil && ctx.Err() == nil {
		// Underlying errors can contain private addresses or authentication
		// details; connection events deliberately expose only a safe summary.
		report(event{Type: "connection_error", Message: "The connection to the Minecraft server was interrupted while forwarding data."})
	}
}

func bridge(ctx context.Context, local, remote net.Conn) error {
	closeBoth := sync.OnceFunc(func() {
		_ = local.Close()
		_ = remote.Close()
	})
	stopClosing := context.AfterFunc(ctx, closeBoth)
	defer stopClosing()
	defer closeBoth()

	// Use the handler goroutine for one direction instead of parking it while
	// two additional copying goroutines run for every Minecraft connection.
	copied := make(chan error, 1)
	go func() { copied <- copyDirection(local, remote, closeBoth) }()
	err := copyDirection(remote, local, closeBoth)
	reverseErr := <-copied
	if ctx.Err() != nil {
		return ctx.Err()
	}
	for _, copyErr := range []error{err, reverseErr} {
		if copyErr != nil && !errors.Is(copyErr, net.ErrClosed) && !errors.Is(copyErr, io.ErrClosedPipe) {
			return copyErr
		}
	}
	return nil
}

func copyDirection(dst, src net.Conn, closeBoth func()) error {
	if _, err := copyRelay(dst, src); err != nil {
		closeBoth()
		return err
	}
	if halfCloser, ok := dst.(interface{ CloseWrite() error }); ok {
		if err := halfCloser.CloseWrite(); err != nil {
			closeBoth()
			return err
		}
	} else {
		// Without half-close support there is no safe way to leave the reverse
		// direction waiting indefinitely after EOF.
		closeBoth()
	}
	return nil
}
