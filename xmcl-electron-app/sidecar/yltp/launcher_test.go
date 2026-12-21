package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func readLauncherEvent(t *testing.T, reader *bufio.Reader) launcherEvent {
	t.Helper()
	_ = reader
	timeout := time.After(2 * time.Second)
	result := make(chan launcherEvent, 1)
	go func() {
		var event launcherEvent
		if err := json.NewDecoder(reader).Decode(&event); err == nil {
			result <- event
		}
	}()
	select {
	case event := <-result:
		return event
	case <-timeout:
		t.Fatal("timed out waiting for launcher helper event")
		return launcherEvent{}
	}
}

func startLauncherHelperPipe(t *testing.T, request launcherRequest) (*io.PipeWriter, *bufio.Reader, <-chan error) {
	t.Helper()
	inputReader, inputWriter := io.Pipe()
	outputReader, outputWriter := io.Pipe()
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		result <- runLauncherHelper(inputReader, outputWriter)
		_ = outputWriter.Close()
	}()
	if _, err := inputWriter.Write(append(encoded, '\n')); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = inputWriter.Close()
		_ = outputReader.Close()
	})
	return inputWriter, bufio.NewReader(outputReader), result
}

func TestLauncherClientHelperReadyAndStopsOnParentEOF(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()

	input, output, done := startLauncherHelperPipe(t, launcherRequest{
		Role: "client", Key: "helper-client-test-key", ServerHost: "127.0.0.1", ServerPort: 39565,
		ListenPort: port, PortStart: 39500, PortEnd: 39599,
	})
	ready := readLauncherEvent(t, output)
	if ready.Type != "ready" || ready.Role != "client" || ready.Port != port {
		t.Fatalf("ready event = %+v", ready)
	}
	if strings.Contains(ready.Message, "helper-client-test-key") {
		t.Fatal("helper included the key in its ready event")
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	stopped := readLauncherEvent(t, output)
	if stopped.Type != "stopped" || stopped.Role != "client" {
		t.Fatalf("stopped event = %+v", stopped)
	}
	if err := <-done; err != nil {
		t.Fatalf("helper returned error after clean parent EOF: %v", err)
	}
	if strings.Contains(ready.Message, "helper-client-test-key") {
		t.Fatal("helper output included the key")
	}
}

func TestLauncherServerHelperReadyAndStopsOnParentEOF(t *testing.T) {
	input, output, done := startLauncherHelperPipe(t, launcherRequest{
		Role: "server", Key: "helper-server-test-key", Listen: "127.0.0.1:0", Target: "127.0.0.1:25565",
	})
	ready := readLauncherEvent(t, output)
	if ready.Type != "ready" || ready.Role != "server" || ready.Address == "" {
		t.Fatalf("ready event = %+v", ready)
	}
	address, err := net.ResolveUDPAddr("udp", ready.Address)
	if err != nil || address.Port == 0 {
		t.Fatalf("ready server address %q, parse error %v", ready.Address, err)
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	stopped := readLauncherEvent(t, output)
	if stopped.Type != "stopped" || stopped.Role != "server" {
		t.Fatalf("stopped event = %+v", stopped)
	}
	if err := <-done; err != nil {
		t.Fatalf("helper returned error after clean parent EOF: %v", err)
	}
}

func TestLauncherHelperRejectsInvalidStartRecords(t *testing.T) {
	cases := []string{
		"{}\n",
		`{"role":"unsupported","key":"not-a-secret"}` + "\n",
		strings.Repeat("x", maxLauncherControlLine+1) + "\n",
	}
	for i, value := range cases {
		if err := runLauncherHelper(strings.NewReader(value), io.Discard); err == nil {
			t.Fatalf("case %d was accepted", i)
		}
	}
}

func TestLauncherStartRecordAcceptsXMCLFieldNames(t *testing.T) {
	// Keep this literal in sync with the control record built by
	// xmcl-electron-app/main/YltpRelayController.ts. Marshalling launcherRequest
	// would hide a field-name mismatch between the two sides.
	record := `{"role":"client","serverHost":"127.0.0.1","serverPort":39565,"localPort":25566,"portStart":39500,"portEnd":39599,"upMbps":4,"key":"integration-test-key"}`
	var request launcherRequest
	decoder := json.NewDecoder(strings.NewReader(record))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		t.Fatalf("XMCL start record was rejected: %v", err)
	}
	if request.ListenPort != 25566 || request.ServerPort != 39565 || request.UpMbps != 4 {
		t.Fatalf("decoded start record = %+v", request)
	}
	if request.Role != "client" || request.ServerHost != "127.0.0.1" || request.PortStart != 39500 || request.PortEnd != 39599 {
		t.Fatalf("decoded start record = %+v", request)
	}
}
