package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// makeImportInbound builds an inbound shaped like the import payload: a clients
// JSON blob plus carried-over ClientStats (the exported traffic counters). The
// stats mirror what controller.importInbound feeds AddInbound after zeroing ids.
func makeImportInbound(tag string, port int, settings string, stats []xray.ClientTraffic) *model.Inbound {
	for i := range stats {
		stats[i].Id = 0
		stats[i].Enable = true
	}
	return &model.Inbound{
		UserId:         1,
		Tag:            tag,
		Enable:         true,
		Listen:         "0.0.0.0",
		Port:           port,
		Protocol:       model.VLESS,
		StreamSettings: `{"network":"tcp"}`,
		Settings:       settings,
		ClientStats:    stats,
	}
}

// TestAddInbound_ImportTwoInboundsSharingClients reproduces the panel report:
// importing inbound #1 then inbound #2 when both carry the same clients (same
// email + subId) used to fail with "UNIQUE constraint failed: client_traffics.email".
// The shared email already owns a row from the first import, and the second
// inbound's ClientStats association tried to plain-INSERT it again.
func TestAddInbound_ImportTwoInboundsSharingClients(t *testing.T) {
	setupConflictDB(t)
	svc := &InboundService{}

	// Inbound #1: clients alice (shared) and bob (unique to #1).
	settings1 := `{"clients":[` +
		`{"id":"11111111-1111-1111-1111-111111111111","email":"alice","subId":"s-alice","enable":true},` +
		`{"id":"22222222-2222-2222-2222-222222222222","email":"bob","subId":"s-bob","enable":true}` +
		`],"decryption":"none","encryption":"none"}`
	in1 := makeImportInbound("in-9101-tcp", 9101, settings1, []xray.ClientTraffic{
		{Email: "alice", Up: 100, Down: 200, Total: 1000},
		{Email: "bob", Up: 1, Down: 2, Total: 1000},
	})
	if _, _, err := svc.AddInbound(in1); err != nil {
		t.Fatalf("import inbound #1: %v", err)
	}

	// Inbound #2: clients alice (same email+subId as #1) and carol (unique to #2).
	settings2 := `{"clients":[` +
		`{"id":"11111111-1111-1111-1111-111111111111","email":"alice","subId":"s-alice","enable":true},` +
		`{"id":"33333333-3333-3333-3333-333333333333","email":"carol","subId":"s-carol","enable":true}` +
		`],"decryption":"none","encryption":"none"}`
	in2 := makeImportInbound("in-9102-tcp", 9102, settings2, []xray.ClientTraffic{
		{Email: "alice", Up: 999, Down: 999, Total: 9999}, // would clobber the shared row if inserted
		{Email: "carol", Up: 3, Down: 4, Total: 1000},
	})
	if _, _, err := svc.AddInbound(in2); err != nil {
		t.Fatalf("import inbound #2 (the reported failure): %v", err)
	}

	// One traffic row per distinct email — no duplicate "alice".
	for _, tc := range []struct {
		email string
		want  int64
	}{
		{"alice", 100}, // preserved from import #1, not clobbered by #2's 999
		{"bob", 1},
		{"carol", 3},
	} {
		var rows []xray.ClientTraffic
		if err := database.GetDB().Where("email = ?", tc.email).Find(&rows).Error; err != nil {
			t.Fatalf("query %s: %v", tc.email, err)
		}
		if len(rows) != 1 {
			t.Fatalf("email %q: got %d traffic rows, want exactly 1", tc.email, len(rows))
		}
		if rows[0].Up != tc.want {
			t.Fatalf("email %q: Up = %d, want %d (shared row should keep the first import's counters)", tc.email, rows[0].Up, tc.want)
		}
	}
}

// TestAddInbound_ImportStatsMissingClientStillGetsTrafficRow covers an import
// payload whose clientStats doesn't cover every client in settings (older
// exports / hand-edited JSON): the uncovered client must still end up with a
// traffic row, or it would escape quota and expiry accounting.
func TestAddInbound_ImportStatsMissingClientStillGetsTrafficRow(t *testing.T) {
	setupConflictDB(t)
	svc := &InboundService{}

	settings := `{"clients":[` +
		`{"id":"44444444-4444-4444-4444-444444444444","email":"dave","subId":"s-dave","enable":true,"totalGB":1000},` +
		`{"id":"55555555-5555-5555-5555-555555555555","email":"erin","subId":"s-erin","enable":true,"totalGB":2000}` +
		`],"decryption":"none","encryption":"none"}`
	// Stats cover dave only; erin is missing.
	in := makeImportInbound("in-9103-tcp", 9103, settings, []xray.ClientTraffic{
		{Email: "dave", Up: 7, Down: 8, Total: 1000},
	})
	if _, _, err := svc.AddInbound(in); err != nil {
		t.Fatalf("import inbound: %v", err)
	}

	var dave xray.ClientTraffic
	if err := database.GetDB().Where("email = ?", "dave").First(&dave).Error; err != nil {
		t.Fatalf("dave row: %v", err)
	}
	if dave.Up != 7 {
		t.Fatalf("dave Up = %d, want 7 (imported counters preserved)", dave.Up)
	}

	var erin xray.ClientTraffic
	if err := database.GetDB().Where("email = ?", "erin").First(&erin).Error; err != nil {
		t.Fatalf("erin must still get a traffic row despite missing from clientStats: %v", err)
	}
	if erin.Up != 0 || erin.Down != 0 {
		t.Fatalf("erin counters = %d/%d, want zeroed", erin.Up, erin.Down)
	}
	if erin.Total != 2000 {
		t.Fatalf("erin Total = %d, want 2000 (quota taken from client settings)", erin.Total)
	}
}

// TestAddInbound_ImportForcedEnableSurvivesDisabledSettingsClient covers a
// regression the AddClientStat OnConflict fix (#5958) could otherwise
// introduce: controller.importInbound forces every ClientStats row to
// Enable=true (imports are meant to bring every client back enabled), but
// Settings.clients[].enable is untouched and can still say false for a client
// that was disabled at export time. AddInbound runs the ClientStats loop
// first (plain insert, Enable=true) and then calls AddClientStat once per
// Settings-derived client on the same email — that second call must not let
// the stale, disabled Settings value win over the forced-enabled row.
func TestAddInbound_ImportForcedEnableSurvivesDisabledSettingsClient(t *testing.T) {
	setupConflictDB(t)
	svc := &InboundService{}

	settings := `{"clients":[` +
		`{"id":"66666666-6666-6666-6666-666666666666","email":"frank","subId":"s-frank","enable":false,"totalGB":5000}` +
		`],"decryption":"none","encryption":"none"}`
	// makeImportInbound forces Enable=true on every stats row, matching
	// controller.importInbound's behavior regardless of what's passed here.
	in := makeImportInbound("in-9104-tcp", 9104, settings, []xray.ClientTraffic{
		{Email: "frank", Up: 10, Down: 20, Total: 5000},
	})
	if _, _, err := svc.AddInbound(in); err != nil {
		t.Fatalf("import inbound: %v", err)
	}

	var frank xray.ClientTraffic
	if err := database.GetDB().Where("email = ?", "frank").First(&frank).Error; err != nil {
		t.Fatalf("frank row: %v", err)
	}
	if !frank.Enable {
		t.Fatalf("frank.Enable = false, want true (import must force-enable even though Settings still says disabled)")
	}
}

func TestAddInboundPreservesStampedAndReusedCreatedAt(t *testing.T) {
	setupConflictDB(t)
	svc := &InboundService{}

	// First import omits created_at: Settings JSON and ClientRecord must store the exact same timestamp.
	settings1 := `{"clients":[{"id":"11111111-1111-1111-1111-111111111111","email":"ImportAlice","subId":"s-import-alice","enable":true}],"decryption":"none"}`
	in1, _, err := svc.AddInbound(makeImportInbound("in-9111-tcp", 9111, settings1, nil))
	if err != nil {
		t.Fatalf("import inbound #1: %v", err)
	}
	rec := lookupClientRecord(t, "ImportAlice")
	c1, ok := settingsClient(t, in1.Id, "ImportAlice")
	if !ok || rec.CreatedAt <= 0 || c1.CreatedAt != rec.CreatedAt {
		t.Fatalf("inbound #1 created_at drifted: settings=%d record=%d", c1.CreatedAt, rec.CreatedAt)
	}

	// Lower canonical timestamp to simulate an older existing client, then import inbound #2 omitting created_at.
	const earlierTs = int64(1700000000000)
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("id = ?", rec.Id).UpdateColumn("created_at", earlierTs).Error; err != nil {
		t.Fatal(err)
	}
	settings2 := `{"clients":[{"id":"11111111-1111-1111-1111-111111111111","email":"importalice","subId":"s-import-alice","enable":true}],"decryption":"none"}`
	in2, _, err := svc.AddInbound(makeImportInbound("in-9112-tcp", 9112, settings2, nil))
	if err != nil {
		t.Fatalf("import inbound #2: %v", err)
	}
	c2, ok := settingsClient(t, in2.Id, "ImportAlice")
	if !ok || c2.CreatedAt != earlierTs {
		t.Fatalf("inbound #2 did not reuse existing canonical identity: ok=%t createdAt=%d want=%d", ok, c2.CreatedAt, earlierTs)
	}

	// Explicit earlier historical timestamp on import #3 still lowers canonical CreatedAt.
	const historicalTs = int64(1600000000000)
	settings3 := `{"clients":[{"id":"11111111-1111-1111-1111-111111111111","email":"ImportAlice","subId":"s-import-alice","enable":true,"created_at":1600000000000}],"decryption":"none"}`
	in3, _, err := svc.AddInbound(makeImportInbound("in-9113-tcp", 9113, settings3, nil))
	if err != nil {
		t.Fatalf("import inbound #3: %v", err)
	}
	c3, ok := settingsClient(t, in3.Id, "ImportAlice")
	recAfter := lookupClientRecord(t, "ImportAlice")
	if !ok || c3.CreatedAt != historicalTs || recAfter.CreatedAt != historicalTs {
		t.Fatalf("historical import failed: settings=%d record=%d want=%d", c3.CreatedAt, recAfter.CreatedAt, historicalTs)
	}
}

func TestAddInboundCaseVariantImportPreservesStatsAndRejectsConflicts(t *testing.T) {
	setupConflictDB(t)
	svc := &InboundService{}

	// 1. Seed canonical ImportAlice on inbound #1 with authoritative counters and lifecycle.
	const earlierTs = int64(1700000000000)
	settings1 := `{"clients":[{"id":"11111111-1111-1111-1111-111111111111","email":"ImportAlice","subId":"s-import-case","enable":true,"totalGB":1000,"expiryTime":123456,"reset":7,"resetDay":15,"resetMax":3,"created_at":1700000000000}],"decryption":"none"}`
	in1, _, err := svc.AddInbound(makeImportInbound("in-9121-tcp", 9121, settings1, []xray.ClientTraffic{
		{Email: "ImportAlice", Up: 100, Down: 200, Total: 1000, ExpiryTime: 123456, Reset: 7, ResetDay: 15, ResetMax: 3},
	}))
	if err != nil {
		t.Fatalf("import inbound #1: %v", err)
	}

	// 2. Import inbound #2 with lowercase email, differing Settings lifecycle, and carried-over stats.
	settings2 := `{"clients":[{"id":"11111111-1111-1111-1111-111111111111","email":"importalice","subId":"s-import-case","enable":false,"totalGB":0,"expiryTime":0,"reset":0}],"decryption":"none"}`
	in2, _, err := svc.AddInbound(makeImportInbound("in-9122-tcp", 9122, settings2, []xray.ClientTraffic{
		{Email: "importalice", Up: 999, Down: 999, Total: 9999, ExpiryTime: 999999, Reset: 99},
	}))
	if err != nil {
		t.Fatalf("import inbound #2 case-variant: %v", err)
	}

	// Verify exactly one canonical traffic row exists (no lowercase orphan) and keeps original lifecycle/counters.
	var trafficRows []xray.ClientTraffic
	if err := database.GetDB().Where("LOWER(email) = ?", "importalice").Find(&trafficRows).Error; err != nil {
		t.Fatal(err)
	}
	if len(trafficRows) != 1 {
		t.Fatalf("traffic rows for importalice = %d (%+v), want exactly 1 canonical row", len(trafficRows), trafficRows)
	}
	row := trafficRows[0]
	if row.Email != "ImportAlice" || row.InboundId != in1.Id || row.Up != 100 || row.Down != 200 ||
		row.Total != 1000 || row.ExpiryTime != 123456 || !row.Enable || row.Reset != 7 || row.ResetDay != 15 || row.ResetMax != 3 {
		t.Fatalf("canonical traffic row corrupted: %+v", row)
	}
	if c2, ok := settingsClient(t, in2.Id, "ImportAlice"); !ok || c2.Email != "ImportAlice" || c2.CreatedAt != earlierTs {
		t.Fatalf("inbound #2 client = (%+v, ok=%t), want canonical ImportAlice @ %d", c2, ok, earlierTs)
	}
	var linkCount int64
	if err := database.GetDB().Model(&model.ClientInbound{}).
		Where("client_id = ? AND inbound_id IN ?", lookupClientRecord(t, "ImportAlice").Id, []int{in1.Id, in2.Id}).
		Count(&linkCount).Error; err != nil || linkCount != 2 {
		t.Fatalf("ImportAlice memberships = %d (err=%v), want 2", linkCount, err)
	}

	// 3. Case-variant import with MISSING stats still populates canonical traffic without creating an orphan.
	settingsMissing1 := `{"clients":[{"id":"22222222-2222-2222-2222-222222222222","email":"MissingCase","subId":"s-missing-case","enable":true,"totalGB":2500,"created_at":1700000000000}],"decryption":"none"}`
	if _, _, err := svc.AddInbound(makeImportInbound("in-9123-tcp", 9123, settingsMissing1, nil)); err != nil {
		t.Fatalf("seed missing-case inbound: %v", err)
	}
	if err := database.GetDB().Where("email = ?", "MissingCase").Delete(&xray.ClientTraffic{}).Error; err != nil {
		t.Fatal(err)
	}
	settingsMissing2 := `{"clients":[{"id":"22222222-2222-2222-2222-222222222222","email":"missingcase","subId":"s-missing-case","enable":true,"totalGB":3500}],"decryption":"none"}`
	if _, _, err := svc.AddInbound(makeImportInbound("in-9124-tcp", 9124, settingsMissing2, nil)); err != nil {
		t.Fatalf("import missing-case inbound #2: %v", err)
	}
	var missingRows []xray.ClientTraffic
	if err := database.GetDB().Where("LOWER(email) = ?", "missingcase").Find(&missingRows).Error; err != nil {
		t.Fatal(err)
	}
	if len(missingRows) != 1 || missingRows[0].Email != "MissingCase" || missingRows[0].Total != 3500 {
		t.Fatalf("missing-stats case variant rows = %+v, want 1 canonical row with total=3500", missingRows)
	}

	// 4. Ambiguous case collisions must roll back atomically without creating inbound, stats, or links.
	countState := func() (inbounds, traffics, links int64) {
		database.GetDB().Model(&model.Inbound{}).Count(&inbounds)
		database.GetDB().Model(&xray.ClientTraffic{}).Count(&traffics)
		database.GetDB().Model(&model.ClientInbound{}).Count(&links)
		return
	}
	inBefore, trBefore, lkBefore := countState()
	for _, tc := range []struct {
		name     string
		port     int
		settings string
		stats    []xray.ClientTraffic
	}{
		{
			name:     "stats_both_case_variants",
			port:     9125,
			settings: settings2,
			stats: []xray.ClientTraffic{
				{Email: "importalice", Up: 1, Down: 1},
				{Email: "ImportAlice", Up: 2, Down: 2},
			},
		},
		{
			name:     "stats_third_case_variant",
			port:     9126,
			settings: settings2,
			stats:    []xray.ClientTraffic{{Email: "IMPORTALICE", Up: 5, Down: 5}},
		},
		{
			name: "settings_conflicting_case_variants",
			port: 9127,
			settings: `{"clients":[` +
				`{"id":"11111111-1111-1111-1111-111111111111","email":"importalice","subId":"s-import-case","enable":true},` +
				`{"id":"11111111-1111-1111-1111-111111111111","email":"ImportAlice","subId":"s-import-case","enable":true}` +
				`],"decryption":"none"}`,
			stats: []xray.ClientTraffic{{Email: "importalice", Up: 1, Down: 1}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := svc.AddInbound(makeImportInbound("in-conflict-"+tc.name, tc.port, tc.settings, tc.stats)); err == nil {
				t.Fatalf("%s unexpectedly succeeded", tc.name)
			}
			inAfter, trAfter, lkAfter := countState()
			if inAfter != inBefore || trAfter != trBefore || lkAfter != lkBefore {
				t.Fatalf("%s did not roll back atomically: before=(%d,%d,%d) after=(%d,%d,%d)",
					tc.name, inBefore, trBefore, lkBefore, inAfter, trAfter, lkAfter)
			}
		})
	}

	// 5. Transactional revalidation rejects stale preflight (recreated SubID) and ambiguous DB identities.
	if err := database.GetDB().Model(&model.ClientRecord{}).
		Where("email = ?", "ImportAlice").Update("sub_id", "s-recreated-new").Error; err != nil {
		t.Fatal(err)
	}
	staleClients := []model.Client{{Email: "importalice", SubID: "s-import-case", Enable: true}}
	if _, _, _, err := normalizeImportedInboundClientsTx(database.GetDB(), staleClients, []int64{0}, 1750000000000); err == nil || !strings.Contains(err.Error(), "Duplicate email") {
		t.Fatalf("normalizeImportedInboundClientsTx stale SubID err = %v, want Duplicate email", err)
	}
	var staleWire []any
	if err := json.Unmarshal([]byte(`[{"email":"importalice","subId":"s-import-case","enable":true}]`), &staleWire); err != nil {
		t.Fatal(err)
	}
	if _, err := normalizeReusedInboundAddClientsTx(database.GetDB(), staleClients, staleWire, staleClients, []int64{0}, 1750000000000); err == nil || !strings.Contains(err.Error(), "Duplicate email") {
		t.Fatalf("normalizeReusedInboundAddClientsTx stale SubID err = %v, want Duplicate email", err)
	}
	if dup := checkEmailsExistAgainstIdentities(
		[]model.Client{{Email: "importalice", SubID: "s-recreated-new"}},
		map[string]existingClientIdentity{"importalice": {Email: "ImportAlice", SubID: "s-recreated-new", Ambiguous: true}},
		"",
	); dup == "" {
		t.Fatal("checkEmailsExistAgainstIdentities accepted ambiguous identity map entry")
	}
}

func TestLoadExistingClientIdentitiesStickyAmbiguityAcrossChunks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		first  model.ClientRecord
		second model.ClientRecord
	}{
		{
			name:   "upper_then_lower",
			first:  model.ClientRecord{Email: "ÉCase", UUID: "aaaaaaaa-1111-2222-3333-444444444441", SubID: "sub-a", CreatedAt: 1000},
			second: model.ClientRecord{Email: "écase", UUID: "aaaaaaaa-1111-2222-3333-444444444442", SubID: "sub-b", CreatedAt: 2000},
		},
		{
			name:   "lower_then_upper",
			first:  model.ClientRecord{Email: "écase", UUID: "aaaaaaaa-1111-2222-3333-444444444442", SubID: "sub-b", CreatedAt: 2000},
			second: model.ClientRecord{Email: "ÉCase", UUID: "aaaaaaaa-1111-2222-3333-444444444441", SubID: "sub-a", CreatedAt: 1000},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			db := database.GetDB()
			single := model.ClientRecord{Email: "ÖSingle", UUID: "aaaaaaaa-1111-2222-3333-444444444443", SubID: "sub-single", CreatedAt: 3000}
			for _, rec := range []model.ClientRecord{tc.first, tc.second, single} {
				if err := db.Create(&rec).Error; err != nil {
					t.Fatalf("seed %q: %v", rec.Email, err)
				}
			}

			// Build sqlInChunk-2 ASCII padding emails before "ÉCase" so caseVariants("ÉCase")
			// splits across chunks: chunk 1 gets ["écase","ÉCase"] (both rows), and chunk 2
			// gets ["ÉCASE","Écase"] (returning ÉCase a second time via SQLite LOWER).
			clients := make([]model.Client, 0, sqlInChunk)
			for i := range sqlInChunk - 2 {
				clients = append(clients, model.Client{Email: fmt.Sprintf("pad-%03d@example.test", i)})
			}
			clients = append(clients, model.Client{Email: "ÉCase", SubID: "sub-a"})

			identities, err := loadExistingClientIdentities(db, clients)
			if err != nil {
				t.Fatalf("loadExistingClientIdentities: %v", err)
			}
			ambig, ok := identities[strings.ToLower("ÉCase")]
			if !ok || !ambig.Ambiguous {
				t.Fatalf("identities[écase] = (%+v, ok=%t), want Ambiguous=true across chunk boundary", ambig, ok)
			}

			// Single Unicode row matched in two chunks must remain non-ambiguous.
			singleClients := make([]model.Client, 0, sqlInChunk)
			for i := range sqlInChunk - 2 {
				singleClients = append(singleClients, model.Client{Email: fmt.Sprintf("spad-%03d@example.test", i)})
			}
			singleClients = append(singleClients, model.Client{Email: "ÖSingle", SubID: "sub-single"})
			singleIDs, err := loadExistingClientIdentities(db, singleClients)
			if err != nil {
				t.Fatalf("loadExistingClientIdentities(single): %v", err)
			}
			nonAmbig, ok := singleIDs[strings.ToLower("ÖSingle")]
			if !ok || nonAmbig.Ambiguous || nonAmbig.Email != "ÖSingle" {
				t.Fatalf("identities[ösingle] = (%+v, ok=%t), want single non-ambiguous ÖSingle", nonAmbig, ok)
			}

			// Both AddInbound (import) and AddInboundClient (slow-add) must refuse ambiguous rows before write.
			inboundSvc := &InboundService{}
			clientSvc := &ClientService{}
			targetIb := mkInbound(t, 9201, model.VLESS, `{"clients":[]}`)
			var inboundsBefore, trafficsBefore int64
			db.Model(&model.Inbound{}).Count(&inboundsBefore)
			db.Model(&xray.ClientTraffic{}).Count(&trafficsBefore)

			importClients := make([]model.Client, 0, sqlInChunk)
			for i := range sqlInChunk - 2 {
				importClients = append(importClients, model.Client{
					ID: fmt.Sprintf("11111111-1111-2222-3333-%012d", i+1), Email: fmt.Sprintf("imp-%03d@example.test", i),
					SubID: fmt.Sprintf("sub-imp-%03d", i), Enable: true,
				})
			}
			importClients = append(importClients, model.Client{
				ID: tc.first.UUID, Email: "ÉCase", SubID: tc.first.SubID, Enable: true,
			})
			clientsJSON, err := json.Marshal(importClients)
			if err != nil {
				t.Fatal(err)
			}
			rawImport := `{"clients":` + string(clientsJSON) + `,"decryption":"none"}`
			if _, _, err := inboundSvc.AddInbound(makeImportInbound("in-ambig-chunk", 9202, rawImport, []xray.ClientTraffic{
				{Email: "ÉCase", Up: 10, Down: 20},
			})); err == nil || !strings.Contains(err.Error(), "Duplicate email") {
				t.Fatalf("AddInbound ambiguous chunk err = %v, want Duplicate email", err)
			}
			if _, err := clientSvc.AddInboundClient(inboundSvc, &model.Inbound{Id: targetIb.Id, Settings: rawImport}); err == nil || !strings.Contains(err.Error(), "Duplicate email") {
				t.Fatalf("AddInboundClient ambiguous chunk err = %v, want Duplicate email", err)
			}

			var inboundsAfter, trafficsAfter int64
			db.Model(&model.Inbound{}).Count(&inboundsAfter)
			db.Model(&xray.ClientTraffic{}).Count(&trafficsAfter)
			if inboundsAfter != inboundsBefore || trafficsAfter != trafficsBefore {
				t.Fatalf("ambiguous rejection mutated DB: inbounds %d->%d traffics %d->%d",
					inboundsBefore, inboundsAfter, trafficsBefore, trafficsAfter)
			}
			for _, orig := range []model.ClientRecord{tc.first, tc.second} {
				var cur model.ClientRecord
				if err := db.Where("email = ?", orig.Email).First(&cur).Error; err != nil || cur.SubID != orig.SubID || cur.CreatedAt != orig.CreatedAt {
					t.Fatalf("canonical row %q mutated: got=%+v err=%v", orig.Email, cur, err)
				}
			}
		})
	}
}
