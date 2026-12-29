package runtime

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// These errors are logged and shown, while the base path is what hides the node's panel.
func TestRequestErrorKeepsTheBasePathOut(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	node := nodeForPlainServer(t, srv, "verify", "token")
	node.BasePath = "/hidden-path/"
	srv.Close()
	_, err := NewRemote(node, nil).ListInboundOptions(t.Context())
	if err == nil || strings.Contains(err.Error(), "hidden-path") || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("error = %v, want the reason without the base path", err)
	}
}
