package virtualtunnel

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

var pkiFileNames = []string{"ca.crt", "ca.key", "server.crt", "server.key", "ta.key"}

func readPKIFiles(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	for _, name := range pkiFileNames {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		files[name] = data
	}
	return files
}

func assertSamePKIFiles(t *testing.T, dir string, want map[string][]byte) {
	t.Helper()
	got := readPKIFiles(t, dir)
	for _, name := range pkiFileNames {
		if string(got[name]) != string(want[name]) {
			t.Fatalf("%s changed; want identical stored material", name)
		}
	}
}

func TestEnsurePKIStoresAndRestoresMaterialAfterFilesDeleted(t *testing.T) {
	root := t.TempDir()
	dbtest.InitDB(t, filepath.Join(root, "x-ui.db"))
	inboundID := 77
	dir := filepath.Join(root, "virtual-tunnels", "77")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	taKeyPath := filepath.Join(dir, "ta.key")
	if err := ensurePKI(dir, inboundID); err != nil {
		t.Fatalf("ensurePKI: %v", err)
	}
	if err := ensureStaticKey(taKeyPath, inboundID); err != nil {
		t.Fatalf("ensureStaticKey: %v", err)
	}
	original := readPKIFiles(t, dir)
	var row model.VirtualTunnelPKI
	if err := database.GetDB().Where("inbound_id = ?", inboundID).First(&row).Error; err != nil {
		t.Fatalf("load stored PKI: %v", err)
	}
	for name, value := range map[string]string{
		"ca.crt": row.CACert, "ca.key": row.CAKey, "server.crt": row.ServerCert,
		"server.key": row.ServerKey, "ta.key": row.TLSCryptKey,
	} {
		if value != string(original[name]) {
			t.Fatalf("stored %s does not match the file", name)
		}
	}
	if err := os.Remove(filepath.Join(dir, "server.key")); err != nil {
		t.Fatal(err)
	}
	if err := ensurePKI(dir, inboundID); err != nil {
		t.Fatalf("ensurePKI after partial delete: %v", err)
	}
	assertSamePKIFiles(t, dir, original)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ensurePKI(dir, inboundID); err != nil {
		t.Fatalf("ensurePKI after full delete: %v", err)
	}
	if err := ensureStaticKey(taKeyPath, inboundID); err != nil {
		t.Fatalf("ensureStaticKey after full delete: %v", err)
	}
	assertSamePKIFiles(t, dir, original)
}

func TestEnsurePKIPersistsExistingFilesToDatabase(t *testing.T) {
	root := t.TempDir()
	dbtest.InitDB(t, filepath.Join(root, "x-ui.db"))
	inboundID := 88
	dir := filepath.Join(root, "virtual-tunnels", "88")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := generatePKI(dir, defaultPKIIdentity, nil, nil); err != nil {
		t.Fatalf("generatePKI: %v", err)
	}
	taKey, err := generateStaticKeyContent()
	if err != nil {
		t.Fatalf("generateStaticKeyContent: %v", err)
	}
	taKeyPath := filepath.Join(dir, "ta.key")
	if err := os.WriteFile(taKeyPath, []byte(taKey), 0o600); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := database.GetDB().Model(&model.VirtualTunnelPKI{}).Where("inbound_id = ?", inboundID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("stored PKI rows before reconcile = %d, want 0", count)
	}
	if err := ensurePKI(dir, inboundID); err != nil {
		t.Fatalf("ensurePKI: %v", err)
	}
	if err := ensureStaticKey(taKeyPath, inboundID); err != nil {
		t.Fatalf("ensureStaticKey: %v", err)
	}
	original := readPKIFiles(t, dir)
	var row model.VirtualTunnelPKI
	if err := database.GetDB().Where("inbound_id = ?", inboundID).First(&row).Error; err != nil {
		t.Fatalf("load stored PKI: %v", err)
	}
	for name, value := range map[string]string{
		"ca.crt": row.CACert, "ca.key": row.CAKey, "server.crt": row.ServerCert,
		"server.key": row.ServerKey, "ta.key": row.TLSCryptKey,
	} {
		if value != string(original[name]) {
			t.Fatalf("stored %s does not match the pre-existing file", name)
		}
	}
}

func TestDeleteStoredPKIRemovesPersistedMaterial(t *testing.T) {
	root := t.TempDir()
	dbtest.InitDB(t, filepath.Join(root, "x-ui.db"))
	inboundID := 99
	dir := filepath.Join(root, "virtual-tunnels", "99")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ensurePKI(dir, inboundID); err != nil {
		t.Fatalf("ensurePKI: %v", err)
	}
	if err := DeleteStoredPKI(inboundID); err != nil {
		t.Fatalf("DeleteStoredPKI: %v", err)
	}
	var count int64
	if err := database.GetDB().Model(&model.VirtualTunnelPKI{}).Where("inbound_id = ?", inboundID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("stored PKI rows after delete = %d, want 0", count)
	}
}
