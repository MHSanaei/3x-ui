package mcp

import "testing"

func TestMeshAPIRoutesExcludedFromMCP(t *testing.T) {
	for _, p := range []string{
		"/tsubasaMesh", "/tsubasaMesh/status", "/tsubasaMesh/inviteRelay", "/tsubasaMesh/shareTCP", "/tsubasaMesh/revoke",
		"/%74subasaMesh/shareTCP", "//tsubasaMesh/revoke", "/./tsubasaMesh/inviteRelay", "/tsubasaMesh%2fshareTCP",
		"/ordinary/../tsubasaMesh/inviteRelay", "/ordinary/%2e%2e/tsubasaMesh/shareTCP",
	} {
		if _, err := cleanAPIPath(p); err == nil {
			t.Fatalf("mesh path allowed: %q", p)
		}
	}
	for _, p := range []string{"/inbounds/list", "/clients/get/alice", "/xray/", "/other/tsubasaMesh"} {
		if _, err := cleanAPIPath(p); err != nil {
			t.Fatalf("ordinary path denied: %q", p)
		}
	}
}
