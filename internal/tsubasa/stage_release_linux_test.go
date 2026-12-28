//go:build linux

package tsubasa

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestOfficialSignedReleaseStage(t *testing.T) {
	root, stage := os.Getenv("TSUBASA_TEST_RELEASE_DIR"), os.Getenv("TSUBASA_TEST_STAGE_DIR")
	if root == "" || stage == "" {
		t.Skip("official release assets and disposable administrator-controlled staging directory required")
	}
	if marker, err := os.ReadFile("/etc/tsubasa-isolated-e2e"); err != nil || string(marker) != "disposable-no-external-network\n" {
		t.Skip("require disposable isolated guest marker")
	}
	dir, err := os.MkdirTemp(stage, "stage-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(dir) }()
	read := func(name string) []byte {
		t.Helper()
		v, e := os.ReadFile(filepath.Join(root, name))
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	m, s, a := read("SHA256SUMS-313.43"), read("SHA256SUMS-313.43.sig"), read("tsubasa-313.43-linux-amd64.tar.gz")
	if _, e := StageSignedRelease(context.Background(), dir, "313.43", m, []byte("bad"), a); e == nil {
		t.Fatal("invalid signature staged")
	}
	path, e := StageSignedRelease(context.Background(), dir, "313.43", m, s, a)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = os.Remove(path) }()
	raw, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	if !bytes.Equal(raw, read("tsubasa-313.43-linux-amd64/tsubasa-tun")) {
		t.Fatal("staged bytes differ from release executable")
	}
	if _, e = StageSignedRelease(context.Background(), dir, "313.43", m, s, a); e == nil {
		t.Fatal("existing signed release overwritten")
	}
	if _, e = StageSignedRelease(context.Background(), dir, "313.44", m, s, a); e == nil {
		t.Fatal("wrong version staged")
	}
	unchanged, e := os.ReadFile(path)
	if e != nil || !bytes.Equal(raw, unchanged) {
		t.Fatal("existing version changed")
	}
}
