package panel

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
)

func TestValidateRepoBuildRejectsTraversalAndBadChecksum(t *testing.T) {
	valid := RepoBuild{
		Commit:       "0123456789abcdef0123456789abcdef01234567",
		SourceCommit: "89abcdef0123456789abcdef0123456789abcdef",
		Version:      "3.12.0",
		Archive:      repoArchivePath,
		SHA256:       strings.Repeat("a", 64),
		Size:         1024,
	}
	if _, err := validateRepoBuild(valid); err != nil {
		t.Fatalf("valid build rejected: %v", err)
	}
	bundle := RepoBuild{
		Commit:       valid.Commit,
		Version:      valid.Version,
		Bundle:       repoBundlePath,
		BundleSHA256: strings.Repeat("b", 64),
		BundleSize:   2048,
	}
	if _, err := validateRepoBuild(bundle); err != nil {
		t.Fatalf("bundle-only build rejected: %v", err)
	}
	both := bundle
	both.Archive, both.SHA256, both.Size = valid.Archive, valid.SHA256, valid.Size
	if _, err := validateRepoBuild(both); err != nil {
		t.Fatalf("build with binary and bundle rejected: %v", err)
	}
	for _, mutate := range []func(*RepoBuild){
		func(b *RepoBuild) { b.Archive = "updates/../x-ui" },
		func(b *RepoBuild) { b.Archive = "/etc/passwd" },
		func(b *RepoBuild) { b.SHA256 = "abc" },
		func(b *RepoBuild) { b.Commit = "not-a-commit" },
		func(b *RepoBuild) { b.Size = repoArchiveLimit + 1 },
		func(b *RepoBuild) {
			b.Bundle = "updates/../bundle.tar.gz"
			b.BundleSHA256 = strings.Repeat("b", 64)
		},
		func(b *RepoBuild) { b.BundleSHA256 = "" },
		func(b *RepoBuild) { b.Bundle = "" },
		func(b *RepoBuild) {
			b.Bundle = repoBundlePath
			b.BundleSHA256 = strings.Repeat("b", 64)
			b.BundleSize = repoBundleLimit + 1
		},
		func(b *RepoBuild) {
			b.Archive, b.SHA256, b.Size = "", "", 0
			b.Bundle, b.BundleSHA256, b.BundleSize = "", "", 0
		},
	} {
		bad := valid
		bad.Bundle, bad.BundleSHA256, bad.BundleSize = bundle.Bundle, bundle.BundleSHA256, bundle.BundleSize
		mutate(&bad)
		if _, err := validateRepoBuild(bad); err == nil {
			t.Errorf("validateRepoBuild(%+v) accepted an invalid build", bad)
		}
	}
}

func TestSameBuildCommitMatchesShortAndFullSHAs(t *testing.T) {
	build := RepoBuild{Commit: "0123456789abcdef0123456789abcdef01234567", SourceCommit: "89abcdef0123456789abcdef0123456789abcdef"}
	if !sameBuildCommit("89abcdef", build) {
		t.Fatal("short current commit did not match the build")
	}
	if sameBuildCommit("deadbeef", build) {
		t.Fatal("a foreign commit matched the build")
	}
}

func TestPanelBackupRotationKeepsNewestFive(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dir)
	dbtest.InitDB(t, filepath.Join(dir, "x-ui.db"))
	for i := 0; i < panelBackupLimit+2; i++ {
		if _, err := createPanelBackup(); err != nil {
			t.Fatalf("create backup %d: %v", i, err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	backups, err := listPanelBackups()
	if err != nil {
		t.Fatal(err)
	}
	if len(backups) != panelBackupLimit {
		t.Fatalf("backups = %d, want %d", len(backups), panelBackupLimit)
	}
	data, err := os.ReadFile(filepath.Join(panelBackupDir(), backups[0].Name))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), "SQLite format 3\x00") {
		t.Fatal("newest backup is not a SQLite database")
	}
}

func TestRestartScriptParses(t *testing.T) {
	script := restartScript(42, "/usr/local/x-ui/updates/.pending-42", "files/0000",
		"/etc/x-ui/update-status.json", "x-ui", 42)
	path := filepath.Join(t.TempDir(), "restart.sh")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("sh", "-n", path).CombinedOutput()
	if err != nil {
		t.Fatalf("restart script syntax: %v: %s", err, out)
	}
}
