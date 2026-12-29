package panel

import (
	"path/filepath"
	"testing"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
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

func TestPasskeyRegistrationUserHandle(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	const rp = "panel.example.org"
	var s UserService
	begin := func(id int, host, port string) PasskeyFlow {
		t.Helper()
		origin := "https://" + host + port
		w, err := webauthn.New(&webauthn.Config{RPID: host, RPDisplayName: "3X-UI", RPOrigins: []string{origin}})
		if err != nil {
			t.Fatal(err)
		}
		options, flow, err := s.BeginPasskey(w, &model.User{Id: id, Username: "demo"}, origin, "laptop")
		if err != nil {
			t.Fatal(err)
		}
		creation, ok := options.(protocol.PublicKeyCredentialCreationOptions)
		if !ok {
			t.Fatalf("unexpected creation options %T", options)
		}
		handle, ok := creation.User.ID.(protocol.URLEncodedBase64)
		if !ok || len(handle) == 0 || len(handle) > 64 || string(handle) != flow.Handle || string(flow.Data.UserID) != flow.Handle {
			t.Fatal("browser options, session and registration must agree on a user handle of 1 to 64 bytes")
		}
		return flow
	}

	// Both sessions start before either credential has been saved.
	first, second := begin(1, rp, ""), begin(1, rp, "")
	if first.Handle != second.Handle || first.Data.Challenge == second.Data.Challenge {
		t.Error("overlapping registrations must share a handle but have independent challenges")
	}
	if begin(1, rp, ":8443").Handle != first.Handle {
		t.Error("changing the port changed the handle for the same RP ID")
	}
	if begin(2, rp, "").Handle == first.Handle || begin(1, "other.example.org", "").Handle == first.Handle {
		t.Error("user handle shared across accounts or RP IDs")
	}

	key := model.Passkey{UserID: 1, Origin: first.Origin, Handle: "legacy-handle", CredentialID: "AQID", Credential: `{"id":"AQID"}`}
	if err := database.GetDB().Create(&key).Error; err != nil {
		t.Fatal(err)
	}
	if begin(1, rp, "").Handle != key.Handle || begin(1, rp, ":8443").Handle != key.Handle {
		t.Error("registration did not reuse the existing handle for this RP ID")
	}
	if begin(1, "other.example.org", "").Handle == key.Handle {
		t.Error("registration reused a stored handle from another RP ID")
	}
}
