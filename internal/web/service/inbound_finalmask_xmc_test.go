package service

import (
	"encoding/json"
	"strings"
	"testing"
)

const completeXmcProfile = `{"username":"Notch","uuid":"069a79f4-44e9-4726-a5be-fca90e38aaf5","texturesValue":"dmFsdWU=","texturesSignature":"c2ln"}`

func TestValidateFinalMaskXmcProfiles(t *testing.T) {
	tests := []struct {
		name           string
		streamSettings string
		wantErr        bool
	}{
		{
			name:           "empty streamSettings",
			streamSettings: "",
			wantErr:        false,
		},
		{
			name:           "no finalmask",
			streamSettings: `{"network":"tcp","security":"none"}`,
			wantErr:        false,
		},
		{
			name:           "non-xmc mask is untouched",
			streamSettings: `{"finalmask":{"tcp":[{"type":"fragment","settings":{"packets":"tlshello"}}]}}`,
			wantErr:        false,
		},
		{
			name:           "xmc with a complete profile",
			streamSettings: `{"finalmask":{"tcp":[{"type":"xmc","settings":{"hostname":"mc.example.com","password":"pw","profiles":[` + completeXmcProfile + `]}}]}}`,
			wantErr:        false,
		},
		{
			name:           "legacy usernames shape without profiles",
			streamSettings: `{"finalmask":{"tcp":[{"type":"xmc","settings":{"hostname":"mc.example.com","password":"pw","usernames":["Dream"]}}]}}`,
			wantErr:        true,
		},
		{
			name:           "xmc with an empty profiles array",
			streamSettings: `{"finalmask":{"tcp":[{"type":"xmc","settings":{"password":"pw","profiles":[]}}]}}`,
			wantErr:        true,
		},
		{
			name:           "profile missing the textures signature",
			streamSettings: `{"finalmask":{"tcp":[{"type":"xmc","settings":{"password":"pw","profiles":[{"username":"Notch","uuid":"069a79f4-44e9-4726-a5be-fca90e38aaf5","texturesValue":"dmFsdWU=","texturesSignature":""}]}}]}}`,
			wantErr:        true,
		},
		{
			name:           "profile with an unparseable uuid",
			streamSettings: `{"finalmask":{"tcp":[{"type":"xmc","settings":{"password":"pw","profiles":[{"username":"Notch","uuid":"not-a-uuid","texturesValue":"dmFsdWU=","texturesSignature":"c2ln"}]}}]}}`,
			wantErr:        true,
		},
		{
			name:           "profile with an out-of-range username",
			streamSettings: `{"finalmask":{"tcp":[{"type":"xmc","settings":{"password":"pw","profiles":[{"username":"ab","uuid":"069a79f4-44e9-4726-a5be-fca90e38aaf5","texturesValue":"dmFsdWU=","texturesSignature":"c2ln"}]}}]}}`,
			wantErr:        true,
		},
		{
			name:           "one complete and one incomplete profile",
			streamSettings: `{"finalmask":{"tcp":[{"type":"xmc","settings":{"password":"pw","profiles":[` + completeXmcProfile + `,{"username":"Herobrine","uuid":"","texturesValue":"","texturesSignature":""}]}}]}}`,
			wantErr:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateFinalMaskXmc(tt.streamSettings)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateFinalMaskXmc(%q) error = %v, wantErr %v", tt.streamSettings, err, tt.wantErr)
			}
		})
	}
}

// xray-core 26.12.22 lets a Yggdrasil API replace the profiles and the password, and refuses
// malformed new keys; the save reports the loader's own reason.
func TestValidateFinalMaskXmcFollowsTheCore(t *testing.T) {
	const refused = "XMC finalmask refused by Xray-core: "
	signed := `"password":"pw","profiles":[` + completeXmcProfile + `]`
	tests := []struct{ name, settings, want string }{
		{"yggdrasil needs neither profiles nor password", `{"yggdrasil":{"api":"https://skin.test/api/yggdrasil"}}`, ""},
		{
			"every new key", `{` + signed + `,"paddings":[{"length":"44","direction":"c2s","delay":"50-150"}],"dataChannel":"acme:a","paddingChannel":"acme:b","protocolVersion":775}`,
			"",
		},
		{"empty password", `{"password":"","profiles":[` + completeXmcProfile + `]}`, refused + "empty password"},
		{
			"password over one RSA block", `{"password":"` + strings.Repeat("p", 114) + `","profiles":[` + completeXmcProfile + `]}`,
			refused + "minecraft password is longer than 113 bytes",
		},
		{
			"vanilla channel", `{` + signed + `,"dataChannel":"minecraft:brand"}`,
			refused + `minecraft channels: data channel: channel id "minecraft:brand" uses the vanilla "minecraft" namespace; vanilla custom payload ids belong to the game`,
		},
		{"half an account", `{"yggdrasil":{"api":"https://skin.test","username":"u"}}`, refused + "minecraft yggdrasil username and password must be set together"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ""
			if err := validateFinalMaskXmc(`{"finalmask":{"tcp":[{"type":"xmc","settings":` + tt.settings + `}]}}`); err != nil {
				got = strings.TrimSpace(err.Error())
			}
			if got != tt.want {
				t.Fatalf("validateFinalMaskXmc = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestStripRefusedXmcMasks(t *testing.T) {
	tests := []struct {
		name        string
		stream      string
		wantDropped int
		wantStream  string
	}{
		{
			name:        "legacy usernames mask is dropped and finalmask removed",
			stream:      `{"network":"tcp","finalmask":{"tcp":[{"type":"xmc","settings":{"usernames":["Dream"],"password":"pw"}}]}}`,
			wantDropped: 1,
			wantStream:  `{"network":"tcp"}`,
		},
		{
			name:        "complete mask is kept",
			stream:      `{"finalmask":{"tcp":[{"type":"xmc","settings":{"password":"pw","profiles":[` + completeXmcProfile + `]}}]}}`,
			wantDropped: 0,
			wantStream:  `{"finalmask":{"tcp":[{"type":"xmc","settings":{"password":"pw","profiles":[` + completeXmcProfile + `]}}]}}`,
		},
		{
			name:        "a yggdrasil mask without profiles is kept",
			stream:      `{"finalmask":{"tcp":[{"type":"xmc","settings":{"yggdrasil":{"api":"https://skin.test"}}}]}}`,
			wantDropped: 0,
			wantStream:  `{"finalmask":{"tcp":[{"type":"xmc","settings":{"yggdrasil":{"api":"https://skin.test"}}}]}}`,
		},
		{
			name:        "sibling masks survive the drop",
			stream:      `{"finalmask":{"tcp":[{"type":"xmc","settings":{"usernames":["Dream"]}},{"type":"fragment","settings":{"packets":"tlshello"}}]}}`,
			wantDropped: 1,
			wantStream:  `{"finalmask":{"tcp":[{"type":"fragment","settings":{"packets":"tlshello"}}]}}`,
		},
		{
			name:        "udp masks are preserved when tcp empties out",
			stream:      `{"finalmask":{"tcp":[{"type":"xmc","settings":{}}],"udp":[{"type":"salamander"}]}}`,
			wantDropped: 1,
			wantStream:  `{"finalmask":{"udp":[{"type":"salamander"}]}}`,
		},
		{
			name:        "stream without finalmask is untouched",
			stream:      `{"network":"tcp","security":"tls"}`,
			wantDropped: 0,
			wantStream:  `{"network":"tcp","security":"tls"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stream map[string]any
			if err := json.Unmarshal([]byte(tt.stream), &stream); err != nil {
				t.Fatalf("unmarshal stream: %v", err)
			}

			dropped, _ := stripRefusedXmcMasks(stream)
			if dropped != tt.wantDropped {
				t.Errorf("stripRefusedXmcMasks dropped = %d, want %d", dropped, tt.wantDropped)
			}

			var want map[string]any
			if err := json.Unmarshal([]byte(tt.wantStream), &want); err != nil {
				t.Fatalf("unmarshal wantStream: %v", err)
			}
			got, err := json.Marshal(stream)
			if err != nil {
				t.Fatalf("marshal stream: %v", err)
			}
			wantJSON, err := json.Marshal(want)
			if err != nil {
				t.Fatalf("marshal want: %v", err)
			}
			if string(got) != string(wantJSON) {
				t.Errorf("stream after strip = %s, want %s", got, wantJSON)
			}
		})
	}
}
