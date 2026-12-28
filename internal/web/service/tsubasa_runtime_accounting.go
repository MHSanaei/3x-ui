package service

import (
	"context"
	"errors"
	"slices"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/tsubasa"
)

// Only the runtime operation owner may change this generation. Its bindings
// were read before launch and must still match the post-launch snapshot.
type tsubasaOwnedAccounting struct {
	inboundID  int
	identity   tsubasa.ProcessIdentity
	generation string
	startedAt  time.Time
	bindings   []TsubasaAccountingBinding
	stopped    bool
}

type tsubasaRuntimeController interface {
	Running() bool
	ReadyGeneration() string
	Stop(context.Context) error
	Reconcile(context.Context, tsubasa.InboundDraft, time.Time) error
	MatchesConfig(tsubasa.InboundDraft, time.Time) bool
	ObserveUsers(context.Context) (tsubasa.UserObservation, error)
}

type tsubasaRosterReloader interface {
	ReloadRoster(context.Context, tsubasa.InboundDraft, time.Time) (tsubasa.UserObservation, tsubasa.UserObservation, bool, error)
}
type tsubasaDesiredRuntime struct {
	inbound  *model.Inbound
	bindings []TsubasaAccountingBinding
	now      time.Time
}

func desiredTsubasaRuntime(ctx context.Context, now time.Time) (tsubasaDesiredRuntime, error) {
	var out tsubasaDesiredRuntime
	out.now = now
	err := readNodeSnapshot(database.GetDB().WithContext(ctx), func(tx *gorm.DB) error {
		var rows []*model.Inbound
		if err := tx.Where("protocol = ?", model.Tsubasa).Limit(2).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) > 1 {
			return errors.New("multiple Tsubasa inbounds")
		}
		if len(rows) == 0 {
			return nil
		}
		out.inbound = rows[0]
		if !out.inbound.Enable {
			return nil
		}
		projection, err := ReadTsubasaQuotaProjection(tx, out.inbound.Id, now)
		if err != nil {
			return err
		}
		ib := projection.EffectiveInbound
		out.inbound = ib
		if err := validateTsubasaInbound(ib, nil); err != nil {
			return err
		}
		conflict, err := checkPortConflictTx(tx, ib, ib.Id)
		if err != nil {
			return err
		}
		if conflict != nil {
			return errors.New("Tsubasa inbound port is already assigned")
		}
		cfg, on, err := tsubasa.ConfigForInbound(tsubasaDraft(ib), now)
		if err != nil || !on {
			return err
		}
		if len(cfg.Clients) != len(projection.ActiveBindings) {
			return ErrTsubasaAccountingStale
		}
		for i, client := range cfg.Clients {
			if client.Name != projection.ActiveBindings[i].PeerName {
				return ErrTsubasaAccountingStale
			}
		}
		out.bindings = projection.ActiveBindings
		return nil
	})
	return out, err
}

func (d tsubasaDesiredRuntime) id() int {
	if d.inbound == nil {
		return 0
	}
	return d.inbound.Id
}

func (d tsubasaDesiredRuntime) sameSnapshot(fresh tsubasaDesiredRuntime) bool {
	return d.id() != 0 && d.id() == fresh.id() &&
		d.inbound.SnapshotRevision == fresh.inbound.SnapshotRevision &&
		slices.Equal(d.bindings, fresh.bindings)
}

func (o *tsubasaOwnedAccounting) matchesObservation(sample tsubasa.UserObservation) bool {
	return o != nil && !o.stopped && o.generation == sample.Generation &&
		o.identity == sample.Identity && o.startedAt.Equal(sample.StartedAt)
}

func (o *tsubasaOwnedAccounting) apply(ctx context.Context, sample tsubasa.UserObservation) error {
	if !o.matchesObservation(sample) {
		return ErrTsubasaAccountingStale
	}
	return ApplyTsubasaAccountingSample(ctx, o.inboundID, o.generation, sample.CapturedAt, sample.Users)
}

func newOwnedTsubasaAccounting(ctx context.Context, desired tsubasaDesiredRuntime, sample tsubasa.UserObservation) (*tsubasaOwnedAccounting, error) {
	if desired.id() == 0 || !validTsubasaAccountingGeneration(sample.Generation) ||
		!validTsubasaAccountingIdentity(sample.Identity) || sample.StartedAt.Before(desired.now) ||
		sample.CapturedAt.Before(sample.StartedAt) || len(desired.bindings) != len(sample.Users) {
		return nil, ErrTsubasaAccountingStale
	}
	peers := make(map[string]bool, len(desired.bindings))
	for _, b := range desired.bindings {
		peers[b.PeerName] = true
	}
	for _, u := range sample.Users {
		if !peers[u.Name] {
			return nil, ErrTsubasaAccountingStale
		}
		delete(peers, u.Name)
	}
	o := &tsubasaOwnedAccounting{
		inboundID: desired.id(), generation: sample.Generation,
		startedAt: sample.StartedAt, identity: sample.Identity, bindings: slices.Clone(desired.bindings),
	}
	if err := BeginTsubasaAccountingGeneration(ctx, o.inboundID, o.generation, o.startedAt, o.identity, desired.inbound.SnapshotRevision, o.bindings); err != nil {
		return nil, err
	}
	return o, nil
}

// Ledger may outlive its core through backup, restore or abrupt exit; never signal an arbitrary PID.
// Retire only after proving the exact boot/PID/start-ticks identity is gone.
func retireStoppedTsubasaAccounting(ctx context.Context, known *tsubasaOwnedAccounting, isGone func(tsubasa.ProcessIdentity) (bool, error)) error {
	var rows []model.TsubasaCounterGeneration
	if err := database.GetDB().WithContext(ctx).Where("active = ?", true).Limit(2).Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) > 1 {
		return ErrTsubasaAccountingStale
	}
	for _, row := range rows {
		if row.StartTicks <= 0 {
			return ErrTsubasaAccountingStale
		}
		identity := tsubasa.ProcessIdentity{BootID: row.BootID, PIDNamespace: row.PIDNamespace, PID: row.PID, StartTicks: uint64(row.StartTicks)}
		// New generations require valid namespaces; legacy rows without one can retire
		// only after proving the kernel boot ID changed.
		if !validTsubasaAccountingIdentityBase(identity) {
			return ErrTsubasaAccountingStale
		}
		confirmed := known != nil && known.stopped && known.generation == row.Generation &&
			known.inboundID == row.InboundID && known.identity == identity
		if !confirmed {
			gone, err := isGone(identity)
			if err != nil || !gone {
				return errors.Join(ErrTsubasaAccountingStale, err)
			}
		}
		if err := CloseTsubasaAccountingGeneration(ctx, row.InboundID, row.Generation, time.Now()); err != nil {
			return err
		}
	}
	return nil
}
