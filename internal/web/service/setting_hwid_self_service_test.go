package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin/binding"

	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
)

func TestSubHwidSelfServiceSettingsSurviveOlderPayload(t *testing.T) {
	setupSettingTestDB(t)
	s := &SettingService{}

	settings, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if settings.SubHwidSelfServiceEnable == nil || *settings.SubHwidSelfServiceEnable {
		t.Fatalf("default subHwidSelfServiceEnable = %v, want false", settings.SubHwidSelfServiceEnable)
	}
	if settings.SubHwidSelfServiceCooldownHours == nil || *settings.SubHwidSelfServiceCooldownHours != 24 {
		t.Fatalf("default subHwidSelfServiceCooldownHours = %v, want 24", settings.SubHwidSelfServiceCooldownHours)
	}

	// Out-of-range cooldown rejected.
	badLow := -1
	settings.SubHwidSelfServiceCooldownHours = &badLow
	if err := s.UpdateAllSetting(settings, SecretClears{}); err == nil {
		t.Fatal("expected error for negative cooldown")
	}
	badHigh := MaxSubHwidSelfServiceCooldownHours + 1
	settings.SubHwidSelfServiceCooldownHours = &badHigh
	if err := s.UpdateAllSetting(settings, SecretClears{}); err == nil {
		t.Fatal("expected error for cooldown above max")
	}

	enabled := true
	cooldown := 48
	settings.SubHwidSelfServiceEnable = &enabled
	settings.SubHwidSelfServiceCooldownHours = &cooldown
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatalf("save self-service settings: %v", err)
	}

	reloaded, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.SubHwidSelfServiceEnable == nil || !*reloaded.SubHwidSelfServiceEnable ||
		reloaded.SubHwidSelfServiceCooldownHours == nil || *reloaded.SubHwidSelfServiceCooldownHours != 48 {
		t.Fatalf("reloaded = %v / %v, want true / 48", reloaded.SubHwidSelfServiceEnable, reloaded.SubHwidSelfServiceCooldownHours)
	}

	// Legacy JSON payload omitting both keys preserves stored values.
	encoded, err := json.Marshal(reloaded)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "subHwidSelfServiceEnable")
	delete(fields, "subHwidSelfServiceCooldownHours")
	fields["pageSize"] = json.RawMessage("35")
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	var decoded entity.AllSetting
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateAllSetting(&decoded, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	afterJSON, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if afterJSON.PageSize != 35 || afterJSON.SubHwidSelfServiceEnable == nil || !*afterJSON.SubHwidSelfServiceEnable ||
		afterJSON.SubHwidSelfServiceCooldownHours == nil || *afterJSON.SubHwidSelfServiceCooldownHours != 48 {
		t.Fatalf("after legacy JSON = page %d enable %v cooldown %v", afterJSON.PageSize, afterJSON.SubHwidSelfServiceEnable, afterJSON.SubHwidSelfServiceCooldownHours)
	}

	// Legacy form payload omitting both keys preserves stored values.
	form := make(url.Values, len(fields))
	for k, v := range fields {
		var str string
		if err := json.Unmarshal(v, &str); err != nil {
			str = string(v)
		}
		form.Set(k, str)
	}
	form.Set("pageSize", "36")
	req := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var legacyForm entity.AllSetting
	if err := binding.Form.Bind(req, &legacyForm); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateAllSetting(&legacyForm, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	afterForm, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if afterForm.PageSize != 36 || afterForm.SubHwidSelfServiceEnable == nil || !*afterForm.SubHwidSelfServiceEnable ||
		afterForm.SubHwidSelfServiceCooldownHours == nil || *afterForm.SubHwidSelfServiceCooldownHours != 48 {
		t.Fatalf("after legacy form = page %d enable %v cooldown %v", afterForm.PageSize, afterForm.SubHwidSelfServiceEnable, afterForm.SubHwidSelfServiceCooldownHours)
	}

	// Explicit false and 0 save cleanly.
	disabled := false
	zero := 0
	afterForm.SubHwidSelfServiceEnable = &disabled
	afterForm.SubHwidSelfServiceCooldownHours = &zero
	if err := s.UpdateAllSetting(afterForm, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	afterReset, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if afterReset.SubHwidSelfServiceEnable == nil || *afterReset.SubHwidSelfServiceEnable ||
		afterReset.SubHwidSelfServiceCooldownHours == nil || *afterReset.SubHwidSelfServiceCooldownHours != 0 {
		t.Fatalf("after reset = %v / %v, want false / 0", afterReset.SubHwidSelfServiceEnable, afterReset.SubHwidSelfServiceCooldownHours)
	}
}
