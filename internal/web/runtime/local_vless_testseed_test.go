package runtime

import (
	"context"
	"net"
	"slices"
	"sync"
	"testing"

	"google.golang.org/grpc"

	"github.com/xtls/xray-core/app/proxyman/command"
	"github.com/xtls/xray-core/proxy/vless"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// testseedCore records the VLESS testseed of every user added through AlterInbound.
type testseedCore struct {
	command.UnimplementedHandlerServiceServer
	mu    sync.Mutex
	seeds map[string][]uint32
}

func (c *testseedCore) AlterInbound(_ context.Context, req *command.AlterInboundRequest) (*command.AlterInboundResponse, error) {
	op, err := req.GetOperation().GetInstance()
	if err != nil {
		return nil, err
	}
	if add, ok := op.(*command.AddUserOperation); ok {
		account, err := add.GetUser().GetAccount().GetInstance()
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		c.seeds[add.GetUser().GetEmail()] = account.(*vless.Account).GetTestseed()
		c.mu.Unlock()
	}
	return &command.AlterInboundResponse{}, nil
}

// A live add must carry the inbound's settings.testseed, as Xray-core's config loader
// does on a restart; without it the client runs with the default Vision padding.
func TestLocalAddsVLESSUsersWithInboundTestseed(t *testing.T) {
	core := &testseedCore{seeds: map[string][]uint32{}}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	command.RegisterHandlerServiceServer(srv, core)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)

	local := NewLocal(LocalDeps{APIPort: func() int { return ln.Addr().(*net.TCPAddr).Port }})
	ib := &model.Inbound{
		Tag:      "vless-tag",
		Protocol: model.VLESS,
		Settings: `{"clients":[],"decryption":"none","testseed":[800,400,800,128]}`,
	}
	user := func(email string) map[string]any {
		return map[string]any{"email": email, "id": "33333333-3333-4333-8333-333333333333", "flow": "xtls-rprx-vision"}
	}

	single := user("single@test")
	if err := local.AddUser(t.Context(), ib, single); err != nil {
		t.Fatal(err)
	}
	batch := []UserAddOp{{User: user("batch@test")}}
	for _, err := range local.AddUsers(t.Context(), ib, batch) {
		if err != nil {
			t.Fatal(err)
		}
	}
	own := user("own@test")
	own["testseed"] = []any{float64(100), float64(50), float64(100), float64(64)}
	if err := local.AddUser(t.Context(), ib, own); err != nil {
		t.Fatal(err)
	}

	want := map[string][]uint32{
		"single@test": {800, 400, 800, 128},
		"batch@test":  {800, 400, 800, 128},
		"own@test":    {100, 50, 100, 64},
	}
	for email, seed := range want {
		if got := core.seeds[email]; !slices.Equal(got, seed) {
			t.Errorf("%s testseed = %v, want %v", email, got, seed)
		}
	}
	if single["testseed"] != nil || batch[0].User["testseed"] != nil {
		t.Fatal("the caller's user map was changed")
	}
}

func TestInboundTestseed(t *testing.T) {
	if got := xray.InboundTestseed("vmess", `{"testseed":[1,2,3,4]}`); got != nil {
		t.Errorf("vmess inbound testseed = %v, want nil", got)
	}
	if got := xray.InboundTestseed("vless", `{"clients":[]}`); got != nil {
		t.Errorf("inbound without testseed = %v, want nil", got)
	}
	if got := xray.InboundTestseed("vless", `{"testseed":[900,0,900,256]}`); got != nil {
		t.Errorf("invalid testseed = %v, want nil", got)
	}
	user := map[string]any{"email": "a@test"}
	if got := xray.WithTestseed(user, nil); got["testseed"] != nil {
		t.Errorf("user got a testseed from nil: %v", got)
	}
}
