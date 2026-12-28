package service

import (
	"encoding/json"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const fallbackHostStream = `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":"/c","keyFile":"/k"}]}}`

// fallbackDests lists where the settings of an inbound send unmatched traffic.
func fallbackDests(t *testing.T, stored string) []string {
	t.Helper()
	var settings struct {
		Fallbacks []struct{ Dest string }
	}
	if err := json.Unmarshal([]byte(stored), &settings); err != nil {
		t.Fatal(err)
	}
	dests := make([]string, 0, len(settings.Fallbacks))
	for _, fallback := range settings.Fallbacks {
		dests = append(dests, fallback.Dest)
	}
	return dests
}

func assertFallbackDests(t *testing.T, where, settings string, want ...string) {
	t.Helper()
	got, _ := json.Marshal(fallbackDests(t, settings))
	wanted, _ := json.Marshal(append([]string{}, want...))
	if string(got) != string(wanted) {
		t.Errorf("%s falls back to %s, want %s", where, got, wanted)
	}
}

// The node reports the list it was pushed. Taken for the inbound's own settings, it would be pushed for good.
func TestFallbackRemovedHereLeavesTheNode(t *testing.T) {
	const child, site = "127.0.0.1:444", "127.0.0.1:8080"
	for _, tc := range []struct {
		name   string
		remove func(t *testing.T, n *syncedNode) error
		want   []string
	}{
		{"one of two", func(t *testing.T, n *syncedNode) error {
			return (&FallbackService{}).SetByMaster(n.row("host").Id, []FallbackInput{{Dest: site}})
		}, []string{site}},
		{"the whole list", func(t *testing.T, n *syncedNode) error {
			return (&FallbackService{}).SetByMaster(n.row("host").Id, nil)
		}, nil},
		{"the inbound it leads to", func(t *testing.T, n *syncedNode) error {
			n.remove("child")
			return nil
		}, []string{site}},
		{"with the TLS it needs", func(t *testing.T, n *syncedNode) error {
			row := n.row("host")
			row.StreamSettings = `{"network":"ws","security":"none","wsSettings":{"path":"/x"}}`
			svc := *n.svc
			svc.ClearIncompatibleFallbacks = true
			_, _, err := svc.UpdateInbound(row)
			return err
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := identityInbound("in-443-tcp", 443, "host", oursUUID, 700)
			host.StreamSettings = fallbackHostStream
			n := newSyncedNode(t, "all", nil, host, identityInbound("in-444-tcp", 444, "child", heldUUID, 5))
			if err := (&FallbackService{}).SetByMaster(n.row("host").Id, []FallbackInput{{ChildId: n.row("child").Id}, {Dest: site}}); err != nil {
				t.Fatal(err)
			}
			n.sync()
			n.sync()
			assertFallbackDests(t, "the node", n.remote.inbounds()[0].Settings, child, site)
			if err := tc.remove(t, n); err != nil {
				t.Fatal(err)
			}
			n.sync()
			n.sync()
			assertFallbackDests(t, "the node", n.remote.inbounds()[0].Settings, tc.want...)
			assertFallbackDests(t, "the stored row", n.row("host").Settings)
			if reloadNode(t, n.node.Id).ConfigDirty {
				t.Error("the node stays pending")
			}
		})
	}
}

// Without rows of this panel the list belongs to the settings, and is kept as the node has it.
func TestFallbacksInTheSettingsOfANodeInboundAreKept(t *testing.T) {
	host := identityInbound("in-443-tcp", 443, "host", oursUUID, 700)
	host.StreamSettings = fallbackHostStream
	host.Settings = host.Settings[:len(host.Settings)-1] + `,"fallbacks":[{"dest":"127.0.0.1:8080"}]}`
	n := newSyncedNode(t, "all", nil, host)
	n.edit("host", func(ib *model.Inbound) { ib.Total = 5 })
	n.sync()
	n.sync()
	assertFallbackDests(t, "the node", n.remote.inbounds()[0].Settings, "127.0.0.1:8080")
	assertFallbackDests(t, "the stored row", n.row("host").Settings, "127.0.0.1:8080")
}
