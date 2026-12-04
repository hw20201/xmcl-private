package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"syscall"

	"tailscale.com/tsnet"
)

type event struct {
	Type    string `json:"type"`
	URL     string `json:"url,omitempty"`
	Message string `json:"message,omitempty"`
	Port    int    `json:"port,omitempty"`
}

var (
	outputMu      sync.Mutex
	authMu        sync.Mutex
	lastAuthURL   string
	domainLabel   = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
	tailscaleIPv4 = mustParseCIDR("100.64.0.0/10")
	tailscaleIPv6 = mustParseCIDR("fd7a:115c:a1e0::/48")
)

// authURLFromLog extracts a trusted Tailscale sign-in URL from a tsnet log
// line. Anything that is not an https login.tailscale.com URL is ignored.
func authURLFromLog(message string) (string, bool) {
	const marker = "https://login.tailscale.com/"
	index := strings.Index(message, marker)
	if index < 0 {
		return "", false
	}
	fields := strings.Fields(message[index:])
	if len(fields) == 0 {
		return "", false
	}
	parsed, err := url.Parse(fields[0])
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() != "login.tailscale.com" || parsed.Port() != "" || parsed.User != nil {
		return "", false
	}
	return parsed.String(), true
}

// watchParent makes the helper exit when the launcher closes its stdin pipe.
// A crashed or force-killed launcher closes the pipe, so the relay cannot be
// left orphaned holding the shared tsnet state directory.
func watchParent(reader io.Reader, cancel context.CancelFunc) {
	go func() {
		_, _ = io.Copy(io.Discard, reader)
		cancel()
	}()
}

func mustParseCIDR(cidr string) *net.IPNet {
	_, network, err := net.ParseCIDR(cidr)
	if err != nil {
		panic(err)
	}
	return network
}

func emit(value event) {
	outputMu.Lock()
	defer outputMu.Unlock()
	_ = json.NewEncoder(os.Stdout).Encode(value)
}

func validTargetHost(host string) bool {
	if host == "" || len(host) > 253 || strings.ContainsAny(host, " \t\r\n/\\\x00") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return tailscaleIPv4.Contains(ip) || tailscaleIPv6.Contains(ip)
	}
	host = strings.TrimSuffix(host, ".")
	if host == "" || !strings.HasSuffix(strings.ToLower(host), ".ts.net") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !domainLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func run(ctx context.Context, host string, port int, stateDir string) error {
	if !validTargetHost(host) {
		return errors.New("invalid target host")
	}
	if port < 1 || port > 65535 {
		return errors.New("invalid target port")
	}
	if stateDir == "" {
		return errors.New("state directory is required")
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	if err := os.Chmod(stateDir, 0o700); err != nil {
		return fmt.Errorf("secure state directory: %w", err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen on loopback: %w", err)
	}
	defer listener.Close()
	localPort := listener.Addr().(*net.TCPAddr).Port

	node := &tsnet.Server{
		Hostname: "xmcl-relay",
		Dir:      stateDir,
		UserLogf: func(format string, args ...any) {
			authURL, ok := authURLFromLog(fmt.Sprintf(format, args...))
			if !ok {
				return
			}
			authMu.Lock()
			changed := authURL != lastAuthURL
			lastAuthURL = authURL
			authMu.Unlock()
			if changed {
				emit(event{Type: "auth_required", URL: authURL})
			}
		},
	}
	if err := node.Start(); err != nil {
		return fmt.Errorf("start Tailscale node: %w", err)
	}
	defer node.Close()

	stopListening := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stopListening()
	if _, err := node.Up(ctx); err != nil {
		return fmt.Errorf("connect to Tailscale: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	emit(event{Type: "ready", Port: localPort})
	remoteAddress := net.JoinHostPort(host, fmt.Sprint(port))
	return serve(ctx, listener, node.Dial, remoteAddress, emit)
}

func main() {
	var host string
	var stateDir string
	var port int
	var watchParentStdin bool
	flag.StringVar(&host, "target-host", "", "single Tailscale/Minecraft target host")
	flag.IntVar(&port, "target-port", 25565, "single Minecraft target TCP port")
	flag.StringVar(&stateDir, "state-dir", "", "persistent per-user Tailscale state directory")
	flag.BoolVar(&watchParentStdin, "watch-parent", false, "exit when the parent process closes stdin")
	flag.Parse()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if watchParentStdin {
		watchParent(os.Stdin, cancel)
	}
	if err := run(ctx, host, port, stateDir); err != nil && !errors.Is(err, context.Canceled) {
		emit(event{Type: "error", Message: err.Error()})
		os.Exit(1)
	}
}
