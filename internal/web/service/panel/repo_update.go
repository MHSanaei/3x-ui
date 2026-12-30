package panel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

const (
	repoIndexPath     = "updates/index.json"
	repoArchivePath   = "updates/x-ui-linux-amd64.gz"
	repoBundlePath    = "updates/x-ui-linux-amd64-bundle.tar.gz"
	repoIndexLimit    = 1 << 20
	repoBranchesLimit = 1 << 20
	repoArchiveLimit  = 200 << 20
	repoBundleLimit   = 300 << 20
	repoCacheTTL      = 2 * time.Minute
	panelBackupLimit  = 5

	// Metadata requests are small; archives are tens of megabytes and may be
	// downloaded over a slow link, so they must not share this deadline.
	repoMetadataTimeout = 6 * time.Second
	repoDownloadTimeout = 30 * time.Minute
)

var (
	repoSlugRe   = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	repoBranchRe = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	repoCommitRe = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
	repoSHARe    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// RepoBuild is one published build from updates/index.json.
type RepoBuild struct {
	Commit       string `json:"commit"`
	SourceCommit string `json:"sourceCommit,omitempty"`
	Version      string `json:"version"`
	Message      string `json:"message,omitempty"`
	BuiltAt      string `json:"builtAt,omitempty"`
	Archive      string `json:"archive,omitempty"`
	SHA256       string `json:"sha256,omitempty"`
	Size         int64  `json:"size,omitempty"`
	Bundle       string `json:"bundle,omitempty"`
	BundleSHA256 string `json:"bundleSha256,omitempty"`
	BundleSize   int64  `json:"bundleSize,omitempty"`
}

// RepoIndex is the per-branch build list the publisher commits under updates/.
type RepoIndex struct {
	Schema int         `json:"schema"`
	Branch string      `json:"branch"`
	Builds []RepoBuild `json:"builds"`
}

// InstalledBuild is the identity of a binary installed in the panel folder.
type InstalledBuild struct {
	Repo        string `json:"repo,omitempty"`
	Branch      string `json:"branch,omitempty"`
	Commit      string `json:"commit,omitempty"`
	Version     string `json:"version,omitempty"`
	InstalledAt string `json:"installedAt,omitempty"`
}

// PanelBackup describes one automatic pre-update backup.
type PanelBackup struct {
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	CreatedAt int64  `json:"createdAt"`
}

// RepoUpdateInfo is the custom-fork update state shown on the overview page.
type RepoUpdateInfo struct {
	Repo              string          `json:"repo"`
	CurrentBranch     string          `json:"currentBranch"`
	CurrentCommit     string          `json:"currentCommit"`
	CurrentVersion    string          `json:"currentVersion"`
	SelectedBranch    string          `json:"selectedBranch"`
	Branches          []string        `json:"branches"`
	Builds            []RepoBuild     `json:"builds"`
	Latest            *RepoBuild      `json:"latest,omitempty"`
	UpdateAvailable   bool            `json:"updateAvailable"`
	Previous          *InstalledBuild `json:"previous,omitempty"`
	RollbackAvailable bool            `json:"rollbackAvailable"`
	Backups           []PanelBackup   `json:"backups"`
	BackupLimit       int             `json:"backupLimit"`
	BackupDir         string          `json:"backupDir"`
	Warnings          []string        `json:"warnings,omitempty"`
}

type repoCacheEntry struct {
	index *RepoIndex
	at    time.Time
}

var repoCache = struct {
	mu       sync.Mutex
	branches []string
	branchAt time.Time
	indexes  map[string]repoCacheEntry
}{indexes: map[string]repoCacheEntry{}}

func repoSlug() (string, error) {
	slug := strings.TrimSpace(config.GetRepoSlug())
	if !repoSlugRe.MatchString(slug) {
		return "", fmt.Errorf("invalid repository %q", slug)
	}
	return slug, nil
}

func validRepoBranch(branch string) bool {
	branch = strings.TrimSpace(branch)
	return branch != "" && len(branch) <= 200 && repoBranchRe.MatchString(branch) &&
		!strings.Contains(branch, "..") && !strings.HasPrefix(branch, "-")
}

func validRepoCommit(commit string) bool {
	return repoCommitRe.MatchString(strings.ToLower(strings.TrimSpace(commit)))
}

func repoRawURL(ref, path string) string {
	return "https://raw.githubusercontent.com/" + config.GetRepoSlug() + "/" + ref + "/" + strings.TrimPrefix(path, "/")
}

func repoAPIURL(path string) string {
	return "https://api.github.com/repos/" + config.GetRepoSlug() + "/" + strings.TrimPrefix(path, "/")
}

func repoHTTPClient() *http.Client {
	return (&service.SettingService{}).NewProxiedHTTPClient(repoMetadataTimeout)
}

func repoDownloadClient() *http.Client {
	return (&service.SettingService{}).NewProxiedHTTPClient(repoDownloadTimeout)
}

func repoGetJSON(rawURL string, limit int64, dst any) error {
	client := repoHTTPClient()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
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
		return fmt.Errorf("GET %s: HTTP %d", rawURL, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, limit)).Decode(dst); err != nil {
		return fmt.Errorf("decode %s: %w", rawURL, err)
	}
	return nil
}

// repoBranches lists active branches, cached briefly to stay under GitHub's
// unauthenticated rate limit. The current branch is always offered.
func repoBranches(current string) ([]string, []string) {
	repoCache.mu.Lock()
	if time.Since(repoCache.branchAt) < repoCacheTTL && len(repoCache.branches) > 0 {
		out := append([]string(nil), repoCache.branches...)
		repoCache.mu.Unlock()
		return out, nil
	}
	repoCache.mu.Unlock()

	var rows []struct {
		Name string `json:"name"`
	}
	err := repoGetJSON(repoAPIURL("branches?per_page=100"), repoBranchesLimit, &rows)
	var warnings []string
	if err != nil {
		warnings = append(warnings, "branches: "+err.Error())
	}
	names := make([]string, 0, len(rows)+1)
	for _, row := range rows {
		if validRepoBranch(row.Name) && !slices.Contains(names, row.Name) {
			names = append(names, row.Name)
		}
	}
	if current != "" && !slices.Contains(names, current) {
		names = append(names, current)
	}
	slices.Sort(names)
	if i := slices.Index(names, "main"); i > 0 {
		names = append([]string{"main"}, append(names[:i], names[i+1:]...)...)
	}
	repoCache.mu.Lock()
	repoCache.branches = append([]string(nil), names...)
	repoCache.branchAt = time.Now()
	repoCache.mu.Unlock()
	return names, warnings
}

// repoBranchHead resolves a slash-containing branch to the commit raw URLs
// should use, so "feat/v2" is never mistaken for a ref plus a path.
func repoBranchHead(branch string) (string, error) {
	var row struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := repoGetJSON(repoAPIURL("branches/"+url.PathEscape(branch)), repoBranchesLimit, &row); err != nil {
		return "", err
	}
	if !validRepoCommit(row.Commit.SHA) {
		return "", errors.New("branch head is not a commit")
	}
	return strings.ToLower(row.Commit.SHA), nil
}

func fetchRepoIndex(branch string) (*RepoIndex, error) {
	branch = strings.TrimSpace(branch)
	if !validRepoBranch(branch) {
		return nil, fmt.Errorf("invalid branch %q", branch)
	}
	repoCache.mu.Lock()
	if cached, ok := repoCache.indexes[branch]; ok && time.Since(cached.at) < repoCacheTTL {
		repoCache.mu.Unlock()
		return cached.index, nil
	}
	repoCache.mu.Unlock()

	ref := branch
	if head, err := repoBranchHead(branch); err == nil {
		ref = head
	}
	var index RepoIndex
	if err := repoGetJSON(repoRawURL(ref, repoIndexPath), repoIndexLimit, &index); err != nil {
		return nil, err
	}
	if index.Schema != 1 {
		return nil, fmt.Errorf("unsupported update index schema %d", index.Schema)
	}
	builds := make([]RepoBuild, 0, len(index.Builds))
	for _, build := range index.Builds {
		clean, err := validateRepoBuild(build)
		if err != nil {
			continue
		}
		builds = append(builds, clean)
	}
	if builds == nil {
		builds = []RepoBuild{}
	}
	index.Builds = builds
	repoCache.mu.Lock()
	repoCache.indexes[branch] = repoCacheEntry{index: &index, at: time.Now()}
	repoCache.mu.Unlock()
	return &index, nil
}

func validateRepoBuild(build RepoBuild) (RepoBuild, error) {
	build.Commit = strings.ToLower(strings.TrimSpace(build.Commit))
	build.SourceCommit = strings.ToLower(strings.TrimSpace(build.SourceCommit))
	build.SHA256 = strings.ToLower(strings.TrimSpace(build.SHA256))
	build.Archive = strings.TrimSpace(build.Archive)
	build.BundleSHA256 = strings.ToLower(strings.TrimSpace(build.BundleSHA256))
	build.Bundle = strings.TrimSpace(build.Bundle)
	if !validRepoCommit(build.Commit) {
		return build, fmt.Errorf("invalid build commit")
	}
	if build.SourceCommit != "" && !validRepoCommit(build.SourceCommit) {
		return build, fmt.Errorf("invalid source commit")
	}
	if err := validateRepoArtifact("archive", build.Archive, build.SHA256, build.Size, repoArchiveLimit); err != nil {
		return build, err
	}
	if err := validateRepoArtifact("bundle", build.Bundle, build.BundleSHA256, build.BundleSize, repoBundleLimit); err != nil {
		return build, err
	}
	if build.Archive == "" && build.Bundle == "" {
		return build, fmt.Errorf("build has no installable artifact")
	}
	return build, nil
}

func validateRepoArtifact(kind, path, checksum string, size, limit int64) error {
	if path == "" && checksum == "" && size == 0 {
		return nil
	}
	if path == "" {
		return fmt.Errorf("invalid %s path", kind)
	}
	if !repoSHARe.MatchString(checksum) {
		return fmt.Errorf("invalid %s checksum", kind)
	}
	clean := filepath.ToSlash(filepath.Clean(path))
	if clean != path || !strings.HasPrefix(clean, "updates/") || strings.Contains(clean, "..") {
		return fmt.Errorf("invalid %s path", kind)
	}
	if size < 0 || size > limit {
		return fmt.Errorf("invalid %s size", kind)
	}
	return nil
}

func shortRepoCommit(commit string) string {
	if len(commit) > 12 {
		return commit[:12]
	}
	return commit
}

func repoUpdateDir() string {
	mainFolder, _ := resolveUpdateFolders()
	return filepath.Join(mainFolder, "updates")
}

func currentBuildMetaPath() string  { return filepath.Join(repoUpdateDir(), "current.json") }
func previousBuildMetaPath() string { return filepath.Join(repoUpdateDir(), "previous.json") }
func previousBinaryPath() string    { return filepath.Join(repoUpdateDir(), "previous-x-ui") }

func readBuildMeta(path string) *InstalledBuild {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var build InstalledBuild
	if err := json.Unmarshal(data, &build); err != nil {
		return nil
	}
	return &build
}

func currentInstalledBuild() InstalledBuild {
	if build := readBuildMeta(currentBuildMetaPath()); build != nil {
		if build.Version == "" {
			build.Version = config.GetBaseVersion()
		}
		return *build
	}
	commit := config.GetBuildCustomCommit()
	if commit == "" {
		commit = config.GetBuildCommit()
	}
	return InstalledBuild{
		Repo:    config.GetRepoSlug(),
		Branch:  config.GetBuildBranch(),
		Commit:  commit,
		Version: config.GetBaseVersion(),
	}
}

func writeBuildMeta(path string, build InstalledBuild) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(build, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// GetRepoUpdateInfo reads the current build identity, branch list, published
// builds for the selected branch, and local rollback/backup state.
func (s *PanelService) GetRepoUpdateInfo(selected string) (*RepoUpdateInfo, error) {
	repo, err := repoSlug()
	if err != nil {
		return nil, err
	}
	current := currentInstalledBuild()
	if current.Repo == "" {
		current.Repo = repo
	}
	if current.Branch == "" {
		current.Branch = "main"
	}
	selected = strings.TrimSpace(selected)
	if selected == "" {
		selected = current.Branch
	}
	if !validRepoBranch(selected) {
		return nil, fmt.Errorf("invalid branch %q", selected)
	}
	branches, warnings := repoBranches(current.Branch)
	if !slices.Contains(branches, selected) {
		branches = append(branches, selected)
	}
	info := &RepoUpdateInfo{
		Repo:           repo,
		CurrentBranch:  current.Branch,
		CurrentCommit:  current.Commit,
		CurrentVersion: current.Version,
		SelectedBranch: selected,
		Branches:       branches,
		BackupLimit:    panelBackupLimit,
		BackupDir:      panelBackupDir(),
		Warnings:       warnings,
	}
	index, err := fetchRepoIndex(selected)
	if err != nil {
		info.Warnings = append(info.Warnings, err.Error())
	} else {
		info.Builds = index.Builds
		if len(index.Builds) > 0 {
			latest := index.Builds[0]
			info.Latest = &latest
			info.UpdateAvailable = current.Commit == "" || !sameBuildCommit(current.Commit, latest)
		}
	}
	info.Previous = readBuildMeta(previousBuildMetaPath())
	if info.Previous != nil {
		if rollbackPayloadAvailable() {
			info.RollbackAvailable = true
		}
	}
	info.Backups, _ = listPanelBackups()
	if info.Branches == nil {
		info.Branches = []string{}
	}
	if info.Builds == nil {
		info.Builds = []RepoBuild{}
	}
	if info.Backups == nil {
		info.Backups = []PanelBackup{}
	}
	return info, nil
}

func sameBuildCommit(current string, build RepoBuild) bool {
	identity := build.SourceCommit
	if identity == "" {
		identity = build.Commit
	}
	return strings.HasPrefix(strings.ToLower(current), strings.ToLower(identity)) ||
		strings.HasPrefix(strings.ToLower(identity), strings.ToLower(current))
}

// findRepoBuild resolves the exact archive to install for a branch and an
// optional commit. An empty commit means the latest published build.
func findRepoBuild(branch, commit string) (RepoBuild, error) {
	index, err := fetchRepoIndex(branch)
	if err != nil {
		return RepoBuild{}, err
	}
	if len(index.Builds) == 0 {
		return RepoBuild{}, errors.New("no published builds on this branch")
	}
	commit = strings.ToLower(strings.TrimSpace(commit))
	if commit == "" {
		return index.Builds[0], nil
	}
	for _, build := range index.Builds {
		identity := build.SourceCommit
		if identity == "" {
			identity = build.Commit
		}
		if strings.HasPrefix(identity, commit) || strings.HasPrefix(build.Commit, commit) {
			return build, nil
		}
	}
	return RepoBuild{}, fmt.Errorf("build %s not found on %s", commit, branch)
}

func repoArchiveURL(build RepoBuild) string {
	return repoRawURL(build.Commit, build.Archive)
}

func repoBundleURL(build RepoBuild) string {
	return repoRawURL(build.Commit, build.Bundle)
}
