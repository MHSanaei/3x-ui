package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestInboundMovePeerTransportVerifiesIdentityAndRejectsRedirects(t *testing.T) {
	identity := InboundMovePeerIdentity{Version: InboundMovePeerVersion, GUID: "test-node", Incarnation: strings.Repeat("a", 64)}
	var requests, redirects atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case InboundMovePeerPath + "/identity":
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": identity})
		case InboundMovePeerPath + "/status":
			var req InboundMovePeerRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": InboundMovePeerStatus{
				Peer: identity, OperationID: req.OperationID, Epoch: req.Epoch + 1,
				InboundID: req.InboundID, Role: req.Role, Resource: req.Resource, SnapshotDigest: req.SnapshotDigest, Active: true,
			}})
		case InboundMovePeerPath + "/reserve":
			http.Redirect(w, r, "/must-not-follow", http.StatusTemporaryRedirect)
		default:
			redirects.Add(1)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	pin := sha256.Sum256(srv.Certificate().Raw)
	node := nodeForServer(t, srv, "pin", hex.EncodeToString(pin[:]))
	node.Guid = identity.GUID
	r := NewRemote(node, nil)
	if got, err := r.IdentifyInboundMovePeer(t.Context()); err != nil || got != identity {
		t.Fatalf("peer identity = %+v, %v", got, err)
	}
	req := InboundMovePeerRequest{Peer: identity, OperationID: "test-operation", Epoch: 3, InboundID: 5, Role: "source", Resource: "tag:source"}
	if _, err := r.LookupInboundMovePeer(t.Context(), req); !errors.Is(err, ErrInboundMovePeerConflict) {
		t.Fatalf("reply with wrong epoch accepted: %v", err)
	}
	if _, err := r.ReserveInboundMovePeer(t.Context(), req); err == nil || redirects.Load() != 0 {
		t.Fatalf("move request followed a redirect: %v, redirects=%d", err, redirects.Load())
	}
	node.TlsVerifyMode = "unrecognized"
	if r.node.TlsVerifyMode != "pin" {
		t.Fatal("editing the input node changed an existing Remote's TLS policy")
	}
	if _, err := NewRemote(node, nil).IdentifyInboundMovePeer(t.Context()); !errors.Is(err, ErrInboundMovePeerTLS) || requests.Load() != 3 {
		t.Fatalf("unverified transport used: %v, requests=%d", err, requests.Load())
	}
}
