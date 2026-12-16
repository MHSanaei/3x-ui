package panel

import (
	"path/filepath"
	"testing"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestPasskeyRegistrationRequiresVerification(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	w, err := webauthn.New(&webauthn.Config{RPID: "localhost", RPDisplayName: "3X-UI", RPOrigins: []string{"http://localhost:34256"}, AuthenticatorSelection: protocol.AuthenticatorSelection{UserVerification: protocol.VerificationRequired}})
	if err != nil {
		t.Fatal(err)
	}
	var s UserService
	_, flow, err := s.BeginPasskey(w, &model.User{Id: 1, Username: "demo"}, "http://localhost:34256", "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if flow.Data.UserVerification != protocol.VerificationRequired {
		t.Fatal("missing user verification requirement")
	}
}
