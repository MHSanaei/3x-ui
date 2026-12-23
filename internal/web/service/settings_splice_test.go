package service

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
)

func assertJSONEqual(t *testing.T, got, want string) {
	t.Helper()
	var gv, wv any
	if err := json.Unmarshal([]byte(got), &gv); err != nil {
		t.Fatalf("unmarshal got: %v\nraw: %s", err, got)
	}
	if err := json.Unmarshal([]byte(want), &wv); err != nil {
		t.Fatalf("unmarshal want: %v\nraw: %s", err, want)
	}
	if !reflect.DeepEqual(gv, wv) {
		t.Fatalf("JSON mismatch:\ngot:  %s\nwant: %s", got, want)
	}
}

func TestFastSettingsIndexSpliceRoundTrip(t *testing.T) {
	seed := `{
  "decryption": "none",
  "testseed": [1, 2, 3],
  "clients": [
    {"email": "alpha@example.com", "id": "u-1", "enable": true, "flow": "xtls-rprx-vision", "comment": "quote\"and\\slash"},
    {"email": "beta@example.com", "id": "u-2", "enable": false, "flow": ""}
  ]
}`
	idx, ok := parseFastSettingsIndex(seed)
	if !ok || !idx.canSplice() {
		t.Fatalf("parseFastSettingsIndex failed: ok=%v", ok)
	}
	if !idx.hasTestseed || idx.visionCnt != 1 {
		t.Fatalf("metadata mismatch: hasTestseed=%v visionCnt=%d", idx.hasTestseed, idx.visionCnt)
	}
	if !idx.hasFoldEmail("ALPHA@example.com") {
		t.Fatal("expected case-insensitive match for alpha@example.com")
	}

	// Append 40 clients across the maxUnindexedTail=32 rebuild threshold.
	cur := idx
	for i := range 40 {
		em := fmt.Sprintf("extra-%02d@example.com", i)
		enc, sp, err := marshalClientWire(model.Client{
			Email:  em,
			ID:     fmt.Sprintf("u-extra-%02d", i),
			SubID:  fmt.Sprintf("sub-%02d", i),
			Enable: true,
		}, "", 1700000000000)
		if err != nil {
			t.Fatalf("marshalClientWire %d: %v", i, err)
		}
		_, cur = cur.spliceAppend([][]byte{enc}, []clientSpan{sp})
	}
	if len(cur.spans) != 42 {
		t.Fatalf("spans = %d, want 42", len(cur.spans))
	}
	if !cur.hasFoldEmail("EXTRA-39@example.com") {
		t.Fatal("missing appended client after tail index rebuild")
	}

	// Clearing the last vision flow when testseed is present must trigger fallback.
	posAlpha, found := cur.findFoldIndex("alpha@example.com")
	if !found {
		t.Fatal("alpha@example.com not found")
	}
	encNoFlow := []byte(`{"email":"alpha@example.com","id":"u-1","enable":true,"flow":""}`)
	if _, _, okSplice := cur.spliceReplaceOne(posAlpha, encNoFlow, clientSpan{email: "alpha@example.com", enable: true}, true); okSplice {
		t.Fatal("expected spliceReplaceOne to fall back when last vision client drops flow with testseed present")
	}

	// Keeping vision flow succeeds in-place.
	encKeepFlow := []byte(`{"email":"alpha@example.com","id":"u-1","enable":true,"flow":"xtls-rprx-vision","comment":"updated"}`)
	replacedRaw, cur, okSplice := cur.spliceReplaceOne(posAlpha, encKeepFlow, clientSpan{email: "alpha@example.com", enable: true, flow: "xtls-rprx-vision"}, true)
	if !okSplice {
		t.Fatal("spliceReplaceOne failed unexpectedly")
	}
	if !strings.Contains(replacedRaw, `"comment":"updated"`) {
		t.Fatalf("updated comment missing in spliced JSON: %s", replacedRaw)
	}

	// spliceReplaceMany updates multiple spans in one pass.
	posBeta, _ := cur.findFoldIndex("beta@example.com")
	posExtra0, _ := cur.findFoldIndex("extra-00@example.com")
	manyRaw, cur, okMany := cur.spliceReplaceMany([]clientReplacement{
		{pos: posExtra0, encoded: []byte(`{"email":"extra-00@example.com","id":"u-extra-00","enable":false}`), span: clientSpan{email: "extra-00@example.com", enable: false}},
		{pos: posBeta, encoded: []byte(`{"email":"beta@example.com","id":"u-2","enable":true}`), span: clientSpan{email: "beta@example.com", enable: true}},
	}, false)
	if !okMany {
		t.Fatal("spliceReplaceMany failed")
	}
	var parsed struct {
		Clients []model.Client `json:"clients"`
	}
	if err := json.Unmarshal([]byte(manyRaw), &parsed); err != nil {
		t.Fatalf("invalid JSON after spliceReplaceMany: %v", err)
	}
	if len(parsed.Clients) != 42 || !parsed.Clients[1].Enable || parsed.Clients[2].Enable {
		t.Fatalf("unexpected client states after spliceReplaceMany: beta=%v extra0=%v", parsed.Clients[1].Enable, parsed.Clients[2].Enable)
	}

	// spliceRemove drops requested positions and leaves valid JSON.
	rmRaw, cur := cur.spliceRemove(map[int]struct{}{posBeta: {}, posExtra0: {}})
	if len(cur.spans) != 40 || cur.hasFoldEmail("beta@example.com") || cur.hasFoldEmail("extra-00@example.com") {
		t.Fatalf("spliceRemove left stale entries: len=%d", len(cur.spans))
	}
	if !json.Valid([]byte(rmRaw)) {
		t.Fatalf("invalid JSON after spliceRemove: %s", rmRaw)
	}

	// Legacy shapes: clients:null and missing clients must refuse direct splicing.
	for _, legacy := range []string{`{"decryption":"none","clients":null}`, `{"decryption":"none"}`} {
		li, ok := parseFastSettingsIndex(legacy)
		if !ok {
			t.Fatalf("parseFastSettingsIndex failed on valid legacy JSON %s", legacy)
		}
		if li.canSplice() {
			t.Fatalf("legacy JSON %s must not be marked spliceable", legacy)
		}
	}

	// scanTopLevelStringFields extracts top-level keys without parsing clients.
	enc, dec, okScan := scanTopLevelStringFields(`{"clients":[{"email":"a"}],"encryption":"mlkem.abc","decryption":"none"}`, "encryption", "decryption")
	if !okScan || enc != "mlkem.abc" || dec != "none" {
		t.Fatalf("scanTopLevelStringFields = (%q, %q, %v), want (mlkem.abc, none, true)", enc, dec, okScan)
	}
	assertJSONEqual(t, `{"a":1,"b":2}`, `{"b":2,"a":1}`)
}

func TestInboundSettingsIdxCacheRollbackAndInvalidation(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)
	InvalidateAllInboundSettingsCache()

	ib := mkInbound(t, 33101, model.VLESS, `{"decryption":"none","clients":[{"email":"seed@example.com","id":"11111111-1111-4111-8111-111111111111","enable":true}]}`)
	db := database.GetDB()

	// Warm the cache inside a committed serialized tx.
	if err := runSerializedTx(func(tx *gorm.DB) error {
		_, idxMap, err := loadInboundsForClientWrite(tx, []int{ib.Id})
		if err != nil {
			return err
		}
		if idxMap[ib.Id] == nil || !idxMap[ib.Id].hasFoldEmail("seed@example.com") {
			t.Fatalf("expected warm fastSettingsIndex for inbound %d", ib.Id)
		}
		return nil
	}); err != nil {
		t.Fatalf("warm tx: %v", err)
	}
	if inboundSettingsIdxCache.getOne(db, ib.Id) == nil {
		t.Fatal("expected inbound index cached after commit")
	}

	// A rolled-back serialized tx must NOT pollute the cache with uncommitted splices.
	wantRollbackErr := fmt.Errorf("force rollback")
	err := runSerializedTx(func(tx *gorm.DB) error {
		_, idxMap, lErr := loadInboundsForClientWrite(tx, []int{ib.Id})
		if lErr != nil {
			return lErr
		}
		enc, sp, _ := marshalClientWire(model.Client{Email: "rolledback@example.com", ID: "22222222-2222-4222-8222-222222222222", Enable: true}, "", 1700000000000)
		newRaw, newIdx := idxMap[ib.Id].spliceAppend([][]byte{enc}, []clientSpan{sp})
		if cErr := commitInboundSettingsDirectWithIdx(tx, ib.Id, newRaw, newIdx); cErr != nil {
			return cErr
		}
		return wantRollbackErr
	})
	if !errors.Is(err, wantRollbackErr) {
		t.Fatalf("err = %v, want %v", err, wantRollbackErr)
	}
	cached := inboundSettingsIdxCache.getOne(db, ib.Id)
	if cached == nil || cached.hasFoldEmail("rolledback@example.com") {
		t.Fatal("rolled-back splice leaked into inboundSettingsIdxCache")
	}

	// Non-settings traffic column updates must NOT evict the cache.
	if err := db.Model(&model.Inbound{}).Where("id = ?", ib.Id).Updates(map[string]any{"up": 123, "down": 456}).Error; err != nil {
		t.Fatalf("traffic update: %v", err)
	}
	if inboundSettingsIdxCache.getOne(db, ib.Id) == nil {
		t.Fatal("non-settings update evicted inboundSettingsIdxCache")
	}

	// Direct settings column writes MUST evict the cache immediately.
	if err := db.Model(&model.Inbound{}).Where("id = ?", ib.Id).Update("settings", `{"decryption":"none","clients":[]}`).Error; err != nil {
		t.Fatalf("direct settings update: %v", err)
	}
	if inboundSettingsIdxCache.getOne(db, ib.Id) != nil {
		t.Fatal("direct settings write failed to evict inboundSettingsIdxCache")
	}

	if !selectsTouchSettings([]string{"*"}, nil) ||
		!selectsTouchSettings([]string{"inbounds.*"}, nil) ||
		!selectsTouchSettings([]string{"`inbounds`.`settings`"}, nil) ||
		selectsTouchSettings([]string{"*"}, []string{"settings"}) ||
		selectsTouchSettings([]string{"up", "down"}, nil) {
		t.Fatal("selectsTouchSettings predicate mismatch")
	}
}

// Catches stale SQLite settings cache overwriting GORM Save edits (PR #7227 review CRITICAL).
func TestInboundSettingsCacheInvalidatedOnSaveAndDirectWriters(t *testing.T) {
	t.Run("gorm Save edit survives later client write", func(t *testing.T) {
		setupBulkDB(t)
		startSerializedWriter(t)
		svc, inboundSvc := &ClientService{}, &InboundService{}

		ib := mkInbound(t, 33111, model.VLESS, `{"decryption":"none","clients":[]}`)
		for _, em := range []string{"keep@example.com", "remove-me@example.com"} {
			if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
				Client:     model.Client{Email: em, Enable: true},
				InboundIds: []int{ib.Id},
			}); err != nil {
				t.Fatalf("Create %s: %v", em, err)
			}
		}
		if inboundSettingsIdxCache.getOne(database.GetDB(), ib.Id) == nil {
			t.Fatal("expected cache warm after client writes")
		}

		// Edit via GORM Save (Selects contains "*") changing top-level decryption and dropping remove-me.
		savedIb, err := inboundSvc.GetInbound(ib.Id)
		if err != nil {
			t.Fatalf("GetInbound: %v", err)
		}
		keepClient, ok := settingsClient(t, ib.Id, "keep@example.com")
		if !ok {
			t.Fatal("keep@example.com missing")
		}
		editedBlob, err := json.Marshal(map[string]any{
			"decryption": "custom-decryption-value",
			"clients":    []model.Client{keepClient},
		})
		if err != nil {
			t.Fatalf("marshal edited: %v", err)
		}
		savedIb.Settings = string(editedBlob)
		if err := database.GetDB().Save(savedIb).Error; err != nil {
			t.Fatalf("tx.Save: %v", err)
		}
		if inboundSettingsIdxCache.getOne(database.GetDB(), ib.Id) != nil {
			t.Fatal("GORM Save did not evict inboundSettingsIdxCache")
		}

		// Subsequent client write must splice onto the Save'd settings, not stale cached JSON.
		if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
			Client:     model.Client{Email: "after-save@example.com", Enable: true},
			InboundIds: []int{ib.Id},
		}); err != nil {
			t.Fatalf("Create after Save: %v", err)
		}
		after, err := inboundSvc.GetInbound(ib.Id)
		if err != nil {
			t.Fatalf("GetInbound after: %v", err)
		}
		if _, dec, ok := scanTopLevelStringFields(after.Settings, "encryption", "decryption"); !ok || dec != "custom-decryption-value" {
			t.Fatalf("decryption = %q (ok=%v), want custom-decryption-value (Save edit was overwritten)", dec, ok)
		}
		if _, resurrected := settingsClient(t, ib.Id, "remove-me@example.com"); resurrected {
			t.Fatal("removed client resurrected after Save + subsequent client write")
		}
		if _, ok := settingsClient(t, ib.Id, "after-save@example.com"); !ok {
			t.Fatal("after-save@example.com missing from settings")
		}
	})

	t.Run("UpdateInbound edit survives later client write", func(t *testing.T) {
		setupBulkDB(t)
		startSerializedWriter(t)
		svc, inboundSvc := &ClientService{}, &InboundService{}

		ib := mkInbound(t, 33112, model.VLESS, `{"decryption":"none","clients":[]}`)
		if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
			Client:     model.Client{Email: "u1@example.com", Enable: true},
			InboundIds: []int{ib.Id},
		}); err != nil {
			t.Fatalf("Create: %v", err)
		}
		cur, err := inboundSvc.GetInbound(ib.Id)
		if err != nil {
			t.Fatalf("GetInbound: %v", err)
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(cur.Settings), &doc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		const updatedDecryption = "mlkem768x25519plus.native.600s.uP0jDRHlN2lkWl8KF6GkyG8vDcRSoKgBvJqKLkm7vVo"
		doc["decryption"] = updatedDecryption
		raw, _ := json.Marshal(doc)
		cur.Settings = string(raw)
		if _, _, err := inboundSvc.UpdateInbound(cur); err != nil {
			t.Fatalf("UpdateInbound: %v", err)
		}
		if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
			Client:     model.Client{Email: "u2@example.com", Enable: true},
			InboundIds: []int{ib.Id},
		}); err != nil {
			t.Fatalf("Create after UpdateInbound: %v", err)
		}
		after, err := inboundSvc.GetInbound(ib.Id)
		if err != nil {
			t.Fatalf("GetInbound after: %v", err)
		}
		if _, dec, ok := scanTopLevelStringFields(after.Settings, "encryption", "decryption"); !ok || dec != updatedDecryption {
			t.Fatalf("decryption = %q (ok=%v), want the form's value", dec, ok)
		}
	})

	t.Run("DelDepletedClients removal survives later client write", func(t *testing.T) {
		setupBulkDB(t)
		startSerializedWriter(t)
		svc, inboundSvc := &ClientService{}, &InboundService{}

		ib := mkInbound(t, 33113, model.VLESS, `{"decryption":"none","clients":[]}`)
		for _, em := range []string{"alive@example.com", "depleted@example.com"} {
			if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
				Client:     model.Client{Email: em, Enable: true, TotalGB: 1000},
				InboundIds: []int{ib.Id},
			}); err != nil {
				t.Fatalf("Create %s: %v", em, err)
			}
		}
		if err := database.GetDB().Model(&xray.ClientTraffic{}).
			Where("email = ?", "depleted@example.com").
			Updates(map[string]any{"enable": false, "up": 600, "down": 500}).Error; err != nil {
			t.Fatalf("mark depleted: %v", err)
		}
		if err := inboundSvc.DelDepletedClients(ib.Id); err != nil {
			t.Fatalf("DelDepletedClients: %v", err)
		}
		if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
			Client:     model.Client{Email: "fresh@example.com", Enable: true},
			InboundIds: []int{ib.Id},
		}); err != nil {
			t.Fatalf("Create after DelDepletedClients: %v", err)
		}
		if _, resurrected := settingsClient(t, ib.Id, "depleted@example.com"); resurrected {
			t.Fatal("depleted client resurrected after DelDepletedClients + subsequent client write")
		}
		if _, ok := settingsClient(t, ib.Id, "fresh@example.com"); !ok {
			t.Fatal("fresh@example.com missing")
		}
	})

	t.Run("RenameGroup and DeleteGroup edits survive later client write", func(t *testing.T) {
		setupBulkDB(t)
		startSerializedWriter(t)
		svc, inboundSvc := &ClientService{}, &InboundService{}

		ib := mkInbound(t, 33114, model.VLESS, `{"decryption":"none","clients":[]}`)
		if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
			Client:     model.Client{Email: "grouped@example.com", Group: "vip", Enable: true},
			InboundIds: []int{ib.Id},
		}); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if _, err := svc.RenameGroup("vip", "vip-renamed"); err != nil {
			t.Fatalf("RenameGroup: %v", err)
		}
		if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
			Client:     model.Client{Email: "after-rename@example.com", Enable: true},
			InboundIds: []int{ib.Id},
		}); err != nil {
			t.Fatalf("Create after RenameGroup: %v", err)
		}
		c, ok := settingsClient(t, ib.Id, "grouped@example.com")
		if !ok || c.Group != "vip-renamed" {
			t.Fatalf("group after RenameGroup + Create = %q (ok=%v), want vip-renamed", c.Group, ok)
		}

		if _, err := svc.DeleteGroup("vip-renamed"); err != nil {
			t.Fatalf("DeleteGroup: %v", err)
		}
		if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
			Client:     model.Client{Email: "after-delgroup@example.com", Enable: true},
			InboundIds: []int{ib.Id},
		}); err != nil {
			t.Fatalf("Create after DeleteGroup: %v", err)
		}
		c, ok = settingsClient(t, ib.Id, "grouped@example.com")
		if !ok || c.Group != "" {
			t.Fatalf("group after DeleteGroup + Create = %q (ok=%v), want empty", c.Group, ok)
		}
	})
}

func assertSS2022KeyBytes(t *testing.T, inboundID int, email string, wantBytes int) {
	t.Helper()
	c, ok := settingsClient(t, inboundID, email)
	if !ok {
		t.Fatalf("client %s missing from inbound %d", email, inboundID)
	}
	raw, err := base64.StdEncoding.DecodeString(c.Password)
	if err != nil {
		t.Fatalf("inbound %d client %s password %q is not valid base64: %v", inboundID, email, c.Password, err)
	}
	if len(raw) != wantBytes {
		t.Fatalf("inbound %d client %s decoded key length = %d bytes, want %d (password=%q)", inboundID, email, len(raw), wantBytes, c.Password)
	}
}

// Catches shared password mutation across SS-2022 inbounds with different key sizes (PR #7227 review HIGH).
func TestShadowsocks2022MixedKeySizesAcrossInbounds(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)
	svc, inboundSvc := &ClientService{}, &InboundService{}

	ss128 := mkInbound(t, 33121, model.Shadowsocks, `{"method":"2022-blake3-aes-128-gcm","password":"AAAAAAAAAAAAAAAAAAAAAA==","clients":[]}`)
	ss256 := mkInbound(t, 33122, model.Shadowsocks, `{"method":"2022-blake3-aes-256-gcm","password":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","clients":[]}`)
	vless := mkInbound(t, 33123, model.VLESS, `{"decryption":"none","clients":[]}`)

	for _, tc := range []struct {
		name string
		ids  []int
	}{
		{"128_then_256", []int{ss128.Id, ss256.Id}},
		{"256_then_128", []int{ss256.Id, ss128.Id}},
	} {
		t.Run("Create_"+tc.name, func(t *testing.T) {
			email := "create-" + tc.name + "@example.com"
			if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
				Client:     model.Client{Email: email, Enable: true},
				InboundIds: tc.ids,
			}); err != nil {
				t.Fatalf("Create: %v", err)
			}
			assertSS2022KeyBytes(t, ss128.Id, email, 16)
			assertSS2022KeyBytes(t, ss256.Id, email, 32)
		})

		t.Run("Update_"+tc.name, func(t *testing.T) {
			email := "update-" + tc.name + "@example.com"
			if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
				Client:     model.Client{Email: email, Enable: true},
				InboundIds: tc.ids,
			}); err != nil {
				t.Fatalf("seed Create: %v", err)
			}
			rec := lookupClientRecord(t, email)
			edited := *rec.ToClient()
			edited.Comment = "rotated"
			edited.Password = ""
			if _, err := svc.Update(inboundSvc, rec.Id, edited, rec.LimitHwid); err != nil {
				t.Fatalf("Update: %v", err)
			}
			assertSS2022KeyBytes(t, ss128.Id, email, 16)
			assertSS2022KeyBytes(t, ss256.Id, email, 32)
		})

		t.Run("Attach_"+tc.name, func(t *testing.T) {
			email := "attach-" + tc.name + "@example.com"
			if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
				Client:     model.Client{Email: email, Enable: true},
				InboundIds: []int{vless.Id},
			}); err != nil {
				t.Fatalf("seed VLESS Create: %v", err)
			}
			rec := lookupClientRecord(t, email)
			if _, err := svc.Attach(inboundSvc, rec.Id, tc.ids); err != nil {
				t.Fatalf("Attach: %v", err)
			}
			assertSS2022KeyBytes(t, ss128.Id, email, 16)
			assertSS2022KeyBytes(t, ss256.Id, email, 32)
		})

		t.Run("BulkCreate_"+tc.name, func(t *testing.T) {
			emails := []string{"bulk-a-" + tc.name + "@example.com", "bulk-b-" + tc.name + "@example.com"}
			payloads := make([]ClientCreatePayload, len(emails))
			for i, em := range emails {
				payloads[i] = ClientCreatePayload{
					Client:     model.Client{Email: em, Enable: true},
					InboundIds: tc.ids,
				}
			}
			res, _, err := svc.BulkCreate(inboundSvc, payloads)
			if err != nil || res.Created != len(emails) {
				t.Fatalf("BulkCreate = (%+v, %v)", res, err)
			}
			for _, em := range emails {
				assertSS2022KeyBytes(t, ss128.Id, em, 16)
				assertSS2022KeyBytes(t, ss256.Id, em, 32)
			}
		})

		t.Run("BulkAttach_"+tc.name, func(t *testing.T) {
			email := "bulkattach-" + tc.name + "@example.com"
			if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
				Client:     model.Client{Email: email, Enable: true},
				InboundIds: []int{vless.Id},
			}); err != nil {
				t.Fatalf("seed VLESS Create: %v", err)
			}
			res, _, err := svc.BulkAttach(inboundSvc, []string{email}, tc.ids)
			if err != nil || len(res.Errors) > 0 {
				t.Fatalf("BulkAttach = (%+v, %v)", res, err)
			}
			assertSS2022KeyBytes(t, ss128.Id, email, 16)
			assertSS2022KeyBytes(t, ss256.Id, email, 32)
		})
	}
}

// Catches live GORM callback registration racing concurrent SettingService writes (PR #7227 review MEDIUM).
func TestInboundSettingsCacheConcurrentSettingWritesAndReinitRace(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)

	ib := mkInbound(t, 33131, model.VLESS, `{"decryption":"none","clients":[]}`)
	clientSvc, inboundSvc, settingSvc := &ClientService{}, &InboundService{}, &SettingService{}

	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	for g := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 10 {
				if err := settingSvc.saveSetting(fmt.Sprintf("raceKey%d", worker), fmt.Sprintf("v-%d", i)); err != nil {
					errCh <- err
					return
				}
			}
		}(g)
	}
	for g := range 2 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 5 {
				em := fmt.Sprintf("race-client-%d-%d@example.com", worker, i)
				if _, err := clientSvc.Create(inboundSvc, &ClientCreatePayload{
					Client:     model.Client{Email: em, Enable: true},
					InboundIds: []int{ib.Id},
				}); err != nil {
					errCh <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent write failed: %v", err)
	}

	// Hold a setting update after SQL execution but before its transaction commits
	// so the old pool has an in-flight write while the new pool is initialized.
	oldDB := database.GetDB()
	if inboundSettingsIdxCache.getOne(oldDB, ib.Id) == nil {
		t.Fatal("expected the client writes to warm the old settings cache")
	}
	const overlapKey = "settings-cache-reinit-overlap"
	if err := settingSvc.saveSetting(overlapKey, "old"); err != nil {
		t.Fatal(err)
	}
	writeStarted := make(chan struct{})
	resumeWrite := make(chan struct{})
	releaseWrite := sync.OnceFunc(func() { close(resumeWrite) })
	defer releaseWrite()
	if err := oldDB.Callback().Update().After("gorm:update").Before("gorm:commit_or_rollback_transaction").
		Register("test:hold_setting_update_through_reinit", func(tx *gorm.DB) {
			if setting, ok := tx.Statement.Dest.(*model.Setting); !ok || setting.Key != overlapKey {
				return
			}
			close(writeStarted)
			select {
			case <-resumeWrite:
			case <-t.Context().Done():
				tx.AddError(t.Context().Err())
			case <-time.After(30 * time.Second):
				tx.AddError(errors.New("timed out waiting for database reinitialization"))
			}
		}); err != nil {
		t.Fatal(err)
	}
	writeResult := make(chan error, 1)
	go func() { writeResult <- settingSvc.saveSetting(overlapKey, "in flight") }()
	select {
	case <-writeStarted:
	case err := <-writeResult:
		t.Fatalf("setting write returned before reaching the barrier: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("setting write did not reach the barrier")
	}

	if err := database.InitDB(filepath.Join(t.TempDir(), "reinit.db")); err != nil {
		t.Fatalf("reinitialize while setting write is in flight: %v", err)
	}
	newDB := database.GetDB()
	if inboundSettingsIdxCache.getOne(newDB, ib.Id) != nil {
		t.Fatal("stale cache entry survived DB re-init")
	}
	if newDB.Callback().Update().Get(settingsIdxUpdateCB) == nil {
		t.Fatal("settings cache update callback was not installed before DB publish")
	}
	if _, err := settingSvc.getSetting(overlapKey); !database.IsNotFound(err) {
		t.Fatalf("old setting leaked across database replacement: %v", err)
	}
	releaseWrite()
	if err := <-writeResult; err != nil {
		t.Fatalf("in-flight setting write: %v", err)
	}
	if err := settingSvc.saveSetting(overlapKey, "new"); err != nil {
		t.Fatalf("write after reinitialization: %v", err)
	}
}

func TestCommitInboundsSettingsBatchChunked(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)

	// Exceed batchChunk=50 to exercise multi-chunk CASE UPDATE.
	const total = 55
	updates := make([]inboundSettingsUpdate, 0, total)
	ids := make([]int, 0, total)
	for i := range total {
		ib := mkInbound(t, 33200+i, model.VLESS, `{"decryption":"none","clients":[]}`)
		ids = append(ids, ib.Id)
		newRaw := fmt.Sprintf(`{"decryption":"none","clients":[{"email":"u%02d@example.com","enable":true}]}`, i)
		idx, _ := parseFastSettingsIndex(newRaw)
		updates = append(updates, inboundSettingsUpdate{inboundId: ib.Id, newSettings: newRaw, newIdx: idx})
	}

	if err := runSerializedTx(func(tx *gorm.DB) error {
		return commitInboundsSettingsBatch(tx, updates)
	}); err != nil {
		t.Fatalf("commitInboundsSettingsBatch: %v", err)
	}

	inboundSvc := &InboundService{}
	for i, id := range ids {
		ib, err := inboundSvc.GetInbound(id)
		if err != nil {
			t.Fatalf("GetInbound(%d): %v", id, err)
		}
		want := fmt.Sprintf("u%02d@example.com", i)
		if !strings.Contains(ib.Settings, want) {
			t.Fatalf("inbound %d settings missing %s: %s", id, want, ib.Settings)
		}
	}
}

// Verifies batched Create honors main's bounded 400-entry rotating orphan cleanup (#7217).
func TestBatchedCreateBoundedOrphanCleanup(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)

	const liveCount = 450
	live := make([]model.Client, liveCount)
	for i := range liveCount {
		live[i] = model.Client{
			Email:  fmt.Sprintf("live-%03d@example.com", i),
			ID:     fmt.Sprintf("30000000-0000-4000-8000-%012d", i+1),
			SubID:  fmt.Sprintf("lsub-%03d", i),
			Enable: true,
		}
	}
	orphanHead := model.Client{Email: "orphan-head@example.com", ID: "30000000-0000-4000-8000-900000000001", SubID: "osub-1", Enable: true}
	orphanTail := model.Client{Email: "orphan-tail@example.com", ID: "30000000-0000-4000-8000-900000000002", SubID: "osub-2", Enable: true}

	entries := append([]model.Client{orphanHead}, live...)
	entries = append(entries, orphanTail)
	ib := mkInbound(t, 33401, model.VLESS, clientsSettings(t, entries))
	svc, inboundSvc := &ClientService{}, &InboundService{}
	if err := svc.SyncInbound(nil, ib.Id, live); err != nil {
		t.Fatalf("seed live SyncInbound: %v", err)
	}

	reads := trackAddOrphanReads(t)
	for i := range 3 {
		*reads = addOrphanReads{}
		em := fmt.Sprintf("new-bounded-%d@example.com", i)
		if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
			Client:     model.Client{Email: em, Enable: true},
			InboundIds: []int{ib.Id},
		}); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
		if reads.probes > 1 || reads.maxEmails > 400 {
			t.Fatalf("Create %d issued %d orphan probes up to %d emails, want <=1 probe of <=400 emails", i, reads.probes, reads.maxEmails)
		}
	}

	emails := settingsClientEmails(t, ib.Id)
	if slices.Contains(emails, orphanHead.Email) || slices.Contains(emails, orphanTail.Email) {
		t.Fatalf("rotating bounded cleanup failed to prune both orphans")
	}
	if len(emails) != liveCount+3 {
		t.Fatalf("surviving settings entries = %d, want %d", len(emails), liveCount+3)
	}
}

func TestFastSettingsScannerRejectsMalformedJSON(t *testing.T) {
	malformed := []struct {
		name string
		raw  string
	}{
		{name: "bare_identifier_top_value", raw: `{"decryption":not-json,"clients":[{"email":"a@example.com"}]}`},
		{name: "truncated_boolean_literal", raw: `{"flag":tru,"clients":[]}`},
		{name: "leading_zero_number", raw: `{"n":01,"clients":[]}`},
		{name: "trailing_decimal_point", raw: `{"n":1.,"clients":[]}`},
		{name: "bare_minus_sign", raw: `{"n":-,"clients":[]}`},
		{name: "nan_literal", raw: `{"n":NaN,"clients":[]}`},
		{name: "mismatched_array_closed_by_brace", raw: `{"meta":[1,2},"clients":[]}`},
		{name: "mismatched_nested_object_array", raw: `{"meta":{"a":[1,2}},"clients":[]}`},
		{name: "mismatched_inside_client_object", raw: `{"clients":[{"email":"a@example.com","extra":[1,2}]}]}`},
		{name: "trailing_comma_in_nested_array", raw: `{"meta":[1,],"clients":[]}`},
		{name: "unquoted_nested_object_key", raw: `{"meta":{a:1},"clients":[]}`},
		{name: "invalid_string_escape_letter", raw: `{"decryption":"bad\escape","clients":[]}`},
		{name: "invalid_string_escape_hex", raw: `{"decryption":"bad\x20","clients":[]}`},
		{name: "invalid_unicode_escape", raw: `{"decryption":"bad\u123g","clients":[]}`},
		{name: "truncated_unicode_escape", raw: `{"decryption":"bad\u12","clients":[]}`},
		{name: "unescaped_control_newline", raw: "{\"decryption\":\"raw\nnewline\",\"clients\":[]}"},
		{name: "unescaped_control_nul", raw: "{\"clients\":[{\"email\":\"a@example.com\",\"comment\":\"a\x00b\"}]}"},
		{name: "invalid_escape_inside_client", raw: `{"clients":[{"email":"a@example.com","comment":"bad\q"}]}`},
		{name: "malformed_enable_token_in_client", raw: `{"clients":[{"email":"a@example.com","enable":truex}]}`},
	}

	for _, tc := range malformed {
		t.Run(tc.name, func(t *testing.T) {
			if idx, ok := parseFastSettingsIndex(tc.raw); ok || idx != nil {
				t.Fatalf("parseFastSettingsIndex accepted malformed JSON %q (canSplice=%v)", tc.raw, idx.canSplice())
			}
			if _, ok := skipJSONValue([]byte(tc.raw), 0); ok {
				t.Fatalf("skipJSONValue accepted malformed JSON %q", tc.raw)
			}
			if _, _, ok := scanTopLevelStringFields(tc.raw, "encryption", "decryption"); ok {
				t.Fatalf("scanTopLevelStringFields accepted malformed JSON %q", tc.raw)
			}
		})
	}
}

func TestBatchedCreateRejectsMalformedSettingsWithoutCommittingCorruptBlob(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)
	InvalidateAllInboundSettingsCache()

	const corruptSettings = `{"decryption":not-json,"clients":[{"email":"seed@example.com","id":"11111111-1111-4111-8111-111111111111","enable":true}]}`
	ib := mkInbound(t, 33421, model.VLESS, corruptSettings)

	svc, inboundSvc := &ClientService{}, &InboundService{}
	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
		Client:     model.Client{Email: "new@example.com", Enable: true},
		InboundIds: []int{ib.Id},
	}); err == nil {
		t.Fatal("Create succeeded against malformed inbound settings, want error")
	}

	if cached := inboundSettingsIdxCache.getOne(database.GetDB(), ib.Id); cached != nil {
		t.Fatal("malformed inbound settings were cached in inboundSettingsIdxCache")
	}
	after, err := inboundSvc.GetInbound(ib.Id)
	if err != nil {
		t.Fatalf("GetInbound: %v", err)
	}
	if after.Settings != corruptSettings {
		t.Fatalf("corrupt inbound settings were modified and committed:\ngot:  %s\nwant: %s", after.Settings, corruptSettings)
	}
}

func TestFastSettingsScannerRejectsDuplicateIndexedKeys(t *testing.T) {
	dupCases := []struct {
		name string
		raw  string
	}{
		{
			name: "duplicate_clients_nonempty_then_empty",
			raw:  `{"clients":[{"email":"old@example.com"}],"clients":[]}`,
		},
		{
			name: "duplicate_clients_escaped_second_key",
			raw:  `{"clients":[{"email":"old@example.com"}],"clie\u006ets":[]}`,
		},
		{
			name: "duplicate_clients_nonempty_then_nonempty",
			raw:  `{"clients":[{"email":"ignored@example.com"}],"clients":[{"email":"effective@example.com"}]}`,
		},
		{
			name: "duplicate_clients_null_then_array",
			raw:  `{"clients":null,"clients":[{"email":"effective@example.com"}]}`,
		},
		{
			name: "duplicate_top_method",
			raw:  `{"method":"aes-128-gcm","method":"chacha20-ietf-poly1305","clients":[]}`,
		},
		{
			name: "duplicate_top_decryption_escaped",
			raw:  `{"decryption":"none","decr\u0079ption":"mlkem768","clients":[]}`,
		},
		{
			name: "duplicate_top_encryption",
			raw:  `{"encryption":"none","encryption":"mlkem768","clients":[]}`,
		},
		{
			name: "duplicate_top_testseed",
			raw:  `{"testseed":[1,2,3,4],"testseed":[5,6,7,8],"clients":[]}`,
		},
		{
			name: "duplicate_client_email",
			raw:  `{"clients":[{"email":"first@example.com","em\u0061il":"second@example.com","enable":true}]}`,
		},
		{
			name: "duplicate_client_enable",
			raw:  `{"clients":[{"email":"a@example.com","enable":true,"enable":false}]}`,
		},
		{
			name: "duplicate_client_flow",
			raw:  `{"clients":[{"email":"a@example.com","flow":"","flow":"xtls-rprx-vision"}]}`,
		},
		{
			name: "folded_client_email",
			raw:  `{"clients":[{"Email":"a@example.com","enable":true}]}`,
		},
		{
			name: "escaped_folded_client_enable",
			raw:  `{"clients":[{"email":"a@example.com","\u0045nable":true}]}`,
		},
		{
			name: "folded_client_flow",
			raw:  `{"clients":[{"email":"a@example.com","Flow":"xtls-rprx-vision"}]}`,
		},
	}

	for _, tc := range dupCases {
		t.Run(tc.name, func(t *testing.T) {
			if idx, ok := parseFastSettingsIndex(tc.raw); ok || idx != nil {
				t.Fatalf("parseFastSettingsIndex accepted duplicate-key JSON %q (canSplice=%v)", tc.raw, idx.canSplice())
			}
		})
	}

	// scanTopLevelStringFields must also reject duplicate requested keys (including escaped spellings).
	if _, _, ok := scanTopLevelStringFields(`{"decryption":"none","decr\u0079ption":"custom","clients":[]}`, "encryption", "decryption"); ok {
		t.Fatal("scanTopLevelStringFields accepted duplicate decryption key")
	}
	if _, _, ok := scanTopLevelStringFields(`{"method":"aes-128-gcm","method":"2022-blake3-aes-128-gcm","clients":[]}`, "method", ""); ok {
		t.Fatal("scanTopLevelStringFields accepted duplicate method key")
	}
}

func TestCaseFoldedClientFieldsPreserveCreateEnableDeleteSemantics(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)
	svc := &ClientService{}
	inbounds := &InboundService{}
	ib := mkInbound(t, 33430, model.VLESS, `{"clients":[]}`)
	client := model.Client{Email: "case-folded@example.com", SubID: "case-folded", Enable: true}
	create := func() {
		t.Helper()
		if _, err := svc.Create(inbounds, &ClientCreatePayload{Client: client, InboundIds: []int{ib.Id}}); err != nil {
			t.Fatal(err)
		}
	}
	create()
	rec := lookupClientRecord(t, client.Email)
	raw := fmt.Sprintf(`{"clients":[{"Email":%q,"id":%q,"\u0045nable":true}]}`, client.Email, rec.UUID)
	if err := database.GetDB().Model(ib).Update("settings", raw).Error; err != nil {
		t.Fatal(err)
	}
	create()
	if got := settingsClientEmails(t, ib.Id); !slices.Equal(got, []string{client.Email}) {
		t.Fatalf("replayed create left %v", got)
	}
	if _, _, err := svc.BulkSetEnable(inbounds, []string{client.Email}, false); err != nil {
		t.Fatal(err)
	}
	if stored, ok := settingsClient(t, ib.Id, client.Email); !ok || stored.Enable {
		t.Fatalf("bulk disable left the aliased credential enabled: %+v", stored)
	}
	if _, err := svc.Delete(inbounds, rec.Id, true); err != nil {
		t.Fatal(err)
	}
	if got := settingsClientEmails(t, ib.Id); len(got) != 0 {
		t.Fatalf("delete left aliased clients: %v", got)
	}
}

func TestDeleteEnabledAliasUsesDecodedEmailAndEnable(t *testing.T) {
	for _, tc := range []struct {
		name string
		keys string
		flow string
	}{
		{"alias last", `"email":"other@x","\u0045mail":%q,"enable":false,"\u0045nable":true,"flow":"","Flow":"xtls-rprx-vision"`, "xtls-rprx-vision"},
		{"canonical last", `"Email":"other@x","email":%q,"Enable":false,"enable":true,"Flow":"xtls-rprx-vision","flow":""`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupClientNodeOrderDB(t)
			spy := &recordingBatchRuntime{}
			useTestRuntimeManager(t).SetLocalRuntimeOverride(spy)
			ib := mkInbound(t, 41006, model.VLESS, `{"clients":[]}`)
			svc := &ClientService{}
			client := groupedRecoveryClient("enabled-alias@x")
			if _, err := svc.Create(&InboundService{}, &ClientCreatePayload{Client: client, InboundIds: []int{ib.Id}}); err != nil {
				t.Fatal(err)
			}
			rec := lookupClientRecord(t, client.Email)
			raw := fmt.Sprintf(`{"clients":["untouched",{"id":%q,%s},null,[1,"keep"]]}`, rec.UUID, fmt.Sprintf(tc.keys, client.Email))
			if err := database.GetDB().Model(ib).Update("settings", raw).Error; err != nil {
				t.Fatal(err)
			}
			doc, err := parseRawSettingsDoc(raw)
			if err != nil {
				t.Fatal(err)
			}
			if stored := doc.clientHeaderAt(1); stored.Email != client.Email || !stored.Enable || stored.Flow != tc.flow {
				t.Fatalf("unexpected decoded client: %+v", stored)
			}
			if _, err := svc.Delete(&InboundService{}, rec.Id, true); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(spy.removedEmails, []string{client.Email}) {
				t.Fatalf("enabled alias removal did not reach runtime and settings: %v", spy.removedEmails)
			}
			updated, err := (&InboundService{}).GetInbound(ib.Id)
			if err != nil {
				t.Fatal(err)
			}
			doc, err = parseRawSettingsDoc(updated.Settings)
			if err != nil {
				t.Fatal(err)
			}
			got := make([]string, 0, len(doc.rawClients))
			for _, entry := range doc.rawClients {
				got = append(got, string(entry))
			}
			if want := []string{`"untouched"`, `null`, `[1,"keep"]`}; !slices.Equal(got, want) {
				t.Fatalf("raw clients = %v, want %v", got, want)
			}
		})
	}
}

func TestDuplicateClientsKeyFallsBackToLastKeyWinsAcrossAppendRemoveAndServiceCache(t *testing.T) {
	svc, inboundSvc := &ClientService{}, &InboundService{}

	cases := []struct {
		name              string
		port              int
		rawSettings       string
		ignoredEmail      string
		seedEffective     string // optional client record to seed so orphan cleanup preserves it
		wantInitialEmails []string
		addEmail          string
		wantAfterAdd      []string
		removeEmail       string
		wantAfterRemove   []string
	}{
		{
			name:              "nonempty_then_empty_plain",
			port:              33431,
			rawSettings:       `{"decryption":"none","clients":[{"email":"ignored@example.com","id":"11111111-1111-4111-8111-111111111111","enable":true}],"clients":[]}`,
			ignoredEmail:      "ignored@example.com",
			wantInitialEmails: nil,
			addEmail:          "fresh1@example.com",
			wantAfterAdd:      []string{"fresh1@example.com"},
			removeEmail:       "fresh1@example.com",
			wantAfterRemove:   nil,
		},
		{
			name:              "nonempty_then_empty_escaped",
			port:              33432,
			rawSettings:       `{"decryption":"none","clients":[{"email":"ignored2@example.com","id":"22222222-2222-4222-8222-222222222222","enable":true}],"clie\u006ets":[]}`,
			ignoredEmail:      "ignored2@example.com",
			wantInitialEmails: nil,
			addEmail:          "fresh2@example.com",
			wantAfterAdd:      []string{"fresh2@example.com"},
			removeEmail:       "fresh2@example.com",
			wantAfterRemove:   nil,
		},
		{
			name:              "nonempty_then_nonempty",
			port:              33433,
			rawSettings:       `{"decryption":"none","clients":[{"email":"ignored3@example.com","id":"33333333-3333-4333-8333-333333333333","enable":true}],"clients":[{"email":"keep3@example.com","id":"44444444-4444-4444-8444-444444444444","enable":true}]}`,
			ignoredEmail:      "ignored3@example.com",
			seedEffective:     "keep3@example.com",
			wantInitialEmails: []string{"keep3@example.com"},
			addEmail:          "fresh3@example.com",
			wantAfterAdd:      []string{"keep3@example.com", "fresh3@example.com"},
			removeEmail:       "keep3@example.com",
			wantAfterRemove:   []string{"fresh3@example.com"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupBulkDB(t)
			startSerializedWriter(t)
			InvalidateAllInboundSettingsCache()
			ib := mkInbound(t, tc.port, model.VLESS, tc.rawSettings)
			if tc.seedEffective != "" {
				rec := &model.ClientRecord{
					Email:     tc.seedEffective,
					UUID:      "44444444-4444-4444-8444-444444444444",
					Enable:    true,
					CreatedAt: time.Now().UnixMilli(),
				}
				if err := database.GetDB().Create(rec).Error; err != nil {
					t.Fatalf("seed ClientRecord: %v", err)
				}
				if err := database.GetDB().Create(&model.ClientInbound{ClientId: rec.Id, InboundId: ib.Id}).Error; err != nil {
					t.Fatalf("seed ClientInbound: %v", err)
				}
			}

			// Direct fast-path helpers must refuse duplicate-key blobs.
			if _, _, ok := removeClientsFast(database.GetDB(), ib.Id, tc.rawSettings, map[string]struct{}{"ignored@example.com": {}}); ok {
				t.Fatal("removeClientsFast unexpectedly accepted duplicate clients key")
			}

			// Authoritative decoder baseline check.
			if got := settingsClientEmails(t, ib.Id); !slices.Equal(got, tc.wantInitialEmails) {
				t.Fatalf("initial decoded clients = %v, want %v", got, tc.wantInitialEmails)
			}

			// Service-level Create must fall back to last-key-wins map decoder, persist canonical JSON,
			// and never resurrect entries from the ignored earlier array.
			if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
				Client:     model.Client{Email: tc.addEmail, Enable: true},
				InboundIds: []int{ib.Id},
			}); err != nil {
				t.Fatalf("Create(%s): %v", tc.addEmail, err)
			}
			if got := settingsClientEmails(t, ib.Id); !slices.Equal(got, tc.wantAfterAdd) {
				t.Fatalf("after Create decoded clients = %v, want %v", got, tc.wantAfterAdd)
			}
			// Cache must either be absent or match the authoritative post-Create client list.
			if cached := inboundSettingsIdxCache.getOne(database.GetDB(), ib.Id); cached != nil {
				if len(cached.spans) != len(tc.wantAfterAdd) {
					t.Fatalf("cached spans after Create = %d, want %d", len(cached.spans), len(tc.wantAfterAdd))
				}
			}

			if tc.removeEmail == tc.addEmail {
				var created model.ClientRecord
				if err := database.GetDB().Where("email = ?", tc.addEmail).First(&created).Error; err != nil {
					t.Fatalf("lookup created %s: %v", tc.addEmail, err)
				}
				if _, err := svc.Delete(inboundSvc, created.Id, true); err != nil {
					t.Fatalf("Delete(%s): %v", tc.removeEmail, err)
				}
			} else {
				if _, err := svc.DelInboundClientByEmail(inboundSvc, ib.Id, tc.removeEmail, true, false); err != nil {
					t.Fatalf("DelInboundClientByEmail(%s): %v", tc.removeEmail, err)
				}
			}
			if got := settingsClientEmails(t, ib.Id); !slices.Equal(got, tc.wantAfterRemove) {
				t.Fatalf("after remove decoded clients = %v, want %v", got, tc.wantAfterRemove)
			}

			// Also verify DelInboundClientByEmail directly on an unnormalized duplicate-key blob
			// (before any Create canonicalized it) never resurrects the ignored first array.
			ib2 := mkInbound(t, tc.port+100, model.VLESS, tc.rawSettings)
			if tc.seedEffective != "" {
				if _, err := svc.DelInboundClientByEmail(inboundSvc, ib2.Id, tc.seedEffective, true, false); err != nil {
					t.Fatalf("DelInboundClientByEmail on raw dup blob: %v", err)
				}
				if got := settingsClientEmails(t, ib2.Id); len(got) != 0 {
					t.Fatalf("after remove on raw dup blob clients = %v, want empty (must not resurrect ignored array)", got)
				}
			} else {
				if _, err := svc.DelInboundClientByEmail(inboundSvc, ib2.Id, tc.ignoredEmail, true, false); !errors.Is(err, ErrClientNotInInbound) {
					t.Fatalf("DelInboundClientByEmail(%s) on nonempty-then-empty dup blob = %v, want ErrClientNotInInbound", tc.ignoredEmail, err)
				}
			}
		})
	}
}
