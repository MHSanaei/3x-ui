package runtime

import (
	"context"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// TestAdoptInboundAliasPushesRowEditedAfterLastDelivery: after a master restart
// the alias association is rediscovered, but an edit made on the master since
// the last delivered push must still reach the node (#7762). Stamping such a
// row as delivered used to swallow the edit and let the next clean sync copy
// the node's old config back over the master.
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
	r.cacheSet(edited.Tag, 7)

	r.AdoptInboundAlias(edited, RemoteInboundOption{Tag: "deployed-under-old-tag", Id: 7})
	if pushed, err := r.ReconcileInbound(context.Background(), edited, true); err != nil || !pushed {
		t.Fatalf("reconcile after alias adoption on an edited row: pushed=%v err=%v, want push", pushed, err)
	}
	if got := counts.inboundUpdates.Load() + counts.adds.Load(); got != 1 {
		t.Fatalf("pushes after adoption=%d, want 1", got)
	}

	// The delivered fingerprint must follow the pushed payload so the next
	// reconcile of the now-converged row skips instead of re-pushing forever.
	if pushed, err := r.ReconcileInbound(context.Background(), edited, true); err != nil || pushed {
		t.Fatalf("reconcile after the push: pushed=%v err=%v, want skip", pushed, err)
	}
	if got := counts.inboundUpdates.Load() + counts.adds.Load(); got != 1 {
		t.Fatalf("pushes after convergence=%d, want 1", got)
	}
}

// TestAdoptInboundAliasStampsRowMatchingLastDelivery: a row identical to the
// last delivered payload is already on the node; adoption keeps the skip stamp
// so an unedited aliased inbound is not pushed (the #6197 guarantee).
func TestAdoptInboundAliasStampsRowMatchingLastDelivery(t *testing.T) {
	srv, counts := newCountingNodeServer(t, `{"success":true}`)

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	ib := &model.Inbound{Id: 4, Tag: "in-7762-keep", Protocol: model.VLESS, Port: 443, Settings: `{"clients":[]}`}
	ib.NodeDeliveredFp = wireFingerprint(wireInbound(ib, r.node.Id))
	r.cacheSet(ib.Tag, 7)

	r.AdoptInboundAlias(ib, RemoteInboundOption{Tag: "deployed-under-old-tag", Id: 7})
	if pushed, err := r.ReconcileInbound(context.Background(), ib, true); err != nil || pushed {
		t.Fatalf("reconcile after adoption of an unchanged row: pushed=%v err=%v, want skip", pushed, err)
	}
	if got := counts.inboundUpdates.Load() + counts.adds.Load(); got != 0 {
		t.Fatalf("pushes=%d, want 0", got)
	}
}

// TestAdoptInboundAliasKeepsStampWithoutDeliveredFingerprint: with nothing
// stored (e.g. right after an upgrade) adoption keeps the pre-#7762 behavior
// of accepting the node's deployed payload as delivered.
func TestAdoptInboundAliasKeepsStampWithoutDeliveredFingerprint(t *testing.T) {
	srv, counts := newCountingNodeServer(t, `{"success":true}`)

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	ib := &model.Inbound{Id: 5, Tag: "in-7762-unknown", Protocol: model.VLESS, Port: 443, Settings: `{"clients":[]}`}
	r.cacheSet(ib.Tag, 7)

	r.AdoptInboundAlias(ib, RemoteInboundOption{Tag: "deployed-under-old-tag", Id: 7})
	if pushed, err := r.ReconcileInbound(context.Background(), ib, true); err != nil || pushed {
		t.Fatalf("reconcile after adoption with no stored fingerprint: pushed=%v err=%v, want skip", pushed, err)
	}
	if got := counts.inboundUpdates.Load() + counts.adds.Load(); got != 0 {
		t.Fatalf("pushes=%d, want 0", got)
	}
}

// TestAdoptInboundAliasStillRoutesEstablishedAlias: an established alias must
// keep routing to the deployed remote id even when its row carries an unsent
// edit, so the push lands on the node's inbound rather than creating a new one.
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
	r.cacheSet(edited.Tag, 7)

	r.AdoptInboundAlias(edited, RemoteInboundOption{Tag: "deployed-under-old-tag", Id: 7})
	r.AdoptInboundAlias(edited, RemoteInboundOption{Tag: "deployed-under-old-tag", Id: 7})
	if id, err := r.resolveRemoteID(context.Background(), edited.Tag); err != nil || id != 7 {
		t.Fatalf("established alias routes to id=%d err=%v, want 7", id, err)
	}
	if pushed, err := r.ReconcileInbound(context.Background(), edited, true); err != nil || !pushed {
		t.Fatalf("reconcile of the edited row: pushed=%v err=%v, want push", pushed, err)
	}
	if got := counts.inboundUpdates.Load() + counts.adds.Load(); got != 1 {
		t.Fatalf("pushes=%d, want 1", got)
	}
}
