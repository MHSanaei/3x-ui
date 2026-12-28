//go:build linux

package tsubasamesh

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMeshManagerIsolated(t *testing.T) {
	if os.Getenv("TSUBASA_ISOLATED_E2E") != "1" {
		t.Skip("requires the disposable no-external-network Linux VM")
	}
	marker, err := os.ReadFile("/etc/tsubasa-isolated-e2e")
	if err != nil || string(marker) != "disposable-no-external-network\n" {
		t.Fatal("isolated guest marker missing")
	}
	path := os.Getenv("TSUBASA_MESH_PROFILE_PATH")
	if !filepath.IsAbs(path) {
		t.Fatal("explicit guest-only profile path required")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var p Profile
	if err := json.Unmarshal(raw, &p); err != nil || p.Validate() != nil {
		t.Fatal("invalid guest mesh profile")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	var m Manager
	defer m.Stop(context.Background())
	if os.Getenv("TSUBASA_MESH_EXPECT_REFUSAL") == "1" {
		if err := m.Start(ctx, p); err == nil {
			t.Fatal("unguarded mesh namespace started")
		}
		if m.child != nil || m.lock != nil || m.runtimeDir != "" {
			t.Fatal("refused startup retained owned resources")
		}
		if _, err := os.Stat(filepath.Join(p.StateDir(), "control.sock")); !os.IsNotExist(err) {
			t.Fatal("refused startup created control socket")
		}
		return
	}
	if err := m.Start(ctx, p); err != nil {
		t.Fatal(err)
	}
	id, runtimeDir := m.identity, m.runtimeDir
	if id.pid <= 0 || id.startTicks == 0 || id.netns.ino == 0 {
		t.Fatal("missing exact owned process identity")
	}
	status, err := m.Status(ctx)
	if err != nil || status.SelfID != p.ExpectedSelfID {
		t.Fatalf("unexpected pinned anchor status: %v", err)
	}
	var competing Manager
	if err := competing.Start(ctx, p); err == nil {
		_ = competing.Stop(context.Background())
		t.Fatal("duplicate owner acquired persistent mesh profile")
	}
	// A sensitive marker written before a mutation prevents an uncertain
	// cold restart without requiring a real map mutation in this lifecycle test.
	if err := m.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(runtimeDir); !os.IsNotExist(err) {
		t.Fatal("private runtime directory retained")
	}
	if _, err := os.Stat(filepath.Join(p.StateDir(), "control.sock")); !os.IsNotExist(err) {
		t.Fatal("owned control socket retained")
	}
	if _, err := os.Stat(p.StateDir()); err != nil {
		t.Fatal("persistent identity directory was removed")
	}
	if current, err := readProcessTicks(id.pid); err == nil && current == id.startTicks {
		t.Fatal("owned process retained after stop")
	}
	if err := m.Start(ctx, p); err != nil {
		t.Fatal("persistent authorized anchor could not restart")
	}
	if m.identity == id {
		t.Fatal("new managed process reused old identity")
	}
	if err := m.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(p.StateDir(), mutationMarker)
	if err := writePrivate(pending, "fixture uncertain mutation\n"); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx, p); err == nil {
		t.Fatal("uncertain persistent mutation was ignored")
	}
	if _, err := os.Stat(pending); err != nil {
		t.Fatal("uncertain mutation marker removed by panel")
	}
	// Only the test's own marker is removed; persistent mesh keys stay untouched.
	if err := os.Remove(pending); err != nil {
		t.Fatal(err)
	}
	t.Log("isolated manager start, pinned anchor, exclusive lock, stop/restart, persistent identity and uncertain mutation gate verified")
}

func TestMeshNamespaceAndProcessIdentity(t *testing.T) {
	// Malformed stat fixtures cannot stand in for actual owned identities.
	if _, err := readProcessTicks(0); err == nil {
		t.Fatal("invalid PID accepted")
	}
	id, err := processNamespace("/proc/self/ns/net")
	if err != nil || id.ino == 0 {
		t.Fatal("could not read current network namespace")
	}
	if f, _, err := openNamespace("/proc/self/ns/net"); err == nil {
		f.Close()
		t.Fatal("host namespace accepted")
	}
}

func TestMeshLauncherConfig(t *testing.T) {
	p := fixtureProfile(t)
	if len(filepath.Join(p.StateDir(), "control.sock")) >= 104 {
		t.Skip("test temp path is too long for Unix control socket")
	}
	plan := launchPlan{Profile: p, RuntimeDir: filepath.Join(p.AdminRoot, ".mesh-runtime-fixture"), PeerSecret: strings.Repeat("a", 64)}
	config, peers, err := renderLaunchPlan(plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"mode = \"server\"", "gateway = false", "firewall = false", "client-to-client = false", fmt.Sprintf("tun = %q", meshTUN)} {
		if !strings.Contains(config, required) {
			t.Fatal("mesh isolation setting missing")
		}
	}
	if strings.Contains(config, plan.PeerSecret) || !strings.Contains(peers, `ips = ["none"]`) ||
		!strings.Contains(peers, `refuse = "mesh-only"`) {
		t.Fatal("mesh compatibility credential not isolated/refused")
	}
}

func TestMeshLauncherArgvRejectsArbitraryCommands(t *testing.T) {
	for _, args := range [][]string{nil, {"shell"}, {"run", "other"}, {"verify", "other"}, {"exec", "/bin/sh"}} {
		if err := RunLauncher(args); err == nil {
			t.Fatal("arbitrary launcher command accepted")
		}
	}
}
