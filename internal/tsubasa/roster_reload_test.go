package tsubasa

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestTsubasaRosterReloadDiffAndPeerSet(t *testing.T) {
	previous := []Client{{Name: "a", Password: "old", IP: "10.9.0.2"}, {Name: "b", Password: "unchanged", IP: "10.9.0.3"}, {Name: "c", Password: "remove", IP: "10.9.0.4"}}
	desired := []Client{{Name: "b", Password: "unchanged", IP: "10.9.0.3"}, {Name: "a", Password: "new", IP: "10.9.0.2"}, {Name: "d", Password: "add", IP: "10.9.0.5"}}
	diff := expectedRosterChange(previous, desired)
	if !diff.matches(ControlReloadResult{Added: []string{"d"}, Changed: []string{"a"}, Removed: []string{"c"}}) ||
		diff.matches(ControlReloadResult{Added: []string{"d"}, Changed: []string{"b"}, Removed: []string{"c"}}) {
		t.Fatal("roster diff did not preserve unchanged client")
	}
	if !rosterPeerNamesMatch(desired, []ControlUser{{Name: "a"}, {Name: "d"}, {Name: "b"}}) ||
		rosterPeerNamesMatch(desired, []ControlUser{{Name: "a"}, {Name: "d"}, {Name: "c"}}) {
		t.Fatal("roster confirmation did not require exactly the desired names")
	}
	before, after := Config{Port: 15300, Clients: previous}, Config{Port: 15300, Clients: desired}
	if !rosterOnlyChange(before, after) {
		t.Fatal("roster-only change rejected")
	}
	after.Port = 15301
	if rosterOnlyChange(before, after) {
		t.Fatal("listener change accepted as roster-only")
	}
}

func TestTsubasaRenderPeerRosterDualStack(t *testing.T) {
	got := renderPeerRoster([]Client{{Name: "peer_123", Password: "test\"secret", IP: "10.9.0.2", IPv6: "fd09::2"}})
	if !strings.Contains(got, `password = "test\"secret"`) ||
		!strings.Contains(got, `ips = ["10.9.0.2", "fd09::2"]`) {
		t.Fatal("invalid private dual-stack roster")
	}
}

func TestTsubasaReplaceOwnedPeers(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("private directory sync uses Linux")
	}
	dir := t.TempDir()
	p := &Prepared{Dir: dir, PeersPath: filepath.Join(dir, "peers.toml")}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.PeersPath, []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := replaceOwnedPeers(p, "after"); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(p.PeersPath)
	if err != nil || string(body) != "after" {
		t.Fatal("replacement not persisted")
	}
	info, err := os.Stat(p.PeersPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("peers file permissions changed")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatal("temporary peer file retained")
	}
}
