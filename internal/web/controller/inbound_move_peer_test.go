package controller

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func TestInboundMovePeerBindsReservationsToAuthenticatedIdentity(t *testing.T) {
	cleanup, err := testpg.IsolatePackage("inbound_move_peer")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	engine, api := newAPIAuthTestEngine(t)
	api.registerInboundMovePeerRoutes(engine.Group(""))
	db := database.GetDB()
	for _, token := range []struct{ secret, scope string }{
		{"source-credential", model.ApiScopeNodeSync},
		{"other-credential", model.ApiScopeNodeSync},
		{"monitor-credential", model.ApiScopeMonitor},
	} {
		if err := db.Create(&model.ApiToken{Name: token.secret, Token: crypto.HashTokenSHA256(token.secret), Enabled: true, Scope: token.scope}).Error; err != nil {
			t.Fatal(err)
		}
	}
	call := func(method, suffix, token string, body any) *httptest.ResponseRecorder {
		t.Helper()
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(method, runtime.InboundMovePeerPath+suffix, bytes.NewReader(encoded))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		return w
	}
	identityResponse := call(http.MethodGet, "/identity", "source-credential", nil)
	var identity struct {
		Obj runtime.InboundMovePeerIdentity
	}
	if err := json.Unmarshal(identityResponse.Body.Bytes(), &identity); err != nil || identityResponse.Code != http.StatusOK || identity.Obj.GUID == "" {
		t.Fatalf("authenticated identity failed: %d, %v", identityResponse.Code, err)
	}
	request := runtime.InboundMovePeerRequest{
		Peer: identity.Obj, CoordinatorGUID: uuid.NewString(), CoordinatorIncarnation: strings.Repeat("a", 64),
		OperationID: uuid.NewString(), Epoch: 17, InboundID: 12, Role: inboundmove.Source,
		Resource: "tag:inbound-12", SnapshotDigest: strings.Repeat("b", 64), KeepDisabled: true,
	}
	source := &model.Inbound{UserId: 1, Tag: "inbound-12", Port: 4412, Protocol: model.VLESS, Settings: `{"clients":[]}`}
	if err := db.Create(source).Error; err != nil {
		t.Fatal(err)
	}
	request.ExpectedLocalID = source.Id
	if w := call(http.MethodPost, "/reserve", "source-credential", request); w.Code != http.StatusConflict {
		t.Fatalf("wire request enrolled an unknown coordinator: status %d", w.Code)
	}
	authority := model.InboundMoveAuthority{
		CoordinatorIncarnation: request.CoordinatorIncarnation, ParticipantIncarnation: request.Peer.Incarnation,
		CredentialDigest: moveBearerFingerprint("source-credential"),
	}
	if err := inboundmove.EnrollPeer(t.Context(), db, request.CoordinatorGUID, authority); err != nil {
		t.Fatal(err)
	}
	if w := call(http.MethodPost, "/reserve", "monitor-credential", request); w.Code != http.StatusForbidden {
		t.Fatalf("monitor received migration authority: %d", w.Code)
	}
	if w := call(http.MethodPost, "/reserve", "other-credential", request); w.Code != http.StatusForbidden {
		t.Fatalf("different credential received migration authority: %d", w.Code)
	}
	// Every step of such a move is refused, so the reservation would only have locked the inbound.
	running := request
	running.KeepDisabled = false
	if w := call(http.MethodPost, "/reserve", "source-credential", running); w.Code != http.StatusBadRequest {
		t.Fatalf("a move without a pause was reserved: %d %s", w.Code, w.Body.String())
	}
	if w := call(http.MethodPost, "/reserve", "source-credential", request); w.Code != http.StatusOK {
		t.Fatalf("enrolled reserve failed: %d %s", w.Code, w.Body.String())
	}
	for range 2 {
		w := call(http.MethodPost, "/status", "source-credential", request)
		var body struct{ Obj runtime.InboundMovePeerStatus }
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK ||
			!body.Obj.Active || body.Obj.OperationID != request.OperationID || body.Obj.Epoch != request.Epoch {
			t.Fatalf("reservation status = %d %s, %v", w.Code, w.Body.String(), err)
		}
	}
	step := request
	step.Step, step.RequestDigest = string(inboundmove.CaptureSource), strings.Repeat("d", 64)
	intent := inboundmove.ParticipantIntent{
		Participant: inboundmove.ParticipantRequest{
			OperationID: request.OperationID, CoordinatorGUID: request.CoordinatorGUID, Epoch: request.Epoch, InboundID: request.InboundID,
			Role: request.Role, Resource: request.Resource, SnapshotDigest: request.SnapshotDigest, Authority: authority, KeepDisabled: true, ExpectedLocalID: source.Id,
		},
		Step: inboundmove.CaptureSource, RequestDigest: step.RequestDigest,
	}
	if w := call(http.MethodPost, "/status", "source-credential", step); w.Code != http.StatusNotFound {
		t.Fatalf("status created evidence for an undispatched step: %d", w.Code)
	}
	if _, execute, err := inboundmove.BeginParticipantAction(t.Context(), db, intent); err != nil || !execute {
		t.Fatalf("could not record the participant's actual step: %t, %v", execute, err)
	}
	evidence := strings.Repeat("e", 64)
	if err := inboundmove.ConfirmParticipantAction(t.Context(), db, intent, evidence); err != nil {
		t.Fatal(err)
	}
	w := call(http.MethodPost, "/status", "source-credential", step)
	var completed struct{ Obj runtime.InboundMovePeerStatus }
	if err := json.Unmarshal(w.Body.Bytes(), &completed); err != nil || w.Code != http.StatusOK ||
		completed.Obj.RequestDigest != step.RequestDigest || completed.Obj.EvidenceDigest != evidence ||
		strings.Contains(w.Body.String(), authority.CredentialDigest) {
		t.Fatalf("status did not return only the requested evidence: %d, %v", w.Code, err)
	}
	step.RequestDigest = strings.Repeat("f", 64)
	if w := call(http.MethodPost, "/status", "source-credential", step); w.Code != http.StatusForbidden {
		t.Fatalf("different request digest received evidence: %d", w.Code)
	}
	stale := request
	stale.CoordinatorIncarnation = strings.Repeat("c", 64)
	if w := call(http.MethodPost, "/reserve", "source-credential", stale); w.Code != http.StatusConflict {
		t.Fatalf("changed coordinator resumed execution: %d", w.Code)
	}
	if w := call(http.MethodPost, "/reserve", "source-credential", request); w.Code != http.StatusConflict {
		t.Fatalf("previous generation could execute after recovery hold: %d", w.Code)
	}
	recovery := runtime.InboundMovePeerRecoveryRequest{Peer: identity.Obj, CoordinatorGUID: request.CoordinatorGUID, InboundID: request.InboundID}
	if w := call(http.MethodPost, "/recoveryStatus", "other-credential", recovery); w.Code != http.StatusForbidden {
		t.Fatalf("recovery view exposed history to another credential: %d", w.Code)
	}
	w = call(http.MethodPost, "/recoveryStatus", "source-credential", recovery)
	var frozen struct {
		Obj runtime.InboundMovePeerRecoveryStatus
	}
	if err := json.Unmarshal(w.Body.Bytes(), &frozen); err != nil || w.Code != http.StatusOK ||
		!frozen.Obj.Evidence.RecoveryRequired || frozen.Obj.Evidence.HighWaterEpoch != request.Epoch ||
		frozen.Obj.Evidence.OperationID != request.OperationID || !frozen.Obj.Evidence.Active {
		t.Fatalf("recovery hold omitted authenticated history: %d, %v", w.Code, err)
	}
	if w := call(http.MethodPost, "/reserve", "source-credential", stale); w.Code != http.StatusConflict {
		t.Fatalf("reading recovery status granted execution authority: %d", w.Code)
	}
}

func TestInboundMovePeerOverPinnedHTTPS(t *testing.T) {
	cleanup, err := testpg.IsolatePackage("inbound_move_pinned_https")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	engine, api := newAPIAuthTestEngine(t)
	api.registerInboundMovePeerRoutes(engine.Group(""))
	const token = "pinned-transport-test-token"
	db := database.GetDB()
	if err := db.Create(&model.ApiToken{
		Name: "node", Token: crypto.HashTokenSHA256(token), Enabled: true, Scope: model.ApiScopeNodeSync,
	}).Error; err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(engine)
	t.Cleanup(srv.Close)
	address, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(address.Port())
	if err != nil {
		t.Fatal(err)
	}
	guid, err := api.settingService.GetPanelGuid()
	if err != nil {
		t.Fatal(err)
	}
	pin := sha256.Sum256(srv.Certificate().Raw)
	remote := runtime.NewRemote(&model.Node{
		Scheme: "https", Address: address.Hostname(), Port: port, Guid: guid, AllowPrivateAddress: true,
		ApiToken: token, TlsVerifyMode: "pin", PinnedCertSha256: hex.EncodeToString(pin[:]),
	}, nil)
	peer, err := remote.IdentifyInboundMovePeer(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	req := runtime.InboundMovePeerRequest{
		Peer: peer, CoordinatorGUID: uuid.NewString(), CoordinatorIncarnation: strings.Repeat("a", 64),
		OperationID: uuid.NewString(), Epoch: 8, InboundID: 5, Role: inboundmove.Destination,
		Resource: "tag:destination", SnapshotDigest: strings.Repeat("b", 64), KeepDisabled: true,
	}
	if err := inboundmove.EnrollPeer(t.Context(), db, req.CoordinatorGUID, model.InboundMoveAuthority{
		CoordinatorIncarnation: req.CoordinatorIncarnation, ParticipantIncarnation: peer.Incarnation,
		CredentialDigest: moveBearerFingerprint(token),
	}); err != nil {
		t.Fatal(err)
	}
	reserved, err := remote.ReserveInboundMovePeer(t.Context(), req)
	if err != nil || !reserved.Active {
		t.Fatalf("reserve over pinned TLS: %+v, %v", reserved, err)
	}
	if status, err := remote.LookupInboundMovePeer(t.Context(), req); err != nil || status != reserved {
		t.Fatalf("lookup over pinned TLS: %+v, %v", status, err)
	}
}

func TestInboundMovePeerRequiresVerifiedMTLSIdentity(t *testing.T) {
	engine, api := newAPIAuthTestEngine(t)
	api.registerInboundMovePeerRoutes(engine.Group(""))
	leaf := &x509.Certificate{RawSubjectPublicKeyInfo: []byte("test peer public key")}
	for _, verified := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodGet, runtime.InboundMovePeerPath+"/identity", nil)
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}}
		want := http.StatusUnauthorized
		if verified {
			req.TLS.VerifiedChains = [][]*x509.Certificate{{leaf}}
			want = http.StatusOK
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("verified=%t: status=%d, want %d", verified, w.Code, want)
		}
	}
}

func TestInboundMovePeerRoutesAllowEnvelopedPayloadsUpTo16MiB(t *testing.T) {
	engine, api := newAPIAuthTestEngine(t)
	api.registerInboundMovePeerRoutes(engine.Group(""))
	leaf := &x509.Certificate{RawSubjectPublicKeyInfo: []byte("test peer public key")}
	tlsState := &tls.ConnectionState{
		PeerCertificates: []*x509.Certificate{leaf},
		VerifiedChains:   [][]*x509.Certificate{{leaf}},
	}

	// 11 MiB JSON exceeds the default 8 MiB ConfigEnvelopeMiddleware ceiling.
	pad := strings.Repeat("x", (11<<20)-64)
	body := []byte(`{"operationId":"` + pad + `"}`)
	compressed := wirecodec.Compress(body)
	hash := wirecodec.Sha256Hex(body)

	for _, suffix := range []string{"/apply", "/preflight"} {
		t.Run("zstd 11MiB "+suffix, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, runtime.InboundMovePeerPath+suffix, bytes.NewReader(compressed))
			req.TLS = tlsState
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Content-Encoding", wirecodec.EncodingZstd)
			req.Header.Set(wirecodec.HashHeader, hash)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			if w.Code != http.StatusConflict {
				t.Fatalf("POST %s with 11 MiB enveloped body got status=%d body=%s, want 409 from handler", suffix, w.Code, w.Body.String())
			}
			if got := w.Header().Get(wirecodec.ConfigLimitHeader); got != strconv.Itoa(MaxMovePeerBodyBytes) {
				t.Fatalf("%s = %q, want %d", wirecodec.ConfigLimitHeader, got, MaxMovePeerBodyBytes)
			}
		})
	}

	t.Run("apply rejects zstd body over 16 MiB", func(t *testing.T) {
		tooBig := bytes.Repeat([]byte("z"), MaxMovePeerBodyBytes+1)
		req := httptest.NewRequest(http.MethodPost, runtime.InboundMovePeerPath+"/apply", bytes.NewReader(wirecodec.Compress(tooBig)))
		req.TLS = tlsState
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Content-Encoding", wirecodec.EncodingZstd)
		req.Header.Set(wirecodec.HashHeader, wirecodec.Sha256Hex(tooBig))
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if w.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("POST /apply > 16 MiB got status=%d, want 413", w.Code)
		}
	})

	t.Run("reserve keeps 8 MiB envelope ceiling", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, runtime.InboundMovePeerPath+"/reserve", bytes.NewReader(compressed))
		req.TLS = tlsState
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Content-Encoding", wirecodec.EncodingZstd)
		req.Header.Set(wirecodec.HashHeader, hash)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if w.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("POST /reserve got status=%d, want 413", w.Code)
		}
		if got := w.Header().Get(wirecodec.ConfigLimitHeader); got != strconv.Itoa(wirecodec.MaxDecodedConfigBytes) {
			t.Fatalf("%s = %q, want %d", wirecodec.ConfigLimitHeader, got, wirecodec.MaxDecodedConfigBytes)
		}
	})
}
