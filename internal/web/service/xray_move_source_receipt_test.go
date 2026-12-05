package service

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestMoveSourceTrafficReceiptIsAtomicAndSurvivesLaterSamples(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "move-source.db"))
	ctx := t.Context()
	client := xray.ClientTraffic{Email: "source-client@example.test", Enable: true}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	source := inboundmove.ParticipantRequest{
		OperationID: uuid.NewString(), CoordinatorGUID: uuid.NewString(), Epoch: 4, InboundID: 17,
		Role: inboundmove.Source, Resource: "tag:source", SnapshotDigest: strings.Repeat("a", 64),
	}
	if _, err := inboundmove.ReserveParticipant(ctx, db, source); err != nil {
		t.Fatal(err)
	}
	check := func(batch string, up int64) {
		t.Helper()
		receipt, err := inboundmove.ReadParticipant(ctx, db, source)
		if err != nil || receipt.SourceBatchID != batch {
			t.Fatalf("source batch receipt = %q, %v, want %q", receipt.SourceBatchID, err, batch)
		}
		if err := db.First(&client, client.Id).Error; err != nil || client.Up != up {
			t.Fatalf("source client usage = %d, %v, want %d", client.Up, err, up)
		}
	}
	svc := &InboundService{}
	batch := uuid.NewString()
	final := []*xray.ClientTraffic{{Email: client.Email, Up: 25}}
	if err := db.Migrator().DropTable(&model.XrayTrafficReceipt{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.AddXrayMoveSourceBatch(batch, nil, final, source); err == nil ||
		!strings.Contains(err.Error(), "xray_traffic_receipts") {
		t.Fatalf("failed source commit = %v, want missing batch receipt table", err)
	}
	check("", 0)
	if err := db.AutoMigrate(&model.XrayTrafficReceipt{}); err != nil {
		t.Fatal(err)
	}
	wrongEpoch := source
	wrongEpoch.Epoch++
	if _, _, err := svc.AddXrayMoveSourceBatch(batch, nil, final, wrongEpoch); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("source batch with wrong epoch = %v", err)
	}
	check("", 0)
	if _, _, err := svc.AddXrayMoveSourceBatch(batch, nil, final, source); err != nil {
		t.Fatal(err)
	}
	check(batch, 25)
	if _, _, err := svc.AddXrayTrafficBatch(uuid.NewString(), nil, []*xray.ClientTraffic{{Email: client.Email, Up: 7}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.AddXrayMoveSourceBatch(batch, nil, final, source); err != nil {
		t.Fatalf("replay of committed final sample: %v", err)
	}
	if _, _, err := svc.AddXrayMoveSourceBatch(uuid.NewString(), nil, final, source); !errors.Is(err, inboundmove.ErrInvalidPhase) {
		t.Fatalf("replacing acknowledged final sample = %v, want invalid phase", err)
	}
	check(batch, 32)
}
