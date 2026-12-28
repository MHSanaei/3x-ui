package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inbounddetails"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestInboundBadgeClientsAreScopedAndPaged(t *testing.T) {
	router := newInboundInfoTestRouter(t)
	db := database.GetDB()
	const comment = "یادداشت <گروه>"
	const noFullSettings = "test:badge-no-full-settings"
	if err := db.Callback().Query().Before("gorm:query").Register(noFullSettings, func(tx *gorm.DB) {
		for _, column := range tx.Statement.Selects {
			if column == "settings" {
				_ = tx.AddError(errors.New("badge requested full settings for ASCII identities"))
				return
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(noFullSettings) })
	var settings struct {
		Clients []map[string]any `json:"clients"`
	}
	for i := range 1100 {
		settings.Clients = append(settings.Clients, map[string]any{
			"email": fmt.Sprintf("member-%04d", i), "enable": i%2 == 0, "comment": comment, "password": "private-secret",
		})
	}
	encoded, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	ib := model.Inbound{UserId: 1, Tag: "owned-badge", Enable: true, Protocol: model.VLESS, Settings: string(encoded)}
	foreign := model.Inbound{UserId: 2, Tag: "other-badge", Enable: true, Protocol: model.VLESS, Settings: string(encoded)}
	for _, row := range []*model.Inbound{&ib, &foreign} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: ib.Id, Email: "MEMBER-0000", Total: 10, Up: 9, Down: 1}).Error; err != nil {
		t.Fatal(err)
	}
	request := func(id int, args string) (int, bool, inbounddetails.InboundBadgePage) {
		t.Helper()
		response := getInboundInfoTestResponse(router, fmt.Sprintf("%d/clients%s", id, args))
		var envelope struct {
			Success bool
			Obj     inbounddetails.InboundBadgePage
		}
		if response.Code == http.StatusOK {
			if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
				t.Fatalf("decode badge page: %v (%s)", err, response.Body)
			}
			if strings.Contains(response.Body.String(), "private-secret") {
				t.Fatalf("badge leaked a password: %s", response.Body)
			}
		}
		return response.Code, envelope.Success, envelope.Obj
	}
	_, success, page := request(ib.Id, "?category=active&page=2&pageSize=100")
	if !success || !page.Available || page.Total != 549 || len(page.Items) != 100 || !page.HasMore ||
		page.Items[0].Email != "member-0202" || page.Items[99].Email != "member-0400" ||
		page.Items[0].Comment != comment {
		t.Fatalf("unexpected active page: success=%v total=%d items=%v", success, page.Total, page.Items)
	}
	_, success, page = request(ib.Id, "?category=depleted")
	if !success || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Email != "member-0000" {
		t.Fatalf("unexpected depleted page: %+v", page)
	}
	_, success, page = request(ib.Id, "?category=active&page=99&pageSize=100")
	if !success || page.Total != 549 || len(page.Items) != 0 || page.HasMore {
		t.Fatalf("out-of-range badge lost the total: %+v", page)
	}
	_, success, page = request(ib.Id, "?category=online")
	if !success || page.Available || len(page.Items) != 0 {
		t.Fatalf("missing online coverage was interpreted as measured: %+v", page)
	}
	for _, args := range []string{"?category=active%27%20OR%201%3D1", "?page=0", "?pageSize=101", "?revision=invalid"} {
		if _, success, page := request(ib.Id, args); success || len(page.Items) != 0 {
			t.Fatalf("accepted invalid query %s: %+v", args, page)
		}
	}
	if _, success, page := request(foreign.Id, "?category=all"); success || len(page.Items) != 0 {
		t.Fatalf("returned a foreign inbound page: %+v", page)
	}
	if status, _, _ := request(ib.Id, "?anonymous=true"); status != http.StatusUnauthorized {
		t.Fatalf("anonymous badge status = %d", status)
	}

	_, success, first := request(ib.Id, "?category=active&pageSize=1")
	if !success || first.Revision == "" || len(first.Items) != 1 || first.Items[0].Email != "member-0002" {
		t.Fatalf("initial page did not establish a revision: %+v", first)
	}
	next := "?category=active&page=2&pageSize=1&revision=" + first.Revision
	_, success, page = request(ib.Id, next)
	if !success || page.Stale || page.Revision != first.Revision || len(page.Items) != 1 || page.Items[0].Email != "member-0004" {
		t.Fatalf("stable page rejected its revision: %+v", page)
	}
	settings.Clients[4]["comment"] = "new comment"
	updated, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&ib).Update("settings", string(updated)).Error; err != nil {
		t.Fatal(err)
	}
	_, success, page = request(ib.Id, next)
	if !success || page.Stale || len(page.Items) != 1 || page.Items[0].Comment != "new comment" {
		t.Fatalf("comment-only edit disrupted the continuation: %+v", page)
	}
	// Swap category members without changing the count or settings order.
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "MEMBER-0000").Update("up", 0).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: ib.Id, Email: "member-0002", Total: 1, Up: 1}).Error; err != nil {
		t.Fatal(err)
	}
	_, success, page = request(ib.Id, next)
	if !success || !page.Stale || page.Total != first.Total || len(page.Items) != 0 || page.HasMore {
		t.Fatalf("same-count category change yielded an unsafe continuation: %+v", page)
	}

	_, success, first = request(ib.Id, "?category=active&pageSize=1")
	if !success || first.Stale || first.Revision == "" || len(first.Items) != 1 || first.Items[0].Email != "member-0000" {
		t.Fatalf("restarting at page one failed: %+v", first)
	}
	if err := db.Model(&ib).Update("settings", `{"clients":[{"email":"member-0000","enable":true}]}`).Error; err != nil {
		t.Fatal(err)
	}
	_, success, page = request(ib.Id, "?category=active&page=2&pageSize=1&revision="+first.Revision)
	if !success || !page.Stale || page.Total != 1 || len(page.Items) != 0 {
		t.Fatalf("membership shrink yielded an unsafe continuation: %+v", page)
	}
}

func TestInboundBadgeClientsUnsupportedProtocol(t *testing.T) {
	router := newInboundInfoTestRouter(t)
	inbound := model.Inbound{
		UserId: 1, Tag: "unsupported-badge", Enable: true, Protocol: model.Mixed,
		Settings: `{"auth":"password","accounts":[{"user":"legacy-account","pass":"private-secret"}]}`,
	}
	if err := database.GetDB().Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	for _, category := range []string{"all", "active", "disabled", "depleted", "expiring", "online"} {
		response := getInboundInfoTestResponse(router, fmt.Sprintf("%d/clients?category=%s", inbound.Id, category))
		var envelope struct {
			Success bool
			Obj     inbounddetails.InboundBadgePage
		}
		if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		page := envelope.Obj
		if response.Code != http.StatusOK || !envelope.Success || page.Available ||
			page.Total != 0 || page.Items == nil || len(page.Items) != 0 || page.HasMore || page.Stale ||
			page.Revision == "" || strings.Contains(response.Body.String(), "legacy-account") ||
			strings.Contains(response.Body.String(), "private-secret") {
			t.Errorf("%s: expected unavailable badge without accounts, got %s", category, response.Body)
		}
	}
}
