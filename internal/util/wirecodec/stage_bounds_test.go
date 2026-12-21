package wirecodec

import (
	"errors"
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
		{name: "exact limit", settings: `{"clients":[{"id":"1"},{"id":"2"}],"unknown":{"nested":[[1,2,3]]}}`, max: 2, want: 2},
		{name: "vless over cap", settings: `{"clients":[{"id":"1"},{"id":"2"},{"id":"3"}]}`, max: 2, wantErr: ErrStageMembershipLimit},
		{name: "wireguard peers", settings: `{"peers":[{"publicKey":"a"},{"publicKey":"b"}]}`, max: 2, want: 2},
		{name: "http accounts", settings: `{"accounts":[{"user":"a","pass":"b"}]}`, max: 2, want: 1},
		{name: "uppercase clients", settings: `{"CLIENTS":[{"id":"1"},{"id":"2"}]}`, max: 2, want: 2},
		{name: "mixed case clients", settings: `{"ClIeNtS":[{"id":"1"}]}`, max: 2, want: 1},
		{name: "uppercase peers", settings: `{"PEERS":[{"publicKey":"a"}]}`, max: 2, want: 1},
		{name: "uppercase accounts", settings: `{"ACCOUNTS":[{"user":"a"},{"user":"b"}]}`, max: 2, want: 2},
		{name: "uppercase over cap", settings: `{"CLIENTS":[{"id":"1"},{"id":"2"},{"id":"3"}]}`, max: 2, wantErr: ErrStageMembershipLimit},
		{name: "mixed recognized keys", settings: `{"clients":[{"id":"1"}],"PEERS":[{"publicKey":"a"}],"Accounts":[{"user":"u"}]}`, max: 3, want: 3},
		{name: "mixed recognized keys over cap", settings: `{"clients":[{"id":"1"}],"PEERS":[{"publicKey":"a"}]}`, max: 1, wantErr: ErrStageMembershipLimit},
		{name: "duplicate case variants sum", settings: `{"clients":[{"id":"1"}],"CLIENTS":[{"id":"2"},{"id":"3"}]}`, max: 3, want: 3},
		{name: "duplicate case variants over cap", settings: `{"clients":[{"id":"1"}],"CLIENTS":[{"id":"2"}]}`, max: 1, wantErr: ErrStageMembershipLimit},
		{name: "duplicate exact keys sum", settings: `{"peers":[{"publicKey":"a"}],"peers":[{"publicKey":"b"}]}`, max: 2, want: 2},
		{name: "nested membership names are not top level", settings: `{"decryption":"none","nested":{"clients":[{"id":"1"},{"id":"2"}],"accounts":[{"user":"a"}]}}`, max: 1, want: 0},
		{name: "malformed json", settings: `{"clients":[`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "non-array membership", settings: `{"clients":{"id":"1"}}`, max: 10, wantErr: ErrStageSettingsInvalid},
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

func TestIsStagedInboundProtocol(t *testing.T) {
	if !IsStagedInboundProtocol("vless") {
		t.Fatal("vless must be qualified for v1 staged reconciliation")
	}
	for _, proto := range []string{"", "VLESS", "vmess", "trojan", "shadowsocks", "mtproto", "tuic", "amneziawg"} {
		if IsStagedInboundProtocol(proto) {
			t.Fatalf("IsStagedInboundProtocol(%q) = true, want false", proto)
		}
	}
}
