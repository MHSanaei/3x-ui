package service

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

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

	// Future positive canonical timestamp (ahead of local wall clock) must be preserved
	// on omitted Create, BulkCreate (splice & non-splice), and slow add without lowering.
	futureTs := time.Now().Add(24 * time.Hour).UnixMilli()
	const futureEmail = "FutureAhead@x"
	const futureSub = "sub-future-ahead"
	const futureUUID = "eeeeeeee-1111-2222-3333-444444444444"
	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
		Client:     model.Client{Email: futureEmail, ID: futureUUID, SubID: futureSub, Enable: true, CreatedAt: futureTs},
		InboundIds: []int{ibA.Id},
	}); err != nil {
		t.Fatalf("seed future Create: %v", err)
	}
	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
		Client:     model.Client{Email: strings.ToLower(futureEmail), SubID: futureSub, Enable: true},
		InboundIds: []int{ibB.Id},
	}); err != nil {
		t.Fatalf("omitted Create against futureTs: %v", err)
	}
	if res, _, err := svc.BulkCreate(inboundSvc, []ClientCreatePayload{{
		Client:     model.Client{Email: strings.ToLower(futureEmail), SubID: futureSub, Enable: true},
		InboundIds: []int{ibC.Id, ibWG.Id},
	}}); err != nil || res.Created != 1 {
		t.Fatalf("omitted BulkCreate (splice+non-splice) against futureTs: created=%d skipped=%+v err=%v", res.Created, res.Skipped, err)
	}
	// Simulate concurrent preflight race: Settings carries preflight-defaulted now while rawCreated=0.
	ibSlow := mkInbound(t, 21016, model.VLESS, `{"clients":[]}`)
	preflightNow := time.Now().UnixMilli()
	if _, err := svc.addInboundClientWithCreated(inboundSvc, &model.Inbound{
		Id:       ibSlow.Id,
		Settings: clientsSettings(t, []model.Client{{ID: futureUUID, Email: strings.ToLower(futureEmail), SubID: futureSub, Enable: true, CreatedAt: preflightNow}}),
	}, false, nil, nil, []int64{0}, preflightNow); err != nil {
		t.Fatalf("slow-add with omitted rawCreated against futureTs: %v", err)
	}
	for _, ibID := range []int{ibA.Id, ibB.Id, ibC.Id, ibWG.Id, ibSlow.Id} {
		c, ok := settingsClient(t, ibID, futureEmail)
		if !ok || c.CreatedAt != futureTs || c.Email != futureEmail {
			t.Fatalf("inbound %d futureTs client = (%q, %d, ok=%t), want (%q, %d)", ibID, c.Email, c.CreatedAt, ok, futureEmail, futureTs)
		}
	}
	if rec := lookupClientRecord(t, futureEmail); rec.CreatedAt != futureTs {
		t.Fatalf("futureTs canonical record lowered to %d, want %d", rec.CreatedAt, futureTs)
	}

	// Explicit earlier positive timestamp against futureTs still lowers as intended.
	ibExplicit := mkInbound(t, 21017, model.VLESS, `{"clients":[]}`)
	explicitEarlier := time.Now().Add(-1 * time.Hour).UnixMilli()
	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
		Client:     model.Client{Email: futureEmail, SubID: futureSub, Enable: true, CreatedAt: explicitEarlier},
		InboundIds: []int{ibExplicit.Id},
	}); err != nil {
		t.Fatalf("explicit earlier Create against futureTs: %v", err)
	}
	if c, ok := settingsClient(t, ibExplicit.Id, futureEmail); !ok || c.CreatedAt != explicitEarlier {
		t.Fatalf("explicit earlier client = (%v, %d), want %d", ok, c.CreatedAt, explicitEarlier)
	}
	if rec := lookupClientRecord(t, futureEmail); rec.CreatedAt != explicitEarlier {
		t.Fatalf("canonical record after explicit earlier = %d, want %d", rec.CreatedAt, explicitEarlier)
	}
}

func TestNegativeCreatedAtLegacyCompatibilityAndFailClosedIdentity(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}
	inboundSvc := &InboundService{}

	// Helper must never convert a negative historical timestamp into a valid positive timestamp.
	if got := reuseExistingClientCreatedAt(1700000000000, -5); got != -5 {
		t.Fatalf("reuseExistingClientCreatedAt(positive, -5) = %d, want -5", got)
	}

	const negTs = int64(-12345)
	const negEmail = "legacy-neg@x"
	const negSub = "sub-legacy-neg"
	const negUUID = "dddddddd-1111-2222-3333-444444444444"

	ibLocal := mkInbound(t, 21021, model.VLESS, `{"clients":[]}`)
	ibReceiver := mkInbound(t, 21022, model.VLESS, `{"clients":[]}`)

	// Existing negative CreatedAt client must still allow creation, toggling, and updates.
	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
		Client:     model.Client{Email: negEmail, ID: negUUID, SubID: negSub, Enable: true, CreatedAt: negTs},
		InboundIds: []int{ibLocal.Id},
	}); err != nil {
		t.Fatalf("Create negative historical CreatedAt: %v", err)
	}
	rec := lookupClientRecord(t, negEmail)
	if rec.CreatedAt != negTs {
		t.Fatalf("stored CreatedAt = %d, want %d", rec.CreatedAt, negTs)
	}
	if rec.ClientDeleteIdentity() != "" {
		t.Fatalf("negative CreatedAt produced non-empty delete identity %q, want fail-closed empty", rec.ClientDeleteIdentity())
	}

	// Toggle enable and update quota/expiry by email (UpdateByEmailJSON -> updateInboundClient).
	if _, err := svc.UpdateByEmailJSON(inboundSvc, negEmail, []byte(`{"enable":false,"totalGB":5000,"expiryTime":1900000000000}`)); err != nil {
		t.Fatalf("UpdateByEmailJSON on negative CreatedAt client: %v", err)
	}
	// Direct UpdateInboundClient with stored negative created_at must also succeed.
	if _, err := svc.UpdateInboundClient(inboundSvc, &model.Inbound{
		Id:       ibLocal.Id,
		Settings: `{"clients":[{"id":"` + negUUID + `","email":"` + negEmail + `","subId":"` + negSub + `","enable":true,"totalGB":6000,"created_at":-12345}]}`,
	}, negEmail); err != nil {
		t.Fatalf("UpdateInboundClient on negative CreatedAt client: %v", err)
	}
	if updated, ok := settingsClient(t, ibLocal.Id, negEmail); !ok || !updated.Enable || updated.TotalGB != 6000 || updated.CreatedAt != negTs {
		t.Fatalf("updated negative client = (%+v, ok=%t), want enable=true total=6000 createdAt=%d", updated, ok, negTs)
	}
	if recAfter := lookupClientRecord(t, negEmail); recAfter.CreatedAt != negTs || recAfter.ClientDeleteIdentity() != "" {
		t.Fatalf("record after update = (createdAt=%d, identity=%q), want (%d, empty)", recAfter.CreatedAt, recAfter.ClientDeleteIdentity(), negTs)
	}

	// Master push (FromNodeSync) for a negative CreatedAt client must succeed on receiver and stay fail-closed.
	receiverSvc := &ClientService{FromNodeSync: true}
	if _, err := receiverSvc.CreateWithContext(t.Context(), inboundSvc, &ClientCreatePayload{
		Client:     model.Client{Email: negEmail, ID: negUUID, SubID: negSub, Enable: true, CreatedAt: negTs},
		InboundIds: []int{ibReceiver.Id},
	}); err != nil {
		t.Fatalf("FromNodeSync CreateWithContext negative CreatedAt: %v", err)
	}
	if cRecv, ok := settingsClient(t, ibReceiver.Id, negEmail); !ok || cRecv.CreatedAt != negTs {
		t.Fatalf("receiver settings negative client = (%+v, ok=%t), want createdAt=%d", cRecv, ok, negTs)
	}
	if recRecv := lookupClientRecord(t, negEmail); recRecv.CreatedAt != negTs || recRecv.ClientDeleteIdentity() != "" {
		t.Fatalf("receiver record = (createdAt=%d, identity=%q), want fail-closed", recRecv.CreatedAt, recRecv.ClientDeleteIdentity())
	}
}

// Links its owner already holds stop working when a client that is added again changes credentials.
func TestReaddKeepsTheCredentialsOfTheClient(t *testing.T) {
	const email, subID = "again@x", "sub-again"
	stored := model.Client{Email: email, SubID: subID, Enable: true, ID: "aaaaaaaa-1111-2222-3333-444444444444", Password: "stored-password", Auth: "stored-auth"}
	sent := model.Client{Email: email, SubID: subID, Enable: true, ID: "bbbbbbbb-1111-2222-3333-444444444444", Password: "sent-password", Auth: "sent-auth"}
	adds := map[string]func(targets []int) error{
		"create": func(targets []int) error {
			_, err := (&ClientService{}).Create(&InboundService{}, &ClientCreatePayload{Client: sent, InboundIds: targets})
			return err
		},
		"bulk create": func(targets []int) error {
			res, _, err := (&ClientService{}).BulkCreate(&InboundService{}, []ClientCreatePayload{{Client: sent, InboundIds: targets}})
			if err == nil && res.Created != 1 {
				err = fmt.Errorf("result %+v", res)
			}
			return err
		},
	}
	for name, add := range adds {
		for _, withNode := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s node=%t", name, withNode), func(t *testing.T) {
				setupBulkDB(t)
				first := mkInbound(t, 21021, model.VLESS, `{"clients":[]}`)
				if _, err := (&ClientService{}).Create(&InboundService{}, &ClientCreatePayload{Client: stored, InboundIds: []int{first.Id}}); err != nil {
					t.Fatal(err)
				}
				targets := []int{
					mkInbound(t, 21022, model.VLESS, `{"clients":[]}`).Id,
					mkInbound(t, 21023, model.Trojan, `{"clients":[]}`).Id,
					mkInbound(t, 21024, model.Hysteria, `{"clients":[]}`).Id,
				}
				if withNode {
					targets = append(targets, mkNodeInbound(t, 21025, model.VLESS, `{"clients":[]}`).Id)
				}
				if err := add(targets); err != nil {
					t.Fatal(err)
				}
				for _, id := range targets {
					c := inboundClientByEmail(t, id, email)
					if c.ID != stored.ID || c.Password != stored.Password || c.Auth != stored.Auth {
						t.Errorf("inbound %d has %s / %s / %s, want the stored credentials", id, c.ID, c.Password, c.Auth)
					}
				}
				if rec := lookupClientRecord(t, email); rec.UUID != stored.ID || rec.Password != stored.Password || rec.Auth != stored.Auth {
					t.Errorf("record has %s / %s / %s, want the stored credentials", rec.UUID, rec.Password, rec.Auth)
				}
			})
		}
	}

	t.Run("a stored password the cipher cannot use", func(t *testing.T) {
		setupBulkDB(t)
		first := mkInbound(t, 21026, model.VLESS, `{"clients":[]}`)
		if _, err := (&ClientService{}).Create(&InboundService{}, &ClientCreatePayload{Client: stored, InboundIds: []int{first.Id}}); err != nil {
			t.Fatal(err)
		}
		const method = "2022-blake3-aes-128-gcm"
		ss := mkInbound(t, 21027, model.Shadowsocks, fmt.Sprintf(`{"method":%q,"password":%q,"clients":[]}`, method, randomShadowsocksClientKey(method)))
		keyed := sent
		keyed.Password = randomShadowsocksClientKey(method)
		if _, err := (&ClientService{}).Create(&InboundService{}, &ClientCreatePayload{Client: keyed, InboundIds: []int{ss.Id}}); err != nil {
			t.Fatal(err)
		}
		if got := inboundClientByEmail(t, ss.Id, email).Password; got != keyed.Password {
			t.Fatalf("password = %q, want the key that was sent", got)
		}
	})
}

// A client that is added again is one client: what the request leaves out stays, and what it sends counts on
// the inbounds the client already had too.
func TestReaddKeepsWhatItOmitsAndSpreadsWhatItSends(t *testing.T) {
	const email, subID = "again@x", "sub-again"
	stored := model.Client{
		Email: email, SubID: subID, Enable: true, ID: "aaaaaaaa-1111-2222-3333-444444444444", Flow: "xtls-rprx-vision",
		TotalGB: 5000, ExpiryTime: 1900000000000, LimitIP: 2, TgID: 77, Comment: "note", Group: "vip",
		ResetDay: 9, ResetMax: 4, TrafficReset: "weekly", TrafficResetDay: 1,
	}
	requests := map[string]struct {
		fields string
		want   func(*model.Client)
		hwid   int
	}{
		"nothing but the identity": {"", func(*model.Client) {}, 3},
		"new limits": {
			`,"enable":false,"totalGB":9000,"comment":"","limitHwid":1`,
			func(c *model.Client) { c.Enable, c.TotalGB, c.Comment = false, 9000, "" }, 1,
		},
	}
	adds := map[string]func(payload ClientCreatePayload) error{
		"create": func(payload ClientCreatePayload) error {
			_, err := (&ClientService{}).Create(&InboundService{}, &payload)
			return err
		},
		"bulk create": func(payload ClientCreatePayload) error {
			res, _, err := (&ClientService{}).BulkCreate(&InboundService{}, []ClientCreatePayload{payload})
			if err == nil && res.Created != 1 {
				err = fmt.Errorf("result %+v", res)
			}
			return err
		},
	}
	type shared struct {
		Enable                             bool
		TotalGB, ExpiryTime, TgID          int64
		LimitIP, ResetDay, ResetMax        int
		Comment, Group, Cycle, Flow, VLESS string
	}
	sharedOf := func(c model.Client) shared {
		return shared{c.Enable, c.TotalGB, c.ExpiryTime, c.TgID, c.LimitIP, c.ResetDay, c.ResetMax, c.Comment, c.Group, c.TrafficReset, c.Flow, c.ID}
	}
	for request, tc := range requests {
		for add, run := range adds {
			for _, target := range []string{"local", "tunnel", "node"} {
				t.Run(request+"/"+add+"/"+target, func(t *testing.T) {
					setupBulkDB(t)
					core := &recordingBatchRuntime{}
					useTestRuntimeManager(t).SetLocalRuntimeOverride(core)
					reality := `{"network":"tcp","security":"reality"}`
					first, second := mkInbound(t, 21031, model.VLESS, `{"clients":[],"decryption":"none"}`), mkInbound(t, 21032, model.VLESS, `{"clients":[],"decryption":"none"}`)
					if err := database.GetDB().Model(&model.Inbound{}).Where("id IN ?", []int{first.Id, second.Id}).Update("stream_settings", reality).Error; err != nil {
						t.Fatal(err)
					}
					if _, err := (&ClientService{}).Create(&InboundService{}, &ClientCreatePayload{Client: stored, InboundIds: []int{first.Id}, LimitHwid: 3}); err != nil {
						t.Fatal(err)
					}
					targets := []int{second.Id}
					switch target {
					case "tunnel":
						targets = append(targets, mkInbound(t, 21033, model.WireGuard, `{"clients":[]}`).Id)
					case "node":
						targets = append(targets, mkNodeInbound(t, 21034, model.Trojan, `{"clients":[]}`).Id)
					}
					ids, err := json.Marshal(targets)
					if err != nil {
						t.Fatal(err)
					}
					var payload ClientCreatePayload
					body := fmt.Sprintf(`{"client":{"email":%q,"subId":%q%s},"inboundIds":%s}`, email, subID, tc.fields, ids)
					if err := json.Unmarshal([]byte(body), &payload); err != nil {
						t.Fatal(err)
					}
					if err := run(payload); err != nil {
						t.Fatal(err)
					}

					want := stored
					tc.want(&want)
					for _, id := range []int{first.Id, second.Id} {
						if got := sharedOf(inboundClientByEmail(t, id, email)); got != sharedOf(want) {
							t.Errorf("inbound %d has %+v, want %+v", id, got, sharedOf(want))
						}
					}
					rec := lookupClientRecord(t, email)
					if got := sharedOf(*rec.ToClient()); got != sharedOf(want) {
						t.Errorf("record has %+v, want %+v", got, sharedOf(want))
					}
					if rec.LimitHwid != tc.hwid {
						t.Errorf("device limit = %d, want %d", rec.LimitHwid, tc.hwid)
					}
					if row := trafficOf(t, email); row.Enable != want.Enable || row.Total != want.TotalGB || row.ExpiryTime != want.ExpiryTime || row.ResetDay != want.ResetDay {
						t.Errorf("usage row = %+v, want the limits of %+v", row, sharedOf(want))
					}
					if removed := slices.Contains(core.removedEmails, email); removed != !want.Enable {
						t.Errorf("taken out of the running core = %t, want %t", removed, !want.Enable)
					}
				})
			}
		}
	}
}
