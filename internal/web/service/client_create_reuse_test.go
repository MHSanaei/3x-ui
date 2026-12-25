package service

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func settingsHoldUUID(t *testing.T, inboundSvc *InboundService, inboundId int, uuid string) bool {
	t.Helper()
	ib, err := inboundSvc.GetInbound(inboundId)
	if err != nil {
		t.Fatalf("GetInbound %d: %v", inboundId, err)
	}
	return strings.Contains(ib.Settings, uuid)
}

func TestCreateRepeatKeepsExistingUUID(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	ibA := mkInbound(t, 21001, model.VLESS, `{"clients":[]}`)
	ibB := mkInbound(t, 21002, model.VLESS, `{"clients":[]}`)

	const originalUUID = "aaaaaaaa-1111-2222-3333-444444444444"
	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
		Client:     model.Client{Email: "repeat@x", ID: originalUUID, SubID: "sub-repeat", Enable: true},
		InboundIds: []int{ibA.Id},
	}); err != nil {
		t.Fatalf("first Create: %v", err)
	}
	if rec := lookupClientRecord(t, "repeat@x"); rec.UUID != originalUUID {
		t.Fatalf("record UUID after first Create = %q, want %q", rec.UUID, originalUUID)
	}

	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
		Client:     model.Client{Email: "repeat@x", SubID: "sub-repeat", Enable: true},
		InboundIds: []int{ibB.Id},
	}); err != nil {
		t.Fatalf("repeat Create: %v", err)
	}

	if rec := lookupClientRecord(t, "repeat@x"); rec.UUID != originalUUID {
		t.Fatalf("record UUID after repeat Create = %q, want %q", rec.UUID, originalUUID)
	}
	if !settingsHoldUUID(t, inboundSvc, ibA.Id, originalUUID) {
		t.Fatalf("inbound A settings lost the original UUID")
	}
	if !settingsHoldUUID(t, inboundSvc, ibB.Id, originalUUID) {
		t.Fatalf("inbound B settings did not reuse the original UUID")
	}
}

func TestReaddCreatedAtRulesAcrossCreateAndBulkCreate(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	ibA := mkInbound(t, 21011, model.VLESS, `{"clients":[]}`)
	ibB := mkInbound(t, 21012, model.VLESS, `{"clients":[]}`)
	ibC := mkInbound(t, 21013, model.Trojan, `{"clients":[]}`)
	ibWG := mkInbound(t, 21014, model.WireGuard, `{"clients":[]}`)

	const earlierTs = int64(1700000000000)
	const historicalTs = int64(1600000000000)
	const newerTs = int64(1800000000000)

	// Negative CreatedAt must be rejected by Create, BulkCreate, and AddInboundClient.
	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
		Client:     model.Client{Email: "neg@x", SubID: "sub-neg", Enable: true, CreatedAt: -1},
		InboundIds: []int{ibA.Id},
	}); err == nil {
		t.Fatal("Create accepted negative CreatedAt")
	}
	if res, _, err := svc.BulkCreate(inboundSvc, []ClientCreatePayload{{
		Client:     model.Client{Email: "neg-bulk@x", SubID: "sub-neg-bulk", Enable: true, CreatedAt: -5},
		InboundIds: []int{ibA.Id},
	}}); err != nil || res.Created != 0 || len(res.Skipped) != 1 {
		t.Fatalf("BulkCreate negative CreatedAt = created:%d skipped:%+v err:%v", res.Created, res.Skipped, err)
	}
	if _, err := svc.AddInboundClient(inboundSvc, &model.Inbound{
		Id: ibA.Id, Settings: `{"clients":[{"id":"11111111-1111-1111-1111-111111111111","email":"neg-add@x","enable":true,"created_at":-1}]}`,
	}); err == nil {
		t.Fatal("AddInboundClient accepted negative CreatedAt")
	}

	// Seed client on ibA with known positive earlierTs.
	const origUUID = "bbbbbbbb-1111-2222-3333-444444444444"
	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
		Client:     model.Client{Email: "ReuseCase@x", ID: origUUID, SubID: "sub-ts", Enable: true, CreatedAt: earlierTs},
		InboundIds: []int{ibA.Id},
	}); err != nil {
		t.Fatalf("seed Create: %v", err)
	}

	// Re-add on ibB with omitted CreatedAt and explicit newerTs on ibC: both must reuse earlierTs.
	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
		Client:     model.Client{Email: "reusecase@x", SubID: "sub-ts", Enable: true},
		InboundIds: []int{ibB.Id},
	}); err != nil {
		t.Fatalf("omitted re-add Create: %v", err)
	}
	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
		Client:     model.Client{Email: "reusecase@x", SubID: "sub-ts", Enable: true, CreatedAt: newerTs},
		InboundIds: []int{ibC.Id},
	}); err != nil {
		t.Fatalf("newer re-add Create: %v", err)
	}
	for _, ibID := range []int{ibA.Id, ibB.Id, ibC.Id} {
		c, ok := settingsClient(t, ibID, "ReuseCase@x")
		if !ok || c.CreatedAt != earlierTs {
			t.Fatalf("inbound %d client = (%v, %d), want earlierTs=%d", ibID, ok, c.CreatedAt, earlierTs)
		}
	}

	// Local BulkCreate (non-splice WireGuard) re-add with omitted CreatedAt reuses earlierTs.
	if res, _, err := svc.BulkCreate(inboundSvc, []ClientCreatePayload{{
		Client:     model.Client{Email: "reusecase@x", SubID: "sub-ts", Enable: false},
		InboundIds: []int{ibWG.Id},
	}}); err != nil || res.Created != 1 {
		t.Fatalf("BulkCreate WireGuard re-add: created=%d skipped=%+v err=%v", res.Created, res.Skipped, err)
	}
	if c, ok := settingsClient(t, ibWG.Id, "ReuseCase@x"); !ok || c.CreatedAt != earlierTs || c.Enable {
		t.Fatalf("WireGuard re-add = (%v, createdAt=%d, enable=%t), want earlierTs and disabled", ok, c.CreatedAt, c.Enable)
	}
	if rec := lookupClientRecord(t, "ReuseCase@x"); rec.CreatedAt != earlierTs || rec.UUID != origUUID {
		t.Fatalf("canonical record drifted: createdAt=%d uuid=%q", rec.CreatedAt, rec.UUID)
	}

	// Explicitly earlier historical timestamp lowers CreatedAt as intended.
	ibD := mkInbound(t, 21015, model.VLESS, `{"clients":[]}`)
	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
		Client:     model.Client{Email: "ReuseCase@x", SubID: "sub-ts", Enable: true, CreatedAt: historicalTs},
		InboundIds: []int{ibD.Id},
	}); err != nil {
		t.Fatalf("historical re-add Create: %v", err)
	}
	if c, ok := settingsClient(t, ibD.Id, "ReuseCase@x"); !ok || c.CreatedAt != historicalTs {
		t.Fatalf("historical inbound client = (%v, %d), want %d", ok, c.CreatedAt, historicalTs)
	}
	if rec := lookupClientRecord(t, "ReuseCase@x"); rec.CreatedAt != historicalTs {
		t.Fatalf("canonical record after historical re-add = %d, want %d", rec.CreatedAt, historicalTs)
	}

	// Legacy record with CreatedAt==0 initializes once across all targets in one fan-out.
	legacy := model.ClientRecord{Email: "legacy-zero@x", UUID: "cccccccc-1111-2222-3333-444444444444", SubID: "sub-legacy-zero"}
	if err := database.GetDB().Create(&legacy).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("id = ?", legacy.Id).UpdateColumn("created_at", 0).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
		Client:     model.Client{Email: "legacy-zero@x", SubID: "sub-legacy-zero", Enable: true},
		InboundIds: []int{ibA.Id, ibB.Id},
	}); err != nil {
		t.Fatalf("legacy zero re-add: %v", err)
	}
	cA, okA := settingsClient(t, ibA.Id, "legacy-zero@x")
	cB, okB := settingsClient(t, ibB.Id, "legacy-zero@x")
	recLegacy := lookupClientRecord(t, "legacy-zero@x")
	if !okA || !okB || cA.CreatedAt <= 0 || cA.CreatedAt != cB.CreatedAt || cA.CreatedAt != recLegacy.CreatedAt {
		t.Fatalf("legacy zero fan-out diverged: ibA=%d ibB=%d rec=%d", cA.CreatedAt, cB.CreatedAt, recLegacy.CreatedAt)
	}
}
