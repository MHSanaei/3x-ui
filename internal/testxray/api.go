package testxray

import (
	"context"
	"net"
	"strconv"
	"testing"

	"github.com/xtls/xray-core/app/proxyman/command"
	"github.com/xtls/xray-core/common/protocol"
	"google.golang.org/grpc"
)

type handlerAPI struct {
	command.UnimplementedHandlerServiceServer
	emails []string
}

func (h *handlerAPI) GetInboundUsers(context.Context, *command.GetInboundUserRequest) (*command.GetInboundUserResponse, error) {
	users := make([]*protocol.User, 0, len(h.emails))
	for _, email := range h.emails {
		users = append(users, &protocol.User{Email: email})
	}
	return &command.GetInboundUserResponse{Users: users}, nil
}

// StartHandlerAPI serves the control API roster used by readiness tests.
// It returns the bound port and stops the server when the test ends.
func StartHandlerAPI(t testing.TB, port int, emails ...string) int {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	command.RegisterHandlerServiceServer(server, &handlerAPI{emails: emails})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return listener.Addr().(*net.TCPAddr).Port
}
