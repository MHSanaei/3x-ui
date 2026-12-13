package job

import (
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestPauseAndDrainCommitsPendingOldTagOnce(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dir)
	dbtest.InitDB(t, filepath.Join(dir, "x-ui.db"))
	db := database.GetDB()
	ib := model.Inbound{UserId: 1, Tag: "old-tag", Protocol: model.VLESS, Settings: "{}"}
	if err := db.Create(&ib).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}

	j := NewXrayTrafficJob()
	j.pending = &xrayTrafficSample{
		id: "pause-batch",
		traffics: []*xray.Traffic{
			{IsInbound: true, Tag: "old-tag", Up: 10, Down: 20},
		},
	}
	resume, err := j.PauseAndDrain()
	if err != nil {
		t.Fatalf("PauseAndDrain: %v", err)
	}
	if j.pending != nil {
		t.Fatal("drain did not clear the pending sample")
	}
	var stored model.Inbound
	if err := db.First(&stored, ib.Id).Error; err != nil {
		t.Fatalf("reload inbound: %v", err)
	}
	if stored.Up != 10 || stored.Down != 20 {
		t.Fatalf("inbound traffic = up %d down %d, want 10/20", stored.Up, stored.Down)
	}
	resume()

	resume, err = j.PauseAndDrain()
	if err != nil {
		t.Fatalf("second PauseAndDrain: %v", err)
	}
	resume()
	if err := db.First(&stored, ib.Id).Error; err != nil {
		t.Fatalf("reload inbound: %v", err)
	}
	if stored.Up != 10 || stored.Down != 20 {
		t.Fatalf("retrying an empty drain double-counted traffic: up %d down %d", stored.Up, stored.Down)
	}
}
