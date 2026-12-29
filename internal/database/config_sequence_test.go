package database

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// A master reads a drop of this number as a restored backup, so every config change has to raise it and
// neither traffic nor a restart may touch it the wrong way.
func TestConfigSequenceCountsConfigChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x-ui.db")
	if err := InitDB(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = CloseDB() })
	ib := &model.Inbound{Tag: "in-1", Port: 4001, Protocol: model.VLESS, Settings: `{"clients":[]}`}
	client := &model.ClientRecord{Email: "a@x", SubID: "s", Enable: true}
	steps := []struct {
		name  string
		moves bool
		run   func() error
	}{
		{"inbound added", true, func() error { return GetDB().Create(ib).Error }},
		{"client added", true, func() error { return GetDB().Create(client).Error }},
		{"client attached", true, func() error {
			return GetDB().Create(&model.ClientInbound{ClientId: client.Id, InboundId: ib.Id}).Error
		}},
		{"traffic counted", false, func() error { return GetDB().Model(ib).Update("up", 5).Error }},
		{"port changed", true, func() error { return GetDB().Model(ib).Update("port", 4002).Error }},
		{"quota changed", true, func() error { return GetDB().Model(client).Update("total_gb", 5).Error }},
		{"client detached", true, func() error {
			return GetDB().Where("client_id = ?", client.Id).Delete(&model.ClientInbound{}).Error
		}},
		{"inbound deleted", true, func() error { return GetDB().Delete(ib).Error }},
	}
	read := func() int64 {
		t.Helper()
		value, err := configSequence(GetDB())
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	last := read()
	for _, step := range steps {
		if err := step.run(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if now := read(); now > last != step.moves || now < last {
			t.Fatalf("%s: sequence went from %d to %d", step.name, last, now)
		}
		last = read()
	}
	if err := CloseDB(); err != nil {
		t.Fatal(err)
	}
	if err := InitDB(path); err != nil {
		t.Fatal(err)
	}
	if now := read(); now < last {
		t.Fatalf("a restart took the sequence from %d back to %d", last, now)
	}
}

func TestConfigMarkShowsOlderDataForGood(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x-ui.db")
	open := func() {
		t.Helper()
		if err := InitDB(path); err != nil {
			t.Fatal(err)
		}
	}
	closed := func() {
		t.Helper()
		if err := CloseDB(); err != nil {
			t.Fatal(err)
		}
	}
	clients := 0
	changed := func(n int) model.ConfigMark {
		t.Helper()
		for range n {
			clients++
			if err := GetDB().Create(&model.ClientRecord{Email: fmt.Sprintf("c%d@x", clients), SubID: "s", Enable: true}).Error; err != nil {
				t.Fatal(err)
			}
		}
		mark, err := ConfigMark(GetDB())
		if err != nil {
			t.Fatal(err)
		}
		return mark
	}
	t.Cleanup(func() { _ = CloseDB() })
	open()
	seen := changed(5)
	closed()
	backup, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	open()
	if now := changed(3); now.WentBackSince(seen) || now.Sequence != seen.Sequence+3 {
		t.Fatalf("a restart went from %+v to %+v", seen, now)
	}
	seen = changed(0)
	closed()

	if err := os.WriteFile(path, backup, 0o600); err != nil {
		t.Fatal(err)
	}
	open()
	if now := changed(30); !now.WentBackSince(seen) || now.Sequence <= seen.Sequence {
		t.Fatalf("an older file further on than before: %+v after %+v", now, seen)
	}

	seen = changed(0)
	if err := RenameConfigData(GetDB()); err != nil {
		t.Fatal(err)
	}
	closed()
	open()
	if now := changed(1); !now.WentBackSince(seen) {
		t.Fatalf("a restore nobody asked about before the restart: %+v after %+v", now, seen)
	}
}
