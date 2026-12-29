package service

import (
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// passwordsByRemark are the passwords the client a has here, which the entries and memberships must agree on.
func passwordsByRemark(t *testing.T) map[string]string {
	t.Helper()
	var rows []model.Inbound
	if err := database.GetDB().Order("id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	passwords := make(map[string]string)
	for _, row := range rows {
		served, err := (&ClientService{}).ListForInbound(nil, row.Id)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range served {
			if entry := inboundClientByEmail(t, row.Id, c.Email); entry.Password != c.Password {
				t.Fatalf("%s lists %s with the password %q and serves %q", row.Remark, c.Email, entry.Password, c.Password)
			}
			if c.Email == "a" {
				passwords[row.Remark] = c.Password
			}
		}
	}
	return passwords
}

func (n *syncedNode) passwordsThere() map[string]string {
	n.t.Helper()
	passwords := make(map[string]string)
	for _, ib := range n.remote.inbounds() {
		clients, err := ParseInboundSettingsClients(ib.Settings)
		if err != nil {
			n.t.Fatal(err)
		}
		for _, c := range clients {
			if c.Email == "a" {
				passwords[ib.Remark] = c.Password
			}
		}
	}
	return passwords
}

func remarked(remark string, row model.Inbound) model.Inbound {
	row.Remark = remark
	return row
}

// An older node serves a client on all its inbounds with the password that was pushed last.
func TestOlderNodeGetsOnePasswordPerClient(t *testing.T) {
	n := newSyncedNode(t, "all", nil,
		remarked("trojan", passwordRow("in-443-tcp", 443, model.Trojan, trojanSettings, "a", sharedPassword)),
		remarked("ss128", passwordRow("in-444-tcp", 444, model.Shadowsocks, ss128Settings, "b", ownKey16)),
		remarked("ss256", passwordRow("in-445-tcp", 445, model.Shadowsocks, ss256Settings, "c", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("c", 32))))))
	here := mkInbound(t, 45443, model.Trojan, fmt.Sprintf(trojanSettings, ""))
	svc := &ClientService{}
	if _, err := svc.AttachByEmail(n.svc, "a", []int{here.Id, n.row("ss128").Id}); err != nil {
		t.Fatal(err)
	}
	got := passwordsByRemark(t)
	key := got["ss128"]
	if !validShadowsocksClientKey(ss128, key) || got["trojan"] != key || got[here.Remark] != sharedPassword {
		t.Fatalf("the passwords are %v, want the key of ss128 on trojan too and %q kept on this panel", got, sharedPassword)
	}
	// The fake node only stores whole inbounds, so what the attach itself sent is put there by hand.
	n.remote.change(2, func(ib *model.Inbound) {
		ib.Settings = fmt.Sprintf(ss128Settings, passwordEntry("b", ownKey16)+","+passwordEntry("a", key))
	})
	n.sequence++
	for range 3 {
		n.tick()
	}
	if there := n.passwordsThere(); there["trojan"] != key || there["ss128"] != key || reloadNode(t, n.node.Id).ConfigDirty {
		t.Fatalf("the node has %v, want %q on both and nothing owed", there, key)
	}

	_, err := svc.AttachByEmail(n.svc, "a", []int{n.row("ss256").Id})
	if want := `inbound 3: client "a" would need two Shadowsocks 2022 keys of different length on node "` + n.node.Name +
		`": its version holds one password per client: update the node first`; err == nil || err.Error() != want {
		t.Fatalf("the attach to a cipher with another key length says %v, want %s", err, want)
	}
	elsewhere := mkInbound(t, 45445, model.Shadowsocks, fmt.Sprintf(ss256Settings, ""))
	if _, err := svc.AttachByEmail(n.svc, "a", []int{elsewhere.Id}); err != nil {
		t.Fatalf("the same cipher on this panel: %v", err)
	}
	if err := database.GetDB().Model(&model.Inbound{}).Where("id > 0").Update("user_id", 1).Error; err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		inboundID int
		refused   bool
	}{{elsewhere.Id, true}, {here.Id, false}} {
		if _, err := n.svc.PreviewDisabledInboundMove(t.Context(), 1, tc.inboundID, n.node.Id); err == nil || errors.Is(err, ErrNodeHoldsOnePassword) != tc.refused {
			t.Fatalf("moving inbound %d to the node: %v, want refused for its key=%t", tc.inboundID, err, tc.refused)
		}
	}
	if _, err := svc.DetachByEmailMany(n.svc, "a", []int{elsewhere.Id}); err != nil {
		t.Fatal(err)
	}
	if again := passwordsByRemark(t); len(again) != 3 || again["trojan"] != key || again["ss128"] != key {
		t.Fatalf("after the refused attach the passwords are %v", again)
	}

	record := lookupClientRecord(t, "a")
	edited := *record.ToClient()
	edited.Password = "a-new-one"
	if _, err := svc.Update(n.svc, record.Id, edited, 0); err != nil {
		t.Fatal(err)
	}
	if got := passwordsByRemark(t); got["ss128"] == key || !validShadowsocksClientKey(ss128, got["ss128"]) || got["trojan"] != got["ss128"] || got[here.Remark] != "a-new-one" {
		t.Fatalf("after a new password they are %v, want one new key on the node in place of %q", got, key)
	}

	// Up to date it keeps them apart, and takes the other cipher too.
	n.run = "data/first/10"
	n.sequence++
	n.sync()
	if _, err := svc.AttachByEmail(n.svc, "a", []int{n.row("ss256").Id}); err != nil {
		t.Fatalf("the updated node: %v", err)
	}
	if _, err := svc.AttachByEmail(n.svc, "a", []int{elsewhere.Id}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.svc.PreviewDisabledInboundMove(t.Context(), 1, elsewhere.Id, n.node.Id); errors.Is(err, ErrNodeHoldsOnePassword) {
		t.Fatalf("moving an inbound to the updated node: %v", err)
	}
	if got := passwordsByRemark(t); !validShadowsocksClientKey(ss256, got["ss256"]) || !validShadowsocksClientKey(ss128, got["ss128"]) {
		t.Fatalf("on the updated node the passwords are %v", got)
	}
}

// What an older node lists can differ from what it serves, so what is taken over has to be made true there.
func TestDifferentPasswordsOfAnOlderNodeBecomeOne(t *testing.T) {
	stamped := func(remark string, port int, protocol model.Protocol, settings, password string, at int) model.Inbound {
		row := passwordRow(fmt.Sprintf("in-%d-tcp", port), port, protocol, settings, "a", password)
		row.Settings = strings.Replace(row.Settings, `"enable":true`, fmt.Sprintf(`"enable":true,"updated_at":%d`, at), 1)
		return remarked(remark, row)
	}
	for _, tc := range []struct {
		name   string
		rows   []model.Inbound
		want   []string
		pushes int
	}{
		{"the later of two", []model.Inbound{
			stamped("one", 443, model.Trojan, trojanSettings, "earlier", 1000),
			stamped("two", 444, model.Trojan, trojanSettings, "later", 2000),
		}, []string{"later", "later"}, 1},
		{"the key, though it is the earlier", []model.Inbound{
			stamped("one", 443, model.Shadowsocks, ss128Settings, ownKey16, 1000),
			stamped("two", 444, model.Trojan, trojanSettings, "later", 2000),
		}, []string{ownKey16, ownKey16}, 1},
		{"none that fits both", []model.Inbound{
			stamped("one", 443, model.Shadowsocks, ss128Settings, ownKey16, 1000),
			stamped("two", 444, model.Shadowsocks, ss256Settings, base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))), 2000),
		}, []string{ownKey16, base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newSyncedNode(t, "all", nil, tc.rows...)
			for range 3 {
				n.sync()
			}
			here, there := passwordsByRemark(t), n.passwordsThere()
			if got := []string{here["one"], here["two"]}; !slices.Equal(got, tc.want) {
				t.Errorf("the panel has %v, want %v", got, tc.want)
			}
			if got := []string{there["one"], there["two"]}; !slices.Equal(got, tc.want) {
				t.Errorf("the node has %v, want %v", got, tc.want)
			}
			if record := lookupClientRecord(t, "a").Password; !slices.Contains(tc.want, record) {
				t.Errorf("the client's own password is %q, want one it is served with", record)
			}
			if len(n.claims) != tc.pushes || reloadNode(t, n.node.Id).ConfigDirty {
				t.Errorf("%d pushes, want %d and nothing owed", len(n.claims), tc.pushes)
			}
			if _, err := (&ClientService{}).DetachByEmailMany(n.svc, "a", []int{n.row("two").Id}); err != nil {
				t.Errorf("off one of them: %v", err)
			}
		})
	}
}

// Stamps cannot say what is written now: the clock can have gone back, or two writes share a millisecond.
func TestPasswordWrittenNowIsTheOneAnOlderNodeGets(t *testing.T) {
	first := passwordRow("in-443-tcp", 443, model.Trojan, trojanSettings, "a", sharedPassword)
	first.Settings = strings.Replace(first.Settings, `"enable":true`, `"enable":true,"updated_at":4102444800000`, 1)
	n := newSyncedNode(t, "all", nil, remarked("one", first), remarked("two", passwordRow("in-444-tcp", 444, model.Trojan, trojanSettings, "a", sharedPassword)))
	sent := model.Client{Email: "a", Password: "written-now", SubID: "suba", Enable: true}
	push := &ClientService{FromNodeSync: true, MasterGuid: "master"}
	if _, err := push.UpdateByEmailClient(n.svc, "a", sent, 0, []string{"email", "password", "subId", "enable"}, n.row("two").Id); err != nil {
		t.Fatal(err)
	}
	if got := passwordsByRemark(t); got["one"] != "written-now" || got["two"] != "written-now" {
		t.Fatalf("the passwords are %v, want the one just written on both", got)
	}
}
