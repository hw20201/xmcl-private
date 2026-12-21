package main

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

// Explicit opt-in only: read-only Minecraft status query via the deployed tunnel.
func TestLiveTunnelStatus(t *testing.T) {
	if os.Getenv("YLTP_LIVE_SMOKE") != "1" {
		t.Skip("live smoke requires explicit opt-in")
	}
	key, err := os.ReadFile("/home/museops/yltp/key.txt")
	if err != nil {
		t.Fatal("cannot read local tunnel key")
	}
	initPSK(strings.TrimSpace(string(key)))
	vi := func(n int) []byte {
		var b []byte
		for {
			v := byte(n & 127)
			n >>= 7
			if n != 0 {
				v |= 128
			}
			b = append(b, v)
			if n == 0 {
				return b
			}
		}
	}
	readVI := func(r io.Reader) (int, error) {
		value := 0
		for i := 0; i < 5; i++ {
			var b [1]byte
			if _, e := io.ReadFull(r, b[:]); e != nil {
				return 0, e
			}
			value |= int(b[0]&127) << (7 * i)
			if b[0]&128 == 0 {
				return value, nil
			}
		}
		return 0, io.ErrUnexpectedEOF
	}
	for attempt := 0; attempt < 3; attempt++ {
		app, tun := net.Pipe()
		app.SetDeadline(time.Now().Add(8 * time.Second))
		cfg := defaultConfig()
		cfg.PortStart = 0
		cfg.PortEnd = 0
		began := time.Now()
		sess, e := dialSession(tun, "127.0.0.1:39565", cfg)
		if e != nil {
			app.Close()
			tun.Close()
			t.Fatal(e)
		}
		go sess.tcpToUdp()
		func() {
			defer func() {
				// Notify the peer before closing our socket, avoiding idle-timeout retries.
				sess.transmit(&frame{typ: pktClose})
				sess.close()
				sess.udp.Close()
				app.Close()
			}()
			host := []byte("localhost")
			body := append([]byte{0}, vi(763)...)
			body = append(body, vi(len(host))...)
			body = append(body, host...)
			var port [2]byte
			binary.BigEndian.PutUint16(port[:], 25565)
			body = append(body, port[:]...)
			body = append(body, 1)
			request := append(vi(len(body)), body...)
			request = append(request, 1, 0)
			if _, e := app.Write(request); e != nil {
				t.Fatal(e)
			}
			n, e := readVI(app)
			if e != nil || n < 1 || n > 2<<20 {
				t.Fatalf("invalid status length %d: %v", n, e)
			}
			response := make([]byte, n)
			if _, e = io.ReadFull(app, response); e != nil {
				t.Fatal(e)
			}
			if response[0] != 0 {
				t.Fatal("unexpected status packet")
			}
			// Parse the string length without logging the response or player identities.
			r := strings.NewReader(string(response[1:]))
			size, e := readVI(r)
			if e != nil || size < 0 || size > r.Len() {
				t.Fatal("invalid status JSON length")
			}
			raw := make([]byte, size)
			io.ReadFull(r, raw)
			var status struct {
				Version struct {
					Name string `json:"name"`
				} `json:"version"`
				Players struct {
					Online int `json:"online"`
				} `json:"players"`
			}
			if json.Unmarshal(raw, &status) != nil {
				t.Fatal("invalid status JSON")
			}
			t.Logf("attempt=%d version=%s online=%d handshake_plus_status=%s", attempt+1, status.Version.Name, status.Players.Online, time.Since(began))
		}()
	}
}
