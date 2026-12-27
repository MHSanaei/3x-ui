package service

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
)

var xraySourceArchiveURL = "https://github.com/XTLS/Xray-core/archive/refs/tags/%s.tar.gz"
var xrayCorePatchBuild = buildPatchedXrayCore

// Pinned SHA-256 digests of official Xray source archives the cutoff patch supports.
var xraySourceArchiveSHA256 = map[string]string{
	"26.12.22": "afc60fed6a42fe60e9206ebf29a3137a84367ab7df68c9e99dee5acbd8e9152f",
}

const maxXraySourceArchiveBytes int64 = 256 << 20

func pinnedXraySourceSHA256(version string) (string, bool) {
	normalized := strings.TrimPrefix(strings.TrimSpace(version), "v")
	digest, ok := xraySourceArchiveSHA256[normalized]
	return digest, ok
}

// buildPatchedXrayCore fetches the requested Xray source, applies the session-cutoff patch, and builds it.
func buildPatchedXrayCore(version, stagedOfficial string) (string, error) {
	if abs, err := filepath.Abs(stagedOfficial); err == nil {
		stagedOfficial = abs
	}
	expectedSHA256, ok := pinnedXraySourceSHA256(version)
	if !ok {
		return "", fmt.Errorf("Xray version %q is not supported by the targeted-cutoff patch: no pinned source archive checksum", version)
	}
	goBin, err := findGoBinary()
	if err != nil {
		return "", err
	}
	client := (&SettingService{}).NewProxiedHTTPClient(2 * time.Minute)
	sourceURL := fmt.Sprintf(xraySourceArchiveURL, version)
	resp, err := client.Get(sourceURL)
	if err != nil {
		return "", fmt.Errorf("download Xray source: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("download Xray source: unexpected HTTP %d", resp.StatusCode)
	}
	archive, err := os.CreateTemp("", "xray-source-*.tar.gz")
	if err != nil {
		return "", err
	}
	archivePath := archive.Name()
	defer os.Remove(archivePath)
	n, copyErr := io.Copy(archive, io.LimitReader(resp.Body, maxXraySourceArchiveBytes+1))
	closeErr := archive.Close()
	if copyErr != nil {
		return "", copyErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	if n > maxXraySourceArchiveBytes {
		return "", errors.New("download Xray source: archive too large")
	}
	actualSHA256, err := fileSHA256(archivePath)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(actualSHA256, expectedSHA256) {
		return "", fmt.Errorf("Xray %s source archive checksum mismatch: got sha256=%s, want sha256=%s", version, actualSHA256, expectedSHA256)
	}
	tree, err := os.MkdirTemp("", "xray-patch-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tree)
	if err := extractTarGz(archivePath, tree); err != nil {
		return "", fmt.Errorf("extract Xray source: %w", err)
	}
	root, err := findXraySourceRoot(tree)
	if err != nil {
		return "", err
	}
	if err := applyXrayCutoffSourcePatch(root); err != nil {
		return "", fmt.Errorf("this Xray version is not compatible with the targeted-cutoff patch: %w", err)
	}
	out := stagedOfficial + ".patched"
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, goBin, "build", "-trimpath", "-ldflags", "-s -w", "-o", out, "./main")
	cmd.Dir = root
	cmd.Env = goBuildEnvironment(runtime.GOOS, runtime.GOARCH)
	buildOut, buildErr := cmd.CombinedOutput()
	if buildErr != nil {
		_ = os.Remove(out)
		return "", fmt.Errorf("build patched Xray: %w: %s", buildErr, strings.TrimSpace(string(buildOut)))
	}
	info, err := os.Stat(out)
	if err != nil || info.Size() == 0 {
		_ = os.Remove(out)
		return "", errors.New("build patched Xray: empty binary")
	}
	if err := os.Chmod(out, 0o755); err != nil {
		_ = os.Remove(out)
		return "", err
	}
	digest, err := fileSHA256(out)
	if err != nil {
		_ = os.Remove(out)
		return "", err
	}
	logger.Infof("Xray %s cutoff patch built: sha256=%s", version, digest)
	return out, nil
}

func goBuildEnvironment(goos, goarch string) []string {
	cacheRoot := filepath.Join(config.GetBinFolderPath(), ".xray-core-patch-cache")
	if abs, err := filepath.Abs(cacheRoot); err == nil {
		cacheRoot = abs
	}
	gopath := filepath.Join(cacheRoot, "gopath")
	_ = os.MkdirAll(filepath.Join(gopath, "pkg", "mod"), 0o755)
	_ = os.MkdirAll(filepath.Join(cacheRoot, "gocache"), 0o755)
	blocked := map[string]bool{
		"CGO_ENABLED": true, "GOOS": true, "GOARCH": true, "HOME": true,
		"GOPATH": true, "GOMODCACHE": true, "GOCACHE": true,
	}
	env := make([]string, 0, len(os.Environ())+8)
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if blocked[key] {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+goarch)
	home := os.Getenv("HOME")
	if home == "" {
		if current, err := user.Current(); err == nil {
			home = current.HomeDir
		}
	}
	if home == "" && goos != "windows" {
		home = "/root"
	}
	if home != "" {
		env = append(env, "HOME="+home)
	}
	env = append(env,
		"GOPATH="+gopath,
		"GOMODCACHE="+filepath.Join(gopath, "pkg", "mod"),
		"GOCACHE="+filepath.Join(cacheRoot, "gocache"),
	)
	return env
}

func findGoBinary() (string, error) {
	if explicit := strings.TrimSpace(os.Getenv("XUI_GO_BIN")); explicit != "" {
		if info, err := os.Stat(explicit); err == nil && !info.IsDir() {
			return explicit, nil
		}
	}
	if path, err := exec.LookPath("go"); err == nil {
		return path, nil
	}
	if info, err := os.Stat("/usr/local/go/bin/go"); err == nil && !info.IsDir() {
		return "/usr/local/go/bin/go", nil
	}
	return "", errors.New("Go toolchain not found; install Go or set XUI_GO_BIN to build the patched Xray core")
}

func extractTarGz(archivePath, dest string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	cleanRoot := filepath.Clean(dest) + string(filepath.Separator)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(h.Name)
		if name == "." || strings.HasPrefix(name, ".."+string(filepath.Separator)) || filepath.IsAbs(name) {
			continue
		}
		target := filepath.Join(dest, name)
		if !strings.HasPrefix(target, cleanRoot) && target != filepath.Clean(dest) {
			continue
		}
		if h.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, io.LimitReader(tr, 64<<20)); err != nil {
			out.Close()
			return err
		}
		if err := out.Close(); err != nil {
			return err
		}
	}
}

func findXraySourceRoot(tree string) (string, error) {
	var found string
	_ = filepath.Walk(tree, func(path string, info os.FileInfo, err error) error {
		if err != nil || !info.IsDir() {
			return nil
		}
		if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
			if _, err := os.Stat(filepath.Join(path, "main")); err == nil {
				found = path
				return filepath.SkipDir
			}
		}
		return nil
	})
	if found == "" {
		return "", errors.New("Xray source: main module not found")
	}
	return found, nil
}

func replaceExactlyOnce(source, old, new string) (string, error) {
	count := strings.Count(source, old)
	if count != 1 {
		return "", fmt.Errorf("source pattern matched %d times", count)
	}
	return strings.Replace(source, old, new, 1), nil
}

func patchSourceFile(path, old, new string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	patched, err := replaceExactlyOnce(string(data), old, new)
	if err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	return os.WriteFile(path, []byte(patched), 0o644)
}

// applyXrayCutoffSourcePatch makes RemoveUser close active streams on 26.12.22+ sources.
func applyXrayCutoffSourcePatch(root string) error {
	hysteriaOld := "\t\tctx, cancel = c.ContextWithParents(ctx, a.Ctx)\n\t\tdefer cancel()\n\t}\n\n\tif _, ok := iConn.(*hysteria.InterConn); ok {"
	hysteriaNew := "\t\tctx, cancel = c.ContextWithParents(ctx, a.Ctx)\n\t\tdefer cancel()\n\t}\n\tstopClose := context.AfterFunc(ctx, func() {\n\t\t_ = conn.Close()\n\t})\n\tdefer stopClose()\n\n\tif _, ok := iConn.(*hysteria.InterConn); ok {"
	if err := patchSourceFile(filepath.Join(root, "proxy", "hysteria", "server.go"), hysteriaOld, hysteriaNew); err != nil {
		return err
	}
	vlessOld := "\tctx, cancel = c.ContextWithParents(ctx, account.Ctx)\n\tdefer cancel()\n\n\tif account.Reverse != nil && request.Command != protocol.RequestCommandRvs {"
	vlessNew := "\tctx, cancel = c.ContextWithParents(ctx, account.Ctx)\n\tdefer cancel()\n\tstopClose := context.AfterFunc(ctx, func() {\n\t\t_ = connection.Close()\n\t})\n\tdefer stopClose()\n\n\tif account.Reverse != nil && request.Command != protocol.RequestCommandRvs {"
	if err := patchSourceFile(filepath.Join(root, "proxy", "vless", "inbound", "inbound.go"), vlessOld, vlessNew); err != nil {
		return err
	}
	vmessOld := "\tctx, cancel = c.ContextWithParents(ctx, request.User.Account.(*vmess.MemoryAccount).Ctx)\n\tdefer cancel()\n\n\tbodyReader, err := svrSession.DecodeRequestBody(request, reader)"
	vmessNew := "\tctx, cancel = c.ContextWithParents(ctx, request.User.Account.(*vmess.MemoryAccount).Ctx)\n\tdefer cancel()\n\tstopClose := context.AfterFunc(ctx, func() {\n\t\t_ = connection.Close()\n\t})\n\tdefer stopClose()\n\n\tbodyReader, err := svrSession.DecodeRequestBody(request, reader)"
	if err := patchSourceFile(filepath.Join(root, "proxy", "vmess", "inbound", "inbound.go"), vmessOld, vmessNew); err != nil {
		return err
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
