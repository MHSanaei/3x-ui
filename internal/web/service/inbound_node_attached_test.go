package service

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// A node report names a few emails; the lookup must scope to those candidates
// without materializing every membership the node owns.
func TestNodeAttachedEmailSubsetScopesCandidates(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	db := database.GetDB()
	nodeOne, nodeTwo := 1, 2
	inbounds := []*model.Inbound{
		{UserId: 1, Tag: "one", Port: 10001, Protocol: model.VLESS, Enable: true, NodeID: &nodeOne},
		{UserId: 1, Tag: "two", Port: 10002, Protocol: model.VLESS, Enable: true, NodeID: &nodeTwo},
		{UserId: 1, Tag: "local", Port: 10003, Protocol: model.VLESS, Enable: true},
	}
	for _, inbound := range inbounds {
		if err := db.Create(inbound).Error; err != nil {
			t.Fatal(err)
		}
	}
	clients := []*model.ClientRecord{
		{Email: "shared@x", Enable: true}, {Email: "node-two@x", Enable: true}, {Email: "local@x", Enable: true},
	}
	for _, client := range clients {
		if err := db.Create(client).Error; err != nil {
			t.Fatal(err)
		}
	}
	for i, client := range clients {
		if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbounds[i].Id}).Error; err != nil {
			t.Fatal(err)
		}
	}

	got, err := nodeAttachedEmailSubset(db, nodeOne, []string{"shared@x", "node-two@x", "local@x", "shared@x"})
	if err != nil || len(got) != 1 {
		t.Fatalf("subset = %v, %v; want only shared@x", got, err)
	}
	if _, ok := got["shared@x"]; !ok {
		t.Fatal("the attached candidate is missing")
	}
	empty, err := nodeAttachedEmailSubset(db, nodeOne, nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty candidates = %v, %v; want no rows", empty, err)
	}

	many := make([]string, 0, sqlInChunk+5)
	for i := 0; i < sqlInChunk+4; i++ {
		many = append(many, fmt.Sprintf("filler-%d@x", i))
	}
	many = append(many, "shared@x")
	got, err = nodeAttachedEmailSubset(db, nodeOne, many)
	if err != nil || len(got) != 1 {
		t.Fatalf("multi-chunk subset = %v, %v; want only shared@x", got, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := nodeAttachedEmailSubset(db.WithContext(ctx), nodeOne, []string{"shared@x"}); err == nil {
		t.Fatal("a failed chunk returned a partial set instead of an error")
	}
}
