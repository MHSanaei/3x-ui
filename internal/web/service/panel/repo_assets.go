package panel

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	panelBundleMaxFile    = 300 << 20
	panelBundleMaxTotal   = 512 << 20
	panelSnapshotManifest = "manifest.json"
	panelCommandPath      = "/usr/bin/x-ui"
)

var panelBundleRequiredMembers = []string{"x-ui", "x-ui.sh", "bin/xray-linux-amd64"}

type panelBundleMember struct {
	Name string
	Mode os.FileMode
}

func panelBundleMemberAllowed(name string) bool {
	switch name {
	case "x-ui", "x-ui.sh", "bin/xray-linux-amd64", "bin/mtg-linux-amd64":
		return true
	}
	if strings.HasPrefix(name, "scripts/") || strings.HasPrefix(name, "deploy/") {
		return true
	}
	if !strings.HasPrefix(name, "bin/") {
		return false
	}
	base := strings.TrimPrefix(name, "bin/")
	if strings.ContainsAny(base, `/\`) {
		return false
	}
	return (strings.HasPrefix(base, "geoip") || strings.HasPrefix(base, "geosite")) &&
		strings.HasSuffix(base, ".dat")
}

func panelBundleMemberMode(name string, tarMode int64) os.FileMode {
	if name == "x-ui" || name == "x-ui.sh" ||
		strings.HasPrefix(name, "bin/xray-") || strings.HasPrefix(name, "bin/mtg-") {
		return 0o755
	}
	mode := os.FileMode(tarMode).Perm()
	if mode == 0 {
		return 0o644
	}
	return mode
}

func cleanPanelBundleName(name string) (string, error) {
	if name == "" || strings.ContainsRune(name, 0) || strings.Contains(name, `\`) {
		return "", fmt.Errorf("invalid bundle member %q", name)
	}
	if strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("invalid bundle member %q", name)
	}
	clean := path.Clean(name)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("invalid bundle member %q", name)
	}
	return clean, nil
}

func extractPanelBundle(archivePath, dest string) ([]panelBundleMember, error) {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return nil, err
	}
	in, err := os.Open(archivePath)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	gz, err := gzip.NewReader(in)
	if err != nil {
		return nil, err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	seen := make(map[string]os.FileMode)
	var total int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read bundle: %w", err)
		}
		name, err := cleanPanelBundleName(hdr.Name)
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag == tar.TypeDir {
			if name == "." || name == "bin" || name == "scripts" || name == "deploy" ||
				strings.HasPrefix(name, "scripts/") || strings.HasPrefix(name, "deploy/") {
				continue
			}
			return nil, fmt.Errorf("unexpected bundle directory %q", hdr.Name)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			return nil, fmt.Errorf("bundle member %q is not a regular file", hdr.Name)
		}
		if !panelBundleMemberAllowed(name) {
			return nil, fmt.Errorf("bundle member %q is not allowed", hdr.Name)
		}
		if _, dup := seen[name]; dup {
			return nil, fmt.Errorf("bundle member %q is duplicated", hdr.Name)
		}
		if hdr.Size <= 0 || hdr.Size > panelBundleMaxFile {
			return nil, fmt.Errorf("invalid size for bundle member %q", hdr.Name)
		}
		total += hdr.Size
		if total > panelBundleMaxTotal {
			return nil, fmt.Errorf("bundle payload exceeds %d bytes", panelBundleMaxTotal)
		}
		target := filepath.Join(dest, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		n, copyErr := io.Copy(out, io.LimitReader(tr, hdr.Size))
		closeErr := out.Close()
		if copyErr != nil {
			return nil, copyErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if n != hdr.Size {
			return nil, fmt.Errorf("bundle member %q is truncated", hdr.Name)
		}
		mode := panelBundleMemberMode(name, hdr.Mode)
		if err := os.Chmod(target, mode); err != nil {
			return nil, err
		}
		seen[name] = mode
	}

	members := make([]panelBundleMember, 0, len(seen))
	for _, required := range panelBundleRequiredMembers {
		if _, ok := seen[required]; !ok {
			return nil, fmt.Errorf("bundle member %q is missing", required)
		}
	}
	for name, mode := range seen {
		members = append(members, panelBundleMember{Name: name, Mode: mode})
	}
	sort.Slice(members, func(i, j int) bool { return members[i].Name < members[j].Name })
	return members, nil
}

type panelInstallFile struct {
	Source string
	Target string
	Mode   os.FileMode
}

type panelSnapshotFile struct {
	Path   string `json:"path"`
	Backup string `json:"backup,omitempty"`
	Mode   uint32 `json:"mode,omitempty"`
	Link   string `json:"link,omitempty"`
}

type panelSnapshot struct {
	Dir   string              `json:"-"`
	Files []panelSnapshotFile `json:"files"`
}

func createPanelSnapshot(dir string, targets []string) (*panelSnapshot, error) {
	if err := os.MkdirAll(filepath.Join(dir, "files"), 0o700); err != nil {
		return nil, err
	}
	snap := &panelSnapshot{Dir: dir}
	seen := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		target = filepath.Clean(target)
		if _, dup := seen[target]; dup {
			continue
		}
		seen[target] = struct{}{}
		entry := panelSnapshotFile{Path: target}
		info, err := os.Lstat(target)
		if errors.Is(err, os.ErrNotExist) {
			snap.Files = append(snap.Files, entry)
			continue
		}
		if err != nil {
			return nil, err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(target)
			if err != nil {
				return nil, err
			}
			entry.Link = link
		case info.Mode().IsRegular():
			entry.Backup = filepath.ToSlash(filepath.Join("files", fmt.Sprintf("%04d", len(snap.Files))))
			entry.Mode = uint32(info.Mode().Perm())
			if entry.Mode == 0 {
				entry.Mode = 0o644
			}
			if err := copyBackupFile(target, filepath.Join(dir, filepath.FromSlash(entry.Backup)), info.Mode().Perm()); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("cannot snapshot non-regular panel file %q", target)
		}
		snap.Files = append(snap.Files, entry)
	}
	if err := writePanelSnapshot(snap); err != nil {
		return nil, err
	}
	return snap, nil
}

func copyBackupFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func writePanelSnapshot(snap *panelSnapshot) error {
	data, err := json.MarshalIndent(struct {
		Files []panelSnapshotFile `json:"files"`
	}{Files: snap.Files}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(snap.Dir, panelSnapshotManifest), append(data, '\n'), 0o600)
}

func readPanelSnapshot(dir string) (*panelSnapshot, error) {
	data, err := os.ReadFile(filepath.Join(dir, panelSnapshotManifest))
	if err != nil {
		return nil, err
	}
	var stored struct {
		Files []panelSnapshotFile `json:"files"`
	}
	if err := json.Unmarshal(data, &stored); err != nil {
		return nil, err
	}
	snap := &panelSnapshot{Dir: dir, Files: stored.Files}
	for _, file := range snap.Files {
		if !filepath.IsAbs(file.Path) {
			return nil, fmt.Errorf("snapshot target %q is not absolute", file.Path)
		}
		if file.Backup == "" {
			continue
		}
		backup := filepath.Clean(filepath.FromSlash(file.Backup))
		if filepath.IsAbs(backup) || backup == ".." || strings.HasPrefix(backup, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("snapshot backup %q escapes its directory", file.Backup)
		}
		if _, err := os.Stat(filepath.Join(dir, backup)); err != nil {
			return nil, err
		}
	}
	return snap, nil
}

func previousPayloadDir() string {
	return filepath.Join(repoUpdateDir(), "previous-payload")
}

func rollbackPayloadAvailable() bool {
	if _, err := os.Stat(previousBinaryPath()); err == nil {
		return true
	}
	_, err := os.Stat(filepath.Join(previousPayloadDir(), panelSnapshotManifest))
	return err == nil
}

func (snap *panelSnapshot) backupPath(file panelSnapshotFile) string {
	return filepath.Join(snap.Dir, filepath.FromSlash(file.Backup))
}

func (snap *panelSnapshot) Restore() error {
	var removals []string
	var installs []panelInstallFile
	var links []panelSnapshotFile
	for _, file := range snap.Files {
		switch {
		case file.Link != "":
			removals = append(removals, file.Path)
			links = append(links, file)
		case file.Backup != "":
			installs = append(installs, panelInstallFile{
				Source: snap.backupPath(file),
				Target: file.Path,
				Mode:   os.FileMode(file.Mode),
			})
		default:
			removals = append(removals, file.Path)
		}
	}
	if err := removePanelFiles(removals); err != nil {
		return err
	}
	if err := installPanelFiles(installs); err != nil {
		return err
	}
	for _, file := range links {
		if err := createPanelSymlink(file.Path, file.Link); err != nil {
			return err
		}
	}
	return nil
}

func replacePanelFile(src, target string, mode os.FileMode) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".x-ui-install-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Chmod(tmpPath, mode.Perm()); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return err
	}
	ok = true
	return nil
}

func installPanelFiles(files []panelInstallFile) error {
	var privileged []panelInstallFile
	for _, file := range files {
		err := replacePanelFile(file.Source, file.Target, file.Mode)
		if err == nil {
			continue
		}
		if isPanelReadOnlyError(err) {
			privileged = append(privileged, file)
			continue
		}
		return err
	}
	if len(privileged) == 0 {
		return nil
	}
	var script strings.Builder
	script.WriteString("#!/bin/sh\nset -eu\n")
	for _, file := range privileged {
		fmt.Fprintf(&script, "mkdir -p %s\n", shellQuote(filepath.Dir(file.Target)))
		fmt.Fprintf(&script, "tmp=%s.x-ui-install.$$\n", shellQuote(file.Target))
		fmt.Fprintf(&script, "cp -f %s \"$tmp\"\n", shellQuote(file.Source))
		fmt.Fprintf(&script, "chmod %04o \"$tmp\"\n", file.Mode.Perm())
		fmt.Fprintf(&script, "mv -f \"$tmp\" %s\n", shellQuote(file.Target))
	}
	return runPanelPrivilegedScript(script.String())
}

func removePanelFiles(targets []string) error {
	var privileged []string
	for _, target := range targets {
		err := os.Remove(target)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			continue
		}
		if isPanelReadOnlyError(err) {
			privileged = append(privileged, target)
			continue
		}
		return err
	}
	if len(privileged) == 0 {
		return nil
	}
	var script strings.Builder
	script.WriteString("#!/bin/sh\nset -eu\n")
	for _, target := range privileged {
		fmt.Fprintf(&script, "rm -f %s\n", shellQuote(target))
	}
	return runPanelPrivilegedScript(script.String())
}

func createPanelSymlink(target, link string) error {
	if err := os.Symlink(link, target); err == nil {
		return nil
	} else if !isPanelReadOnlyError(err) {
		return err
	}
	script := fmt.Sprintf("#!/bin/sh\nset -eu\nln -s %s %s\n", shellQuote(link), shellQuote(target))
	return runPanelPrivilegedScript(script)
}

func isPanelReadOnlyError(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS)
}

func runPanelPrivilegedScript(script string) error {
	systemdRun, err := exec.LookPath("systemd-run")
	if err != nil {
		return errors.New("panel update needs a writable system directory and systemd-run is unavailable")
	}
	shell, err := exec.LookPath("sh")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(repoUpdateDir(), ".privileged-*.sh")
	if err != nil {
		return err
	}
	scriptPath := file.Name()
	defer os.Remove(scriptPath)
	if _, err := file.WriteString(script); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Chmod(scriptPath, 0o700); err != nil {
		return err
	}
	unit := fmt.Sprintf("x-ui-panel-apply-%d", time.Now().UnixNano())
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, systemdRun, "--quiet", "--collect", "--wait", "--pipe", "--unit", unit, shell, scriptPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("panel file install outside the service sandbox: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func writePanelRestoreScript(stageDir string, snap *panelSnapshot, currentMeta string) error {
	var script strings.Builder
	script.WriteString("#!/bin/sh\nset -eu\n")
	for _, file := range snap.Files {
		switch {
		case file.Link != "":
			fmt.Fprintf(&script, "rm -f %s\n", shellQuote(file.Path))
			fmt.Fprintf(&script, "ln -s %s %s\n", shellQuote(file.Link), shellQuote(file.Path))
		case file.Backup != "":
			fmt.Fprintf(&script, "mkdir -p %s\n", shellQuote(filepath.Dir(file.Path)))
			fmt.Fprintf(&script, "tmp=%s.x-ui-restore.$$\n", shellQuote(file.Path))
			fmt.Fprintf(&script, "cp -f %s \"$tmp\"\n", shellQuote(snap.backupPath(file)))
			fmt.Fprintf(&script, "chmod %04o \"$tmp\"\n", os.FileMode(file.Mode).Perm())
			fmt.Fprintf(&script, "mv -f \"$tmp\" %s\n", shellQuote(file.Path))
		default:
			fmt.Fprintf(&script, "rm -f %s\n", shellQuote(file.Path))
		}
	}
	fmt.Fprintf(&script, "mkdir -p %s\n", shellQuote(filepath.Dir(currentMeta)))
	fmt.Fprintf(&script, "tmp=%s.x-ui-restore.$$\n", shellQuote(currentMeta))
	fmt.Fprintf(&script, "cp -f %s \"$tmp\"\n", shellQuote(filepath.Join(stageDir, "current.json")))
	script.WriteString("chmod 0644 \"$tmp\"\n")
	fmt.Fprintf(&script, "mv -f \"$tmp\" %s\n", shellQuote(currentMeta))
	return os.WriteFile(filepath.Join(stageDir, "restore.sh"), []byte(script.String()), 0o700)
}
