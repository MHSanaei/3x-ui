package virtualtunnel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestOpenVPNStatusDeltasReachUsageCollector(t *testing.T) {
	root := t.TempDir()
	dbtest.InitDB(t, filepath.Join(root, "x-ui.db"))
	t.Setenv("XUI_BIN_FOLDER", root)
	usageMu.Lock()
	lastOpenVPNSessions = map[int]map[string]openVPNSession{}
	usageMu.Unlock()
	t.Cleanup(func() {
		usageMu.Lock()
		lastOpenVPNSessions = map[int]map[string]openVPNSession{}
		usageMu.Unlock()
	})
	ib := &model.Inbound{UserId: 1, Enable: true, Tag: "vpn-openvpn", Protocol: model.OpenVPN, Port: 1194}
	if err := database.GetDB().Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	dir := tunnelDir(ib.Id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	status := func(rx, tx int) {
		body := strings.Join([]string{
			"OpenVPN CLIENT LIST",
			"Updated,2026-12-22 06:00:00",
			"Common Name,Real Address,Bytes Received,Bytes Sent,Connected Since",
			"alice@example.test,203.0.113.8:50000," + itoa(rx) + "," + itoa(tx) + ",2026-12-22 05:59:00",
			"ROUTING TABLE",
			"Virtual Address,Common Name,Real Address,Last Ref",
			"GLOBAL STATS",
			"END",
		}, "\n")
		if err := os.WriteFile(filepath.Join(dir, "status.log"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	collect := func() []OpenVPNUsage {
		usage, err := CollectOpenVPNUsage()
		if err != nil {
			t.Fatal(err)
		}
		return usage
	}
	status(1000, 2000)
	got := collect()
	if len(got) != 1 || got[0].InboundID != ib.Id || got[0].Up != 1000 || got[0].Down != 2000 {
		t.Fatalf("first snapshot must count the full new session, got %+v", got)
	}
	if len(got[0].Clients) != 1 || got[0].Clients[0].Email != "alice@example.test" || got[0].Clients[0].Up != 1000 || got[0].Clients[0].Down != 2000 {
		t.Fatalf("first snapshot client usage = %+v", got[0].Clients)
	}
	status(1300, 2600)
	got = collect()
	if len(got) != 1 || got[0].InboundID != ib.Id || got[0].Tag != ib.Tag || got[0].Up != 300 || got[0].Down != 600 {
		t.Fatalf("second snapshot delta = %+v", got)
	}
	if len(got[0].Clients) != 1 || got[0].Clients[0].Email != "alice@example.test" || got[0].Clients[0].Up != 300 || got[0].Clients[0].Down != 600 {
		t.Fatalf("client delta = %+v", got[0].Clients)
	}
	if again := collect(); len(again) != 0 {
		t.Fatalf("unchanged snapshot must not double count, got %+v", again)
	}
	status(1450, 2800)
	got = collect()
	if len(got) != 1 || got[0].Up != 150 || got[0].Down != 200 {
		t.Fatalf("third snapshot delta = %+v", got)
	}
}

func TestOpenVPNUsagePersistsAcrossRestartWithoutDoubleCounting(t *testing.T) {
	root := t.TempDir()
	dbtest.InitDB(t, filepath.Join(root, "x-ui.db"))
	t.Setenv("XUI_BIN_FOLDER", root)
	resetUsage := func() {
		usageMu.Lock()
		lastOpenVPNSessions = map[int]map[string]openVPNSession{}
		usageMu.Unlock()
	}
	resetUsage()
	t.Cleanup(resetUsage)
	ib := &model.Inbound{UserId: 1, Enable: true, Tag: "vpn-openvpn", Protocol: model.OpenVPN, Port: 1194}
	if err := database.GetDB().Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	dir := tunnelDir(ib.Id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	status := func(rx, tx int) {
		body := strings.Join([]string{
			"OpenVPN CLIENT LIST",
			"Updated,2026-12-22 06:00:00",
			"Common Name,Real Address,Bytes Received,Bytes Sent,Connected Since",
			"alice@example.test,203.0.113.8:50000," + itoa(rx) + "," + itoa(tx) + ",2026-12-22 05:59:00",
			"ROUTING TABLE",
			"Virtual Address,Common Name,Real Address,Last Ref",
			"GLOBAL STATS",
			"END",
		}, "\n")
		if err := os.WriteFile(filepath.Join(dir, "status.log"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	collect := func() []OpenVPNUsage {
		usage, err := CollectOpenVPNUsage()
		if err != nil {
			t.Fatal(err)
		}
		return usage
	}
	status(1000, 2000)
	if got := collect(); len(got) != 1 || got[0].Up != 1000 || got[0].Down != 2000 {
		t.Fatalf("first snapshot = %+v, want full 1000/2000", got)
	}
	if _, err := os.Stat(openVPNSessionsPath(ib.Id)); err != nil {
		t.Fatalf("sessions baseline was not persisted: %v", err)
	}
	resetUsage()
	status(1500, 2300)
	got := collect()
	if len(got) != 1 || got[0].Up != 500 || got[0].Down != 300 {
		t.Fatalf("after restart = %+v, want only the 500/300 delta", got)
	}
	resetUsage()
	if got := collect(); len(got) != 0 {
		t.Fatalf("after restart without new bytes = %+v, want no double counting", got)
	}
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", ib.Id).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	if got := collect(); len(got) != 0 {
		t.Fatalf("disabled inbound usage = %+v", got)
	}
	if _, err := os.Stat(openVPNSessionsPath(ib.Id)); !os.IsNotExist(err) {
		t.Fatalf("sessions baseline for disabled inbound still exists: %v", err)
	}
	usageMu.Lock()
	_, stillRemembered := lastOpenVPNSessions[ib.Id]
	usageMu.Unlock()
	if stillRemembered {
		t.Fatal("disabled inbound still has in-memory session state")
	}
}

func TestOpenVPNOnlineReportsConnectedUsersAndTags(t *testing.T) {
	root := t.TempDir()
	dbtest.InitDB(t, filepath.Join(root, "x-ui.db"))
	t.Setenv("XUI_BIN_FOLDER", root)
	ib := &model.Inbound{UserId: 1, Enable: true, Tag: "vpn-openvpn", Protocol: model.OpenVPN, Port: 1194}
	if err := database.GetDB().Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	dir := tunnelDir(ib.Id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := "OpenVPN CLIENT LIST\nCommon Name,Real Address,Bytes Received,Bytes Sent,Connected Since\n" +
		"alice@example.test,203.0.113.8:50000,10,20,2026-12-22 05:59:00\n" +
		"bob@example.test,203.0.113.9:50001,30,40,2026-12-22 05:59:01\nROUTING TABLE\nEND\n"
	if err := os.WriteFile(filepath.Join(dir, "status.log"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	emails, tags, err := OpenVPNOnline()
	if err != nil {
		t.Fatal(err)
	}
	if len(emails) != 2 || len(tags) != 1 || tags[0] != ib.Tag {
		t.Fatalf("online emails=%v tags=%v", emails, tags)
	}
	seen := map[string]bool{}
	for _, e := range emails {
		seen[e] = true
	}
	if !seen["alice@example.test"] || !seen["bob@example.test"] {
		t.Fatalf("online emails = %v", emails)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [24]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
