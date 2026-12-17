package xray

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadInboundTLSFileUsesCoreDirectoryAndFollowsRenewalSymlinks(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XRAY_LOCATION_CERT", dir)
	path := filepath.Join(dir, "current.pem")
	if err := os.Symlink("first.pem", path); err != nil {
		t.Skipf("cannot create renewal symlink: %v", err)
	}
	for _, version := range []string{"first", "second"} {
		if err := os.WriteFile(filepath.Join(dir, version+".pem"), []byte(version), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string) {
		t.Helper()
		got, err := ReadInboundTLSFile("current.pem")
		if err != nil || string(got) != want {
			t.Fatalf("read through renewal symlink = %q, %v, want %q", got, err, want)
		}
	}
	check("first")
	if err := os.Symlink("second.pem", filepath.Join(dir, "renewed.pem")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "renewed.pem"), path); err != nil {
		t.Fatal(err)
	}
	check("second")
}

func TestReadInboundTLSFileRejectsInvalidFilesWithoutPath(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name string
		size int64
		want string
	}{
		{"missing", -1, "missing"},
		{"empty", 0, "regular file"},
		{"oversized", maxCertFileBytes + 1, "regular file"},
		{"directory", -1, "regular file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, "private-marker-"+tc.name)
			if tc.name == "directory" {
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			} else if tc.size >= 0 {
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Truncate(path, tc.size); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := ReadInboundTLSFile(path); err == nil ||
				!strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "private-marker") {
				t.Fatalf("read error = %v, want safe %q diagnostic", err, tc.want)
			}
		})
	}
	if _, err := BoundedInboundTLSContent(strings.Repeat("a", maxCertFileBytes+1)); err == nil {
		t.Fatal("accepted oversized inline PEM")
	}
}
