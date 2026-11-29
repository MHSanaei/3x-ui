package service

import (
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
)

func TestSaveExternalTrafficInformRequiresURIWhenEnabled(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	s := new(SettingService)
	const endpoint = "https://example.test/traffic"
	for _, tc := range []struct {
		name, uri, wantURI, wantError string
		enabled                       bool
	}{
		{name: "disabled with no URI"},
		{name: "enabled with a valid URI", enabled: true, uri: " " + endpoint + " ", wantURI: endpoint},
		{name: "enabled with an empty URI", enabled: true, wantURI: endpoint, wantError: "external traffic inform URI is required when enabled"},
		{name: "enabled with a whitespace URI", enabled: true, uri: " \t ", wantURI: endpoint, wantError: "external traffic inform URI is required when enabled"},
		{name: "disable and clear"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings, err := s.GetAllSetting()
			if err != nil {
				t.Fatal(err)
			}
			settings.ExternalTrafficInformEnable, settings.ExternalTrafficInformURI = tc.enabled, tc.uri
			err = s.UpdateAllSetting(settings, SecretClears{})
			if tc.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || err.Error() != tc.wantError {
				t.Errorf("save error = %v, want %q", err, tc.wantError)
			}
			stored, err := s.GetAllSetting()
			if err != nil {
				t.Fatal(err)
			}
			if stored.ExternalTrafficInformEnable != tc.enabled || stored.ExternalTrafficInformURI != tc.wantURI {
				t.Errorf("stored settings = (%t, %q), want (%t, %q)", stored.ExternalTrafficInformEnable, stored.ExternalTrafficInformURI, tc.enabled, tc.wantURI)
			}
		})
	}
}
