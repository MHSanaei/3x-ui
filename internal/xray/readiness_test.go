package xray

import (
	"context"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
)

func TestCheckReadyRejectsForeignControlAPI(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	defer server.Stop()
	go func() { _ = server.Serve(listener) }()
	defer listener.Close()

	cfg := &Config{InboundConfigs: []InboundConfig{
		{Tag: "api", Port: listener.Addr().(*net.TCPAddr).Port, Protocol: "tunnel"},
		{Tag: "users", Port: 12345, Protocol: "vless", Settings: []byte(`{"clients":[{"email":"user@test","id":"11111111-1111-4111-8111-111111111111"}]}`)},
	}}
	process := NewProcess(cfg)
	err = process.CheckReady(context.Background(), 2*time.Second)
	if err == nil {
		t.Fatal("a foreign gRPC service satisfied Xray readiness")
	}
}

func TestReadinessProbeUsesACredentialedHandler(t *testing.T) {
	cfg := &Config{InboundConfigs: []InboundConfig{
		{Tag: "relay", Protocol: "socks", Settings: []byte(`{"auth":"password"}`)},
		{Tag: "users", Protocol: "vless", Settings: []byte(`{"clients":[{"email":"user@test","id":"11111111-1111-4111-8111-111111111111"}]}`)},
	}}
	tag, emails := readinessProbe(cfg)
	if tag != "users" {
		t.Fatalf("readiness handler = %q, want a handler whose users the API can report", tag)
	}
	if _, ok := emails["user@test"]; !ok || len(emails) != 1 {
		t.Fatalf("readiness emails = %v", emails)
	}
}
