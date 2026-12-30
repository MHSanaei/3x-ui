package panel

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
)

type panelUpdateStage struct {
	Dir        string
	Snapshot   *panelSnapshot
	MainBackup string
}

// StartRepoUpdate installs a published build from the tracked branch and
// restarts the panel.
func (s *PanelService) StartRepoUpdate(branch, commit string) (int64, error) {
	if _, err := repoSlug(); err != nil {
		return 0, err
	}
	branch = strings.TrimSpace(branch)
	if !validRepoBranch(branch) {
		return 0, fmt.Errorf("invalid branch %q", branch)
	}
	if runtime.GOOS != "linux" {
		return 0, errors.New("panel self-update is supported only on Linux")
	}
	build, err := findRepoBuild(branch, commit)
	if err != nil {
		return 0, err
	}
	return s.installRepoBuild(branch, build, "update")
}

// StartRepoRollback restores the files and identity saved before the last
// update. The rolled-back-from build becomes the new previous build.
func (s *PanelService) StartRepoRollback() (int64, error) {
	if _, err := repoSlug(); err != nil {
		return 0, err
	}
	if runtime.GOOS != "linux" {
		return 0, errors.New("panel self-update is supported only on Linux")
	}
	previousMeta := readBuildMeta(previousBuildMetaPath())
	if previousMeta == nil {
		return 0, errors.New("no previous panel build is recorded")
	}
	return s.installRepoRollback(*previousMeta)
}

func (s *PanelService) installRepoBuild(branch string, build RepoBuild, reason string) (int64, error) {
	runID := time.Now().UnixNano()
	if !acquireUpdateSlot(runID) {
		return 0, errors.New("a panel update is already in progress")
	}
	writePendingStatus(runID)
	launched := false
	defer func() {
		if !launched {
			writeFailedStatus(runID)
			releaseUpdateSlot()
		}
	}()

	target, err := os.Executable()
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(repoUpdateDir(), 0o755); err != nil {
		return 0, err
	}
	current := currentInstalledBuild()
	if err := writeBuildMeta(currentBuildMetaPath(), current); err != nil {
		return 0, err
	}
	files, cleanupPayload, err := preparePanelRepoPayload(build, target)
	if err != nil {
		return 0, err
	}
	defer cleanupPayload()

	backup, err := createPanelBackup()
	if err != nil {
		return 0, fmt.Errorf("pre-update backup failed: %w", err)
	}
	stage, err := createPanelUpdateStage(runID, installTargets(files, target), target, current)
	if err != nil {
		return 0, err
	}
	stageKept := false
	defer func() {
		if !stageKept {
			_ = os.RemoveAll(stage.Dir)
		}
	}()

	if err := installPanelFiles(files); err != nil {
		restorePanelStage(stage, current)
		return 0, err
	}
	next := InstalledBuild{
		Repo:        config.GetRepoSlug(),
		Branch:      branch,
		Commit:      buildIdentity(build),
		Version:     build.Version,
		InstalledAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := writeBuildMeta(currentBuildMetaPath(), next); err != nil {
		restorePanelStage(stage, current)
		return 0, fmt.Errorf("write build identity: %w", err)
	}
	if err := launchRestartScript(runID, stage); err != nil {
		restorePanelStage(stage, current)
		return 0, err
	}
	stageKept = true
	logger.Infof("panel update installed branch=%s build=%s mode=%s backup=%s reason=%s",
		branch, shortRepoCommit(buildIdentity(build)), repoPayloadMode(build), backup.Name, reason)
	launched = true
	return runID, nil
}

func (s *PanelService) installRepoRollback(previous InstalledBuild) (int64, error) {
	runID := time.Now().UnixNano()
	if !acquireUpdateSlot(runID) {
		return 0, errors.New("a panel update is already in progress")
	}
	writePendingStatus(runID)
	launched := false
	defer func() {
		if !launched {
			writeFailedStatus(runID)
			releaseUpdateSlot()
		}
	}()

	target, err := os.Executable()
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(repoUpdateDir(), 0o755); err != nil {
		return 0, err
	}
	current := currentInstalledBuild()
	if err := writeBuildMeta(currentBuildMetaPath(), current); err != nil {
		return 0, err
	}
	if _, err := createPanelBackup(); err != nil {
		return 0, fmt.Errorf("pre-rollback backup failed: %w", err)
	}

	var (
		previousSnapshot *panelSnapshot
		targets          []string
	)
	if _, statErr := os.Stat(filepath.Join(previousPayloadDir(), panelSnapshotManifest)); statErr == nil {
		snapshot, err := readPanelSnapshot(previousPayloadDir())
		if err != nil {
			return 0, fmt.Errorf("read previous panel bundle: %w", err)
		}
		if !snapshotHasTarget(snapshot, target) {
			return 0, errors.New("previous panel bundle does not contain the panel binary")
		}
		previousSnapshot = snapshot
		targets = snapshotTargets(snapshot, target)
	} else {
		if _, err := os.Stat(previousBinaryPath()); err != nil {
			return 0, errors.New("previous panel build is missing")
		}
		targets = []string{filepath.Clean(target)}
	}

	stage, err := createPanelUpdateStage(runID, targets, target, current)
	if err != nil {
		return 0, err
	}
	stageKept := false
	defer func() {
		if !stageKept {
			_ = os.RemoveAll(stage.Dir)
		}
	}()

	if previousSnapshot != nil {
		if err := previousSnapshot.Restore(); err != nil {
			restorePanelStage(stage, current)
			return 0, fmt.Errorf("restore previous panel files: %w", err)
		}
	} else {
		if err := installPanelFiles([]panelInstallFile{{
			Source: previousBinaryPath(),
			Target: target,
			Mode:   0o755,
		}}); err != nil {
			restorePanelStage(stage, current)
			return 0, fmt.Errorf("restore previous panel binary: %w", err)
		}
	}
	if err := writeBuildMeta(currentBuildMetaPath(), previous); err != nil {
		restorePanelStage(stage, current)
		return 0, fmt.Errorf("write rollback identity: %w", err)
	}
	if err := launchRestartScript(runID, stage); err != nil {
		restorePanelStage(stage, current)
		return 0, err
	}
	stageKept = true
	logger.Infof("panel rollback installed branch=%s build=%s", previous.Branch, shortRepoCommit(previous.Commit))
	launched = true
	return runID, nil
}

func buildIdentity(build RepoBuild) string {
	if build.SourceCommit != "" {
		return build.SourceCommit
	}
	return build.Commit
}

func createPanelUpdateStage(runID int64, targets []string, target string, current InstalledBuild) (stage *panelUpdateStage, err error) {
	stageDir := filepath.Join(repoUpdateDir(), fmt.Sprintf(".pending-%d", runID))
	defer func() {
		if err != nil {
			_ = os.RemoveAll(stageDir)
		}
	}()
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return nil, err
	}
	if err := writeBuildMeta(filepath.Join(stageDir, "current.json"), current); err != nil {
		return nil, err
	}
	if err := writeBuildMeta(filepath.Join(stageDir, "previous.json"), current); err != nil {
		return nil, err
	}
	snap, err := createPanelSnapshot(filepath.Join(stageDir, "payload"), targets)
	if err != nil {
		return nil, err
	}
	mainBackup := ""
	for _, file := range snap.Files {
		if file.Path != filepath.Clean(target) {
			continue
		}
		mainBackup = file.Backup
		break
	}
	if mainBackup == "" {
		if err := copyFile(target, filepath.Join(stageDir, "previous-x-ui"), 0o755); err != nil {
			return nil, fmt.Errorf("save previous panel binary: %w", err)
		}
	}
	if err := writePanelRestoreScript(stageDir, snap, currentBuildMetaPath()); err != nil {
		return nil, err
	}
	return &panelUpdateStage{Dir: stageDir, Snapshot: snap, MainBackup: mainBackup}, nil
}

func restorePanelStage(stage *panelUpdateStage, current InstalledBuild) {
	if stage == nil {
		return
	}
	_ = stage.Snapshot.Restore()
	_ = writeBuildMeta(currentBuildMetaPath(), current)
}

func installTargets(files []panelInstallFile, target string) []string {
	target = filepath.Clean(target)
	targets := []string{target}
	seen := map[string]struct{}{target: {}}
	for _, file := range files {
		clean := filepath.Clean(file.Target)
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		targets = append(targets, clean)
	}
	return targets
}

func snapshotTargets(snapshot *panelSnapshot, target string) []string {
	target = filepath.Clean(target)
	targets := []string{target}
	seen := map[string]struct{}{target: {}}
	for _, file := range snapshot.Files {
		clean := filepath.Clean(file.Path)
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		targets = append(targets, clean)
	}
	return targets
}

func snapshotHasTarget(snapshot *panelSnapshot, target string) bool {
	target = filepath.Clean(target)
	for _, file := range snapshot.Files {
		if file.Path == target && file.Backup != "" {
			return true
		}
	}
	return false
}

func repoPayloadMode(build RepoBuild) string {
	if build.Bundle != "" {
		return "bundle"
	}
	return "binary"
}

func preparePanelRepoPayload(build RepoBuild, target string) ([]panelInstallFile, func(), error) {
	tempDir, err := os.MkdirTemp(repoUpdateDir(), ".payload-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(tempDir) }
	files, err := buildPanelRepoPayload(build, target, tempDir)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return files, cleanup, nil
}

func buildPanelRepoPayload(build RepoBuild, target, tempDir string) ([]panelInstallFile, error) {
	if build.Bundle != "" {
		archive := filepath.Join(tempDir, "bundle.tar.gz")
		if err := downloadRepoBundle(build, archive); err != nil {
			return nil, err
		}
		unpacked := filepath.Join(tempDir, "bundle")
		members, err := extractPanelBundle(archive, unpacked)
		if err != nil {
			return nil, err
		}
		binDir, err := filepath.Abs(config.GetBinFolderPath())
		if err != nil {
			return nil, err
		}
		files := bundlePanelFiles(unpacked, members, target, filepath.Dir(target), binDir, panelCommandPath)
		if len(files) == 0 {
			return nil, errors.New("panel bundle has no files to install")
		}
		return files, nil
	}
	if build.Archive == "" {
		return nil, errors.New("published build has no installable artifact")
	}
	compressed := filepath.Join(tempDir, "archive.gz")
	if err := downloadRepoArchive(build, compressed); err != nil {
		return nil, err
	}
	newBin := filepath.Join(tempDir, "x-ui")
	if err := gunzipBinary(compressed, newBin); err != nil {
		return nil, err
	}
	if err := os.Chmod(newBin, 0o755); err != nil {
		return nil, err
	}
	return []panelInstallFile{{Source: newBin, Target: target, Mode: 0o755}}, nil
}

func bundlePanelFiles(unpacked string, members []panelBundleMember, target, installDir, binDir, commandPath string) []panelInstallFile {
	files := []panelInstallFile{
		{Source: filepath.Join(unpacked, "x-ui"), Target: target, Mode: 0o755},
		{Source: filepath.Join(unpacked, "x-ui.sh"), Target: filepath.Join(installDir, "x-ui.sh"), Mode: 0o755},
		{Source: filepath.Join(unpacked, "x-ui.sh"), Target: commandPath, Mode: 0o755},
	}
	for _, member := range members {
		var dest string
		switch {
		case strings.HasPrefix(member.Name, "bin/"):
			dest = filepath.Join(binDir, strings.TrimPrefix(member.Name, "bin/"))
		case strings.HasPrefix(member.Name, "scripts/"), strings.HasPrefix(member.Name, "deploy/"):
			dest = filepath.Join(installDir, filepath.FromSlash(member.Name))
		default:
			continue
		}
		mode := member.Mode.Perm()
		if mode == 0 {
			mode = 0o644
		}
		files = append(files, panelInstallFile{
			Source: filepath.Join(unpacked, filepath.FromSlash(member.Name)),
			Target: dest,
			Mode:   mode,
		})
	}
	return files
}

func downloadRepoArchive(build RepoBuild, dest string) error {
	return downloadRepoFile(repoArchiveURL(build), repoArchiveLimit, build.SHA256, build.Size, dest, repoDownloadClient())
}

func downloadRepoBundle(build RepoBuild, dest string) error {
	return downloadRepoFile(repoBundleURL(build), repoBundleLimit, build.BundleSHA256, build.BundleSize, dest, repoDownloadClient())
}

func downloadRepoArchiveFromURL(rawURL string, build RepoBuild, dest string, client *http.Client) error {
	return downloadRepoFile(rawURL, repoArchiveLimit, build.SHA256, build.Size, dest, client)
}

func downloadRepoFile(rawURL string, limit int64, expectedSHA string, expectedSize int64, dest string, client *http.Client) error {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "3x-ui-panel")
	if token := config.GetRepoToken(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download panel build: HTTP %d", resp.StatusCode)
	}
	file, err := os.Create(dest)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		_ = file.Close()
		if !ok {
			_ = os.Remove(dest)
		}
	}()
	hasher := sha256.New()
	n, err := io.Copy(io.MultiWriter(file, hasher), io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return err
	}
	if n > limit {
		return fmt.Errorf("panel build exceeds %d bytes", limit)
	}
	if expectedSize > 0 && n != expectedSize {
		return fmt.Errorf("panel build size mismatch: got %d, want %d", n, expectedSize)
	}
	if got := hex.EncodeToString(hasher.Sum(nil)); got != expectedSHA {
		return fmt.Errorf("panel build checksum mismatch")
	}
	if err := file.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}

func gunzipBinary(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	gz, err := gzip.NewReader(in)
	if err != nil {
		return err
	}
	defer gz.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		_ = out.Close()
		if !ok {
			_ = os.Remove(dst)
		}
	}()
	n, err := io.Copy(out, io.LimitReader(gz, 300<<20))
	if err != nil {
		return err
	}
	if n == 0 {
		return errors.New("panel build archive is empty")
	}
	if err := out.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}

func writePendingStatus(runID int64) {
	status := PanelUpdateStatus{
		RunID: strconv.FormatInt(runID, 10),
		State: updateStatePending,
	}
	data, _ := json.Marshal(status)
	_ = os.WriteFile(config.GetUpdateStatusFilePath(), data, 0o600)
}

func writeFailedStatus(runID int64) {
	status := PanelUpdateStatus{
		RunID:      strconv.FormatInt(runID, 10),
		State:      updateStateFailed,
		ExitCode:   1,
		FinishedAt: time.Now().Unix(),
	}
	data, _ := json.Marshal(status)
	_ = os.WriteFile(config.GetUpdateStatusFilePath(), data, 0o600)
}

func restartScript(runID int64, stageDir, mainBackup, statusFile, service string, panelPID int) string {
	var script strings.Builder
	script.WriteString("#!/bin/sh\nset -u\n")
	fmt.Fprintf(&script, "run_id=%s\n", shellQuote(strconv.FormatInt(runID, 10)))
	fmt.Fprintf(&script, "status_file=%s\n", shellQuote(statusFile))
	fmt.Fprintf(&script, "stage=%s\n", shellQuote(stageDir))
	fmt.Fprintf(&script, "updates=%s\n", shellQuote(repoUpdateDir()))
	fmt.Fprintf(&script, "main_backup=%s\n", shellQuote(mainBackup))
	fmt.Fprintf(&script, "service=%s\n", shellQuote(service))
	fmt.Fprintf(&script, "panel_pid=%d\n", panelPID)
	script.WriteString(`
status() {
  code="$2"; message="$3"
  message=$(printf '%s' "$message" | tr -d '\r\n' | tr -d '"\\')
  printf '{"runId":"%s","state":"%s","exitCode":%d,"finishedAt":%d}' "$run_id" "$1" "$code" "$(date +%s)" > "$status_file.tmp"
  mv -f "$status_file.tmp" "$status_file"
}
restart() {
  if command -v systemctl >/dev/null 2>&1; then systemctl restart "$service" && return 0; fi
  if command -v rc-service >/dev/null 2>&1; then rc-service "$service" restart && return 0; fi
  if command -v service >/dev/null 2>&1; then service "$service" restart && return 0; fi
  return 1
}
commit_previous() {
  [ -d "$stage/payload" ] || return 1
  if [ -d "$updates/previous-payload" ]; then
    rm -rf "$updates/.previous-payload.old" || return 1
    mv "$updates/previous-payload" "$updates/.previous-payload.old" || return 1
  fi
  if ! mv "$stage/payload" "$updates/previous-payload"; then
    if [ -d "$updates/.previous-payload.old" ]; then mv "$updates/.previous-payload.old" "$updates/previous-payload"; fi
    return 1
  fi
  if [ -f "$stage/previous.json" ]; then mv -f "$stage/previous.json" "$updates/previous.json" || return 1; fi
  if [ -n "$main_backup" ] && [ -f "$updates/previous-payload/$main_backup" ]; then
    cp -f "$updates/previous-payload/$main_backup" "$updates/previous-x-ui" || return 1
  elif [ -f "$stage/previous-x-ui" ]; then
    mv -f "$stage/previous-x-ui" "$updates/previous-x-ui" || return 1
  fi
  rm -rf "$updates/.previous-payload.old"
  rm -rf "$stage"
  return 0
}
finish_success() {
  if ! commit_previous; then
    echo "x-ui panel update: could not save the rollback state" >&2
  fi
  status success 0 "$1"
  exit 0
}
restore_previous() {
  if [ -x "$stage/restore.sh" ]; then sh "$stage/restore.sh"; else return 1; fi
}
sleep 1
if kill -USR2 "$panel_pid" 2>/dev/null; then
  sleep 2
  if kill -0 "$panel_pid" 2>/dev/null; then finish_success "panel re-executed"; fi
fi
if restart; then finish_success "panel restarted"; fi
restore_ok=1
restore_previous || restore_ok=0
if [ "$restore_ok" = 1 ]; then
  rm -rf "$stage"
else
  echo "x-ui panel update: could not fully restore the previous files" >&2
fi
if restart; then
  if [ "$restore_ok" = 1 ]; then
    status failed 1 "panel restart failed; previous build restored"
  else
    status failed 1 "panel restart failed; restore may be incomplete"
  fi
  exit 1
fi
if [ "$restore_ok" = 1 ]; then
  status failed 1 "panel restart failed; previous build restored but the panel needs a manual restart"
else
  status failed 1 "panel restart failed; restore may be incomplete and the panel needs a manual restart"
fi
exit 1
`)
	return script.String()
}

func launchRestartScript(runID int64, stage *panelUpdateStage) error {
	statusFile := config.GetUpdateStatusFilePath()
	scriptPath := filepath.Join(repoUpdateDir(), ".restart.sh")
	service := strings.TrimSpace(os.Getenv("XUI_SERVICE_NAME"))
	if service == "" {
		service = "x-ui"
	}
	script := restartScript(runID, stage.Dir, stage.MainBackup, statusFile, service, os.Getpid())
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		return err
	}
	shell, err := exec.LookPath("sh")
	if err != nil {
		return errors.New("sh is required to restart the panel")
	}
	if systemdRun, err := exec.LookPath("systemd-run"); err == nil {
		unit := fmt.Sprintf("x-ui-panel-update-%d", runID)
		cmd := exec.CommandContext(context.Background(), systemdRun,
			"--unit", unit, "--collect", shell, scriptPath)
		if out, err := cmd.CombinedOutput(); err == nil {
			return nil
		} else if !strings.Contains(string(out), "System has not been booted with systemd") &&
			!strings.Contains(string(out), "Failed to connect to bus") {
			logger.Warning("systemd-run panel updater failed, using detached process:", strings.TrimSpace(string(out)))
		}
	}
	cmd := exec.CommandContext(context.Background(), shell, scriptPath)
	cmd.Env = os.Environ()
	setDetachedProcess(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start panel restarter: %w", err)
	}
	return cmd.Process.Release()
}
