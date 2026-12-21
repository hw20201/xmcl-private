package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
)

const maxLauncherControlLine = 64 << 10

type launcherRequest struct {
	Role       string  `json:"role"`
	Key        string  `json:"key"`
	ServerHost string  `json:"serverHost,omitempty"`
	ServerPort int     `json:"serverPort,omitempty"`
	ListenPort int     `json:"listenPort,omitempty"`
	PortStart  int     `json:"portStart,omitempty"`
	PortEnd    int     `json:"portEnd,omitempty"`
	UpMbps     float64 `json:"upMbps,omitempty"`
	Listen     string  `json:"listen,omitempty"`
	Target     string  `json:"target,omitempty"`
}

type launcherEvent struct {
	Type    string `json:"type"`
	Role    string `json:"role,omitempty"`
	Version string `json:"version"`
	Port    int    `json:"port,omitempty"`
	Address string `json:"address,omitempty"`
	Message string `json:"message,omitempty"`
}

type launcherEmitter struct {
	mu sync.Mutex
	w  io.Writer
}

func (e *launcherEmitter) emit(value launcherEvent) {
	value.Version = version
	e.mu.Lock()
	defer e.mu.Unlock()
	_ = json.NewEncoder(e.w).Encode(value)
}

func readLauncherControl(reader *bufio.Reader) ([]byte, error) {
	line := make([]byte, 0, 4096)
	for {
		part, err := reader.ReadSlice('\n')
		if len(line)+len(part) > maxLauncherControlLine {
			return nil, errors.New("launcher control record is too large")
		}
		line = append(line, part...)
		if err == nil {
			return line, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			return nil, errors.New("launcher closed input before the start record")
		}
		return nil, errors.New("could not read launcher control record")
	}
}

func validLauncherKey(key string) bool {
	key = strings.TrimSpace(key)
	return key != "" && len(key) <= 4096 && !strings.ContainsRune(key, '\x00')
}

func runLauncherHelper(stdin io.Reader, stdout io.Writer) error {
	reader := bufio.NewReader(stdin)
	line, err := readLauncherControl(reader)
	if err != nil {
		return err
	}
	var request launcherRequest
	decoder := json.NewDecoder(strings.NewReader(string(line)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return errors.New("launcher start record is invalid")
	}
	if !validLauncherKey(request.Key) {
		request.Key = ""
		return errors.New("a valid YLTP key is required")
	}
	key := strings.TrimSpace(request.Key)
	request.Key = ""
	emitter := &launcherEmitter{w: stdout}
	parentDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, reader)
		close(parentDone)
	}()

	switch request.Role {
	case "client":
		cfg := defaultConfig()
		if request.ServerHost != "" {
			cfg.ServerHost = strings.TrimSpace(request.ServerHost)
		}
		if request.ServerPort != 0 {
			cfg.ServerPort = request.ServerPort
		}
		if request.ListenPort != 0 {
			cfg.ListenPort = request.ListenPort
		}
		if request.PortStart != 0 {
			cfg.PortStart = request.PortStart
		}
		if request.PortEnd != 0 {
			cfg.PortEnd = request.PortEnd
		}
		if request.UpMbps != 0 {
			cfg.UpMbps = request.UpMbps
			cfg.DownMbps = request.UpMbps * 3
			if cfg.DownMbps > 1000 {
				cfg.DownMbps = 1000
			}
		}
		ctl := &controller{cfg: cfg, state: "未启动"}
		ctl.onEvent = emitter.emit
		if err := ctl.startWithKey(cfg, key, false); err != nil {
			key = ""
			return err
		}
		key = ""
		ctl.mu.Lock()
		port := ctl.cfg.ListenPort
		ctl.mu.Unlock()
		emitter.emit(launcherEvent{Type: "ready", Role: request.Role, Port: port})
		<-parentDone
		ctl.stop()
		emitter.emit(launcherEvent{Type: "stopped", Role: request.Role})
		return nil

	case "server":
		keyBytes := []byte(key)
		initPSKBytes(keyBytes)
		for i := range keyBytes {
			keyBytes[i] = 0
		}
		key = ""
		listen := request.Listen
		if listen == "" {
			listen = ":39565"
		}
		target := request.Target
		if target == "" {
			target = "127.0.0.1:25565"
		}
		if _, err := net.ResolveUDPAddr("udp", listen); err != nil {
			return errors.New("server UDP listen address is invalid")
		}
		if _, _, err := net.SplitHostPort(target); err != nil {
			return errors.New("server TCP target is invalid")
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ready := make(chan string, 1)
		serverErr := make(chan error, 1)
		go func() {
			serverErr <- runServerContext(ctx, listen, target, func(addr net.Addr) {
				ready <- addr.String()
			})
		}()
		select {
		case address := <-ready:
			emitter.emit(launcherEvent{Type: "ready", Role: request.Role, Address: address})
		case err := <-serverErr:
			if err == nil {
				return nil
			}
			return err
		case <-parentDone:
			cancel()
			<-serverErr
			emitter.emit(launcherEvent{Type: "stopped", Role: request.Role})
			return nil
		}
		select {
		case <-parentDone:
			cancel()
			err := <-serverErr
			if err != nil {
				emitter.emit(launcherEvent{Type: "error", Role: request.Role, Message: err.Error()})
				return err
			}
			emitter.emit(launcherEvent{Type: "stopped", Role: request.Role})
			return nil
		case err := <-serverErr:
			if err != nil {
				emitter.emit(launcherEvent{Type: "error", Role: request.Role, Message: err.Error()})
				return err
			}
			return nil
		}

	default:
		return errors.New("launcher role must be client or server")
	}
}
