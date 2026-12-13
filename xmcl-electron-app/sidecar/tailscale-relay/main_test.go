package main

import (
	"bufio"
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

func TestValidTargetHost(t *testing.T) {
	tests := []struct {
		host string
		want bool
	}{
		{host: "minecraft.example.ts.net", want: true},
		{host: "100.64.0.10", want: true},
		{host: "fd7a:115c:a1e0::1", want: true},
		{host: "server-1.tailnet.ts.net.", want: true},
		{host: "100.127.255.254", want: true},
		{host: "", want: false},
		{host: "bad host", want: false},
		{host: "bad..host", want: false},
		{host: "-bad.example", want: false},
		{host: "bad.example/other", want: false},
		{host: "public.example.com", want: false},
		{host: "127.0.0.1", want: false},
		{host: "100.128.0.1", want: false},
		{host: "2001:db8::1", want: false},
		{host: "a" + string(make([]byte, 254)), want: false},
	}
	for _, test := range tests {
		t.Run(test.host, func(t *testing.T) {
			if got := validTargetHost(test.host); got != test.want {
				t.Fatalf("validTargetHost(%q) = %v, want %v", test.host, got, test.want)
			}
		})
	}
}

func TestAuthURLFromLog(t *testing.T) {
	tests := []struct {
		name    string
		message string
		want    string
		ok      bool
	}{
		{
			name:    "trusted login url",
			message: "To authenticate, visit: https://login.tailscale.com/a/abc123",
			want:    "https://login.tailscale.com/a/abc123",
			ok:      true,
		},
		{
			name:    "untrusted host",
			message: "visit https://login.tailscale.com.example.org/a/abc123",
			ok:      false,
		},
		{
			name:    "plain http",
			message: "visit http://login.tailscale.com/a/abc123",
			ok:      false,
		},
		{
			name:    "no url",
			message: "state is running",
			ok:      false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := authURLFromLog(test.message)
			if ok != test.ok || (ok && got != test.want) {
				t.Fatalf("authURLFromLog(%q) = (%q, %v), want (%q, %v)", test.message, got, ok, test.want, test.ok)
			}
		})
	}
}

func TestReadAuthKey(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "newline terminated", input: "tskey-auth-example\n", want: "tskey-auth-example"},
		{name: "CRLF terminated", input: "tskey-auth-example\r\n", want: "tskey-auth-example"},
		{name: "final line without newline", input: "tskey-auth-example", want: "tskey-auth-example"},
		{name: "empty", input: "\n", wantErr: true},
		{name: "leading whitespace", input: " tskey-auth-example\n", wantErr: true},
		{name: "trailing whitespace", input: "tskey-auth-example \n", wantErr: true},
		{name: "embedded whitespace", input: "tskey-auth bad\n", wantErr: true},
		{name: "embedded NUL", input: "tskey-auth\x00example\n", wantErr: true},
		{name: "oversized", input: strings.Repeat("a", 4097), wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := readAuthKey(bufio.NewReader(strings.NewReader(test.input)))
			if (err != nil) != test.wantErr {
				t.Fatalf("readAuthKey() error = %v, wantErr %v", err, test.wantErr)
			}
			if got != test.want {
				t.Fatalf("readAuthKey() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestWatchParentCancelsOnEOF(t *testing.T) {
	reader, writer := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watchParent(reader, cancel)
	select {
	case <-ctx.Done():
		t.Fatal("watchParent canceled before stdin reached EOF")
	case <-time.After(50 * time.Millisecond):
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("watchParent did not cancel after stdin reached EOF")
	}
}
