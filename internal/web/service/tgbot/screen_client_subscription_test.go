package tgbot

import (
	"net/url"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// The bot has no request host of its own. It must borrow the host the panel was
// opened on instead of falling back to localhost.
func TestSubscriptionURLUsesPanelHost(t *testing.T) {
	service.ForgetPanelHost()
	t.Cleanup(service.ForgetPanelHost)
	tb := initReportDB(t)
	seedClientForTgUser(t, 4242, "url@x")
	service.RememberPanelHost("panel.example.com")

	subURL, _, err := tb.buildSubscriptionURLs("url@x")
	if err != nil {
		t.Fatalf("buildSubscriptionURLs: %v", err)
	}
	if strings.Contains(subURL, "localhost") {
		t.Fatalf("subscription URL points at localhost: %q", subURL)
	}
	parsed, err := url.Parse(subURL)
	if err != nil {
		t.Fatalf("parse %q: %v", subURL, err)
	}
	if parsed.Hostname() != "panel.example.com" {
		t.Errorf("subscription host = %q, want the panel host", parsed.Hostname())
	}
	if !strings.HasSuffix(subURL, "/sub-url@x") {
		t.Errorf("subscription URL = %q, want it to end with the client SubID", subURL)
	}
}

// A configured subURI is a reverse-proxy address and stays authoritative.
func TestSubscriptionURLPrefersConfiguredSubURI(t *testing.T) {
	service.ForgetPanelHost()
	t.Cleanup(service.ForgetPanelHost)
	tb := initReportDB(t)
	seedClientForTgUser(t, 4242, "url@x")
	service.RememberPanelHost("panel.example.com")
	db := database.GetDB()
	if err := db.Where("key = ?", "subURI").Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Setting{Key: "subURI", Value: "https://sub.example.com/custom/"}).Error; err != nil {
		t.Fatal(err)
	}

	subURL, _, err := tb.buildSubscriptionURLs("url@x")
	if err != nil {
		t.Fatalf("buildSubscriptionURLs: %v", err)
	}
	if subURL != "https://sub.example.com/custom/sub-url@x" {
		t.Errorf("subscription URL = %q, want the configured subURI", subURL)
	}
}
