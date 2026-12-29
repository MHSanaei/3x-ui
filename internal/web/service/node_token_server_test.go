package service

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// The panel shows nobody the token of a node, and sends it to no other server than the one it was entered for.
func TestStoredNodeTokenStaysWithItsServer(t *testing.T) {
	setupConflictDB(t)
	useTestRuntimeManager(t)
	db := database.GetDB()
	const token = "stored-token"
	pin, otherPin := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	pinned := func(n *model.Node) { n.TlsVerifyMode, n.PinnedCertSha256 = "pin", pin }
	plain := func(n *model.Node) { n.Scheme = "http" }
	unchecked := func(n *model.Node) { n.TlsVerifyMode = "skip" }
	for _, tc := range []struct {
		name   string
		stored func(*model.Node)
		edit   func(*NodeMutationRequest)
		// want is the token the edited node is asked with; needed is that the edit has to bring one.
		want   string
		needed bool
	}{
		{name: "a rename", edit: func(r *NodeMutationRequest) { r.Name = "renamed" }, want: token},
		{name: "a rename without TLS", stored: plain, edit: func(r *NodeMutationRequest) { r.Name = "renamed too" }, want: token},
		{name: "the address in capitals", edit: func(r *NodeMutationRequest) { r.Address = "NODE.example.com" }, want: token},
		{name: "another path on a checked server", edit: func(r *NodeMutationRequest) { r.BasePath = "/panel/" }, want: token},
		{name: "another address", edit: func(r *NodeMutationRequest) { r.Address = "other.example.com" }, needed: true},
		{name: "another address with its token", edit: func(r *NodeMutationRequest) { r.Address, r.ApiToken = "other.example.com", new("its-own") }, want: "its-own"},
		{name: "another port", edit: func(r *NodeMutationRequest) { r.Port = 2054 }, needed: true},
		{name: "the check switched off", edit: func(r *NodeMutationRequest) { r.TlsVerifyMode = "skip" }, needed: true},
		{name: "no TLS any more", edit: func(r *NodeMutationRequest) { r.Scheme = "http" }, needed: true},
		{name: "a pin instead of the check", edit: func(r *NodeMutationRequest) { r.TlsVerifyMode, r.PinnedCertSha256 = "pin", otherPin }, needed: true},
		{name: "another address behind the same pin", stored: pinned, edit: func(r *NodeMutationRequest) {
			r.Address, r.PinnedCertSha256 = "other.example.com", strings.ToUpper(pin)
		}, want: token},
		{name: "another pin", stored: pinned, edit: func(r *NodeMutationRequest) { r.PinnedCertSha256 = otherPin }, needed: true},
		{name: "TLS for a server without it", stored: plain, edit: func(r *NodeMutationRequest) { r.Scheme = "https" }, want: token},
		// Saved, a pin lets the token follow it anywhere, so whoever sets one has to know the token.
		{name: "a pin for a server nobody checked", stored: unchecked, edit: func(r *NodeMutationRequest) { r.TlsVerifyMode, r.PinnedCertSha256 = "pin", pin }, needed: true},
		{name: "a pin for a server without TLS", stored: plain, edit: func(r *NodeMutationRequest) { r.Scheme, r.TlsVerifyMode, r.PinnedCertSha256 = "https", "pin", pin }, needed: true},
		{name: "another address nobody checks", stored: unchecked, edit: func(r *NodeMutationRequest) { r.Address = "192.0.2.9" }, needed: true},
		{name: "the certificate of the panel instead", edit: func(r *NodeMutationRequest) { r.TlsVerifyMode = "mtls" }, want: token},
		{name: "another address with the certificate of the panel", edit: func(r *NodeMutationRequest) { r.Address, r.TlsVerifyMode = "other.example.com", "mtls" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := &model.Node{Name: tc.name, Scheme: "https", Address: "node.example.com", Port: 2053, BasePath: "/", ApiToken: token, Enable: true, TlsVerifyMode: "verify", InboundSyncMode: "all"}
			if tc.stored != nil {
				tc.stored(node)
			}
			if err := db.Create(node).Error; err != nil {
				t.Fatal(err)
			}
			request := func() *NodeMutationRequest {
				req := nodeRequestFrom(node)
				req.PinnedCertSha256 = node.PinnedCertSha256
				tc.edit(req)
				return req
			}
			svc := &NodeService{}
			refused := func(what string, err error) {
				t.Helper()
				if got := err != nil && strings.Contains(err.Error(), "enter the API token of this one"); got != tc.needed || err != nil && !got {
					t.Errorf("%s: %v, want the token asked for: %t", what, err, tc.needed)
				}
			}
			asked, err := svc.RuntimeNodeFromRequest(node.Id, request())
			refused("test", err)
			if err == nil && asked.ApiToken != tc.want {
				t.Errorf("test: sends %q, want %q", asked.ApiToken, tc.want)
			}
			refused("save", svc.UpdateFromRequest(node.Id, request()))
			want := tc.want
			if tc.needed {
				want = token
			}
			if saved := reloadNode(t, node.Id); saved.ApiToken != want || tc.needed && saved.Address != node.Address {
				t.Errorf("saved %q with the token %q, want %q", saved.Address, saved.ApiToken, want)
			}
		})
	}
}
