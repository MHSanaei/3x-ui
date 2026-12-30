package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/crypto/nodetoken"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func TestDeliveryPeerHoldsWithAnEncryptedNodeToken(t *testing.T) {
	setupConflictDB(t)
	enableNodeTokenEncryption(t)
	mgr := runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }})
	runtime.SetManager(mgr)
	t.Cleanup(func() { runtime.SetManager(nil) })

	svc := &NodeService{}
	node := &model.Node{Name: "sealed", Scheme: "http", Address: "127.0.0.1", Port: 2096, ApiToken: "secret", Enable: true}
	if err := svc.Create(node); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if stored := rawStoredToken(t, node.Id); !nodetoken.IsEncrypted(stored) {
		t.Fatalf("stored token = %q, want it encrypted at rest", stored)
	}

	rt, err := mgr.RuntimeFor(&node.Id)
	if err != nil {
		t.Fatalf("RuntimeFor: %v", err)
	}
	db := database.GetDB()
	if err := checkNodeDeliveryPeer(t.Context(), db, rt, node.Id, database.ConnectionGeneration()); err != nil {
		t.Fatalf("checkNodeDeliveryPeer on the dispatch runtime = %v, want nil", err)
	}

	var sealed model.Node
	if err := db.First(&sealed, node.Id).Error; err != nil {
		t.Fatalf("load stored row: %v", err)
	}
	opened, err := svc.GetById(node.Id)
	if err != nil {
		t.Fatalf("GetById: %v", err)
	}
	fromSealed, err := mgr.RemoteFor(&sealed)
	if err != nil {
		t.Fatalf("RemoteFor(stored row): %v", err)
	}
	fromOpened, err := mgr.RemoteFor(opened)
	if err != nil {
		t.Fatalf("RemoteFor(decrypted row): %v", err)
	}
	if fromSealed != fromOpened {
		t.Fatal("the stored and the decrypted row of one node got two runtimes, so each caller drops the other's alias state")
	}
	if !fromOpened.MatchesDeliveryEnrollment(&sealed) {
		t.Fatal("the runtime does not match its own node's stored row")
	}
}
