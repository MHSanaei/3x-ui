package service

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/tsubasa"
)

var errTsubasaQuotaSnapshot = errors.New("invalid Tsubasa quota or eligibility snapshot")

// TsubasaQuotaState separates administrator intent from effective eligibility.
// These are sampled panel counters, not an upstream immediate/hard traffic cap.
type TsubasaQuotaState struct {
	OperatorEnabled bool
	Expired         bool
	Exhausted       bool
	Total           int64
	Up              int64
	Down            int64
}

func (s TsubasaQuotaState) Eligible() bool {
	return s.OperatorEnabled && !s.Expired && !s.Exhausted
}

// ComputeTsubasaQuotaState uses subtraction to avoid overflow when adding saturated counters.
// Zero Total is unlimited but still requires valid counter values.
func ComputeTsubasaQuotaState(enabled bool, expiry, total, up, down int64, now time.Time) (TsubasaQuotaState, error) {
	if now.UnixMilli() <= 0 || expiry < 0 || total < 0 || total > database.TrafficMax ||
		up < 0 || up > database.TrafficMax || down < 0 || down > database.TrafficMax {
		return TsubasaQuotaState{}, errTsubasaQuotaSnapshot
	}
	return TsubasaQuotaState{
		OperatorEnabled: enabled,
		Expired:         expiry > 0 && expiry <= now.UnixMilli(),
		Exhausted:       total > 0 && (up >= total || down >= total-up),
		Total:           total, Up: up, Down: down,
	}, nil
}

type TsubasaQuotaPeer struct {
	Binding TsubasaAccountingBinding
	State   TsubasaQuotaState
	// Subscription identity is private alongside normalized credentials.
	subID string
}

type TsubasaQuotaProjection struct {
	// Effective roster is a private copy; never persist it.
	// Adapter receives only eligible peers, not panel policy or counters it cannot enforce.
	EffectiveInbound *model.Inbound `json:"-"`
	InboundState     TsubasaQuotaState
	Peers            map[string]TsubasaQuotaPeer `json:"-"`
	ActiveBindings   []TsubasaAccountingBinding  `json:"-"`
}

// AuthorizedPeer proves current subscription identity and eligibility; verify link credentials/addresses against EffectiveInbound.
// Never fall back to stale cached authorization after a read error.
func (p TsubasaQuotaProjection) AuthorizedPeer(email, subID string) (TsubasaQuotaPeer, bool) {
	peer, ok := p.Peers[email]
	return peer, ok && subID != "" && peer.subID == subID &&
		p.InboundState.Eligible() && peer.State.Eligible()
}

type tsubasaQuotaJoinedPeer struct {
	model.ClientRecord
	Incarnation      string
	StatID           *int
	StatTotal        *int64
	StatUp           *int64
	StatDown         *int64
	StatEnable       *bool
	StatExpiry       *int64
	StatResetDays    *int
	StatResetDay     *int
	StatResetWeekday *int
	StatResetMax     *int
	StatResetCount   *int
}

// ReadTsubasaQuotaProjection reads the authoritative local inbound and exact membership/traffic identities.
// Caller supplies a consistent DB snapshot and rereads before publishing persisted links or starting a process.
func ReadTsubasaQuotaProjection(tx *gorm.DB, inboundID int, now time.Time) (TsubasaQuotaProjection, error) {
	var result TsubasaQuotaProjection
	if tx == nil || inboundID <= 0 {
		return result, errTsubasaQuotaSnapshot
	}
	var ib model.Inbound
	if err := tx.Where("id = ? AND protocol = ? AND node_id IS NULL", inboundID, model.Tsubasa).Take(&ib).Error; err != nil {
		return result, tsubasaAccountingMissing(err)
	}
	if (ib.TrafficReset != "" && ib.TrafficReset != "never") || ib.PreservesClientTraffic() {
		return result, errTsubasaQuotaSnapshot
	}
	state, err := ComputeTsubasaQuotaState(ib.Enable, ib.ExpiryTime, ib.Total, ib.Up, ib.Down, now)
	if err != nil {
		return result, err
	}
	// Shared global email-keyed traffic is not a local exclusive Tsubasa
	// identity. Refuse a restored or concurrently malformed membership.
	own := tx.Model(&model.ClientInbound{}).Select("client_id").Where("inbound_id = ?", inboundID)
	var shared int64
	if err := tx.Model(&model.ClientInbound{}).Where("inbound_id != ? AND client_id IN (?)", inboundID, own).Count(&shared).Error; err != nil {
		return result, err
	}
	if shared != 0 {
		return result, errTsubasaQuotaSnapshot
	}
	var rows []tsubasaQuotaJoinedPeer
	if err := tx.Table("clients c").
		Select(`c.*, ci.incarnation AS incarnation, ct.id AS stat_id,
			ct.total AS stat_total, ct.up AS stat_up, ct.down AS stat_down,
			ct.enable AS stat_enable, ct.expiry_time AS stat_expiry,
			ct.reset AS stat_reset_days, ct.reset_day AS stat_reset_day,
			ct.reset_weekday AS stat_reset_weekday, ct.reset_max AS stat_reset_max,
			ct.reset_count AS stat_reset_count`).
		Joins("JOIN client_inbounds ci ON ci.client_id = c.id").
		Joins("LEFT JOIN client_traffics ct ON ct.email = c.email").
		Where("ci.inbound_id = ?", inboundID).Order("c.id ASC").Limit(65).Find(&rows).Error; err != nil {
		return result, err
	}
	// A missing normalized record is not an absent peer. Fail closed rather
	// than silently omit corrupted links from a runtime/subscription picture.
	var linked int64
	if err := tx.Model(&model.ClientInbound{}).Where("inbound_id = ?", inboundID).Count(&linked).Error; err != nil {
		return result, err
	}
	if linked != int64(len(rows)) || len(rows) > 64 {
		return result, errTsubasaQuotaSnapshot
	}
	peers := make(map[string]TsubasaQuotaPeer, len(rows))
	seenEmails := make(map[string]bool, len(rows))
	clients := make([]model.Client, 0, len(rows))
	bindings := make([]TsubasaAccountingBinding, 0, len(rows))
	for _, row := range rows {
		if row.Id <= 0 || row.Email == "" || strings.TrimSpace(row.Email) != row.Email ||
			seenEmails[strings.ToLower(row.Email)] || row.Incarnation == "" ||
			row.StatID == nil || *row.StatID <= 0 || row.StatTotal == nil ||
			row.StatUp == nil || row.StatDown == nil || row.StatEnable == nil ||
			row.StatExpiry == nil || row.StatResetDays == nil || row.StatResetDay == nil ||
			row.StatResetWeekday == nil || row.StatResetMax == nil || row.StatResetCount == nil ||
			*row.StatTotal != row.TotalGB || *row.StatEnable != row.Enable ||
			*row.StatExpiry != row.ExpiryTime || row.LimitIP != 0 || row.LimitHwid != 0 ||
			row.Reset != 0 || row.ResetDay != 0 || row.ResetWeekday != 0 || row.ResetMax != 0 ||
			*row.StatResetDays != 0 || *row.StatResetDay != 0 || *row.StatResetWeekday != 0 ||
			*row.StatResetMax != 0 || *row.StatResetCount != 0 ||
			(row.TrafficReset != "" && row.TrafficReset != "never") {
			return result, errTsubasaQuotaSnapshot
		}
		seenEmails[strings.ToLower(row.Email)] = true
		peerState, err := ComputeTsubasaQuotaState(row.Enable, row.ExpiryTime, row.TotalGB, *row.StatUp, *row.StatDown, now)
		if err != nil {
			return result, err
		}
		binding := TsubasaAccountingBinding{
			ClientID: row.Id, Incarnation: row.Incarnation, PeerName: tsubasaAccountingPeerName(row.Email),
			Email: row.Email, TrafficID: *row.StatID,
		}
		peers[row.Email] = TsubasaQuotaPeer{Binding: binding, State: peerState, subID: row.SubID}
		client := row.ToClient()
		client.Enable = peerState.Eligible()
		client.TotalGB = 0
		clients = append(clients, *client)
		if state.Eligible() && peerState.Eligible() {
			bindings = append(bindings, binding)
		}
	}
	slices.SortFunc(bindings, func(a, b TsubasaAccountingBinding) int {
		return strings.Compare(a.PeerName, b.PeerName)
	})
	ib.Enable = state.Eligible()
	ib.Total = 0
	ib.ClientStats = nil
	effective, err := tsubasaInboundWithClients(&ib, clients)
	if err != nil {
		return result, err
	}
	return TsubasaQuotaProjection{
		EffectiveInbound: effective, InboundState: state, Peers: peers, ActiveBindings: bindings,
	}, nil
}

// Validate panel quota separately; upstream adapter intentionally refuses native quota claims.
// Only a read-only effective projection using checked server-owned usage drives the roster.
func tsubasaQuotaValidationDraft(ib *model.Inbound, now time.Time) (tsubasa.InboundDraft, error) {
	draft := tsubasaDraft(ib)
	if _, err := ComputeTsubasaQuotaState(ib.Enable, ib.ExpiryTime, ib.Total, 0, 0, now); err != nil {
		return tsubasa.InboundDraft{}, err
	}
	var settings tsubasa.InboundSettings
	if err := json.Unmarshal([]byte(ib.Settings), &settings); err != nil {
		return tsubasa.InboundDraft{}, errTsubasaQuotaSnapshot
	}
	for i := range settings.Clients {
		peer := &settings.Clients[i]
		if _, err := ComputeTsubasaQuotaState(peer.Enable, peer.ExpiryTime, peer.TotalGB, 0, 0, now); err != nil {
			return tsubasa.InboundDraft{}, err
		}
		peer.TotalGB = 0
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return tsubasa.InboundDraft{}, errTsubasaQuotaSnapshot
	}
	draft.Total, draft.Settings = 0, string(raw)
	return draft, nil
}

// TsubasaQuotaProjectionSnapshot gives subscription callers a fresh consistent
// read transaction. Never read cached counters when emitting persisted links.
func TsubasaQuotaProjectionSnapshot(db *gorm.DB, inboundID int, now time.Time) (TsubasaQuotaProjection, error) {
	if db == nil {
		return TsubasaQuotaProjection{}, errTsubasaQuotaSnapshot
	}
	var out TsubasaQuotaProjection
	err := readNodeSnapshot(db, func(tx *gorm.DB) error {
		var err error
		out, err = ReadTsubasaQuotaProjection(tx, inboundID, now)
		return err
	})
	return out, err
}
