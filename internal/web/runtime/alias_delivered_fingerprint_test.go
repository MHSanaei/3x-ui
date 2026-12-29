package runtime

import (
	"context"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// After restart, an alias whose row differs from its durable baseline stays
// unstamped so reconcile pushes the unsent master edit (#7762).
func TestAdoptInboundAliasPushesRowEditedAfterLastDelivery(t *testing.T) {
	srv, counts := newCountingNodeServer(t, `{"success":true}`)

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	delivered := &model.Inbound{Tag: "in-7762", Protocol: model.VLESS, Port: 443, Settings: `{"clients":[]}`}
	edited := &model.Inbound{
		Id:              3,
		Tag:             delivered.Tag,
		Protocol:        model.VLESS,
		Port:            443,
		Settings:        `{"clients":[{"email":"new@x"}]}`,
		NodeDeliveredFp: wireFingerprint(wireInbound(delivered, r.node.Id)),
	}
	r.noteHeld(edited.Tag, 7)

	r.AdoptInboundAlias(edited, RemoteInboundOption{Tag: "deployed-under-old-tag", Id: 7})
	if pushed, err := r.ReconcileInbound(context.Background(), edited, holding(7, edited.Tag)); err != nil || !pushed {
		t.Fatalf("reconcile after alias adoption on an edited row: pushed=%v err=%v, want push", pushed, err)
	}
	if got := counts.inboundUpdates.Load() + counts.adds.Load(); got != 1 {
		t.Fatalf("pushes after adoption=%d, want 1", got)
	}

	// The service stores what was delivered after each push; the next reconcile then
	// skips the now-converged row instead of re-pushing forever.
	edited.NodeDeliveredFp = InboundWireFingerprint(edited, r.node.Id)
	if pushed, err := r.ReconcileInbound(context.Background(), edited, holding(7, edited.Tag)); err != nil || pushed {
		t.Fatalf("reconcile after the push: pushed=%v err=%v, want skip", pushed, err)
	}
	if got := counts.inboundUpdates.Load() + counts.adds.Load(); got != 1 {
		t.Fatalf("pushes after convergence=%d, want 1", got)
	}
}

// A row matching its durable baseline keeps the #6197 skip stamp on adoption.
func TestAdoptInboundAliasStampsRowMatchingLastDelivery(t *testing.T) {
	srv, counts := newCountingNodeServer(t, `{"success":true}`)

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	ib := &model.Inbound{Id: 4, Tag: "in-7762-keep", Protocol: model.VLESS, Port: 443, Settings: `{"clients":[]}`}
	ib.NodeDeliveredFp = wireFingerprint(wireInbound(ib, r.node.Id))
	r.noteHeld(ib.Tag, 7)

	r.AdoptInboundAlias(ib, RemoteInboundOption{Tag: "deployed-under-old-tag", Id: 7})
	if pushed, err := r.ReconcileInbound(context.Background(), ib, holding(7, ib.Tag)); err != nil || pushed {
		t.Fatalf("reconcile after adoption of an unchanged row: pushed=%v err=%v, want skip", pushed, err)
	}
	if got := counts.inboundUpdates.Load() + counts.adds.Load(); got != 0 {
		t.Fatalf("pushes=%d, want 0", got)
	}
}

// Without a durable baseline (upgraded row), adoption keeps legacy skip behavior
// in memory without mutating persisted state.
func TestAdoptInboundAliasKeepsStampWithoutDeliveredFingerprint(t *testing.T) {
	srv, counts := newCountingNodeServer(t, `{"success":true}`)

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	ib := &model.Inbound{Id: 5, Tag: "in-7762-unknown", Protocol: model.VLESS, Port: 443, Settings: `{"clients":[]}`}
	r.noteHeld(ib.Tag, 7)

	r.AdoptInboundAlias(ib, RemoteInboundOption{Tag: "deployed-under-old-tag", Id: 7})
	if pushed, err := r.ReconcileInbound(context.Background(), ib, holding(7, ib.Tag)); err != nil || pushed {
		t.Fatalf("reconcile after adoption with no stored fingerprint: pushed=%v err=%v, want skip", pushed, err)
	}
	if got := counts.inboundUpdates.Load() + counts.adds.Load(); got != 0 {
		t.Fatalf("pushes=%d, want 0", got)
	}
}

// An established alias keeps routing to the deployed remote ID without restamping.
func TestAdoptInboundAliasStillRoutesEstablishedAlias(t *testing.T) {
	srv, counts := newCountingNodeServer(t, `{"success":true}`)

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	delivered := &model.Inbound{Tag: "in-7762-established", Protocol: model.VLESS, Port: 443, Settings: `{"clients":[]}`}
	edited := &model.Inbound{
		Id:              6,
		Tag:             delivered.Tag,
		Protocol:        model.VLESS,
		Port:            443,
		Settings:        `{"clients":[{"email":"later@x"}]}`,
		NodeDeliveredFp: wireFingerprint(wireInbound(delivered, r.node.Id)),
	}
	r.noteHeld(edited.Tag, 7)

	r.AdoptInboundAlias(edited, RemoteInboundOption{Tag: "deployed-under-old-tag", Id: 7})
	r.AdoptInboundAlias(edited, RemoteInboundOption{Tag: "deployed-under-old-tag", Id: 7})
	if id, err := r.resolveRemoteID(context.Background(), edited); err != nil || id != 7 {
		t.Fatalf("established alias routes to id=%d err=%v, want 7", id, err)
	}
	if pushed, err := r.ReconcileInbound(context.Background(), edited, holding(7, edited.Tag)); err != nil || !pushed {
		t.Fatalf("reconcile of the edited row: pushed=%v err=%v, want push", pushed, err)
	}
	if got := counts.inboundUpdates.Load() + counts.adds.Load(); got != 1 {
		t.Fatalf("pushes=%d, want 1", got)
	}
}
