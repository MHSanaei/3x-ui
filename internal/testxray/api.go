package testxray

import (
	"context"
	"net"
	"strconv"
	"sync"
	"testing"

	"github.com/xtls/xray-core/app/proxyman/command"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/proxy/vless"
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
	mu      sync.RWMutex
	rosters map[string][]User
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

func (h *handlerAPI) ListInbounds(context.Context, *command.ListInboundsRequest) (*command.ListInboundsResponse, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	response := &command.ListInboundsResponse{Inbounds: []*core.InboundHandlerConfig{{Tag: "api"}}}
	for tag := range h.rosters {
		if tag != "api" {
			response.Inbounds = append(response.Inbounds, &core.InboundHandlerConfig{Tag: tag})
		}
	}
	return response, nil
}

// HandlerServer is a mutable control API fixture for one test panel.
type HandlerServer struct {
	Port int
	api  *handlerAPI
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
