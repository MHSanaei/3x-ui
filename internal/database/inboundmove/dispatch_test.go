package inboundmove_test

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestInboundMoveDispatchExpiryOnlyAllowsStatusLookup(t *testing.T) {
	path := openMoveDB(t)
	ctx, db := t.Context(), database.GetDB()
	job, err := inboundmove.Reserve(ctx, db, newPlan(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.BeginExecution(ctx, db, job.OperationID, job.Epoch); err != nil {
		t.Fatal(err)
	}
	claim := func() error {
		dispatch, err := inboundmove.ClaimPendingStep(ctx, db, job.OperationID, job.Epoch, time.Minute)
		if err == nil && (dispatch.Step != inboundmove.ReserveSource || dispatch.LookupOnly) {
			return inboundmove.ErrInvalidPhase
		}
		return err
	}
	a, b := contend(claim, claim)
	if a != nil {
		a, b = b, a
	}
	if a != nil || !errors.Is(b, inboundmove.ErrDispatchInProgress) {
		t.Fatalf("two workers claimed the same step: %v and %v", a, b)
	}
	if err := db.Model(&job).Update("step_dispatch_until", 1).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.InitDB(path); err != nil {
		t.Fatal(err)
	}
	db = database.GetDB()
	for range 2 {
		got, err := inboundmove.ClaimPendingStep(ctx, db, job.OperationID, job.Epoch, time.Minute)
		if err != nil || !got.LookupOnly || got.Job.ActiveInboundID == nil ||
			got.Step != inboundmove.ReserveSource || got.Job.Phase != inboundmove.RecoveryRequired {
			t.Fatalf("reopened expired dispatch = %+v, %v", got, err)
		}
	}
}

func TestConcurrentOperationIDCannotReserveDifferentInbounds(t *testing.T) {
	openMoveDB(t)
	ctx, db := t.Context(), database.GetDB()
	first := newPlan(t)
	secondInbound := model.Inbound{Tag: "move-second", Port: 4443}
	if err := db.Create(&secondInbound).Error; err != nil {
		t.Fatal(err)
	}
	second := first
	second.InboundID = secondInbound.Id
	claim := func(plan inboundmove.Plan) func() error {
		return func() error {
			_, err := inboundmove.Reserve(ctx, db, plan)
			return err
		}
	}
	a, b := contend(claim(first), claim(second))
	if b == nil {
		first, second, a, b = second, first, b, a
	}
	if a != nil || !errors.Is(b, inboundmove.ErrIdentityMismatch) {
		t.Fatalf("different bindings for the same id: %v and %v", a, b)
	}
	if err := inboundmove.CheckInboundFence(ctx, db, second.InboundID); err != nil {
		t.Fatalf("the rejected operation left a reservation: %v", err)
	}
	if a, b := contend(claim(first), claim(first)); a != nil || b != nil {
		t.Fatalf("identical replays failed: %v and %v", a, b)
	}
	second.OperationID = uuid.NewString()
	if _, err := inboundmove.Reserve(ctx, db, second); err != nil {
		t.Fatalf("a different operation could not reserve the free inbound: %v", err)
	}
}
