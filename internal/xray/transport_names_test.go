package xray

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/xtls/xray-core/app/proxyman"
	"github.com/xtls/xray-core/app/proxyman/command"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/splithttp"
	"google.golang.org/grpc"
)

// coreBeforeRename answers like the released cores before 26.12.22, which know neither the
// message raw.Config nor the protocol names "raw" and "xhttp" (#7582).
type coreBeforeRename struct {
	command.UnimplementedHandlerServiceServer
	accepted []*internet.StreamConfig
}

func (c *coreBeforeRename) read(stream *internet.StreamConfig) error {
	for _, transport := range stream.GetTransportSettings() {
		if transport.GetSettings().GetType() == "xray.transport.internet.raw.Config" {
			return errors.New("proto: not found")
		}
	}
	for _, unknown := range []string{"raw", "xhttp"} {
		if stream.GetProtocolName() == unknown {
			return errors.New("unknown transport protocol: " + unknown)
		}
	}
	c.accepted = append(c.accepted, stream)
	return nil
}

func (c *coreBeforeRename) AddInbound(_ context.Context, req *command.AddInboundRequest) (*command.AddInboundResponse, error) {
	settings, err := req.GetInbound().GetReceiverSettings().GetInstance()
	if err != nil {
		return nil, err
	}
	if err := c.read(settings.(*proxyman.ReceiverConfig).GetStreamSettings()); err != nil {
		return nil, fmt.Errorf("app/proxyman/inbound: failed to parse stream config > %w", err)
	}
	return &command.AddInboundResponse{}, nil
}

func (c *coreBeforeRename) AddOutbound(_ context.Context, req *command.AddOutboundRequest) (*command.AddOutboundResponse, error) {
	settings, err := req.GetOutbound().GetSenderSettings().GetInstance()
	if err != nil {
		return nil, err
	}
	if err := c.read(settings.(*proxyman.SenderConfig).GetStreamSettings()); err != nil {
		return nil, fmt.Errorf("app/proxyman/outbound: failed to parse stream settings > %w", err)
	}
	return &command.AddOutboundResponse{}, nil
}

const (
	hotVLESSID      = "7f6f2f52-0f3c-4b5e-9d8a-2f1c0e6b7a11"
	hotTCPStream    = `{"network":"tcp","security":"none","tcpSettings":{"header":{"type":"none"}}}`
	hotHeaderStream = `{"network":"raw","security":"none","rawSettings":{"header":{"type":"http"}}}`
	hotXHTTPStream  = `{"network":"xhttp","security":"none","xhttpSettings":{"path":"/hot","mode":"packet-up"}}`
)

func hotInbound(tag string, port int, stream string) []byte {
	return fmt.Appendf(nil, `{"tag":%q,"listen":"127.0.0.1","port":%d,"protocol":"vless","settings":{"decryption":"none","clients":[{"id":%q}]},"streamSettings":%s}`,
		tag, port, hotVLESSID, stream)
}

func hotOutbound(tag string, port int, stream string) []byte {
	return fmt.Appendf(nil, `{"tag":%q,"protocol":"vless","settings":{"address":"127.0.0.1","port":%d,"id":%q,"encryption":"none"},"streamSettings":%s}`,
		tag, port, hotVLESSID, stream)
}

func TestHotAddIsReadableByACoreBeforeTheTransportRename(t *testing.T) {
	core := &coreBeforeRename{}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	command.RegisterHandlerServiceServer(srv, core)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)
	api := &XrayAPI{}
	if err := api.Init(ln.Addr().(*net.TCPAddr).Port); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(api.Close)

	const (
		tcpConfig   = "xray.transport.internet.tcp.Config"
		xhttpConfig = "xray.transport.internet.splithttp.Config"
		download    = `{"network":"xhttp","xhttpSettings":{"path":"/hot","downloadSettings":{"address":"127.0.0.1","port":443,"network":"xhttp","security":"tls","xhttpSettings":{"path":"/hot"}}}}`
	)
	for _, tc := range []struct{ name, stream, protocol, message string }{
		{"tcp", hotTCPStream, "tcp", tcpConfig},
		{"tcp with an http header", hotHeaderStream, "tcp", tcpConfig},
		{"tcp without settings", `{"network":"tcp"}`, "tcp", ""},
		{"xhttp", hotXHTTPStream, "splithttp", xhttpConfig},
		{"xhttp with a download stream", download, "splithttp", xhttpConfig},
	} {
		for kind, add := range map[string]func() error{
			"inbound":  func() error { return api.AddInbound(hotInbound("hot", 1080, tc.stream)) },
			"outbound": func() error { return api.AddOutbound(hotOutbound("hot", 1080, tc.stream)) },
		} {
			t.Run(tc.name+" "+kind, func(t *testing.T) {
				core.accepted = nil
				if err := add(); err != nil {
					t.Fatalf("add %s: %v", kind, err)
				}
				if len(core.accepted) != 1 {
					t.Fatalf("the core accepted %d streams, want 1", len(core.accepted))
				}
				assertStreamNames(t, core.accepted[0], tc.protocol, tc.message)
			})
		}
	}
}

func assertStreamNames(t *testing.T, stream *internet.StreamConfig, protocol, message string) {
	t.Helper()
	if stream.GetProtocolName() != protocol {
		t.Errorf("stream protocol = %q, want %q", stream.GetProtocolName(), protocol)
	}
	for _, transport := range stream.GetTransportSettings() {
		if transport.GetProtocolName() != protocol || transport.GetSettings().GetType() != message {
			t.Errorf("transport = %q %q, want %q %q", transport.GetProtocolName(), transport.GetSettings().GetType(), protocol, message)
		}
		if transport.GetSettings().GetType() != serial.GetMessageType(&splithttp.Config{}) {
			continue
		}
		settings, err := transport.GetSettings().GetInstance()
		if err != nil {
			t.Fatal(err)
		}
		if download := settings.(*splithttp.Config).GetDownloadSettings(); download != nil {
			assertStreamNames(t, download, protocol, message)
		}
	}
}

// TestXrayE2E_HotAddedTransportsCarryTraffic sends bytes through a hot-added outbound into a
// hot-added inbound. It passes on any core that the version switcher offers.
func TestXrayE2E_HotAddedTransportsCarryTraffic(t *testing.T) {
	if os.Getenv("XRAY_E2E_BINARY") == "" {
		t.Skip("set XRAY_E2E_BINARY to an xray binary to run this test")
	}
	streams := map[string]string{"tcp": hotTCPStream, "header": hotHeaderStream, "xhttp": hotXHTTPStream}
	echoPort, _ := startTCPEcho(t)
	entryPorts := map[string]int{}
	var entries []any
	for name := range streams {
		entryPorts[name] = freePort(t)
		entries = append(entries, map[string]any{
			"listen": "127.0.0.1", "port": entryPorts[name], "protocol": "tunnel", "tag": "entry-" + name,
			"settings": map[string]any{"address": "127.0.0.1", "port": echoPort, "network": "tcp"},
		})
	}
	core := startE2ECore(t, entries, func(config map[string]any) {
		config["outbounds"].([]any)[0].(map[string]any)["settings"] = map[string]any{"finalRules": []any{map[string]any{"action": "allow"}}}
		routing := config["routing"].(map[string]any)
		for name := range streams {
			routing["rules"] = append(routing["rules"].([]any), map[string]any{
				"type": "field", "inboundTag": []string{"entry-" + name}, "outboundTag": "out-" + name,
			})
		}
	})
	for name, stream := range streams {
		t.Run(name, func(t *testing.T) {
			port := freePort(t)
			if err := core.api.AddInbound(hotInbound("in-"+name, port, stream)); err != nil {
				t.Fatalf("hot add inbound: %v", err)
			}
			if err := core.api.AddOutbound(hotOutbound("out-"+name, port, stream)); err != nil {
				t.Fatalf("hot add outbound: %v", err)
			}
			conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(entryPorts[name])), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := conn.Write([]byte("hot-added")); err != nil {
				t.Fatal(err)
			}
			reply := make([]byte, len("hot-added"))
			if _, err := io.ReadFull(conn, reply); err != nil || string(reply) != "hot-added" {
				t.Fatalf("echo through the hot-added pair = %q, %v", reply, err)
			}
		})
	}
}
