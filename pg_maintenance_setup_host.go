package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"

	"github.com/mhsanaei/3x-ui/v3/internal/pgmaintenance"
)

var aptUnsafeLineRe = regexp.MustCompile(`(?m)^(Remv |Inst [^ ]+ \[)`)

// verifyOfflinePanelServiceConfig checks systemd unit and drop-in overrides when x-ui.service is stopped.
func verifyOfflinePanelServiceConfig(envPath, dbType, dsn, loadState, envProp, envFilesProp string) error {
	loadState = strings.TrimSpace(loadState)
	if loadState == "not-found" {
		return nil
	}
	if loadState != "loaded" {
		return errors.New("x-ui.service systemd state is ambiguous; align or start x-ui.service before setup")
	}

	envTokens, err := splitSystemdTokens(envProp)
	if err != nil {
		return errors.New("x-ui.service Environment configuration is ambiguous; align or start x-ui.service before setup")
	}
	envHasMatchingType := false
	envHasMatchingDSN := false
	for _, tok := range envTokens {
		key, val, ok := strings.Cut(tok, "=")
		if !ok {
			continue
		}
		switch key {
		case "XUI_DB_TYPE":
			if strings.ToLower(strings.TrimSpace(val)) != dbType {
				return errors.New("x-ui.service overrides XUI_DB_TYPE differently from the panel environment file; align the service configuration before setup")
			}
			envHasMatchingType = true
		case "XUI_DB_DSN":
			if strings.TrimSpace(val) != dsn {
				return errors.New("x-ui.service overrides XUI_DB_DSN differently from the panel environment file; align the service configuration before setup")
			}
			envHasMatchingDSN = true
		}
	}

	envFiles, err := parseSystemdEnvironmentFiles(envFilesProp)
	if err != nil {
		return errors.New("x-ui.service EnvironmentFiles configuration is ambiguous; align or start x-ui.service before setup")
	}
	matchedEnvPath := false
	cleanEnvPath := filepath.Clean(envPath)
	envPathInfo, envPathErr := os.Stat(cleanEnvPath)

	for _, fpath := range envFiles {
		cleanOther := filepath.Clean(fpath)
		same := cleanOther == cleanEnvPath
		if !same && envPathErr == nil {
			if otherInfo, err := os.Stat(cleanOther); err == nil && os.SameFile(envPathInfo, otherInfo) {
				same = true
			}
		}
		if same {
			matchedEnvPath = true
			continue
		}
		if _, err := os.Lstat(cleanOther); errors.Is(err, os.ErrNotExist) {
			continue
		}
		vals, err := godotenv.Read(cleanOther)
		if err != nil {
			return errors.New("x-ui.service loads an unreadable additional environment file; align or start x-ui.service before setup")
		}
		if rawType, ok := vals["XUI_DB_TYPE"]; ok && strings.ToLower(strings.TrimSpace(rawType)) != dbType {
			return errors.New("x-ui.service loads an additional environment file with a conflicting XUI_DB_TYPE; align the service configuration before setup")
		}
		if rawDSN, ok := vals["XUI_DB_DSN"]; ok && strings.TrimSpace(rawDSN) != dsn {
			return errors.New("x-ui.service loads an additional environment file with a conflicting XUI_DB_DSN; align the service configuration before setup")
		}
	}

	if !matchedEnvPath && (!envHasMatchingType || !envHasMatchingDSN) {
		return errors.New("x-ui.service does not reference the installed panel environment file; align or start x-ui.service before setup")
	}
	return nil
}

func splitSystemdTokens(input string) ([]string, error) {
	var tokens []string
	var cur strings.Builder
	inToken := false
	var quote byte
	escaped := false

	for i := 0; i < len(input); i++ {
		c := input[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			inToken = true
			continue
		}
		if quote != 0 {
			if c == '\\' && quote == '"' {
				escaped = true
				continue
			}
			if c == quote {
				quote = 0
				continue
			}
			cur.WriteByte(c)
			continue
		}
		switch c {
		case ' ', '\t', '\r', '\n':
			if inToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inToken = false
			}
		case '"', '\'':
			quote = c
			inToken = true
		case '\\':
			escaped = true
			inToken = true
		default:
			cur.WriteByte(c)
			inToken = true
		}
	}
	if escaped || quote != 0 {
		return nil, errors.New("unterminated escape or quote")
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens, nil
}

func parseSystemdEnvironmentFiles(prop string) ([]string, error) {
	tokens, err := splitSystemdTokens(prop)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, tok := range tokens {
		if strings.HasPrefix(tok, "(") && strings.HasSuffix(tok, ")") {
			continue
		}
		tok = strings.TrimPrefix(tok, "-")
		if tok == "" {
			continue
		}
		if !filepath.IsAbs(tok) {
			return nil, errors.New("non-absolute EnvironmentFile entry")
		}
		files = append(files, tok)
	}
	return files, nil
}

func validACLPermBits(bits string) bool {
	return len(bits) == 3 &&
		(bits[0] == 'r' || bits[0] == '-') &&
		(bits[1] == 'w' || bits[1] == '-') &&
		(bits[2] == 'x' || bits[2] == '-')
}

// computeTraverseACLSpec returns the minimal setfacl -n -m spec for traversal
// without broadening effective permissions of any existing group or named entry.
func computeTraverseACLSpec(accessACL, runnerUser string) (string, error) {
	hasMask := false
	maskBits := ""
	groupBits := ""
	hasLatentX := false

	for _, rawLine := range strings.Split(accessACL, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" || strings.HasPrefix(line, "default:") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) != 3 {
			return "", fmt.Errorf("unsupported ACL entry %q; adjust traversal permissions explicitly", line)
		}
		kind, qual, bits := parts[0], parts[1], strings.TrimSpace(parts[2])
		if !validACLPermBits(bits) {
			return "", fmt.Errorf("unsupported ACL permission bits in %q; adjust traversal permissions explicitly", line)
		}
		switch kind {
		case "user":
			if qual == runnerUser {
				return "", fmt.Errorf("existing runner ACL for %s does not permit traversal; adjust it explicitly", runnerUser)
			}
			if qual != "" && bits[2] == 'x' {
				hasLatentX = true
			}
		case "group":
			if qual == "" {
				groupBits = bits
			}
			if bits[2] == 'x' {
				hasLatentX = true
			}
		case "mask":
			if qual != "" {
				return "", fmt.Errorf("unsupported ACL mask entry %q; adjust traversal permissions explicitly", line)
			}
			hasMask = true
			maskBits = bits
		case "other":
		default:
			return "", fmt.Errorf("unsupported ACL tag %q; adjust traversal permissions explicitly", kind)
		}
	}
	if hasMask {
		if maskBits[2] == 'x' {
			return fmt.Sprintf("u:%s:--x", runnerUser), nil
		}
		if hasLatentX {
			return "", errors.New("ACL mask blocks traversal and another group or named entry has latent execute permission; changing it could broaden other permissions")
		}
		return fmt.Sprintf("u:%s:--x,m::%sx", runnerUser, maskBits[:2]), nil
	}
	if !validACLPermBits(groupBits) {
		return "", errors.New("cannot read group permissions from directory ACL")
	}
	return fmt.Sprintf("u:%s:--x,m::%sx", runnerUser, groupBits[:2]), nil
}

type hostPrepHelper struct {
	aptUpdated bool
}

func (h *hostPrepHelper) ensureAptUpdated(ctx context.Context) error {
	if h.aptUpdated {
		return nil
	}
	if _, err := exec.LookPath("apt-get"); err != nil {
		return errors.New("apt-get is required to install missing packages")
	}
	cmd := exec.CommandContext(ctx, "apt-get", "update", "-qq")
	cmd.Env = cleanRootHostEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("apt-get update failed: %s", strings.TrimSpace(string(out)))
	}
	h.aptUpdated = true
	return nil
}

func (h *hostPrepHelper) safeAptInstallNoUpgrade(ctx context.Context, pkg string) error {
	if err := h.ensureAptUpdated(ctx); err != nil {
		return err
	}
	sim := exec.CommandContext(ctx, "apt-get", "install", "-s", "--no-remove", "--no-upgrade", "--no-install-recommends", pkg)
	sim.Env = cleanRootHostEnv()
	simOut, err := sim.CombinedOutput()
	if err != nil {
		return fmt.Errorf("cannot safely install %s without upgrades or side effects: %s", pkg, strings.TrimSpace(string(simOut)))
	}
	if aptUnsafeLineRe.Match(simOut) {
		return fmt.Errorf("refusing to install %s because apt would upgrade or remove existing packages", pkg)
	}
	inst := exec.CommandContext(ctx, "apt-get", "install", "-y", "-qq", "--no-remove", "--no-upgrade", "--no-install-recommends", pkg)
	inst.Env = cleanRootHostEnv()
	if out, err := inst.CombinedOutput(); err != nil {
		return fmt.Errorf("failed to install %s: %s", pkg, strings.TrimSpace(string(out)))
	}
	return nil
}

func aptCandidateVersion(ctx context.Context, pkg string) (string, error) {
	cmd := exec.CommandContext(ctx, "apt-cache", "policy", pkg)
	cmd.Env = cleanRootHostEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "Candidate:" {
			return fields[1], nil
		}
	}
	return "", nil
}

func dpkgCompareVersionsGE(ctx context.Context, have, min string) bool {
	return exec.CommandContext(ctx, "dpkg", "--compare-versions", have, "ge", min).Run() == nil
}

func (h *hostPrepHelper) ensurePgRepackPackage(ctx context.Context, major int) (string, error) {
	bin := fmt.Sprintf("/usr/lib/postgresql/%d/bin/pg_repack", major)
	ctrl := fmt.Sprintf("/usr/share/postgresql/%d/extension/pg_repack.control", major)
	if info, err := os.Stat(ctrl); err == nil && info.Mode().IsRegular() {
		if ver, verErr := pgmaintenance.ReadPgRepackBinaryVersion(ctx, bin); verErr == nil {
			if dpkgCompareVersionsGE(ctx, ver, pgmaintenance.MinPgRepackVersion) {
				return bin, nil
			}
			return "", fmt.Errorf("installed pg_repack for PostgreSQL %d is version %s, below supported minimum %s; upgrade postgresql-%d-repack from a supported repository (such as PGDG) first", major, ver, pgmaintenance.MinPgRepackVersion, major)
		} else if _, statErr := os.Stat(bin); statErr == nil {
			return "", verErr
		}
	}

	pkg := fmt.Sprintf("postgresql-%d-repack", major)
	if err := h.ensureAptUpdated(ctx); err != nil {
		return "", err
	}
	candidate, err := aptCandidateVersion(ctx, pkg)
	if err != nil || candidate == "" || candidate == "(none)" {
		return "", fmt.Errorf("%s (>= %s) is not available in configured apt sources; configure the official PostgreSQL (PGDG) repository first", pkg, pgmaintenance.MinPgRepackVersion)
	}
	upstream := candidate
	if _, after, ok := strings.Cut(upstream, ":"); ok {
		upstream = after
	}
	if before, _, ok := strings.Cut(upstream, "-"); ok {
		upstream = before
	}
	if before, _, ok := strings.Cut(upstream, "+"); ok {
		upstream = before
	}
	if !dpkgCompareVersionsGE(ctx, upstream, pgmaintenance.MinPgRepackVersion) {
		return "", fmt.Errorf("configured apt sources only offer %s %s (< %s); configure the official PostgreSQL (PGDG) repository to provide >= %s", pkg, candidate, pgmaintenance.MinPgRepackVersion, pgmaintenance.MinPgRepackVersion)
	}
	if err := h.safeAptInstallNoUpgrade(ctx, pkg); err != nil {
		return "", err
	}
	if info, err := os.Stat(ctrl); err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s installed but %s is missing", pkg, ctrl)
	}
	ver, err := pgmaintenance.ReadPgRepackBinaryVersion(ctx, bin)
	if err != nil {
		return "", fmt.Errorf("%s installed but %s is invalid: %w", pkg, bin, err)
	}
	if !dpkgCompareVersionsGE(ctx, ver, pgmaintenance.MinPgRepackVersion) {
		return "", fmt.Errorf("installed pg_repack version %s is below supported minimum %s", ver, pgmaintenance.MinPgRepackVersion)
	}
	return bin, nil
}

func (h *hostPrepHelper) ensurePgstattuplePackage(ctx context.Context, major int) error {
	ctrl := fmt.Sprintf("/usr/share/postgresql/%d/extension/pgstattuple.control", major)
	if info, err := os.Stat(ctrl); err == nil && info.Mode().IsRegular() {
		return nil
	}
	pkg := fmt.Sprintf("postgresql-contrib-%d", major)
	if err := h.ensureAptUpdated(ctx); err != nil {
		return err
	}
	candidate, err := aptCandidateVersion(ctx, pkg)
	if err == nil && candidate != "" && candidate != "(none)" {
		if err := h.safeAptInstallNoUpgrade(ctx, pkg); err != nil {
			return err
		}
		if info, statErr := os.Stat(ctrl); statErr == nil && info.Mode().IsRegular() {
			return nil
		}
	}
	return fmt.Errorf("pgstattuple extension control file (%s) is unavailable for PostgreSQL %d; install the matching contrib package from configured apt sources", ctrl, major)
}

func ensureRunnerUserAndStateDir(ctx context.Context, runnerUser, stateDir string) error {
	if exec.CommandContext(ctx, "id", runnerUser).Run() != nil {
		cmd := exec.CommandContext(ctx, "useradd", "--system", "--user-group", "--no-create-home", "--shell", "/usr/sbin/nologin", runnerUser)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("create runner user %s: %s", runnerUser, strings.TrimSpace(string(out)))
		}
	}
	cmd := exec.CommandContext(ctx, "install", "-d", "-o", "root", "-g", runnerUser, "-m", "2770", stateDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("prepare state directory %s: %s", stateDir, strings.TrimSpace(string(out)))
	}
	return nil
}

func (h *hostPrepHelper) ensureTraverseACL(ctx context.Context, runnerUser, target string, allowInstallACL bool) error {
	if !filepath.IsAbs(target) {
		return fmt.Errorf("cannot apply traversal ACL to non-absolute path: %s", target)
	}
	realTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return fmt.Errorf("cannot resolve path %s: %w", target, err)
	}
	info, err := os.Stat(realTarget)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("resolved path is not a directory: %s", realTarget)
	}
	// Check actual traversal as the runner, including named ACL entries.
	canTraverse := func(dir string) bool {
		return exec.CommandContext(ctx, "runuser", "-u", runnerUser, "--", "/bin/sh", "-c", "cd \"$1\"", "sh", dir).Run() == nil
	}
	parts := strings.Split(strings.TrimPrefix(realTarget, "/"), "/")
	current := ""
	for _, part := range parts {
		if part == "" {
			continue
		}
		current += "/" + part
		if canTraverse(current) {
			continue
		}
		if _, lookErr := exec.LookPath("setfacl"); lookErr != nil {
			if !allowInstallACL {
				return fmt.Errorf("%s cannot traverse %s; grant minimal --x ACL or install acl first", runnerUser, current)
			}
			if err := h.safeAptInstallNoUpgrade(ctx, "acl"); err != nil {
				return err
			}
		}
		getCmd := exec.CommandContext(ctx, "getfacl", "-cp", "--", current)
		getCmd.Env = cleanRootHostEnv()
		aclOut, err := getCmd.Output()
		if err != nil {
			return fmt.Errorf("cannot inspect traversal ACL on %s: %w", current, err)
		}
		spec, err := computeTraverseACLSpec(string(aclOut), runnerUser)
		if err != nil {
			return fmt.Errorf("%s: %w", current, err)
		}
		setCmd := exec.CommandContext(ctx, "setfacl", "-n", "-m", spec, current)
		setCmd.Env = cleanRootHostEnv()
		if out, err := setCmd.CombinedOutput(); err != nil {
			return fmt.Errorf("failed to apply minimal traversal ACL on %s: %s", current, strings.TrimSpace(string(out)))
		}
		if !canTraverse(current) {
			return fmt.Errorf("%s still cannot traverse %s after applying ACL", runnerUser, current)
		}
	}
	return nil
}

func cleanRootHostEnv() []string {
	return []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"LANG=C",
		"LC_ALL=C",
		"DEBIAN_FRONTEND=noninteractive",
	}
}

func parsePostgresMajorFromDataDir(dataDir string) (int, error) {
	raw, err := os.ReadFile(filepath.Join(dataDir, "PG_VERSION"))
	if err != nil {
		return 0, errors.New("cannot read the configured cluster version")
	}
	major, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || major < pgmaintenance.MinPostgresMajor || major > pgmaintenance.MaxPostgresMajor {
		return 0, fmt.Errorf("unsupported PostgreSQL major version: %s", strings.TrimSpace(string(raw)))
	}
	return major, nil
}

func readSystemIDFromDataDir(ctx context.Context, pgMajor int, dataDir string) (string, error) {
	control := fmt.Sprintf("/usr/lib/postgresql/%d/bin/pg_controldata", pgMajor)
	if _, err := os.Stat(control); err != nil {
		return "", errors.New("install the matching PostgreSQL tools")
	}
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, control, dataDir)
	cmd.Env = cleanRootHostEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", errors.New("cannot identify the configured data directory")
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "Database system identifier:") {
			id := strings.TrimSpace(strings.TrimPrefix(line, "Database system identifier:"))
			if id != "" {
				return id, nil
			}
		}
	}
	return "", errors.New("cannot identify the configured data directory")
}
