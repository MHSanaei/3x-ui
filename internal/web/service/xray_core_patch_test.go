package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
