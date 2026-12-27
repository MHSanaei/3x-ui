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
		{name: "empty clients array", settings: `{"clients":[],"decryption":"none"}`, max: 10, want: 0},
		{name: "vless clients", settings: `{"clients":[{"id":"1"},{"id":"2"}],"decryption":"none"}`, max: 2, want: 2},
		{name: "exact limit", settings: `{"clients":[{"id":"1"},{"id":"2"}],"unknown":{"nested":[[1,2,3]]}}`, max: 2, want: 2},
		{name: "vless over cap", settings: `{"clients":[{"id":"1"},{"id":"2"},{"id":"3"}]}`, max: 2, wantErr: ErrStageMembershipLimit},
		{name: "empty settings rejected", settings: "", max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "missing clients rejected", settings: `{"decryption":"none"}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "null clients rejected", settings: `{"clients":null,"decryption":"none"}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "uppercase clients rejected", settings: `{"CLIENTS":[{"id":"1"}]}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "mixed case clients rejected", settings: `{"ClIeNtS":[{"id":"1"}]}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "duplicate clients rejected", settings: `{"clients":[{"id":"1"}],"clients":[{"id":"2"}]}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "duplicate case variant clients rejected", settings: `{"clients":[{"id":"1"}],"CLIENTS":[{"id":"2"}]}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "users alias rejected", settings: `{"users":[{"id":"1"}],"decryption":"none"}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "clients plus users rejected", settings: `{"clients":[{"id":"1"}],"users":[{"id":"2"}]}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "peers key rejected", settings: `{"clients":[],"peers":[{"publicKey":"a"}]}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "accounts key rejected", settings: `{"clients":[],"accounts":[{"user":"a"}]}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "nested membership names ignored when root clients exists", settings: `{"clients":[{"id":"1"}],"nested":{"users":[{"id":"2"}],"clients":[{"id":"3"}]}}`, max: 1, want: 1},
		{name: "malformed json", settings: `{"clients":[`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "non-array clients", settings: `{"clients":{"id":"1"}}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "non-object client entry rejected", settings: `{"clients":[123]}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "null client entry rejected", settings: `{"clients":[null]}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "case variant client flow rejected", settings: `{"clients":[{"id":"1","email":"a@x","Flow":"xtls-rprx-vision"}]}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "case variant client email rejected", settings: `{"clients":[{"id":"1","Email":"a@x"}]}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "case variant client enable rejected", settings: `{"clients":[{"id":"1","Enable":false}]}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "duplicate client flow rejected", settings: `{"clients":[{"id":"1","flow":"","flow":"xtls-rprx-vision"}]}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "non-string client id rejected", settings: `{"clients":[{"id":123}]}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "non-bool client enable rejected", settings: `{"clients":[{"id":"1","enable":"true"}]}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "case variant top-level Flow rejected", settings: `{"Flow":"xtls-rprx-vision","clients":[]}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "disabled client with legitimate metadata accepted", settings: `{"clients":[{"id":"1","email":"a@x","enable":false,"flow":"","totalGB":100,"customMeta":{"k":"v"}}]}`, max: 10, want: 1},
		{name: "trailing tokens", settings: `{"clients":[]} {}`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "non-object root", settings: `[]`, max: 10, wantErr: ErrStageSettingsInvalid},
		{name: "excessive nesting", settings: `{"clients":[],` + `"a":` + strings.Repeat(`{"b":`, 40) + `1` + strings.Repeat(`}`, 40) + `}`, max: 10, wantErr: ErrStageSettingsInvalid},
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

func TestValidateStagedVLESSPayloadMetadataBounds(t *testing.T) {
	baseSettings := `{"clients":[{"id":"1"},{"id":"2"}],"decryption":"none"}`
	if got, err := ValidateStagedVLESSPayload(baseSettings, `{"network":"tcp","security":"none"}`, `{"enabled":false}`, 10, 512, 64, StageMaxClientTokens); err != nil || got != 2 {
		t.Fatalf("valid payload = (%d, %v), want (2, nil)", got, err)
	}
	// Large roster is permitted while non-roster metadata stays below byte and token caps.
	largeRoster := `{"clients":[` + strings.Repeat(`{"id":"11111111-1111-4111-8111-111111111111","email":"u@test"},`, 50) + `{"id":"22222222-2222-4222-8222-222222222222","email":"z@test"}],"decryption":"none"}`
	if got, err := ValidateStagedVLESSPayload(largeRoster, `{"network":"tcp"}`, `{"enabled":false}`, 100, 128, 32, StageMaxClientTokens); err != nil || got != 51 {
		t.Fatalf("large roster with small metadata = (%d, %v), want (51, nil)", got, err)
	}
	// Oversized streamSettings, sniffing, or non-roster settings field must fail with ErrStageMetadataLimit.
	if _, err := ValidateStagedVLESSPayload(baseSettings, `{"pad":"`+strings.Repeat("x", 200)+`"}`, `{}`, 10, 128, 64, StageMaxClientTokens); !errors.Is(err, ErrStageMetadataLimit) {
		t.Fatalf("oversized streamSettings err = %v, want ErrStageMetadataLimit", err)
	}
	if _, err := ValidateStagedVLESSPayload(baseSettings, `{}`, `{"pad":"`+strings.Repeat("y", 200)+`"}`, 10, 128, 64, StageMaxClientTokens); !errors.Is(err, ErrStageMetadataLimit) {
		t.Fatalf("oversized sniffing err = %v, want ErrStageMetadataLimit", err)
	}
	if _, err := ValidateStagedVLESSPayload(`{"clients":[],"pad":"`+strings.Repeat("z", 200)+`"}`, `{}`, `{}`, 10, 128, 64, StageMaxClientTokens); !errors.Is(err, ErrStageMetadataLimit) {
		t.Fatalf("oversized non-roster settings err = %v, want ErrStageMetadataLimit", err)
	}
	// High non-roster token fan-out must fail with ErrStageMetadataLimit.
	manyTokens := `{"arr":[` + strings.Repeat(`1,`, 40) + `1]}`
	if _, err := ValidateStagedVLESSPayload(baseSettings, manyTokens, `{}`, 10, 4096, 30, StageMaxClientTokens); !errors.Is(err, ErrStageMetadataLimit) {
		t.Fatalf("excessive non-roster tokens err = %v, want ErrStageMetadataLimit", err)
	}
	// Lowered per-client token budget rejects bloated client objects while preserving normal objects.
	bloatedClient := `{"clients":[{"id":"1","email":"a@x","extra":[1,2,3,4,5,6,7,8,9,10]}],"decryption":"none"}`
	if _, err := ValidateStagedVLESSPayload(bloatedClient, `{}`, `{}`, 10, 4096, 256, 12); !errors.Is(err, ErrStageMetadataLimit) {
		t.Fatalf("excessive client tokens err = %v, want ErrStageMetadataLimit", err)
	}
	// Excessive nesting in streamSettings or sniffing must fail with ErrStageSettingsInvalid.
	deep := strings.Repeat(`{"a":`, 35) + `1` + strings.Repeat(`}`, 35)
	if _, err := ValidateStagedVLESSPayload(baseSettings, deep, `{}`, 10, 4096, 256, StageMaxClientTokens); !errors.Is(err, ErrStageSettingsInvalid) {
		t.Fatalf("deep streamSettings err = %v, want ErrStageSettingsInvalid", err)
	}
	if _, err := ValidateStagedVLESSPayload(baseSettings, `{}`, deep, 10, 4096, 256, StageMaxClientTokens); !errors.Is(err, ErrStageSettingsInvalid) {
		t.Fatalf("deep sniffing err = %v, want ErrStageSettingsInvalid", err)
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
