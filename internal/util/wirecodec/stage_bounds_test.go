package wirecodec

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestCountInboundSettingsMemberships(t *testing.T) {
	tests := []struct {
		name     string
		settings string
		max      int
		want     int
		wantErr  error
	}{
		{name: "empty", settings: "", max: 10, want: 0},
		{name: "null clients", settings: `{"clients":null,"decryption":"none"}`, max: 10, want: 0},
		{name: "vless clients", settings: `{"clients":[{"id":"1"},{"id":"2"}],"decryption":"none"}`, max: 2, want: 2},
		{name: "vless over cap", settings: `{"clients":[{"id":"1"},{"id":"2"},{"id":"3"}]}`, max: 2, wantErr: ErrStageMembershipLimit},
		{name: "wireguard peers", settings: `{"peers":[{"publicKey":"a"},{"publicKey":"b"}]}`, max: 2, want: 2},
		{name: "http accounts", settings: `{"accounts":[{"user":"a","pass":"b"}]}`, max: 2, want: 1},
		{name: "combined keys over cap", settings: `{"clients":[{"id":"1"}],"peers":[{"publicKey":"a"}]}`, max: 1, wantErr: ErrStageMembershipLimit},
		{name: "malformed json", settings: `{"clients":[`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "trailing tokens", settings: `{"clients":[]} {}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "non-object root", settings: `[]`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "excessive nesting", settings: strings.Repeat(`{"a":`, 40) + `1` + strings.Repeat(`}`, 40), max: 10, wantErr: ErrStageSettingsInvalid},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CountInboundSettingsMemberships(tc.settings, tc.max)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got (%d, %v), want (%d, nil)", got, err, tc.want)
			}
		})
	}
}

func TestLookupStageConfigErrors(t *testing.T) {
	cases := []struct {
		code   string
		status int
	}{
		{StageTooLargeCode, http.StatusRequestEntityTooLarge},
		{StageBusyCode, http.StatusTooManyRequests},
		{StageBusyCode, http.StatusServiceUnavailable},
		{StageStaleCode, http.StatusConflict},
		{StageIntegrityFailedCode, http.StatusBadRequest},
		{StageInvalidRequestCode, http.StatusBadRequest},
	}
	for _, tc := range cases {
		got, ok := LookupConfigError(tc.code, tc.status)
		if !ok || got.Code != tc.code || got.Message == "" {
			t.Fatalf("LookupConfigError(%q, %d) = (%+v, %t)", tc.code, tc.status, got, ok)
		}
	}
}
