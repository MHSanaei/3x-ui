package inboundmove_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
)

func TestParticipantActionReplayRequiresEvidenceAndPreservesReservation(t *testing.T) {
	openMoveDB(t)
	ctx, db := t.Context(), database.GetDB()
	p := newParticipantRequest()
	p.Authority = testMoveAuthority()
	if err := inboundmove.EnrollPeer(ctx, db, p.CoordinatorGUID, p.Authority); err != nil {
		t.Fatal(err)
	}
	if _, err := inboundmove.ReserveParticipant(ctx, db, p); err != nil {
		t.Fatal(err)
	}
	intent := inboundmove.ParticipantIntent{
		Participant: p, Step: inboundmove.StageDestination, RequestDigest: strings.Repeat("a", 64),
	}
	skipped := intent
	skipped.Step = inboundmove.ActivateDestination
	if _, _, err := inboundmove.BeginParticipantAction(ctx, db, skipped); !errors.Is(err, inboundmove.ErrInvalidPhase) {
		t.Fatalf("activation before staging: %v", err)
	}
	first, execute, err := inboundmove.BeginParticipantAction(ctx, db, intent)
	if err != nil || !execute || first.ResultDigest != "" {
		t.Fatalf("stage intent = %+v, execute=%t, %v", first, execute, err)
	}
	if _, execute, err := inboundmove.BeginParticipantAction(ctx, db, intent); execute || !errors.Is(err, inboundmove.ErrActionUncertain) {
		t.Fatalf("repeated pending stage: execute=%t, %v", execute, err)
	}
	changed := intent
	changed.RequestDigest = strings.Repeat("b", 64)
	if _, _, err := inboundmove.BeginParticipantAction(ctx, db, changed); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("changed stage request: %v", err)
	}
	result := strings.Repeat("c", 64)
	if err := inboundmove.ConfirmParticipantAction(ctx, db, intent, result); err != nil {
		t.Fatal(err)
	}
	if prior, execute, err := inboundmove.BeginParticipantAction(ctx, db, intent); execute || err != nil || prior.ResultDigest != result {
		t.Fatalf("stage replay = %+v, execute=%t, %v", prior, execute, err)
	}
	if err := inboundmove.ConfirmParticipantAction(ctx, db, intent, changed.RequestDigest); !errors.Is(err, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("changed stage result: %v", err)
	}
	if err := inboundmove.ReleaseParticipant(ctx, db, p); !errors.Is(err, inboundmove.ErrInvalidPhase) {
		t.Fatalf("release before verification: %v", err)
	}
	for _, step := range []inboundmove.Step{
		inboundmove.ValidateDestination, inboundmove.ActivateDestination,
		inboundmove.VerifyDestination, inboundmove.ReleaseDestination,
	} {
		next := intent
		next.Step = step
		if _, execute, err := inboundmove.BeginParticipantAction(ctx, db, next); err != nil || !execute {
			t.Fatalf("begin %s: execute=%t, %v", step, execute, err)
		}
		if err := inboundmove.ConfirmParticipantAction(ctx, db, next, result); err != nil {
			t.Fatalf("confirm %s: %v", step, err)
		}
	}
	receipt, err := inboundmove.ReadParticipant(ctx, db, p)
	if err != nil || receipt.ActiveResource != nil {
		t.Fatalf("confirmed release must free the slot in the same transaction: %+v, %v", receipt, err)
	}
	if err := inboundmove.ReleaseParticipant(ctx, db, p); err != nil {
		t.Fatal(err)
	}
	if prior, execute, err := inboundmove.BeginParticipantAction(ctx, db, intent); execute || err != nil || prior.ResultDigest != result {
		t.Fatalf("released receipt was not historical: %+v, execute=%t, %v", prior, execute, err)
	}
}

func TestBoundSourceBatchRequiresAccountingIntent(t *testing.T) {
	openMoveDB(t)
	ctx, db := t.Context(), database.GetDB()
	p := newParticipantRequest()
	p.Role = inboundmove.Source
	p.Authority = testMoveAuthority()
	if err := inboundmove.EnrollPeer(ctx, db, p.CoordinatorGUID, p.Authority); err != nil {
		t.Fatal(err)
	}
	if _, err := inboundmove.ReserveParticipant(ctx, db, p); err != nil {
		t.Fatal(err)
	}
	const batch = "ac5c4327-8cf1-41cd-8212-e83120067af1"
	if recorded, err := inboundmove.RecordSourceBatch(db.WithContext(ctx), p, batch); recorded || !errors.Is(err, inboundmove.ErrInvalidPhase) {
		t.Fatalf("source accounting before quiescence: recorded=%t, %v", recorded, err)
	}
}
