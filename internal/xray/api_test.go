package xray

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/xtls/xray-core/proxy/vless"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestRemoveUserGuardsNilHandlerClient(t *testing.T) {
	err := (&XrayAPI{}).RemoveUser("in-443-tcp", "user@example.com")
	if err == nil {
		t.Fatal("RemoveUser with an uninitialized HandlerServiceClient must return an error")
	}
}

func TestGetRequiredUserString_Present(t *testing.T) {
	user := map[string]any{"email": "alice@example.com"}
	got, err := getRequiredUserString(user, "email")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "alice@example.com" {
		t.Fatalf("got %q, want %q", got, "alice@example.com")
	}
}

func TestGetRequiredUserString_Missing(t *testing.T) {
	user := map[string]any{}
	if _, err := getRequiredUserString(user, "email"); err == nil {
		t.Fatal("expected error for missing key")
	}
}

func TestGetRequiredUserString_NilValue(t *testing.T) {
	user := map[string]any{"email": nil}
	if _, err := getRequiredUserString(user, "email"); err == nil {
		t.Fatal("expected error for nil value")
	}
}

func TestGetRequiredUserString_WrongType(t *testing.T) {
	user := map[string]any{"email": 42}
	_, err := getRequiredUserString(user, "email")
	if err == nil {
		t.Fatal("expected error for non-string value")
	}
	if !strings.Contains(err.Error(), "invalid type") {
		t.Fatalf("expected %q in error, got: %v", "invalid type", err)
	}
}

func TestGetOptionalUserString_Present(t *testing.T) {
	user := map[string]any{"flow": "xtls-rprx-vision"}
	got, err := getOptionalUserString(user, "flow")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "xtls-rprx-vision" {
		t.Fatalf("got %q, want %q", got, "xtls-rprx-vision")
	}
}

func TestGetOptionalUserString_MissingReturnsEmptyNoError(t *testing.T) {
	user := map[string]any{}
	got, err := getOptionalUserString(user, "flow")
	if err != nil {
		t.Fatalf("unexpected error for missing optional field: %v", err)
	}
	if got != "" {
		t.Fatalf("got %q, want empty string", got)
	}
}

func TestGetOptionalUserString_NilReturnsEmptyNoError(t *testing.T) {
	user := map[string]any{"flow": nil}
	got, err := getOptionalUserString(user, "flow")
	if err != nil {
		t.Fatalf("unexpected error for nil optional field: %v", err)
	}
	if got != "" {
		t.Fatalf("got %q, want empty string", got)
	}
}

func TestGetOptionalUserString_WrongTypeErrors(t *testing.T) {
	user := map[string]any{"flow": []string{"a", "b"}}
	if _, err := getOptionalUserString(user, "flow"); err == nil {
		t.Fatal("expected error for non-string optional value")
	}
}

func TestHandlerRemovalConfirmed(t *testing.T) {
	const absent = "not enough information for making a decision"
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, true},
		{"unknown absence", status.Error(codes.Unknown, absent), true},
		{"normalized absence", status.Error(codes.Unknown, "  NOT ENOUGH INFORMATION FOR MAKING A DECISION  "), true},
		{"wrapped absence", fmt.Errorf("remove handler: %w", status.Error(codes.Unknown, absent)), true},
		{"unrelated unknown contains absence", status.Error(codes.Unknown, "proxy said: "+absent), false},
		{"wrapper contains absence", fmt.Errorf("%s: %w", absent, status.Error(codes.Unknown, "unknown failure")), false},
		{"unavailable not found", status.Error(codes.Unavailable, "handler not found"), false},
		{"not-found absence", status.Error(codes.NotFound, absent), true},
		{"plain absence text", errors.New(absent), false},
		{"unknown not-found text", status.Error(codes.Unknown, "handler not found"), false},
		{"unavailable", status.Error(codes.Unavailable, absent), false},
		{"deadline", status.Error(codes.DeadlineExceeded, absent), false},
		{"canceled", status.Error(codes.Canceled, absent), false},
		{"permission denied", status.Error(codes.PermissionDenied, absent), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := HandlerRemovalConfirmed(tt.err); got != tt.want {
				t.Fatalf("HandlerRemovalConfirmed(%v) = %t, want %t", tt.err, got, tt.want)
			}
		})
	}
}

func TestUserRemovalConfirmedRejectsTransportErrors(t *testing.T) {
	missingUser := status.Error(codes.Unknown, "user alice@example.com not found")
	if !UserRemovalConfirmed(missingUser) {
		t.Fatal("explicit missing-user status must confirm removal")
	}
	for _, err := range []error{
		status.Error(codes.Unavailable, "user alice@example.com not found"),
		status.Error(codes.DeadlineExceeded, "user alice@example.com not found"),
		status.Error(codes.PermissionDenied, "user alice@example.com not found"),
		errors.New("user alice@example.com not found"),
	} {
		if UserRemovalConfirmed(err) {
			t.Fatalf("transport/plain error %v must not confirm removal", err)
		}
	}
}

func TestBuildUserAccountVLESSTestseedAndTestpre(t *testing.T) {
	decodeWithUseNumber := func(t *testing.T, raw string) map[string]any {
		t.Helper()
		var user map[string]any
		dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
		dec.UseNumber()
		if err := dec.Decode(&user); err != nil {
			t.Fatalf("decode user: %v", err)
		}
		return user
	}

	cases := []struct {
		name         string
		user         map[string]any
		wantTestseed []uint32
		wantTestpre  uint32
	}{
		{
			name: "json.Number from hot-diff UseNumber decoder",
			user: decodeWithUseNumber(t, `{
				"email": "alice@example.test",
				"id": "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333",
				"flow": "xtls-rprx-vision",
				"testseed": [900, 500, 900, 256],
				"testpre": 2
			}`),
			wantTestseed: []uint32{900, 500, 900, 256},
			wantTestpre:  2,
		},
		{
			name: "float64 from standard json.Unmarshal",
			user: map[string]any{
				"email":    "alice@example.test",
				"id":       "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333",
				"testseed": []any{float64(900), float64(500), float64(900), float64(256)},
				"testpre":  float64(3),
			},
			wantTestseed: []uint32{900, 500, 900, 256},
			wantTestpre:  3,
		},
		{
			name: "typed uint32 slice and uint32",
			user: map[string]any{
				"email":    "alice@example.test",
				"id":       "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333",
				"testseed": []uint32{100, 200, 300, 400},
				"testpre":  uint32(5),
			},
			wantTestseed: []uint32{100, 200, 300, 400},
			wantTestpre:  5,
		},
		{
			name: "int and int64 elements",
			user: map[string]any{
				"email":    "alice@example.test",
				"id":       "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333",
				"testseed": []any{int(10), int64(20), uint(30), uint64(40)},
				"testpre":  int64(4),
			},
			wantTestseed: []uint32{10, 20, 30, 40},
			wantTestpre:  4,
		},
		{
			name: "invalid testseed element does not zero-fill",
			user: map[string]any{
				"email":    "alice@example.test",
				"id":       "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333",
				"testseed": []any{json.Number("900"), "bad", json.Number("900"), json.Number("256")},
				"testpre":  json.Number("-1"),
			},
			wantTestseed: nil,
			wantTestpre:  0,
		},
		{
			name: "fractional or negative values rejected",
			user: map[string]any{
				"email":    "alice@example.test",
				"id":       "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333",
				"testseed": []any{float64(900), float64(1.5), float64(900), float64(256)},
				"testpre":  float64(-2),
			},
			wantTestseed: nil,
			wantTestpre:  0,
		},
		{
			name: "uint32 overflow rejected",
			user: map[string]any{
				"email":    "alice@example.test",
				"id":       "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333",
				"testseed": []any{json.Number("900"), json.Number("4294967296"), json.Number("900"), json.Number("256")},
				"testpre":  json.Number("4294967296"),
			},
			wantTestseed: nil,
			wantTestpre:  0,
		},
		{
			name: "zero random bound at index 1 in []any rejected",
			user: map[string]any{
				"email":    "alice@example.test",
				"id":       "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333",
				"testseed": []any{json.Number("900"), json.Number("0"), json.Number("900"), json.Number("256")},
			},
			wantTestseed: nil,
		},
		{
			name: "zero random bound at index 3 in []any rejected",
			user: map[string]any{
				"email":    "alice@example.test",
				"id":       "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333",
				"testseed": []any{json.Number("900"), json.Number("500"), json.Number("900"), json.Number("0")},
			},
			wantTestseed: nil,
		},
		{
			name: "zero random bound in []uint32 rejected",
			user: map[string]any{
				"email":    "alice@example.test",
				"id":       "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333",
				"testseed": []uint32{900, 0, 900, 256},
			},
			wantTestseed: nil,
		},
		{
			name: "zero at indices 0 and 2 allowed when bounds at 1 and 3 are positive",
			user: map[string]any{
				"email":    "alice@example.test",
				"id":       "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333",
				"testseed": []any{json.Number("0"), json.Number("500"), json.Number("0"), json.Number("256")},
			},
			wantTestseed: []uint32{0, 500, 0, 256},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tm, err := buildUserAccount("vless", tc.user)
			if err != nil {
				t.Fatalf("buildUserAccount: %v", err)
			}
			if tm == nil {
				t.Fatal("buildUserAccount returned nil account for vless")
			}
			account := new(vless.Account)
			if err := proto.Unmarshal(tm.Value, account); err != nil {
				t.Fatalf("unmarshal vless account: %v", err)
			}
			if !slices.Equal(account.GetTestseed(), tc.wantTestseed) {
				t.Fatalf("Testseed = %v, want %v", account.GetTestseed(), tc.wantTestseed)
			}
			if account.GetTestpre() != tc.wantTestpre {
				t.Fatalf("Testpre = %d, want %d", account.GetTestpre(), tc.wantTestpre)
			}
		})
	}
}

func TestComputeHotDiffVLESSTestseedAndInheritance(t *testing.T) {
	oldCfg := &Config{
		InboundConfigs: []InboundConfig{{
			Tag:      "vless-443",
			Protocol: "vless",
			Port:     443,
			Settings: []byte(`{
				"decryption": "none",
				"testseed": [800, 400, 800, 128],
				"clients": [
					{"email": "existing@example.test", "id": "11111111-1111-1111-1111-111111111111", "flow": "xtls-rprx-vision"}
				]
			}`),
		}},
	}
	newCfg := &Config{
		InboundConfigs: []InboundConfig{{
			Tag:      "vless-443",
			Protocol: "vless",
			Port:     443,
			Settings: []byte(`{
				"decryption": "none",
				"testseed": [800, 400, 800, 128],
				"clients": [
					{"email": "existing@example.test", "id": "11111111-1111-1111-1111-111111111111", "flow": "xtls-rprx-vision"},
					{"email": "custom@example.test", "id": "22222222-2222-2222-2222-222222222222", "flow": "xtls-rprx-vision", "testseed": [900, 500, 900, 256], "testpre": 2},
					{"email": "inherited@example.test", "id": "33333333-3333-3333-3333-333333333333", "flow": "xtls-rprx-vision"},
					{"email": "short@example.test", "id": "44444444-4444-4444-4444-444444444444", "flow": "xtls-rprx-vision", "testseed": [1, 2]}
				]
			}`),
		}},
	}

	diff, ok := ComputeHotDiff(oldCfg, newCfg)
	if !ok {
		t.Fatal("expected hot diff to be API-applicable")
	}
	if len(diff.AddedUsers) != 3 {
		t.Fatalf("expected 3 added users, got %d: %+v", len(diff.AddedUsers), diff.AddedUsers)
	}

	gotByEmail := make(map[string]*vless.Account, len(diff.AddedUsers))
	for _, op := range diff.AddedUsers {
		tm, err := buildUserAccount(op.Protocol, op.User)
		if err != nil {
			t.Fatalf("buildUserAccount(%s): %v", op.Email, err)
		}
		account := new(vless.Account)
		if err := proto.Unmarshal(tm.Value, account); err != nil {
			t.Fatalf("unmarshal(%s): %v", op.Email, err)
		}
		gotByEmail[op.Email] = account
	}

	if got := gotByEmail["custom@example.test"]; !slices.Equal(got.GetTestseed(), []uint32{900, 500, 900, 256}) || got.GetTestpre() != 2 {
		t.Fatalf("custom client got testseed=%v testpre=%d, want [900 500 900 256] and 2", got.GetTestseed(), got.GetTestpre())
	}
	for _, email := range []string{"inherited@example.test", "short@example.test"} {
		if got := gotByEmail[email].GetTestseed(); !slices.Equal(got, []uint32{800, 400, 800, 128}) {
			t.Fatalf("%s got testseed=%v, want inherited [800 400 800 128]", email, got)
		}
	}
}
