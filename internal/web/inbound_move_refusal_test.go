package web

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// A node over plain HTTP, or from before moves, is up and authorized: to be told to check just that sends the
// operator the wrong way.
func TestMoveNamesWhatTheNodeLacks(t *testing.T) {
	panel := startContractNode(t)
	panel.masterWithToken(t, model.ApiScopeAdmin)
	old := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(old.Close)
	pin := sha256.Sum256(old.Certificate().Raw)
	for _, tc := range []struct{ name, scheme, want string }{
		{"plain http", "http", "HTTPS"},
		{"from before moves", "https", "too old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(old.URL)
			if err != nil {
				t.Fatal(err)
			}
			port, err := strconv.Atoi(u.Port())
			if err != nil {
				t.Fatal(err)
			}
			node := model.Node{
				Name: tc.name, Scheme: tc.scheme, Address: u.Hostname(), Port: port, BasePath: "/", ApiToken: "tok", Guid: tc.name, Enable: true,
				AllowPrivateAddress: true, TlsVerifyMode: "pin", PinnedCertSha256: base64.StdEncoding.EncodeToString(pin[:]),
			}
			if err := database.GetDB().Create(&node).Error; err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("%s/panel/api/inbounds/move/enroll/%d", panel.srv.URL, node.Id), nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer contract-"+model.ApiScopeAdmin)
			resp, err := panel.srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var reply struct{ Msg string }
			if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusConflict || !strings.Contains(reply.Msg, tc.want) {
				t.Fatalf("HTTP %d %q, want a conflict that says %q", resp.StatusCode, reply.Msg, tc.want)
			}
		})
	}
}
