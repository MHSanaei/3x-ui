package controller

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inboundsummary"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestInboundSummaryReturnsOwnedCountsWithoutClientDetails(t *testing.T) {
	router := newInboundInfoTestRouter(t)
	db := database.GetDB()
	owned := model.Inbound{
		UserId: 1, Tag: "owned", Remark: "owned", Enable: true, Protocol: model.VLESS,
		Settings: `{"clients":[{"email":"private-email","enable":true,"password":"private-secret"},{"email":"no-stats","enable":true},{"email":"","enable":true}]}`,
	}
	foreign := model.Inbound{UserId: 2, Tag: "foreign", Remark: "foreign", Enable: true, Protocol: model.VLESS}
	if err := db.Create(&[]model.Inbound{owned, foreign}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("tag = ?", owned.Tag).First(&owned).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: owned.Id, Email: "PRIVATE-EMAIL", Total: 10, Up: 9, Down: 1}).Error; err != nil {
		t.Fatal(err)
	}
	response := getInboundInfoTestResponse(router, "summary")
	if response.Code != http.StatusOK {
		t.Fatalf("owned summary response = %d %s", response.Code, response.Body)
	}
	var envelope struct {
		Success bool
		Obj     []inboundsummary.Row
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	want := inboundsummary.Counts{Total: 3, Active: 1, Depleted: 1}
	if !envelope.Success || len(envelope.Obj) != 1 || envelope.Obj[0].ID != owned.Id ||
		envelope.Obj[0].Counts != want || envelope.Obj[0].Online != nil {
		t.Fatalf("unexpected summary: %s", response.Body)
	}
	for _, forbidden := range []string{"private-email", "private-secret", "foreign", "clientStats", "settings"} {
		if strings.Contains(response.Body.String(), forbidden) {
			t.Fatalf("summary disclosed %q: %s", forbidden, response.Body)
		}
	}
	if anonymous := getInboundInfoTestResponse(router, "summary?anonymous=true"); anonymous.Code == http.StatusOK {
		t.Fatalf("anonymous summary was accepted: %s", anonymous.Body)
	}
}
