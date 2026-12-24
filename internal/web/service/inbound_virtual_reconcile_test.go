package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/virtualtunnel"
)

func TestRemovalLeavesXraySessionsExcludesOpenVPN(t *testing.T) {
	inbound := &model.Inbound{Protocol: model.OpenVPN, Enable: true}
	if removalLeavesXraySessions(inbound) {
		t.Fatal("OpenVPN sidecar must not request an Xray core restart")
	}
}

func TestApplyTrafficBatchReconcilesOpenVPNWithoutXrayRuntime(t *testing.T) {
	root := t.TempDir()
	dbtest.InitDB(t, filepath.Join(root, "x-ui.db"))
	t.Setenv("XUI_BIN_FOLDER", root)

	inbound := &model.Inbound{
		UserId: 1, Protocol: model.OpenVPN, Enable: true, Tag: "vpn-batch-test", Port: 1194,
		Settings: `{"port":1194,"transport":"udp","ipv4PoolCidr":"10.66.0.0/16"}`,
	}
	if err := database.GetDB().Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	alice := &model.ClientRecord{Email: "alice@example.test", Password: "alice-pass", Enable: true}
	bob := &model.ClientRecord{Email: "bob@example.test", Password: "bob-pass", Enable: true}
	for _, rec := range []*model.ClientRecord{alice, bob} {
		if err := database.GetDB().Create(rec).Error; err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Create(&model.ClientInbound{ClientId: rec.Id, InboundId: inbound.Id}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := virtualtunnel.PrepareInbound(inbound); err != nil {
		t.Fatalf("seed PrepareInbound: %v", err)
	}
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("id = ?", alice.Id).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	batch := newTrafficMutationBatch()
	batch.localPlans = []trafficLocalApplyPlan{{action: trafficRemoveUser, inbound: *inbound, email: alice.Email}}
	if needRestart := (&InboundService{}).applyTrafficMutationBatch(batch); needRestart {
		t.Fatal("OpenVPN client removal requested an Xray restart")
	}
	users, err := os.ReadFile(filepath.Join(root, "virtual-tunnels", "1", "users.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(users), alice.Email) {
		t.Fatalf("disabled OpenVPN client still has credentials: %s", users)
	}
	if !strings.Contains(string(users), "bob@example.test\tbob-pass") {
		t.Fatalf("active OpenVPN client lost credentials: %s", users)
	}
}
