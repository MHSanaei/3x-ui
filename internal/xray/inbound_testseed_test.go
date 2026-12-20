package xray

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestInboundTestseedMatchesTheDecoder(t *testing.T) {
	seed := []uint32{800, 400, 800, 128}
	cases := []struct {
		name     string
		protocol string
		settings string
		want     []uint32
	}{
		{"canonical", "vless", `{"clients":[],"testseed":[800,400,800,128]}`, seed},
		{"case variant", "vless", `{"clients":[],"TestSeed":[800,400,800,128]}`, seed},
		{"escaped key", "vless", `{"clients":[],"test\u0073eed":[800,400,800,128]}`, seed},
		{"long s", "vless", `{"clients":[],"teſtseed":[800,400,800,128]}`, seed},
		{"escaped long s", "vless", `{"clients":[],"te\u017Ftseed":[800,400,800,128]}`, seed},
		{"escaped symbol only", "vless", `{"clients":[{"email":"a\u0026b\u003c"}]}`, nil},
		{"absent", "vless", `{"clients":[{"email":"a&b"}],"decryption":"none"}`, nil},
		{"malformed", "vless", `{"testseed":[800,400`, nil},
		{"zero bound", "vless", `{"testseed":[900,0,900,256]}`, nil},
		{"not vless", "vmess", `{"testseed":[800,400,800,128]}`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := InboundTestseed(tc.protocol, tc.settings); !slices.Equal(got, tc.want) {
				t.Fatalf("InboundTestseed = %v, want %v", got, tc.want)
			}
			// The guard must never skip settings the decoder would read a testseed from.
			if tc.protocol == "vless" && vlessSettingsTestseed([]byte(tc.settings)) != nil && !mayHaveTestseedKey(tc.settings) {
				t.Fatal("guard skipped settings that hold a testseed")
			}
		})
	}
}

// Ordinary settings without a testseed must stay on the fast path, without a decode.
func TestMayHaveTestseedKeySkipsOrdinarySettings(t *testing.T) {
	for _, settings := range []string{
		`{"clients":[{"email":"a\u0026b\u003c","flow":"xtls-rprx-vision"}],"decryption":"none","fallbacks":[]}`,
		largeSettings(200, ""),
	} {
		if mayHaveTestseedKey(settings) {
			t.Fatalf("guard flagged settings without a testseed: %.80s", settings)
		}
	}
}

func TestWithInboundTestseedKeepsTheUserSeed(t *testing.T) {
	own := map[string]any{"email": "a", "testseed": []any{float64(100), float64(50), float64(100), float64(64)}}
	if got := WithInboundTestseed("vless", `{"testseed":[800,400,800,128]}`, own); got["testseed"] == nil || got["testseed"].([]any)[0] != float64(100) {
		t.Fatalf("user seed replaced: %v", got["testseed"])
	}
	user := map[string]any{"email": "b"}
	got := WithInboundTestseed("vless", `{"testseed":[800,400,800,128]}`, user)
	if !slices.Equal(got["testseed"].([]uint32), []uint32{800, 400, 800, 128}) || user["testseed"] != nil {
		t.Fatalf("got %v, input %v", got, user)
	}
}

// largeSettings is a VLESS settings document with n clients, like a busy inbound.
func largeSettings(n int, testseed string) string {
	clients := make([]map[string]any, n)
	for i := range clients {
		clients[i] = map[string]any{"id": fmt.Sprintf("%08d-1111-4111-8111-111111111111", i), "email": fmt.Sprintf("user-%d@example.test", i), "flow": "xtls-rprx-vision", "limitIp": 2, "totalGB": 0, "expiryTime": 0, "enable": true, "subId": strings.Repeat("s", 16)}
	}
	data, _ := json.Marshal(map[string]any{"clients": clients, "decryption": "none"})
	if testseed != "" {
		return strings.TrimSuffix(string(data), "}") + `,"testseed":` + testseed + "}"
	}
	return string(data)
}

func BenchmarkInboundTestseed(b *testing.B) {
	for _, tc := range []struct{ name, seed string }{{"no seed", ""}, {"seeded", "[800,400,800,128]"}} {
		settings := largeSettings(20000, tc.seed)
		b.Run(fmt.Sprintf("%s/%dKB", tc.name, len(settings)/1024), func(b *testing.B) {
			b.SetBytes(int64(len(settings)))
			for b.Loop() {
				InboundTestseed("vless", settings)
			}
		})
	}
}
