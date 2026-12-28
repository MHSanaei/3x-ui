//go:build linux

package tsubasamesh

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestTrustedConfiguredMeshProfileFile(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("root-owned profile fixture requires root")
	}
	root, err := os.MkdirTemp("/run", "mesh-configured-profile-")
	if err != nil {
		t.Skip("trusted fixture directory unavailable")
	}
	defer os.RemoveAll(root)
	raw := configuredProfileFixture(t)
	write := func(dir, name string, mode os.FileMode, body []byte) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, body, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	valid := write(root, "profile.json", 0o600, raw)
	t.Setenv(configuredProfileEnv, valid)
	got, on, err := LoadConfiguredProfile()
	if err != nil || !on || got.ID != "anchor" {
		t.Fatal("private root-owned profile was not loaded")
	}
	readonly := write(root, "readonly.json", 0o400, raw)
	if _, err := readTrustedConfiguredProfile(readonly); err != nil {
		t.Fatal("read-only private profile rejected")
	}
	wide := write(root, "public.json", 0o644, raw)
	sym := filepath.Join(root, "symlink.json")
	if err := os.Symlink(valid, sym); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "private")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	write(sub, "profile.json", 0o600, raw)
	symDir := filepath.Join(root, "symlink-dir")
	if err := os.Symlink(sub, symDir); err != nil {
		t.Fatal(err)
	}
	writable := filepath.Join(root, "writable")
	if err := os.Mkdir(writable, 0o700); err != nil {
		t.Fatal(err)
	}
	unsafe := write(writable, "profile.json", 0o600, raw)
	if err := os.Chmod(writable, 0o777); err != nil {
		t.Fatal(err)
	}
	large := write(root, "large.json", 0o600, []byte(strings.Repeat(" ", maxConfiguredProfile+1)))
	fifo := filepath.Join(root, "profile-fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"broad mode": wide, "symlink": sym, "symlink ancestor": filepath.Join(symDir, "profile.json"),
		"writable ancestor": unsafe, "oversized": large, "fifo": fifo, "directory": sub,
		"unclean": root + "/./profile.json",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := readTrustedConfiguredProfile(path); err == nil || err.Error() != errConfiguredProfile.Error() {
				t.Fatal("untrusted profile not rejected with generic error")
			}
		})
	}
	foreign := write(root, "foreign.json", 0o600, raw)
	if err := os.Chown(foreign, 65534, 65534); err == nil {
		if _, err := readTrustedConfiguredProfile(foreign); err == nil {
			t.Fatal("nonroot-owned profile accepted")
		}
	}
	link := filepath.Join(root, "hardlink.json")
	if err := os.Link(valid, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readTrustedConfiguredProfile(link); err == nil {
		t.Fatal("profile with multiple hard links accepted")
	}
}
