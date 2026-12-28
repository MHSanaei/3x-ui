package inboundmove_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestReleaseAbandonedAnswersOnlyItsOwnCoordinator(t *testing.T) {
	openMoveDB(t)
	ctx, db := t.Context(), database.GetDB()
	p := newParticipantRequest()
	p.Role, p.KeepDisabled, p.ExpectedLocalID, p.Authority = inboundmove.Destination, true, 0, testMoveAuthority()
	if err := inboundmove.EnrollPeer(ctx, db, p.CoordinatorGUID, p.Authority); err != nil {
		t.Fatal(err)
	}
	if _, err := inboundmove.ReserveParticipant(ctx, db, p); err != nil {
		t.Fatal(err)
	}
	active := func(operationID string) bool {
		t.Helper()
		var rows int64
		if err := db.Model(&model.InboundMoveParticipant{}).Where("operation_id = ? AND active_resource IS NOT NULL", operationID).Count(&rows).Error; err != nil {
			t.Fatal(err)
		}
		return rows != 0
	}
	stranger, otherInbound := p, p
	stranger.Authority.CredentialDigest = strings.Repeat("f", 64)
	otherInbound.InboundID++
	for name, request := range map[string]inboundmove.ParticipantRequest{"another credential": stranger, "another inbound": otherInbound} {
		if _, err := inboundmove.ReleaseAbandoned(ctx, db, request); !errors.Is(err, inboundmove.ErrIdentityMismatch) || !active(p.OperationID) {
			t.Fatalf("%s: err=%v, still held=%t", name, err, active(p.OperationID))
		}
	}
	// Both panels restarted since: the ordinary steps need a rebind, which asks the lost server.
	p.Authority.CoordinatorIncarnation, p.Authority.ParticipantIncarnation = strings.Repeat("9", 64), strings.Repeat("8", 64)
	for range 2 {
		if _, err := inboundmove.ReleaseAbandoned(ctx, db, p); err != nil || active(p.OperationID) {
			t.Fatalf("release after both panels restarted: %v, still held=%t", err, active(p.OperationID))
		}
	}
}

func TestReleaseAbandonedRefusesAReservationThatArrivesLater(t *testing.T) {
	openMoveDB(t)
	ctx, db := t.Context(), database.GetDB()
	p := newParticipantRequest()
	p.Role, p.KeepDisabled, p.ExpectedLocalID, p.Authority = inboundmove.Destination, true, 0, testMoveAuthority()
	if err := inboundmove.EnrollPeer(ctx, db, p.CoordinatorGUID, p.Authority); err != nil {
		t.Fatal(err)
	}
	if _, err := inboundmove.ReleaseAbandoned(ctx, db, p); err != nil {
		t.Fatalf("release of a move the node never heard of: %v", err)
	}
	if late, err := inboundmove.ReserveParticipant(ctx, db, p); err != nil || late.ActiveResource != nil {
		t.Fatalf("the late reservation was made: %+v, %v", late, err)
	}
	next := p
	next.OperationID, next.Epoch = uuid.NewString(), p.Epoch+2
	if held, err := inboundmove.ReserveParticipant(ctx, db, next); err != nil || held.ActiveResource == nil {
		t.Fatalf("the next move: %+v, %v", held, err)
	}
	between := p
	between.OperationID, between.Epoch = uuid.NewString(), p.Epoch+1
	if _, err := inboundmove.ReleaseAbandoned(ctx, db, between); err != nil {
		t.Fatalf("release of an older move the node never heard of: %v", err)
	}
	if held, err := inboundmove.ReserveParticipant(ctx, db, next); err != nil || held.ActiveResource == nil {
		t.Fatalf("an older move's release freed the running one: %+v, %v", held, err)
	}
}

// Such a receipt outlives the move: it refuses the coordinator's later ones and keeps older backups from being restored.
func TestReleaseAbandonedStoresNothingForAPanelThatIsNotEnrolled(t *testing.T) {
	openMoveDB(t)
	ctx, db := t.Context(), database.GetDB()
	p := newParticipantRequest()
	p.Role, p.KeepDisabled, p.ExpectedLocalID, p.Authority = inboundmove.Destination, true, 0, testMoveAuthority()
	releaseStores := func(name string, request inboundmove.ParticipantRequest, want int64) {
		t.Helper()
		var stored int64
		if _, err := inboundmove.ReleaseAbandoned(ctx, db, request); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if err := db.Model(&model.InboundMoveParticipant{}).Count(&stored).Error; err != nil || stored != want {
			t.Errorf("%s: %d receipts stored, want %d (%v)", name, stored, want, err)
		}
	}
	releaseStores("before any enrollment", p, 0)
	if err := inboundmove.EnrollPeer(ctx, db, p.CoordinatorGUID, p.Authority); err != nil {
		t.Fatal(err)
	}
	stranger := p
	stranger.Authority.CredentialDigest = strings.Repeat("f", 64)
	releaseStores("another credential", stranger, 0)
	releaseStores("the enrolled panel", p, 1)
}
