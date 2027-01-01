package tgbot

import (
	"net"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// Xray that does not take the new client live has to be restarted for it, or the client the bot
// just reported as added cannot connect.
func TestAddClientAsksForARestartWhenXrayDidNotTakeIt(t *testing.T) {
	tb, _ := newFlowWizard(t)
	ib := seedRealityInbound(t, "unreached-in", "unreached", 4470)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	previous := runtime.GetManager()
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return closedPort }}))
	t.Cleanup(func() { runtime.SetManager(previous) })

	xray := &service.XrayService{}
	xray.IsNeedRestartAndSetFalse()
	t.Cleanup(func() { xray.IsNeedRestartAndSetFalse() })
	draft := draftFor(9001, 1)
	draft.email = "bot@x"
	draft.subID = "botsub"
	draft.receiverInboundIDs = []int{ib.Id}
	tapFlowAdmin(tb, 9001, 1, "add_client_submit_enable")

	if _, saved := clientFlowInInbound(t, ib.Id, "bot@x"); !saved {
		t.Fatal("the bot did not save the client")
	}
	if !xray.IsNeedRestartAndSetFalse() {
		t.Error("no restart was asked for")
	}
}
