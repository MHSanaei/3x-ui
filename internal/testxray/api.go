package testxray

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"strconv"
	"sync"
	"testing"

	"github.com/xtls/xray-core/app/proxyman"
	"github.com/xtls/xray-core/app/proxyman/command"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/proxy/blackhole"
	"github.com/xtls/xray-core/proxy/vless"
	"github.com/xtls/xray-core/transport/internet"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type User struct {
	Email   string
	Secret  string
	Account *serial.TypedMessage
}

type handlerAPI struct {
	command.UnimplementedHandlerServiceServer
	mu            sync.RWMutex
	rosters       map[string][]User
	launchFile    string
	portOverrides map[string]uint32
}

func (h *handlerAPI) GetInboundUsers(_ context.Context, request *command.GetInboundUserRequest) (*command.GetInboundUserResponse, error) {
	h.mu.RLock()
	roster, ok := h.rosters[request.Tag]
	h.mu.RUnlock()
	if !ok {
		return nil, status.Error(codes.NotFound, "no such handler")
	}
	users := make([]*protocol.User, 0, len(roster))
	for _, user := range roster {
		entry := &protocol.User{Email: user.Email, Account: user.Account}
		if user.Secret != "" {
			entry.Account = serial.ToTypedMessage(&vless.Account{Id: user.Secret})
		}
		users = append(users, entry)
	}
	return &command.GetInboundUserResponse{Users: users}, nil
}

type launchDescriptor struct {
	Inbounds []struct {
		Tag, Listen, Protocol string
		Settings              json.RawMessage
		Port                  uint32
		Stream                struct{ Network string } `json:"streamSettings"`
	}
	Outbounds []struct{ Tag, Protocol, SendThrough string }
}

func (h *handlerAPI) readLaunch() launchDescriptor {
	var launch launchDescriptor
	raw, err := os.ReadFile(h.launchFile)
	if err == nil {
		_ = json.Unmarshal(raw, &launch)
	}
	return launch
}

func (h *handlerAPI) ListInbounds(context.Context, *command.ListInboundsRequest) (*command.ListInboundsResponse, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	launch := h.readLaunch()
	response := &command.ListInboundsResponse{}
	appendHandler := func(tag string) {
		receiver := &proxyman.ReceiverConfig{}
		var proxy *serial.TypedMessage
		for _, inbound := range launch.Inbounds {
			if inbound.Tag == tag {
				if inbound.Listen != "" {
					receiver.Listen = xnet.NewIPOrDomain(xnet.ParseAddress(inbound.Listen))
				}
				port := inbound.Port
				if override, exists := h.portOverrides[tag]; exists {
					port = override
				}
				if port != 0 {
					receiver.PortList = &xnet.PortList{Range: []*xnet.PortRange{{From: port, To: port}}}
				}
				if inbound.Stream.Network != "" {
					receiver.StreamSettings = &internet.StreamConfig{ProtocolName: inbound.Stream.Network}
				}
				settings := inbound.Settings
				if len(settings) == 0 || string(settings) == "null" {
					settings = json.RawMessage("{}")
				}
				source := conf.InboundDetourConfig{
					Tag: inbound.Tag, Protocol: inbound.Protocol, Settings: &settings,
					PortList: &conf.PortList{},
				}
				if built, err := source.Build(); err == nil {
					proxy = built.GetProxySettings()
				}
				break
			}
		}
		response.Inbounds = append(response.Inbounds, &core.InboundHandlerConfig{Tag: tag, ReceiverSettings: serial.ToTypedMessage(receiver), ProxySettings: proxy})
	}
	appendHandler("api")
	for tag := range h.rosters {
		if tag != "api" {
			appendHandler(tag)
		}
	}
	return response, nil
}

func (h *handlerAPI) ListOutbounds(context.Context, *command.ListOutboundsRequest) (*command.ListOutboundsResponse, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	response := &command.ListOutboundsResponse{}
	for _, outbound := range h.readLaunch().Outbounds {
		if outbound.Tag == "" && outbound.Protocol == "blackhole" && outbound.SendThrough != "" {
			sender := &proxyman.SenderConfig{Via: xnet.NewIPOrDomain(xnet.ParseAddress(outbound.SendThrough))}
			response.Outbounds = append(response.Outbounds, &core.OutboundHandlerConfig{
				SenderSettings: serial.ToTypedMessage(sender), ProxySettings: serial.ToTypedMessage(&blackhole.Config{}),
			})
		}
	}
	return response, nil
}

// HandlerServer is a mutable control API fixture for one test panel.
type HandlerServer struct {
	Port int
	api  *handlerAPI
}

// UseLaunchConfig gives the fake server the launch descriptor its shell child
// cannot consume. Readiness tests can leave it disconnected to model a foreign API.
func (h *HandlerServer) UseLaunchConfig(path string) {
	h.api.mu.Lock()
	h.api.launchFile = path
	h.api.mu.Unlock()
}

func (h *HandlerServer) Remove(tag string) {
	h.api.mu.Lock()
	delete(h.api.rosters, tag)
	h.api.mu.Unlock()
}

func (h *HandlerServer) OverrideListenerPort(tag string, port uint32) {
	h.api.mu.Lock()
	if h.api.portOverrides == nil {
		h.api.portOverrides = make(map[string]uint32)
	}
	h.api.portOverrides[tag] = port
	h.api.mu.Unlock()
}

// Set replaces one handler's roster, so a test can mirror a disabled client.
func (h *HandlerServer) Set(tag string, users ...User) {
	h.api.mu.Lock()
	h.api.rosters[tag] = users
	h.api.mu.Unlock()
}

// StartHandlerAPI serves the control API roster used by readiness tests.
func StartHandlerAPI(t testing.TB, port int, rosters map[string][]User) *HandlerServer {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	if rosters == nil {
		rosters = make(map[string][]User)
	}
	api := &handlerAPI{rosters: rosters}
	server := grpc.NewServer()
	command.RegisterHandlerServiceServer(server, api)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return &HandlerServer{Port: listener.Addr().(*net.TCPAddr).Port, api: api}
}
