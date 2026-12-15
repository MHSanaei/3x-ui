package xray

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
