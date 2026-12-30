package panel

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type bundleTestEntry struct {
	Name string
	Body string
	Link string
	Type byte
	Mode int64
}

func writeTestBundle(t *testing.T, entries []bundleTestEntry) string {
	t.Helper()
	archive := filepath.Join(t.TempDir(), "bundle.tar.gz")
	file, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(file)
	tw := tar.NewWriter(gz)
	for _, entry := range entries {
		typeflag := entry.Type
		if typeflag == 0 {
			typeflag = tar.TypeReg
		}
		header := &tar.Header{
			Name:     entry.Name,
			Mode:     entry.Mode,
			Size:     int64(len(entry.Body)),
			Typeflag: typeflag,
			Linkname: entry.Link,
		}
		if header.Mode == 0 {
			header.Mode = 0o644
		}
		if typeflag == tar.TypeDir {
			header.Size = 0
		}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if typeflag == tar.TypeReg && entry.Body != "" {
			if _, err := tw.Write([]byte(entry.Body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return archive
}

func validBundleTestEntries() []bundleTestEntry {
	return []bundleTestEntry{
		{Name: "x-ui", Body: "new-main", Mode: 0o755},
		{Name: "x-ui.sh", Body: "new-script", Mode: 0o755},
		{Name: "bin/xray-linux-amd64", Body: "new-xray", Mode: 0o755},
		{Name: "bin/mtg-linux-amd64", Body: "new-mtg", Mode: 0o755},
		{Name: "bin/geoip.dat", Body: "new-geoip", Mode: 0o644},
		{Name: "bin/geosite.dat", Body: "new-geosite", Mode: 0o644},
		{Name: "scripts/install-postgres-maintenance.sh", Body: "new-installer", Mode: 0o755},
		{
			Name: "deploy/postgres-maintenance/3x-ui-pg-maintenance.service",
			Body: "new-maintenance-unit",
			Mode: 0o644,
		},
	}
}

func bundleEntriesWithout(entries []bundleTestEntry, name string) []bundleTestEntry {
	out := make([]bundleTestEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.Name != name {
			out = append(out, entry)
		}
	}
	return out
}

func TestExtractPanelBundleAcceptsSupportedFiles(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "bundle")
	members, err := extractPanelBundle(writeTestBundle(t, validBundleTestEntries()), dest)
	if err != nil {
		t.Fatalf("extractPanelBundle: %v", err)
	}
	want := []panelBundleMember{
		{Name: "bin/geoip.dat", Mode: 0o644},
		{Name: "bin/geosite.dat", Mode: 0o644},
		{Name: "bin/mtg-linux-amd64", Mode: 0o755},
		{Name: "bin/xray-linux-amd64", Mode: 0o755},
		{Name: "deploy/postgres-maintenance/3x-ui-pg-maintenance.service", Mode: 0o644},
		{Name: "scripts/install-postgres-maintenance.sh", Mode: 0o755},
		{Name: "x-ui", Mode: 0o755},
		{Name: "x-ui.sh", Mode: 0o755},
	}
	if !slices.Equal(members, want) {
		t.Fatalf("members = %v, want %v", members, want)
	}
	checks := map[string]string{
		"x-ui":                 "new-main",
		"x-ui.sh":              "new-script",
		"bin/xray-linux-amd64": "new-xray",
		"bin/mtg-linux-amd64":  "new-mtg",
		"bin/geoip.dat":        "new-geoip",
		"bin/geosite.dat":      "new-geosite",
		"scripts/install-postgres-maintenance.sh":                  "new-installer",
		"deploy/postgres-maintenance/3x-ui-pg-maintenance.service": "new-maintenance-unit",
	}
	for name, body := range checks {
		got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(name)))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if string(got) != body {
			t.Fatalf("%s = %q, want %q", name, got, body)
		}
	}
	if info, err := os.Stat(filepath.Join(dest, "x-ui")); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("x-ui mode = %v, err = %v, want 0755", info.Mode().Perm(), err)
	}
	if info, err := os.Stat(filepath.Join(dest, "bin", "geoip.dat")); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("geoip.dat mode = %v, err = %v, want 0644", info.Mode().Perm(), err)
	}
}

func TestExtractPanelBundleRejectsUnsafeMembers(t *testing.T) {
	valid := validBundleTestEntries()
	symlink := append([]bundleTestEntry(nil), valid...)
	for i := range symlink {
		if symlink[i].Name == "bin/xray-linux-amd64" {
			symlink[i] = bundleTestEntry{Name: symlink[i].Name, Link: "/etc/passwd", Type: tar.TypeSymlink}
		}
	}
	duplicate := append(append([]bundleTestEntry(nil), valid...), bundleTestEntry{Name: "x-ui", Body: "second-main"})
	empty := append([]bundleTestEntry(nil), valid...)
	for i := range empty {
		if empty[i].Name == "bin/geoip.dat" {
			empty[i].Body = ""
		}
	}
	tests := []struct {
		name    string
		entries []bundleTestEntry
		wantErr string
	}{
		{
			name:    "parent traversal",
			entries: append(append([]bundleTestEntry(nil), valid...), bundleTestEntry{Name: "../evil", Body: "evil"}),
			wantErr: "invalid bundle member",
		},
		{
			name:    "absolute path",
			entries: append(append([]bundleTestEntry(nil), valid...), bundleTestEntry{Name: "/tmp/evil", Body: "evil"}),
			wantErr: "invalid bundle member",
		},
		{
			name:    "symlink member",
			entries: symlink,
			wantErr: "not a regular file",
		},
		{
			name:    "unknown file",
			entries: append(append([]bundleTestEntry(nil), valid...), bundleTestEntry{Name: "bin/config.json", Body: "{}"}),
			wantErr: "not allowed",
		},
		{
			name:    "duplicate member",
			entries: duplicate,
			wantErr: "duplicated",
		},
		{
			name:    "missing xray",
			entries: bundleEntriesWithout(valid, "bin/xray-linux-amd64"),
			wantErr: "missing",
		},
		{
			name:    "empty member",
			entries: empty,
			wantErr: "invalid size",
		},
		{
			name:    "unexpected directory",
			entries: append(append([]bundleTestEntry(nil), valid...), bundleTestEntry{Name: "etc/", Type: tar.TypeDir}),
			wantErr: "unexpected bundle directory",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "bundle")
			_, err := extractPanelBundle(writeTestBundle(t, test.entries), dest)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("extractPanelBundle error = %v, want containing %q", err, test.wantErr)
			}
		})
	}
}

func writeTestFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func TestBundleInstallAndSnapshotRestoreAllFiles(t *testing.T) {
	root := t.TempDir()
	installDir := filepath.Join(root, "install")
	binDir := filepath.Join(installDir, "bin")
	target := filepath.Join(installDir, "x-ui")
	command := filepath.Join(root, "usr", "bin", "x-ui")
	unpacked := filepath.Join(root, "unpacked")
	writeTestFile(t, filepath.Join(unpacked, "x-ui"), "new-main", 0o755)
	writeTestFile(t, filepath.Join(unpacked, "x-ui.sh"), "new-script", 0o755)
	writeTestFile(t, filepath.Join(unpacked, "bin", "xray-linux-amd64"), "new-xray", 0o755)
	writeTestFile(t, filepath.Join(unpacked, "bin", "geoip.dat"), "new-geoip", 0o644)
	writeTestFile(t, filepath.Join(unpacked, "scripts", "install-postgres-maintenance.sh"), "new-installer", 0o755)
	writeTestFile(t, filepath.Join(unpacked, "deploy", "postgres-maintenance", "3x-ui-pg-maintenance.service"), "new-maintenance-unit", 0o644)
	writeTestFile(t, target, "old-main", 0o755)
	writeTestFile(t, filepath.Join(installDir, "x-ui.sh"), "old-script", 0o755)
	writeTestFile(t, filepath.Join(binDir, "xray-linux-amd64"), "old-xray", 0o755)

	files := bundlePanelFiles(
		unpacked,
		[]panelBundleMember{
			{Name: "x-ui", Mode: 0o755},
			{Name: "x-ui.sh", Mode: 0o755},
			{Name: "bin/geoip.dat", Mode: 0o644},
			{Name: "bin/xray-linux-amd64", Mode: 0o755},
			{Name: "scripts/install-postgres-maintenance.sh", Mode: 0o755},
			{Name: "deploy/postgres-maintenance/3x-ui-pg-maintenance.service", Mode: 0o644},
		},
		target,
		installDir,
		binDir,
		command,
	)
	snapshot, err := createPanelSnapshot(filepath.Join(root, "snapshot"), installTargets(files, target))
	if err != nil {
		t.Fatalf("createPanelSnapshot: %v", err)
	}
	if err := installPanelFiles(files); err != nil {
		t.Fatalf("installPanelFiles: %v", err)
	}
	wantNew := map[string]struct {
		body string
		mode os.FileMode
	}{
		target:                               {"new-main", 0o755},
		filepath.Join(installDir, "x-ui.sh"): {"new-script", 0o755},
		command:                              {"new-script", 0o755},
		filepath.Join(binDir, "xray-linux-amd64"):                                                   {"new-xray", 0o755},
		filepath.Join(binDir, "geoip.dat"):                                                          {"new-geoip", 0o644},
		filepath.Join(installDir, "scripts", "install-postgres-maintenance.sh"):                     {"new-installer", 0o755},
		filepath.Join(installDir, "deploy", "postgres-maintenance", "3x-ui-pg-maintenance.service"): {"new-maintenance-unit", 0o644},
	}
	for path, want := range wantNew {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read installed %s: %v", path, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want.body || info.Mode().Perm() != want.mode {
			t.Fatalf("%s = %q mode %o, want %q mode %o", path, got, info.Mode().Perm(), want.body, want.mode)
		}
	}
	if err := snapshot.Restore(); err != nil {
		t.Fatalf("snapshot.Restore: %v", err)
	}
	for path, want := range map[string]string{
		target:                               "old-main",
		filepath.Join(installDir, "x-ui.sh"): "old-script",
		filepath.Join(binDir, "xray-linux-amd64"): "old-xray",
	} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read restored %s: %v", path, err)
		}
		if string(got) != want {
			t.Fatalf("restored %s = %q, want %q", path, got, want)
		}
	}
	for _, path := range []string{
		command,
		filepath.Join(binDir, "geoip.dat"),
		filepath.Join(installDir, "scripts", "install-postgres-maintenance.sh"),
		filepath.Join(installDir, "deploy", "postgres-maintenance", "3x-ui-pg-maintenance.service"),
	} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s exists after restore, want removed (err=%v)", path, err)
		}
	}
}

func TestPanelRestoreScriptRestoresFilesAndIdentity(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "install", "x-ui")
	command := filepath.Join(root, "usr", "bin", "x-ui")
	writeTestFile(t, target, "old-main", 0o755)
	writeTestFile(t, command, "old-command", 0o755)
	stageDir := filepath.Join(root, "stage")
	snap, err := createPanelSnapshot(filepath.Join(stageDir, "payload"), []string{target, command})
	if err != nil {
		t.Fatal(err)
	}
	currentMeta := filepath.Join(root, "current.json")
	oldBuild := InstalledBuild{Commit: "old-commit", Version: "3.13.0"}
	if err := writeBuildMeta(filepath.Join(stageDir, "current.json"), oldBuild); err != nil {
		t.Fatal(err)
	}
	if err := writeBuildMeta(currentMeta, oldBuild); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, target, "new-main", 0o755)
	writeTestFile(t, command, "new-command", 0o755)
	if err := writeBuildMeta(currentMeta, InstalledBuild{Commit: "new-commit", Version: "3.13.5"}); err != nil {
		t.Fatal(err)
	}
	if err := writePanelRestoreScript(stageDir, snap, currentMeta); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("sh", filepath.Join(stageDir, "restore.sh")).CombinedOutput()
	if err != nil {
		t.Fatalf("restore.sh: %v: %s", err, out)
	}
	for path, want := range map[string]string{target: "old-main", command: "old-command"} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("%s = %q, want %q", path, got, want)
		}
	}
	gotMeta := readBuildMeta(currentMeta)
	if gotMeta == nil || gotMeta.Commit != "old-commit" {
		t.Fatalf("current identity after restore = %+v, want old-commit", gotMeta)
	}
}

func writeFakeRestartCommands(t *testing.T, root string, exitCode int) {
	t.Helper()
	bin := filepath.Join(root, "fake-bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"systemctl", "rc-service", "service"} {
		path := filepath.Join(bin, name)
		script := "#!/bin/sh\nexit " + string(rune('0'+exitCode)) + "\n"
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
}

func deadTestPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sh", "-c", "exit 0")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func TestRestartScriptCommitsRollbackOnSuccess(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XUI_MAIN_FOLDER", root)
	writeFakeRestartCommands(t, root, 0)
	updates := repoUpdateDir()
	stageDir := filepath.Join(updates, ".pending-7")
	previous := InstalledBuild{Commit: "previous-commit", Version: "3.13.0", Branch: "test"}
	if err := writeBuildMeta(filepath.Join(stageDir, "previous.json"), previous); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(stageDir, "payload", "files", "0000"), "previous-main", 0o755)
	statusFile := filepath.Join(root, "status.json")
	scriptPath := filepath.Join(root, "restart.sh")
	script := restartScript(7, stageDir, "files/0000", statusFile, "x-ui", deadTestPID(t))
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sh", scriptPath).CombinedOutput(); err != nil {
		t.Fatalf("restart script: %v: %s", err, out)
	}
	var status PanelUpdateStatus
	data, err := os.ReadFile(statusFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &status); err != nil {
		t.Fatalf("status JSON %q: %v", data, err)
	}
	if status.RunID != "7" || status.State != updateStateSuccess || status.ExitCode != 0 {
		t.Fatalf("status = %+v, want run 7 success", status)
	}
	if got := readBuildMeta(filepath.Join(updates, "previous.json")); got == nil || got.Commit != "previous-commit" {
		t.Fatalf("previous.json = %+v, want previous-commit", got)
	}
	for path, want := range map[string]string{
		filepath.Join(updates, "previous-payload", "files", "0000"): "previous-main",
		filepath.Join(updates, "previous-x-ui"):                     "previous-main",
	} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if string(got) != want {
			t.Fatalf("%s = %q, want %q", path, got, want)
		}
	}
	if _, err := os.Stat(stageDir); !os.IsNotExist(err) {
		t.Fatalf("stage directory still exists: %v", err)
	}
}

func TestRestartScriptRestoresAndReportsFailure(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XUI_MAIN_FOLDER", root)
	writeFakeRestartCommands(t, root, 1)
	updates := repoUpdateDir()
	stageDir := filepath.Join(updates, ".pending-8")
	marker := filepath.Join(root, "restored")
	restoreScript := "#!/bin/sh\nprintf restored > " + shellQuote(marker) + "\nexit 0\n"
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, "restore.sh"), []byte(restoreScript), 0o700); err != nil {
		t.Fatal(err)
	}
	statusFile := filepath.Join(root, "status.json")
	scriptPath := filepath.Join(root, "restart.sh")
	script := restartScript(8, stageDir, "files/0000", statusFile, "x-ui", deadTestPID(t))
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("sh", scriptPath).CombinedOutput()
	if err == nil {
		t.Fatalf("restart script succeeded unexpectedly: %s", out)
	}
	if markerData, err := os.ReadFile(marker); err != nil || string(markerData) != "restored" {
		t.Fatalf("restore marker = %q, err = %v", markerData, err)
	}
	var status PanelUpdateStatus
	data, err := os.ReadFile(statusFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &status); err != nil {
		t.Fatalf("status JSON %q: %v", data, err)
	}
	if status.RunID != "8" || status.State != updateStateFailed || status.ExitCode != 1 {
		t.Fatalf("status = %+v, want run 8 failure", status)
	}
}
