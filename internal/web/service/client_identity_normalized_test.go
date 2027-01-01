package service

import (
	"errors"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Identity now comes from the clients table, so settings JSON that drifted from
// it no longer decides who may claim an email (#6252).
func TestAddInboundClientIgnoresStaleSettingsSubIds(t *testing.T) {
	t.Run("stale entry no longer blocks the email", func(t *testing.T) {
		setupBulkDB(t)
		cs := &ClientService{}
		is := &InboundService{}

		target := mkInbound(t, 21101, model.VLESS, `{"clients": []}`)
		// Never synced, so no clients row backs it: pure settings-JSON drift.
		mkInbound(t, 21102, model.VLESS, `{"clients": [{"email": "bob@x", "subId": "s-old", "enable": true}]}`)

		add := []model.Client{{ID: "id-bob", Email: "bob@x", Enable: true, SubID: "s-new"}}
		if _, err := cs.AddInboundClient(is, &model.Inbound{Id: target.Id, Settings: clientsSettings(t, add)}); err != nil {
			t.Fatalf("AddInboundClient rejected by a stale settings entry: %v", err)
		}
		if got := recordSubID(t, "bob@x"); got != "s-new" {
			t.Errorf("stored subId = %q, want %q", got, "s-new")
		}
	})

	t.Run("two drifted subIds no longer lock out the matching one", func(t *testing.T) {
		setupBulkDB(t)
		cs := &ClientService{}
		is := &InboundService{}

		seed := []model.Client{{ID: "id-bob", Email: "bob@x", Enable: true, SubID: "s1"}}
		owner := mkInbound(t, 21103, model.VLESS, clientsSettings(t, seed))
		if err := cs.SyncInbound(nil, owner.Id, seed); err != nil {
			t.Fatalf("seed SyncInbound: %v", err)
		}
		// A second inbound whose JSON disagrees about the subId. The old scan
		// locked the email to "" and then rejected even the correct subId.
		mkInbound(t, 21104, model.VLESS, `{"clients": [{"email": "bob@x", "subId": "s2", "enable": true}]}`)
		target := mkInbound(t, 21105, model.VLESS, `{"clients": []}`)

		add := []model.Client{{ID: "id-bob", Email: "bob@x", Enable: true, SubID: "s1"}}
		if _, err := cs.AddInboundClient(is, &model.Inbound{Id: target.Id, Settings: clientsSettings(t, add)}); err != nil {
			t.Fatalf("AddInboundClient rejected the matching subId: %v", err)
		}
	})
}

// A mismatched subId must still be rejected: the check moved tables, it did not
// get weaker.
func TestAddInboundClientStillRejectsMismatchedSubId(t *testing.T) {
	setupBulkDB(t)
	cs := &ClientService{}
	is := &InboundService{}

	seed := []model.Client{{ID: "id-bob", Email: "bob@x", Enable: true, SubID: "s1"}}
	owner := mkInbound(t, 21111, model.VLESS, clientsSettings(t, seed))
	if err := cs.SyncInbound(nil, owner.Id, seed); err != nil {
		t.Fatalf("seed SyncInbound: %v", err)
	}
	target := mkInbound(t, 21112, model.VLESS, `{"clients": []}`)

	add := []model.Client{{ID: "id-other", Email: "bob@x", Enable: true, SubID: "s-different"}}
	_, err := cs.AddInboundClient(is, &model.Inbound{Id: target.Id, Settings: clientsSettings(t, add)})
	if err == nil {
		t.Fatal("a different subId for a taken email was accepted")
	}
	if !strings.Contains(err.Error(), "Duplicate email") {
		t.Errorf("error = %q, want it to mention Duplicate email", err)
	}
}

// emailsUsedByOtherInbounds keys on lower(email); the clients table stores the
// email as typed under a case-sensitive unique index, so a plain IN would miss.
func TestEmailsUsedByOtherInboundsMatchesCaseInsensitively(t *testing.T) {
	setupBulkDB(t)
	cs := &ClientService{}
	is := &InboundService{}

	seed := []model.Client{{ID: "id-a", Email: "Alice@x", Enable: true, SubID: "s-a"}}
	ibA := mkInbound(t, 21121, model.VLESS, clientsSettings(t, seed))
	ibB := mkInbound(t, 21122, model.VLESS, clientsSettings(t, seed))
	for _, ib := range []*model.Inbound{ibA, ibB} {
		if err := cs.SyncInbound(nil, ib.Id, seed); err != nil {
			t.Fatalf("seed SyncInbound: %v", err)
		}
	}

	shared, err := is.emailsUsedByOtherInbounds(database.GetDB(), []string{"alice@x"}, ibA.Id)
	if err != nil {
		t.Fatalf("emailsUsedByOtherInbounds: %v", err)
	}
	if !shared["alice@x"] {
		t.Error("lower-cased lookup missed a stored mixed-case email")
	}
	used, err := is.emailUsedByOtherInbounds(database.GetDB(), "alice@x", ibA.Id)
	if err != nil {
		t.Fatalf("emailUsedByOtherInbounds: %v", err)
	}
	if !used {
		t.Error("emailUsedByOtherInbounds missed a stored mixed-case email")
	}

	// The traffic row is shared, so removing the client from one inbound keeps it.
	if err := database.GetDB().Create(&xray.ClientTraffic{
		InboundId: ibA.Id, Email: "Alice@x", Enable: true,
	}).Error; err != nil {
		t.Fatalf("seed traffic: %v", err)
	}
	if _, err := cs.DelInboundClientByEmail(is, ibA.Id, "Alice@x", false, false); err != nil {
		t.Fatalf("DelInboundClientByEmail: %v", err)
	}
	var count int64
	if err := database.GetDB().Model(&xray.ClientTraffic{}).Where("email = ?", "Alice@x").Count(&count).Error; err != nil {
		t.Fatalf("count traffic: %v", err)
	}
	if count == 0 {
		t.Error("traffic row purged even though the email is still on another inbound")
	}
}

// Guard, not a reproducer: this passes before the delta too. It pins the one
// delta case that is not obviously safe — the rename the taken-email guard
// refuses, where the old record must still lose this inbound's link.
func TestUpdateInboundClientRenameToTakenEmailDetachesOldLink(t *testing.T) {
	setupBulkDB(t)
	cs := &ClientService{}
	is := &InboundService{}

	const subID = "s-shared"
	oldSeed := []model.Client{{ID: "id-old", Email: "old@x", Enable: true, SubID: subID}}
	newSeed := []model.Client{{ID: "id-new", Email: "new@x", Enable: true, SubID: subID}}
	ibX := mkInbound(t, 21131, model.VLESS, clientsSettings(t, oldSeed))
	ibY := mkInbound(t, 21132, model.VLESS, clientsSettings(t, newSeed))
	if err := cs.SyncInbound(nil, ibX.Id, oldSeed); err != nil {
		t.Fatalf("seed X: %v", err)
	}
	if err := cs.SyncInbound(nil, ibY.Id, newSeed); err != nil {
		t.Fatalf("seed Y: %v", err)
	}

	renamed := []model.Client{{ID: "id-old", Email: "new@x", Enable: true, SubID: subID}}
	if _, err := cs.UpdateInboundClient(is,
		&model.Inbound{Id: ibX.Id, Settings: clientsSettings(t, renamed)}, "old@x"); err != nil {
		t.Fatalf("UpdateInboundClient: %v", err)
	}

	links := linksOf(t, ibX.Id)
	if len(links) != 1 {
		t.Fatalf("inbound X link count = %d, want 1: %v", len(links), links)
	}
	if _, ok := links[recordID(t, "new@x")]; !ok {
		t.Error("inbound X is not linked to the new@x record")
	}
	// The refused rename leaves old@x behind; it must not still claim inbound X.
	if _, ok := links[recordID(t, "old@x")]; ok {
		t.Error("old@x kept its link to inbound X after the rename")
	}
}

func recordSubID(t *testing.T, email string) string {
	t.Helper()
	var rec model.ClientRecord
	if err := database.GetDB().Where("email = ?", email).First(&rec).Error; err != nil {
		t.Fatalf("record %q: %v", email, err)
	}
	return rec.SubID
}

// The stored record must carry the subId the panel generated into the settings
// JSON. Building the membership delta from the pre-stamp request values instead
// of the stamped wire entries silently desyncs the two.
func TestAddInboundClientPersistsTheGeneratedSubId(t *testing.T) {
	setupBulkDB(t)
	cs := &ClientService{}
	is := &InboundService{}

	ib := mkInbound(t, 21141, model.VLESS, `{"clients": []}`)
	add := []model.Client{{ID: "id-nosub", Email: "nosub@x", Enable: true}}
	if _, err := cs.AddInboundClient(is, &model.Inbound{Id: ib.Id, Settings: clientsSettings(t, add)}); err != nil {
		t.Fatalf("AddInboundClient: %v", err)
	}

	stored := recordSubID(t, "nosub@x")
	if stored == "" {
		t.Fatal("client record has no subId; the generated one was not persisted")
	}
	inSettings := settingsSubID(t, ib.Id, "nosub@x")
	if stored != inSettings {
		t.Errorf("record subId = %q but settings JSON says %q: the two representations desynced",
			stored, inSettings)
	}
}

// clients.email is unique but case-sensitive, so an identity check that does not
// fold case lets a second record for the same address be created.
func TestAddInboundClientRejectsCaseVariantOfTakenEmail(t *testing.T) {
	setupBulkDB(t)
	cs := &ClientService{}
	is := &InboundService{}

	seed := []model.Client{{ID: "id-mix", Email: "Bob@x", Enable: true, SubID: "s-mix"}}
	owner := mkInbound(t, 21151, model.VLESS, clientsSettings(t, seed))
	if err := cs.SyncInbound(nil, owner.Id, seed); err != nil {
		t.Fatalf("seed SyncInbound: %v", err)
	}
	target := mkInbound(t, 21152, model.VLESS, `{"clients": []}`)

	add := []model.Client{{ID: "id-other", Email: "bob@x", Enable: true, SubID: "s-other"}}
	_, err := cs.AddInboundClient(is, &model.Inbound{Id: target.Id, Settings: clientsSettings(t, add)})
	if err == nil {
		var count int64
		database.GetDB().Model(&model.ClientRecord{}).
			Where("LOWER(email) = ?", "bob@x").Count(&count)
		t.Fatalf("a case variant of a taken email was accepted; clients now holds %d rows for bob@x", count)
	}
	if !strings.Contains(err.Error(), "Duplicate email") {
		t.Errorf("error = %q, want it to mention Duplicate email", err)
	}
}

func settingsSubID(t *testing.T, inboundId int, email string) string {
	t.Helper()
	var ib model.Inbound
	if err := database.GetDB().First(&ib, inboundId).Error; err != nil {
		t.Fatalf("load inbound: %v", err)
	}
	clients, err := ParseInboundSettingsClients(ib.Settings)
	if err != nil {
		t.Fatalf("parse settings: %v", err)
	}
	for _, c := range clients {
		if c.Email == email {
			return c.SubID
		}
	}
	t.Fatalf("%q not found in settings", email)
	return ""
}

func attachEmailToInbound(t *testing.T, db *gorm.DB, tag, email string) {
	t.Helper()
	id := nodeInboundID(t, db, tag)
	clients, err := (&ClientService{}).ListForInbound(db, id)
	if err != nil {
		t.Fatalf("list clients of %q: %v", tag, err)
	}
	clients = append(clients, model.Client{Email: email, Enable: true})
	if err := (&ClientService{}).SyncInbound(db, id, clients); err != nil {
		t.Fatalf("attach %q to %q: %v", email, tag, err)
	}
}

func countTrafficRows(t *testing.T, db *gorm.DB, email string) int64 {
	t.Helper()
	var rows int64
	if err := db.Model(xray.ClientTraffic{}).Where("email = ?", email).Count(&rows).Error; err != nil {
		t.Fatalf("count rows of %q: %v", email, err)
	}
	return rows
}

// SQLite's LOWER() folds ASCII only, so an email with a non-ASCII capital must
// still be recognised as attached to a sibling inbound.
func TestEmailUsedByOtherInbounds_NonASCIICapital(t *testing.T) {
	db := initTrafficTestDB(t)
	createNodeInbound(t, db, 1, "n1-a", 41001)
	createNodeInbound(t, db, 1, "n1-b", 41002)
	svc := &InboundService{}

	emails := []string{"Ivan", "Иван", "Ömer", "ÉMILE"}
	for _, email := range emails {
		attachEmailToInbound(t, db, "n1-a", email)
		attachEmailToInbound(t, db, "n1-b", email)
	}
	except := nodeInboundID(t, db, "n1-a")

	shared, err := svc.emailsUsedByOtherInbounds(db, emails, except)
	if err != nil {
		t.Fatalf("emailsUsedByOtherInbounds: %v", err)
	}
	for _, email := range emails {
		used, err := svc.emailUsedByOtherInbounds(db, email, except)
		if err != nil {
			t.Fatalf("emailUsedByOtherInbounds(%q): %v", email, err)
		}
		if !used {
			t.Errorf("emailUsedByOtherInbounds(%q) = false, the client is attached to n1-b", email)
		}
		if !shared[strings.ToLower(email)] {
			t.Errorf("emailsUsedByOtherInbounds misses %q, the client is attached to n1-b", email)
		}
	}
}

// The traffic row holds usage, quota and expiry for every inbound of the client:
// a node dropping its inbound must not take it from the panel's own inbound.
func TestNodeInboundSweep_KeepsSharedRowOfNonASCIICapitalEmail(t *testing.T) {
	db := initTrafficTestDB(t)
	own := &model.Inbound{UserId: 1, Tag: "own-in", Enable: true, Port: 41000, Protocol: model.VLESS}
	if err := db.Create(own).Error; err != nil {
		t.Fatalf("create own inbound: %v", err)
	}
	createNodeInbound(t, db, 1, "n1-a", 41001)
	createNodeInbound(t, db, 1, "n1-b", 41002)
	svc := &InboundService{}

	for _, email := range []string{"Ivan", "Иван"} {
		client := model.Client{Email: email, Enable: true, TotalGB: 1 << 30}
		attachEmailToInbound(t, db, "own-in", email)
		attachEmailToInbound(t, db, "n1-a", email)
		if err := svc.AddClientStat(db, nodeInboundID(t, db, "n1-a"), &client); err != nil {
			t.Fatalf("AddClientStat(%q): %v", email, err)
		}
	}

	snap := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{{Tag: "n1-b"}}}
	if _, err := svc.setRemoteTrafficLocked(1, snap, false, false); err != nil {
		t.Fatalf("setRemoteTrafficLocked: %v", err)
	}

	for _, email := range []string{"Ivan", "Иван"} {
		if rows := countTrafficRows(t, db, email); rows != 1 {
			t.Errorf("%q is still attached to own-in but has %d client_traffics rows, want 1", email, rows)
		}
	}
}

// The duplicate-email check folds in Go as well: neither the stored spelling nor
// a case variant of it may be claimed under another subId.
func TestAddInboundClientRejectsTakenNonASCIICapitalEmail(t *testing.T) {
	for _, email := range []string{"Иван", "иван", "ИВАН"} {
		t.Run(email, func(t *testing.T) {
			setupBulkDB(t)
			cs := &ClientService{}
			is := &InboundService{}

			seed := []model.Client{{ID: "id-ivan", Email: "Иван", Enable: true, SubID: "s-ivan"}}
			owner := mkInbound(t, 21161, model.VLESS, clientsSettings(t, seed))
			if err := cs.SyncInbound(nil, owner.Id, seed); err != nil {
				t.Fatalf("seed SyncInbound: %v", err)
			}
			target := mkInbound(t, 21162, model.VLESS, `{"clients": []}`)

			add := []model.Client{{ID: "id-other", Email: email, Enable: true, SubID: "s-other"}}
			_, err := cs.AddInboundClient(is, &model.Inbound{Id: target.Id, Settings: clientsSettings(t, add)})
			if err == nil {
				t.Fatalf("%q was accepted although Иван is taken", email)
			}
			if !strings.Contains(err.Error(), "Duplicate email") {
				t.Errorf("error = %q, want it to mention Duplicate email", err)
			}
		})
	}
}

// Create and BulkCreate look the email up themselves before the shared check runs, so
// they have to fold it the same way: a miss there rewrites the live client's record.
func TestCreateRefusesTakenNonASCIIEmail(t *testing.T) {
	creates := map[string]func(cs *ClientService, item ClientCreatePayload) error{
		"single": func(cs *ClientService, item ClientCreatePayload) error {
			_, err := cs.Create(&InboundService{}, &item)
			return err
		},
		"bulk": func(cs *ClientService, item ClientCreatePayload) error {
			result, _, err := cs.BulkCreate(&InboundService{}, []ClientCreatePayload{item})
			if err == nil && len(result.Skipped) == 1 {
				return errors.New(result.Skipped[0].Reason)
			}
			return err
		},
	}
	for name, create := range creates {
		for _, email := range []string{"Иван", "иван", "ИВАН"} {
			t.Run(name+"/"+email, func(t *testing.T) {
				setupBulkDB(t)
				cs := &ClientService{}
				owner := mkInbound(t, 21171, model.VLESS, `{"clients": []}`)
				target := mkInbound(t, 21172, model.VLESS, `{"clients": []}`)
				live := model.Client{ID: "11111111-1111-4111-8111-111111111111", Email: "Иван", SubID: "s-ivan", Enable: true, TotalGB: 100}
				if _, err := cs.Create(&InboundService{}, &ClientCreatePayload{Client: live, InboundIds: []int{owner.Id}}); err != nil {
					t.Fatalf("create the live client: %v", err)
				}

				err := create(cs, ClientCreatePayload{
					Client:     model.Client{ID: "22222222-2222-4222-8222-222222222222", Email: email, SubID: "s-other", Enable: true, TotalGB: 7},
					InboundIds: []int{target.Id},
				})
				if err == nil || !strings.Contains(err.Error(), "email already in use") {
					t.Errorf("creating %q beside Иван: %v, want email already in use", email, err)
				}
				rec := lookupClientRecord(t, "Иван")
				if rec.UUID != live.ID || rec.SubID != live.SubID || rec.TotalGB != live.TotalGB {
					t.Errorf("the live client became uuid=%s subId=%s total=%d", rec.UUID, rec.SubID, rec.TotalGB)
				}
			})
		}
	}
}

// Every other identity check ignores case, so a rename that only differs in case from
// another client leaves two clients no later write can tell apart.
func TestRenameRefusesCaseVariantOfAnotherClient(t *testing.T) {
	for taken, wanted := range map[string]string{"alice": "ALICE", "Иван": "иван"} {
		t.Run(wanted, func(t *testing.T) {
			setupBulkDB(t)
			for _, rec := range []model.ClientRecord{{Email: taken, SubID: "s-1"}, {Email: "bob", SubID: "s-2"}} {
				if err := database.GetDB().Create(&rec).Error; err != nil {
					t.Fatal(err)
				}
			}
			bob := lookupClientRecord(t, "bob")
			renamed := *bob.ToClient()
			renamed.Email = wanted
			_, err := (&ClientService{}).Update(&InboundService{}, bob.Id, renamed, 0)
			if err == nil || !strings.Contains(err.Error(), "Duplicate email") {
				t.Fatalf("rename bob to %q beside %q: %v, want Duplicate email", wanted, taken, err)
			}
			lookupClientRecord(t, "bob")
		})
	}
}

// The client is not its own duplicate when the case of its name and its subscription change together.
func TestCaseRenameWithNewSubIDIsAccepted(t *testing.T) {
	setupBulkDB(t)
	cs := &ClientService{}
	ib := mkInbound(t, 21173, model.VLESS, `{"clients": []}`)
	if _, err := cs.Create(&InboundService{}, &ClientCreatePayload{
		Client:     model.Client{ID: "11111111-1111-4111-8111-111111111111", Email: "Bob", SubID: "s-old", Enable: true},
		InboundIds: []int{ib.Id},
	}); err != nil {
		t.Fatal(err)
	}
	rec := lookupClientRecord(t, "Bob")
	updated := *rec.ToClient()
	updated.Email, updated.SubID = "bob", "s-new"
	if _, err := cs.Update(&InboundService{}, rec.Id, updated, 0); err != nil {
		t.Fatalf("rename Bob to bob with a new subId: %v", err)
	}
	if got := lookupClientRecord(t, "bob").SubID; got != "s-new" {
		t.Errorf("subId = %q, want s-new", got)
	}
}
