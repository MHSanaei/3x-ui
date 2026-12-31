package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
)

func TestClientSubLinkLookupLargeTunnelSelection(t *testing.T) {
	router := groupTestRouter(t)
	db := database.GetDB()
	const peers = 5000
	const selected = 998
	records := make([]model.ClientRecord, peers)
	clients := make([]model.Client, peers)
	for i := range records {
		email := fmt.Sprintf("tunnel-%05d@example.test", i)
		subID := fmt.Sprintf("sub-%d", i)
		records[i] = model.ClientRecord{Email: email, SubID: subID, Password: "unneeded"}
		clients[i] = model.Client{Email: email, SubID: subID}
	}
	settings, err := json.Marshal(map[string]any{"clients": clients})
	if err != nil {
		t.Fatal(err)
	}
	inbound := model.Inbound{Tag: "large-tunnel", Protocol: model.WireGuard, Settings: string(settings)}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.CreateInBatches(records, 100).Error; err != nil {
		t.Fatal(err)
	}
	links := make([]model.ClientInbound, peers)
	for i, record := range records {
		links[i] = model.ClientInbound{ClientId: record.Id, InboundId: inbound.Id}
	}
	if err := db.CreateInBatches(links, 200).Error; err != nil {
		t.Fatal(err)
	}
	var queries []string
	const observer = "test:subLinkLookupProjection"
	if err := db.Callback().Query().Before("gorm:query").Register(observer, func(tx *gorm.DB) {
		queries = append(queries, tx.Statement.Table+":"+strings.Join(tx.Statement.Selects, ","))
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(observer) })

	emails := make([]string, 0, selected+2)
	expected := make(map[string]model.ClientRecord, selected)
	for _, record := range records[:selected] {
		emails = append(emails, record.Email)
		expected[record.Email] = record
	}
	emails = append(emails, emails[0], "missing@example.test")
	raw, err := json.Marshal(map[string][]string{"emails": emails})
	if err != nil {
		t.Fatal(err)
	}
	out := groupAPIRequest(router, http.MethodPost, "/subLinks/lookup", string(raw))
	var result struct {
		Success bool
		Obj     []map[string]json.RawMessage
	}
	if err := json.Unmarshal(out.Body.Bytes(), &result); out.Code != http.StatusOK || err != nil || !result.Success || len(result.Obj) != selected {
		t.Fatalf("lookup status %d, success=%t, rows=%d, decode=%v", out.Code, result.Success, len(result.Obj), err)
	}
	for _, row := range result.Obj {
		var got struct {
			ID    int
			Email string
			SubID string
		}
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		record, ok := expected[got.Email]
		if !ok || len(row) != 3 || got.ID != record.Id || got.SubID != record.SubID {
			t.Fatalf("unexpected lookup row: %s", raw)
		}
		delete(expected, got.Email)
	}
	if !slices.Equal(queries, []string{"clients:id,email,sub_id", "clients:id,email,sub_id", "clients:id,email,sub_id"}) {
		t.Fatalf("lookup must only read the client identity projection in batches: %v", queries)
	}

	queries = nil
	emails = append(emails, "one-too-many@example.test")
	raw, err = json.Marshal(map[string][]string{"emails": emails})
	if err != nil {
		t.Fatal(err)
	}
	out = groupAPIRequest(router, http.MethodPost, "/subLinks/lookup", string(raw))
	result.Success = true
	if err := json.Unmarshal(out.Body.Bytes(), &result); err != nil || result.Success || len(queries) != 0 {
		t.Fatalf("oversized selection was not rejected before querying: %s, queries=%v", out.Body, queries)
	}
}

func TestClientSubLinkLookupTokenScopes(t *testing.T) {
	cleanup, err := testpg.IsolatePackage("client_sub_link_lookup_scope")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	router, auth := newAPIAuthTestEngine(t)
	clients := router.Group("/panel/api/clients", auth.checkAPIAuth, auth.enforceTokenScope)
	clients.POST("/subLinks/lookup", (&ClientController{}).lookupSubLinkIdentities)
	for _, scope := range []string{model.ApiScopeAdmin, model.ApiScopeMonitor, model.ApiScopeNodeSync, model.ApiScopeNodeAdmin} {
		token := model.ApiToken{Name: scope, Token: crypto.HashTokenSHA256(scope), Scope: scope, Enabled: true}
		if err := database.GetDB().Create(&token).Error; err != nil {
			t.Fatal(err)
		}
		want := http.StatusForbidden
		if scope == model.ApiScopeAdmin {
			want = http.StatusOK
		}
		req := httptest.NewRequest(http.MethodPost, "/panel/api/clients/subLinks/lookup", strings.NewReader(`{"emails":["alice@example.test"]}`))
		req.Header.Set("Authorization", "Bearer "+scope)
		req.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		router.ServeHTTP(out, req)
		if out.Code != want {
			t.Fatalf("scope %q got %d, want %d: %s", scope, out.Code, want, out.Body)
		}
	}
}

// The Clients page remembers the database row ID across pages and verifies it
// against /subLinks/lookup before exporting any selected subscription link.
func TestPagedClientSubscriptionLinkIdentities(t *testing.T) {
	router := groupTestRouter(t)
	db := database.GetDB()
	records := []model.ClientRecord{
		{Email: "first@example.test", SubID: "first-sub"},
		{Email: "second@example.test", SubID: "second-sub"},
	}
	if err := db.Create(&records).Error; err != nil {
		t.Fatal(err)
	}
	type identity struct {
		ID    int    `json:"id"`
		Email string `json:"email"`
		SubID string `json:"subId"`
	}
	var selected []identity
	for i, record := range records {
		out := groupAPIRequest(router, http.MethodGet, fmt.Sprintf("/list/paged?page=%d&pageSize=1", i+1), "")
		var result struct {
			Success bool
			Obj     struct {
				Items []identity
			}
		}
		if err := json.Unmarshal(out.Body.Bytes(), &result); out.Code != http.StatusOK || err != nil || !result.Success || len(result.Obj.Items) != 1 {
			t.Fatalf("page %d returned %s (decode=%v)", i+1, out.Body, err)
		}
		got := result.Obj.Items[0]
		want := identity{ID: record.Id, Email: record.Email, SubID: record.SubID}
		if got != want {
			t.Errorf("page %d identity = %+v, want %+v", i+1, got, want)
		}
		selected = append(selected, got)
	}
	out := groupAPIRequest(router, http.MethodPost, "/subLinks/lookup", `{"emails":["first@example.test","second@example.test"]}`)
	var lookup struct {
		Success bool
		Obj     []identity
	}
	if err := json.Unmarshal(out.Body.Bytes(), &lookup); out.Code != http.StatusOK || err != nil || !lookup.Success || len(lookup.Obj) != len(records) {
		t.Fatalf("lookup returned %s (decode=%v)", out.Body, err)
	}
	byEmail := make(map[string]identity, len(lookup.Obj))
	for _, row := range lookup.Obj {
		byEmail[row.Email] = row
	}
	for _, row := range selected {
		if row.ID == 0 || byEmail[row.Email] != row {
			t.Errorf("selected client %+v cannot be verified against %+v", row, byEmail[row.Email])
		}
	}
}

// Until rows carried an id, API callers could edit a paged row and post it back.
func TestPagedClientRowCanBeSentBack(t *testing.T) {
	router := groupTestRouter(t)
	db := database.GetDB()
	const storedUUID, rotatedUUID = "8d3cbb0e-4f0f-4a42-9c6c-0d0d5d7a1e11", "5b1f5d2e-7a51-4c0c-8a57-2f3f0f1f9c22"
	inbound := model.Inbound{
		Tag: "row-round-trip", Protocol: model.VLESS, Port: 12345,
		Settings: `{"clients":[{"id":"` + storedUUID + `","email":"row@example.test","subId":"row-sub","enable":true}],"decryption":"none"}`,
	}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	record := model.ClientRecord{Email: "row@example.test", SubID: "row-sub", UUID: storedUUID, Enable: true}
	if err := db.Create(&record).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: record.Id, InboundId: inbound.Id}).Error; err != nil {
		t.Fatal(err)
	}
	post := func(route string, body any) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		out := groupAPIRequest(router, http.MethodPost, route, string(raw))
		var reply struct{ Success bool }
		if err := json.Unmarshal(out.Body.Bytes(), &reply); err != nil || !reply.Success {
			t.Errorf("%s with %s answered %s (decode=%v)", route, raw, out.Body, err)
		}
	}
	stored := func(email string) model.ClientRecord {
		t.Helper()
		var row model.ClientRecord
		if err := db.Where("email = ?", email).First(&row).Error; err != nil {
			t.Fatalf("%s: %v", email, err)
		}
		return row
	}

	var page struct {
		Obj struct{ Items []map[string]any }
	}
	list := groupAPIRequest(router, http.MethodGet, "/list/paged", "")
	if err := json.Unmarshal(list.Body.Bytes(), &page); err != nil || len(page.Obj.Items) != 1 {
		t.Fatalf("paged list returned %s (decode=%v)", list.Body, err)
	}
	row := page.Obj.Items[0]

	row["comment"] = "edited"
	post("/update/row@example.test", row)
	if got := stored("row@example.test"); got.Comment != "edited" || got.UUID != storedUUID {
		t.Errorf("after sending the row back: comment %q uuid %q, want edited and the stored UUID", got.Comment, got.UUID)
	}

	post("/update/row@example.test", map[string]any{"id": rotatedUUID})
	if got := stored("row@example.test").UUID; got != rotatedUUID {
		t.Errorf("a UUID sent as id was not applied: %q, want %q", got, rotatedUUID)
	}

	row["email"], row["subId"] = "copy@example.test", "copy-sub"
	post("/bulkCreate", []any{map[string]any{"client": row, "inboundIds": []int{inbound.Id}}})
	if got := stored("copy@example.test").UUID; len(got) != len(storedUUID) || got == rotatedUUID {
		t.Errorf("a client created from a row got uuid %q, want a new one", got)
	}
}
