package runtime

import (
	"context"
	"encoding/json"
	"net"
	"slices"
	"sync"
	"testing"

	"google.golang.org/grpc"

	"github.com/xtls/xray-core/app/proxyman/command"
	"github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/proxy/vless"
	vlessInbound "github.com/xtls/xray-core/proxy/vless/inbound"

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

	// Unique mixed-case override must win, while ambiguous canonical+alias maps must
	// inherit the inbound seed instead of taking a canonical-only shortcut (#7701).
	uniqueMixed := user("mixed-own@test")
	uniqueMixed["Testseed"] = []any{float64(100), float64(50), float64(100), float64(64)}
	if err := local.AddUser(t.Context(), ib, uniqueMixed); err != nil {
		t.Fatal(err)
	}
	ambiguous := user("ambiguous@test")
	ambiguous["testseed"] = []any{float64(100), float64(50), float64(100), float64(64)}
	ambiguous["Testseed"] = []any{float64(200), float64(50), float64(200), float64(64)}
	if err := local.AddUser(t.Context(), ib, ambiguous); err != nil {
		t.Fatal(err)
	}
	if got := core.seeds["mixed-own@test"]; !slices.Equal(got, []uint32{100, 50, 100, 64}) {
		t.Errorf("mixed-own@test testseed = %v, want [100 50 100 64]", got)
	}
	if got := core.seeds["ambiguous@test"]; !slices.Equal(got, []uint32{800, 400, 800, 128}) {
		t.Errorf("ambiguous@test testseed = %v, want inherited [800 400 800 128]", got)
	}
	if _, ok := ambiguous["Testseed"]; !ok || ambiguous["testseed"] == nil {
		t.Fatal("ambiguous caller map was mutated")
	}

	// AddUserWithResolvedTestseed treats nil as authoritative (never re-parses ib.Settings).
	resolvedNil := user("resolved-nil@test")
	if err := local.AddUserWithResolvedTestseed(t.Context(), ib, resolvedNil, nil); err != nil {
		t.Fatal(err)
	}
	if got := core.seeds["resolved-nil@test"]; len(got) != 0 {
		t.Errorf("resolved-nil@test testseed = %v, want empty (nil must not re-parse settings)", got)
	}
	resolvedExplicit := user("resolved-explicit@test")
	if err := local.AddUserWithResolvedTestseed(t.Context(), ib, resolvedExplicit, []uint32{700, 300, 700, 128}); err != nil {
		t.Fatal(err)
	}
	if got := core.seeds["resolved-explicit@test"]; !slices.Equal(got, []uint32{700, 300, 700, 128}) {
		t.Errorf("resolved-explicit@test testseed = %v, want [700 300 700 128]", got)
	}

	// Live AddUser/AddUsers must match pinned Xray-core GenXrayInboundConfig decoding
	// across unsafe arithmetic, short/null, escaped, and raw duplicate inbound seeds.
	const uid = "33333333-3333-4333-8333-333333333333"
	parityCases := []struct {
		name     string
		settings string
		want     []uint32
	}{
		{"negative padding unsafe", `{"clients":[{"id":"` + uid + `","email":"p@test","flow":"xtls-rprx-vision"}],"decryption":"none","testseed":[900,500,0,256]}`, nil},
		{"int32 sum overflow unsafe", `{"clients":[{"id":"` + uid + `","email":"p@test","flow":"xtls-rprx-vision"}],"decryption":"none","testseed":[1,2147483648,1,256]}`, nil},
		{"short legacy seed", `{"clients":[{"id":"` + uid + `","email":"p@test","flow":"xtls-rprx-vision"}],"decryption":"none","testseed":[900,500]}`, nil},
		{"null-element legacy seed", `{"clients":[{"id":"` + uid + `","email":"p@test","flow":"xtls-rprx-vision"}],"decryption":"none","testseed":[0,500,null,256]}`, nil},
		{"escaped valid seed", `{"clients":[{"id":"` + uid + `","email":"p@test","flow":"xtls-rprx-vision"}],"decryption":"none","\u0074estseed":[1,500,0,256]}`, []uint32{1, 500, 0, 256}},
		{"duplicate raw valid then valid2", `{"clients":[{"id":"` + uid + `","email":"p@test","flow":"xtls-rprx-vision"}],"decryption":"none","testseed":[900,500,900,256],"Testseed":[100,50,100,30]}`, []uint32{100, 50, 100, 30}},
		{"duplicate raw valid then invalid", `{"clients":[{"id":"` + uid + `","email":"p@test","flow":"xtls-rprx-vision"}],"decryption":"none","testseed":[900,500,900,256],"Testseed":[900,0,900,256]}`, nil},
		{"absent seed", `{"clients":[{"id":"` + uid + `","email":"p@test","flow":"xtls-rprx-vision"}],"decryption":"none"}`, nil},
	}
	for i, tc := range parityCases {
		t.Run("parity/"+tc.name, func(t *testing.T) {
			caseIb := &model.Inbound{Tag: "vless-parity", Protocol: model.VLESS, Port: 443, Settings: tc.settings}
			email := "parity-" + string(rune('a'+i)) + "@test"
			if err := local.AddUser(t.Context(), caseIb, user(email)); err != nil {
				t.Fatalf("AddUser: %v", err)
			}
			liveSeed := core.seeds[email]

			// Compare against pinned Xray-core Build of GenXrayInboundConfig.
			var parsed conf.VLessInboundConfig
			if err := json.Unmarshal(caseIb.GenXrayInboundConfig().Settings, &parsed); err != nil {
				t.Fatalf("unmarshal GenXrayInboundConfig: %v", err)
			}
			built, err := parsed.Build()
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			memUser, err := built.(*vlessInbound.Config).Users[0].ToMemoryUser()
			if err != nil {
				t.Fatalf("ToMemoryUser: %v", err)
			}
			coreSeed := memUser.Account.(*vless.MemoryAccount).Testseed
			if !slices.Equal(liveSeed, tc.want) || !slices.Equal(liveSeed, coreSeed) {
				t.Fatalf("live=%v core=%v want=%v", liveSeed, coreSeed, tc.want)
			}
		})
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
