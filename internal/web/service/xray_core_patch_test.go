package service

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
)

func TestApplyXrayCutoffSourcePatchInsertsConnectionWatchers(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"proxy/hysteria/server.go":       "\t\tctx, cancel = c.ContextWithParents(ctx, a.Ctx)\n\t\tdefer cancel()\n\t}\n\n\tif _, ok := iConn.(*hysteria.InterConn); ok {",
		"proxy/vless/inbound/inbound.go": "\tctx, cancel = c.ContextWithParents(ctx, account.Ctx)\n\tdefer cancel()\n\n\tif account.Reverse != nil && request.Command != protocol.RequestCommandRvs {",
		"proxy/vmess/inbound/inbound.go": "\tctx, cancel = c.ContextWithParents(ctx, request.User.Account.(*vmess.MemoryAccount).Ctx)\n\tdefer cancel()\n\n\tbodyReader, err := svrSession.DecodeRequestBody(request, reader)",
	}
	for rel, body := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := applyXrayCutoffSourcePatch(root); err != nil {
		t.Fatalf("applyXrayCutoffSourcePatch: %v", err)
	}
	for rel := range files {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), "context.AfterFunc") {
			t.Fatalf("%s was not patched", rel)
		}
	}
	if err := applyXrayCutoffSourcePatch(root); err == nil {
		t.Fatal("patching an already patched source should fail instead of double-patching")
	}
}

func TestApplyXrayCutoffSourcePatchPatchesRealPinnedXraySources(t *testing.T) {
	packageDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/xtls/xray-core")
	cmd.Dir = packageDir
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("xray-core module directory unavailable: %v", err)
	}
	moduleDir := strings.TrimSpace(string(out))
	if moduleDir == "" {
		t.Skip("xray-core module directory unavailable")
	}
	files := []string{
		"proxy/hysteria/server.go",
		"proxy/vless/inbound/inbound.go",
		"proxy/vmess/inbound/inbound.go",
	}
	root := t.TempDir()
	originals := make(map[string][]byte, len(files))
	for _, rel := range files {
		data, err := os.ReadFile(filepath.Join(moduleDir, filepath.FromSlash(rel)))
		if err != nil {
			t.Skipf("pinned xray-core source %s unavailable: %v", rel, err)
		}
		originals[rel] = data
		dst := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := applyXrayCutoffSourcePatch(root); err != nil {
		t.Fatalf("applyXrayCutoffSourcePatch on pinned xray-core: %v", err)
	}
	for _, rel := range files {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(data, []byte("context.AfterFunc")) {
			t.Fatalf("%s was not patched", rel)
		}
		if bytes.Equal(data, originals[rel]) {
			t.Fatalf("%s did not differ from the pinned original", rel)
		}
	}
}

func TestBuildPatchedXrayCoreRejectsSourceChecksumMismatch(t *testing.T) {
	archive := []byte("tampered Xray source archive")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/26.12.22.tar.gz" && r.URL.Path != "/v26.12.22.tar.gz" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(archive)
	}))
	t.Cleanup(srv.Close)
	prevURL := xraySourceArchiveURL
	xraySourceArchiveURL = srv.URL + "/%s.tar.gz"
	t.Cleanup(func() { xraySourceArchiveURL = prevURL })
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	fakeGo := filepath.Join(t.TempDir(), "go")
	if err := os.WriteFile(fakeGo, []byte("not a real go binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XUI_GO_BIN", fakeGo)
	for _, version := range []string{"26.12.22", "v26.12.22"} {
		t.Run(version, func(t *testing.T) {
			staged := filepath.Join(t.TempDir(), "xray")
			if err := os.WriteFile(staged, []byte("official"), 0o755); err != nil {
				t.Fatal(err)
			}
			_, err := buildPatchedXrayCore(version, staged)
			if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
				t.Fatalf("buildPatchedXrayCore err = %v, want checksum mismatch", err)
			}
			if _, statErr := os.Stat(staged + ".patched"); !os.IsNotExist(statErr) {
				t.Fatalf("patched binary exists after checksum mismatch: %v", statErr)
			}
		})
	}
}

func TestBuildPatchedXrayCoreRejectsUnsupportedVersionBeforeDownload(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "unexpected download", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	prevURL := xraySourceArchiveURL
	xraySourceArchiveURL = srv.URL + "/%s.tar.gz"
	t.Cleanup(func() { xraySourceArchiveURL = prevURL })
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	for _, version := range []string{"26.12.23", "v26.12.23"} {
		_, err := buildPatchedXrayCore(version, filepath.Join(t.TempDir(), "xray"))
		if err == nil || !strings.Contains(err.Error(), "not supported") || !strings.Contains(err.Error(), strings.TrimPrefix(version, "v")) {
			t.Fatalf("buildPatchedXrayCore(%q) err = %v, want unsupported version error", version, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("unsupported version made %d HTTP downloads, want 0", hits.Load())
	}
}

func TestGoBuildEnvironmentPreservesOperatorGOPROXY(t *testing.T) {
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	const operatorProxy = "https://proxy.example,direct"
	t.Setenv("GOPROXY", operatorProxy)
	env := goBuildEnvironment("linux", "amd64")
	var proxies []string
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(key, "GOPROXY") {
			proxies = append(proxies, value)
		}
		if strings.Contains(entry, "goproxy.cn") {
			t.Fatalf("build environment still forces goproxy.cn: %q", entry)
		}
	}
	if len(proxies) != 1 || proxies[0] != operatorProxy {
		t.Fatalf("GOPROXY entries = %v, want [%s]", proxies, operatorProxy)
	}
}

func TestFindGoBinaryDoesNotTrustTempGo(t *testing.T) {
	t.Setenv("XUI_GO_BIN", "")
	t.Setenv("PATH", t.TempDir())
	got, err := findGoBinary()
	if err != nil {
		if !strings.Contains(err.Error(), "XUI_GO_BIN") || !strings.Contains(strings.ToLower(err.Error()), "install go") {
			t.Fatalf("findGoBinary err = %v, want install Go or set XUI_GO_BIN guidance", err)
		}
		return
	}
	if got == "/tmp/go/bin/go" {
		t.Fatalf("findGoBinary returned untrusted %q", got)
	}
	if got != "/usr/local/go/bin/go" {
		t.Fatalf("findGoBinary returned %q, want an error or /usr/local/go/bin/go", got)
	}
}
