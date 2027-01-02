package service

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/mattn/go-sqlite3"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/tuic"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/random"
	"github.com/mhsanaei/3x-ui/v3/internal/virtualtunnel"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func hasForbiddenClientChar(s string) bool {
	for _, r := range s {
		if r == '/' || r == '\\' || r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

// SubIDValid reports whether subID can be one subscription URL path segment.
func SubIDValid(subID string) bool {
	return subID != "" && subID != "." && subID != ".." && !hasForbiddenClientChar(subID)
}

func validateClientEmail(email string) error {
	if email == "." || email == ".." {
		return common.NewError("client email must not be '.' or '..'")
	}
	if hasForbiddenClientChar(email) {
		return common.NewError("client email contains an invalid character:", email)
	}
	return nil
}

func validateClientsNames(clients []model.Client) error {
	for _, client := range clients {
		if err := validateClientEmail(client.Email); err != nil {
			return err
		}
		if err := validateClientSubID(client.SubID); err != nil {
			return err
		}
	}
	return nil
}

func validateClientSubID(subID string) error {
	if hasForbiddenClientChar(subID) {
		return common.NewError("client subId contains an invalid character:", subID)
	}
	return nil
}

// Rejected rather than coerced: an unknown cycle would leave the operator with
// a field that reads as configured while no job ever selects the client.
func validateClientTrafficReset(period string, day int) error {
	switch period {
	case "", "never", "hourly", "daily", "weekly", "monthly":
	default:
		return common.NewError("client trafficReset must be never, hourly, daily, weekly or monthly, got:", period)
	}
	if day < 0 || day > 31 {
		return common.NewError("client trafficResetDay must be between 0 and 31, got:", day)
	}
	return nil
}

// Rejected rather than clamped: nextCalendarRenewal would silently move an
// out-of-range day, and a negative one drops out of the renewal query entirely.
func validateClientResetDay(day int) error {
	if day < 0 || day > 31 {
		return common.NewError("client resetDay must be between 0 and 31, got:", day)
	}
	return nil
}

// Rejected rather than coerced: a negative cap reads as "unlimited" to a caller
// but selects nothing, so the client would silently stop renewing.
func validateClientResetMax(resetMax int) error {
	if resetMax < 0 {
		return common.NewError("client resetMax must not be negative, got:", resetMax)
	}
	return nil
}

func validateClientRenewal(client model.Client) error {
	if err := validateClientResetDay(client.ResetDay); err != nil {
		return err
	}
	if client.Reset > maxClientResetDays {
		return common.NewError("client reset must not exceed", maxClientResetDays, "days")
	}
	if client.ResetWeekday < 0 || client.ResetWeekday > 7 {
		return common.NewError("client resetWeekday must be between 0 and 7, got:", client.ResetWeekday)
	}
	if client.ResetWeekday > 0 && (client.Reset > 0 || client.ResetDay > 0) {
		return common.NewError("client weekly renewal cannot be combined with reset or resetDay")
	}
	return nil
}

var errNegativeQuota = errors.New("totalGB must be >= 0")

// validateNewClientLimits refuses a limit that no job would ever act on.
func validateNewClientLimits(client model.Client) error {
	if client.TotalGB < 0 {
		return errNegativeQuota
	}
	if err := validateClientResetMax(client.ResetMax); err != nil {
		return err
	}
	return validateClientTrafficReset(client.TrafficReset, client.TrafficResetDay)
}

// prepareNewClient checks and normalizes a client that a batch is about to create.
func prepareNewClient(client *model.Client) error {
	client.Email = strings.TrimSpace(client.Email)
	if client.Email == "" {
		return errors.New("client email is required")
	}
	if err := validateClientsNames([]model.Client{*client}); err != nil {
		return err
	}
	if err := validateClientRenewal(*client); err != nil {
		return err
	}
	if err := validateNewClientLimits(*client); err != nil {
		return err
	}
	normalizeClientTrafficReset(client)
	if client.ForwardedPortsSpec() == "" {
		client.ForwardedPorts = nil
	}
	client.ClientHostRuleIds = model.NormalizeClientHostRuleIds(client.ClientHostRuleIds)
	if client.SubID == "" {
		client.SubID = uuid.NewString()
	}
	return nil
}

func validateClientsRenewal(clients []model.Client) error {
	for _, client := range clients {
		if err := validateClientRenewal(client); err != nil {
			return err
		}
	}
	return nil
}

// normalizeClientTrafficReset stores what the inbound path would store, so the
// day never reaches the DB as a 0 that three layers downstream each clamp to 1.
func normalizeClientTrafficReset(c *model.Client) {
	if c.TrafficReset == "" {
		c.TrafficReset = "never"
	}
	c.TrafficResetDay = normalizeTrafficResetDay(c.TrafficResetDay)
}

// ClientResetCycle is the slice of a client the reset job needs: enough to know
// whether it is due, and whether its disable is the quota's doing or the operator's.
type ClientResetCycle struct {
	Email           string
	TrafficResetDay int
	Enable          bool
	Total           int64
	Up              int64
	Down            int64
	// Zone is that of the client's inbounds which another panel manages, and InboundResetAt the last reset of any.
	Zone           string
	InboundResetAt int64
}

// Depleted reports a client the quota switched off. A reset restores that one;
// a client disabled below its quota was switched off by hand and stays off.
func (c ClientResetCycle) Depleted() bool {
	return c.Total > 0 && clampedTrafficAdd(c.Up, c.Down) >= c.Total
}

const clientResetCycleColumns = "c.email, c.traffic_reset_day, c.enable, COALESCE(ct.total, 0) AS total, COALESCE(ct.up, 0) AS up, COALESCE(ct.down, 0) AS down"

func clientResetCycles(tx *gorm.DB) *gorm.DB {
	return tx.Table("clients c").
		Select(clientResetCycleColumns).
		Joins("LEFT JOIN client_traffics ct ON ct.email = c.email")
}

// GetClientsByTrafficReset returns the clients whose own reset cycle matches the
// period, independent of the cycle configured on the inbounds they belong to.
func (s *ClientService) GetClientsByTrafficReset(period string) ([]ClientResetCycle, error) {
	var cycles []ClientResetCycle
	inbounds := func(column string) *gorm.DB {
		return database.GetDB().Table("client_inbounds ci").Select(column).Joins("JOIN inbounds i ON i.id = ci.inbound_id").Where("ci.client_id = c.id")
	}
	err := clientResetCycles(database.GetDB()).
		Select(clientResetCycleColumns+", COALESCE((?), '') AS zone, COALESCE((?), 0) AS inbound_reset_at",
			inbounds("i.traffic_reset_zone").Where("i.traffic_reset_zone <> ''").Order("i.id").Limit(1),
			inbounds("MAX(i.last_traffic_reset_time)")).
		Where("c.traffic_reset = ?", period).
		Scan(&cycles).Error
	if err != nil {
		return nil, err
	}
	return cycles, overlayCycleUsage(database.GetDB(), cycles)
}

// overlayCycleUsage raises the counters to the usage a client was cut off on, which another panel or one
// node may have counted: by the stored ones it would look switched off by hand.
func overlayCycleUsage(tx *gorm.DB, cycles []ClientResetCycle) error {
	rows := make([]xray.ClientTraffic, len(cycles))
	for i, c := range cycles {
		rows[i] = xray.ClientTraffic{Email: c.Email, Up: c.Up, Down: c.Down, Total: c.Total}
	}
	overlayGlobalTrafficValues(tx, rows)
	if err := overlayNodeUsage(tx, rows); err != nil {
		return err
	}
	for i := range cycles {
		cycles[i].Up, cycles[i].Down = rows[i].Up, rows[i].Down
	}
	return nil
}

// quotaDisabledEmails lists the disabled clients that reached their quota, limited to within unless nil.
// Read it before zeroing the counters, which hides why a client is off.
func quotaDisabledEmails(tx *gorm.DB, within []string) ([]string, error) {
	var cycles []ClientResetCycle
	if err := clientResetCycles(tx).Where("c.enable = ?", false).Scan(&cycles).Error; err != nil {
		return nil, err
	}
	if within != nil {
		in := make(map[string]bool, len(within))
		for _, e := range within {
			in[e] = true
		}
		cycles = slices.DeleteFunc(cycles, func(c ClientResetCycle) bool { return !in[c.Email] })
	}
	if err := overlayCycleUsage(tx, cycles); err != nil {
		return nil, err
	}
	var emails []string
	for _, c := range cycles {
		if c.Depleted() {
			emails = append(emails, c.Email)
		}
	}
	return emails, nil
}

var errFallbackSlowPath = errors.New("fallback to per-inbound path")

// perInboundWhenReserved lets a bulk action go on without the inbound that is being moved.
func perInboundWhenReserved(err error) error {
	if errors.Is(err, inboundmove.ErrReserved) {
		return errFallbackSlowPath
	}
	return err
}

// Create applies the client to every requested inbound: one failing inbound no
// longer aborts the others, so the error can name several and needRestart holds.
func (s *ClientService) Create(inboundSvc *InboundService, payload *ClientCreatePayload) (bool, error) {
	return s.CreateWithContext(context.Background(), inboundSvc, payload)
}

// reuseExistingClientCreatedAt keeps a known positive timestamp on re-add
// for omitted (0) or newer positive inputs; negative values stay untouched.
func reuseExistingClientCreatedAt(existingCreatedAt, incomingCreatedAt int64) int64 {
	if existingCreatedAt > 0 && (incomingCreatedAt == 0 || existingCreatedAt < incomingCreatedAt) {
		return existingCreatedAt
	}
	return incomingCreatedAt
}

// resolveCreateClientCreatedAt applies existing-row reuse to the caller's raw
// requested timestamp and defaults omitted (0) inputs to the per-request now.
func resolveCreateClientCreatedAt(existingCreatedAt, requestedCreatedAt, now int64, reuse bool) int64 {
	ts := requestedCreatedAt
	if reuse {
		ts = reuseExistingClientCreatedAt(existingCreatedAt, requestedCreatedAt)
	}
	if ts == 0 {
		return now
	}
	return ts
}

// CreateWithContext applies the request context to delivery after the local commits.
func (s *ClientService) CreateWithContext(ctx context.Context, inboundSvc *InboundService, payload *ClientCreatePayload) (bool, error) {
	if payload == nil {
		return false, common.NewError("empty payload")
	}
	// A repeated id adds nothing but another copy of the client held through the fan-out.
	payload.InboundIds = uniqueInts(payload.InboundIds)
	client := payload.Client
	if strings.TrimSpace(client.Email) == "" {
		return false, common.NewError("client email is required")
	}
	if s.FromNodeSync {
		client = client.ForOtherPanel()
	} else {
		if err := validateClientsNames([]model.Client{client}); err != nil {
			return false, err
		}
		if client.TotalGB < 0 {
			return false, errNegativeQuota
		}
	}
	if err := validateClientRenewal(client); err != nil {
		return false, err
	}
	if err := validateClientResetMax(client.ResetMax); err != nil {
		return false, err
	}
	if err := validateClientTrafficReset(client.TrafficReset, client.TrafficResetDay); err != nil {
		return false, err
	}
	normalizeClientTrafficReset(&client)
	// Nothing to withdraw on a new client, so a blank spec is no spec.
	if client.ForwardedPortsSpec() == "" {
		client.ForwardedPorts = nil
	}
	client.ClientHostRuleIds = model.NormalizeClientHostRuleIds(client.ClientHostRuleIds)
	if len(payload.InboundIds) == 0 {
		return false, common.NewError("at least one inbound is required")
	}

	if client.SubID == "" {
		client.SubID = uuid.NewString()
	}
	// Enable: omit defaults true via ClientCreatePayload.UnmarshalJSON; explicit false kept.
	requestedCreatedAt := client.CreatedAt
	now := time.Now().UnixMilli()
	client.UpdatedAt = now
	if s.FromNodeSync {
		// A client that is off here does not come back on because a panel adds it to another inbound.
		off, err := clientsOffHere(database.GetDB(), []model.Client{client})
		if err != nil {
			return false, err
		}
		if len(off) > 0 {
			kept, _, err := clientsKeptOff(database.GetDB(), strings.TrimSpace(s.MasterGuid), s.SwitchesKnown, off)
			if err != nil {
				return false, err
			}
			client.Enable = len(kept) == 0
		}
	}
	limitHwid, readdRestart := payload.LimitHwid, false
	if !s.FromNodeSync {
		found, err := clientRecordsByFoldedEmail(database.GetDB(), client.Email)
		if err != nil {
			return false, err
		}
		if stored := found[strings.ToLower(client.Email)]; readdable(stored, client.SubID) {
			storedFlow, err := s.EffectiveFlow(nil, stored.Id)
			if err != nil {
				return false, err
			}
			if limitHwid, readdRestart, err = s.readd(inboundSvc, payload, &client, stored, storedFlow); err != nil {
				return readdRestart, err
			}
		}
	}

	if allLocalNonTunnelInbounds(payload.InboundIds) {
		if needRestart, handled, err := s.createBatchedNonTunnel(inboundSvc, client, payload.InboundIds, limitHwid, now, requestedCreatedAt, nil); handled {
			return needRestart || readdRestart, err
		}
	}

	found, err := clientRecordsByFoldedEmail(database.GetDB(), client.Email)
	if err != nil {
		return false, err
	}
	existing, emailTaken := found[strings.ToLower(client.Email)]
	if !emailTaken {
		existing = &model.ClientRecord{}
	}
	if emailTaken {
		if !readdable(existing, client.SubID) {
			return false, common.NewError("email already in use:", client.Email)
		}
		client.Email = existing.Email
		s.reuseStored(&client, existing)
	}
	client.CreatedAt = resolveCreateClientCreatedAt(existing.CreatedAt, requestedCreatedAt, now, emailTaken && !s.FromNodeSync)

	if err := checkSubIDFree(database.GetDB(), client.SubID, client.Email); err != nil {
		return readdRestart, err
	}

	// Virtual inbounds reuse the checks above so an existing email cannot be
	// silently overwritten; their membership lives in the normalized tables.
	if allVirtualTunnelInbounds(payload.InboundIds) {
		return s.createVirtualInboundClients(client, payload, now, payload.LimitHwid)
	}

	// Prepared before any inbound is written: fillProtocolDefaults mints the
	// shared credentials on the first inbound and every later one reuses them.
	adds := make([]*model.Inbound, 0, len(payload.InboundIds))
	prepared := make(map[int]model.Client, len(payload.InboundIds))
	for _, ibId := range payload.InboundIds {
		inbound, getErr := getInboundForClientPreparation(ibId, client.Secret == "")
		if getErr != nil {
			return readdRestart, fmt.Errorf("inbound %d: %w", ibId, getErr)
		}
		clientForInbound := client
		s.reusePassword(&clientForInbound, inbound, existing)
		if err := s.fillProtocolDefaults(&clientForInbound, inbound); err != nil {
			return readdRestart, fmt.Errorf("inbound %d: %w", ibId, err)
		}
		propagateMintedCredentials(&client, clientForInbound)
		placeTunnelAddresses(&clientForInbound, inbound)
		if err := validateAmneziaWGClientWrite(inbound, []model.Client{clientForInbound}, ""); err != nil {
			return readdRestart, fmt.Errorf("inbound %d: %w", ibId, err)
		}
		settingsPayload, mErr := json.Marshal(map[string][]model.Client{"clients": {clientForInbound}})
		if mErr != nil {
			return readdRestart, fmt.Errorf("inbound %d: %w", ibId, mErr)
		}
		adds = append(adds, &model.Inbound{Id: ibId, Settings: string(settingsPayload), NodeID: inbound.NodeID, Protocol: inbound.Protocol})
		prepared[ibId] = clientForInbound
	}
	pushes := make([]queuedClientCreate, len(adds))
	needRestart, saveErr := s.createMixedInboundBatches(inboundSvc, client, adds, prepared, pushes, now, requestedCreatedAt)
	// Finish create metadata before remote delivery can overlap a later rename.
	if saveErr == nil && client.ClientHostRuleIds != nil {
		saveErr = database.GetDB().Model(&model.ClientRecord{}).
			Where("email = ?", client.Email).
			Update("client_host_rule_ids", model.EncodeClientHostRuleIds(client.ClientHostRuleIds)).Error
	}
	if saveErr == nil && (limitHwid > 0 || (emailTaken && existing.LimitHwid != limitHwid)) {
		saveErr = s.setClientLimitHwidByEmail(client.Email, limitHwid)
	}
	remoteRestart, pushErr := s.pushClientCreates(ctx, pushes)
	return needRestart || readdRestart || remoteRestart, errors.Join(saveErr, pushErr)
}

type createWritePlan struct {
	inbound      *model.Inbound
	prevSettings string
	newSettings  string
	client       model.Client
	ssMethod     string
	pruned       bool
}

type createNodeBatch struct {
	nodeID    *int
	prepared  map[int]model.Client
	protocols map[int]model.Protocol
	pushes    map[int]*queuedClientCreate
}

func (s *ClientService) createMixedInboundBatches(inboundSvc *InboundService, client model.Client, adds []*model.Inbound, prepared map[int]model.Client, pushes []queuedClientCreate, now, requestedCreatedAt int64) (bool, error) {
	const batchTargets = 12
	groups := make(map[int][]int)
	eligible := make(map[int]bool)
	var applies []inboundApply
	for i, add := range adds {
		nodeID := 0
		if add.NodeID != nil {
			nodeID = *add.NodeID
		}
		if !isTunnelCreateProtocol(add.Protocol) {
			if _, checked := eligible[nodeID]; !checked {
				rt, push, _, err := inboundSvc.nodePushPlan(add)
				_, remote := rt.(*runtime.Remote)
				eligible[nodeID] = err == nil && (nodeID == 0 || !push || remote)
			}
			if eligible[nodeID] {
				groups[nodeID] = append(groups[nodeID], i)
				continue
			}
		}
		applies = append(applies, inboundApply{id: add.Id, nodeID: add.NodeID, run: func() (bool, error) {
			return s.addInboundClientWithCreated(inboundSvc, add, true, &pushes[i], nil, []int64{requestedCreatedAt}, now)
		}})
	}
	for _, nodeID := range slices.Sorted(maps.Keys(groups)) {
		for positions := range slices.Chunk(groups[nodeID], batchTargets) {
			ids := make([]int, len(positions))
			batch := createNodeBatch{
				nodeID: adds[positions[0]].NodeID, prepared: prepared,
				protocols: make(map[int]model.Protocol, len(positions)),
				pushes:    make(map[int]*queuedClientCreate, len(positions)),
			}
			for j, i := range positions {
				ids[j] = adds[i].Id
				batch.protocols[ids[j]] = adds[i].Protocol
				batch.pushes[ids[j]] = &pushes[i]
			}
			applies = append(applies, inboundApply{id: ids[0], nodeID: batch.nodeID, batch: true, run: func() (bool, error) {
				var errs []error
				remaining := ids
				for {
					restart, handled, err := s.createBatchedNonTunnel(inboundSvc, client, remaining, 0, now, requestedCreatedAt, &batch)
					if !handled {
						break
					}
					var invalid *inboundClientValidationError
					if len(remaining) > 1 && errors.As(err, &invalid) {
						if rejected := slices.Index(remaining, invalid.inboundID); rejected >= 0 {
							// Validation rejected the transaction before commit. Retry only the remaining targets.
							errs = append(errs, err)
							remaining = slices.Delete(remaining, rejected, rejected+1)
							continue
						}
					}
					if len(errs) == 0 {
						return restart, err
					}
					return restart, errors.Join(append(errs, err)...)
				}
				var restart bool
				for _, i := range positions {
					if !slices.Contains(remaining, adds[i].Id) {
						continue
					}
					nr, err := s.addInboundClientWithCreated(inboundSvc, adds[i], true, &pushes[i], nil, []int64{requestedCreatedAt}, now)
					restart = restart || nr
					if err != nil {
						errs = append(errs, fmt.Errorf("inbound %d: %w", adds[i].Id, err))
					}
				}
				return restart, errors.Join(errs...)
			}})
		}
	}
	return fanoutInboundApplies(applies)
}

func isTunnelCreateProtocol(protocol model.Protocol) bool {
	return protocol == model.WireGuard || protocol == model.AmneziaWG
}

func isCreateBatchConstraint(err error) bool {
	var sqliteErr sqlite3.Error
	var postgresErr interface{ SQLState() string }
	return (errors.As(err, &sqliteErr) && sqliteErr.Code == sqlite3.ErrConstraint) ||
		(errors.As(err, &postgresErr) && (strings.HasPrefix(postgresErr.SQLState(), "23") || postgresErr.SQLState() == "P0001"))
}

// allLocalNonTunnelInbounds checks metadata without reading settings or taking
// inbound locks, so remote/tunnel operations fall back without blocking on peers.
func allLocalNonTunnelInbounds(ids []int) bool {
	if len(ids) == 0 {
		return false
	}
	found := 0
	for _, batch := range chunkInts(ids, sqlInChunk) {
		var rows []struct {
			Id       int
			Protocol model.Protocol
			NodeID   *int
		}
		if err := database.GetDB().Model(&model.Inbound{}).
			Select("id, protocol, node_id").
			Where("id IN ?", batch).
			Find(&rows).Error; err != nil {
			return false
		}
		for _, r := range rows {
			found++
			if r.NodeID != nil || isTunnelCreateProtocol(r.Protocol) {
				return false
			}
		}
	}
	return found == len(ids)
}

func (s *ClientService) createBatchedNonTunnel(inboundSvc *InboundService, client model.Client, uniqueIDs []int, limitHwid int, now, requestedCreatedAt int64, batch *createNodeBatch) (bool, bool, error) {
	defer InvalidateSubData()
	locks, unlock := lockInboundsSortedWithLocks(uniqueIDs)
	defer unlock()

	var plans []createWritePlan
	var errs []error
	var nextOrphanOffsets map[int]int
	var expectedNode *int
	if batch != nil {
		expectedNode = batch.nodeID
	}
	turns := make(map[int]*nodeConfigTurn)
	defer func() {
		for _, turn := range turns {
			turn.release()
		}
	}()
	txErr := runSerializedTxThen(func(tx *gorm.DB) error {
		found, err := clientRecordsByFoldedEmail(tx, client.Email)
		if err != nil {
			return err
		}
		existing, emailTaken := found[strings.ToLower(client.Email)]
		if !emailTaken {
			existing = &model.ClientRecord{}
		}
		if emailTaken {
			if !readdable(existing, client.SubID) {
				return common.NewError("email already in use:", client.Email)
			}
			client.Email = existing.Email
			s.reuseStored(&client, existing)
		}
		client.CreatedAt = resolveCreateClientCreatedAt(existing.CreatedAt, requestedCreatedAt, now, emailTaken && !s.FromNodeSync)

		if err := checkSubIDFree(tx, client.SubID, client.Email); err != nil {
			return err
		}

		inboundsByID, idxByID, err := loadInboundsForClientWrite(tx.Clauses(clause.Locking{Strength: "UPDATE"}).Order("id"), uniqueIDs)
		if batch != nil {
			err = perInboundWhenReserved(err)
		}
		if err != nil {
			return err
		}
		for _, ibId := range uniqueIDs {
			ib := inboundsByID[ibId]
			if ib == nil {
				if batch != nil {
					return errFallbackSlowPath
				}
				return fmt.Errorf("inbound %d: %w", ibId, gorm.ErrRecordNotFound)
			}
			if differentInboundHosts(ib.NodeID, expectedNode) || isTunnelCreateProtocol(ib.Protocol) {
				return errFallbackSlowPath
			}
			if batch != nil && ib.Protocol != batch.protocols[ibId] {
				return errFallbackSlowPath
			}
		}

		var prunedOrphans map[int]bool
		idxByID, nextOrphanOffsets, prunedOrphans, err = compactAddOrphansBatched(tx, idxByID, locks, uniqueIDs)
		if err != nil {
			return err
		}

		settingsUpdates := make([]inboundSettingsUpdate, 0, len(uniqueIDs))
		deltas := make([]inboundClientDelta, 0, len(uniqueIDs))
		for _, ibId := range uniqueIDs {
			ib := inboundsByID[ibId]
			idx := idxByID[ibId]
			clientForInbound := client
			if batch != nil {
				clientForInbound = batch.prepared[ibId]
				clientForInbound.Email = client.Email
				if !s.FromNodeSync {
					clientForInbound.CreatedAt = client.CreatedAt
				}
				// A concurrent create or edit can establish credentials after preparation.
				clientForInbound.ID = cmp.Or(existing.UUID, clientForInbound.ID)
				clientForInbound.Auth = cmp.Or(existing.Auth, clientForInbound.Auth)
				clientForInbound.Secret = cmp.Or(existing.Secret, clientForInbound.Secret)
			}
			s.reusePassword(&clientForInbound, ib, existing)
			if err := s.fillProtocolDefaultsWithIdx(&clientForInbound, ib, idx); err != nil {
				if batch == nil {
					return fmt.Errorf("inbound %d: %w", ibId, err)
				}
				errs = append(errs, fmt.Errorf("inbound %d: %w", ibId, err))
				continue
			}
			propagateMintedCredentials(&client, clientForInbound)
			if err := validateTuicClientEmails(ib.Protocol, []model.Client{clientForInbound}); err != nil {
				if batch == nil {
					return fmt.Errorf("inbound %d: %w", ibId, err)
				}
				errs = append(errs, fmt.Errorf("inbound %d: %w", ibId, err))
				continue
			}
			finalClient := clientWithInboundFlowIdx(clientForInbound, ib, idx)
			if err := s.validateNewClient(ib.Protocol, finalClient); err != nil {
				errs = append(errs, fmt.Errorf("inbound %d: %w", ibId, err))
				continue
			}

			if idx != nil && idx.canSplice() {
				if idx.hasFoldEmail(finalClient.Email) {
					if prunedOrphans[ibId] {
						settingsUpdates = append(settingsUpdates, inboundSettingsUpdate{
							inboundId:   ib.Id,
							newSettings: idx.raw,
							newIdx:      idx,
						})
					}
					continue
				}
				ssMethod := ""
				if ib.Protocol == model.Shadowsocks {
					ssMethod = idx.topMethod
				}
				encoded, sp, mErr := marshalClientWire(finalClient, ssMethod, now)
				if mErr != nil {
					errs = append(errs, fmt.Errorf("inbound %d: %w", ibId, mErr))
					continue
				}
				newSettings, newIdx := idx.spliceAppend([][]byte{encoded}, []clientSpan{sp})
				prevSettings := ib.Settings
				ibCopy := *ib
				ibCopy.Settings = newSettings
				plans = append(plans, createWritePlan{
					inbound:      &ibCopy,
					prevSettings: prevSettings,
					newSettings:  newSettings,
					client:       finalClient,
					ssMethod:     ssMethod,
					pruned:       prunedOrphans[ibId],
				})
				settingsUpdates = append(settingsUpdates, inboundSettingsUpdate{
					inboundId:   ib.Id,
					newSettings: newSettings,
					newIdx:      newIdx,
				})
				deltas = append(deltas, inboundClientDelta{
					inboundId: ib.Id,
					protocol:  ib.Protocol,
					nodeID:    ib.NodeID,
					hasMeta:   true,
					changed:   []model.Client{finalClient},
				})
				continue
			}

			doc, dErr := parseRawSettingsDoc(ib.Settings)
			if dErr != nil {
				errs = append(errs, fmt.Errorf("inbound %d: %w", ibId, dErr))
				continue
			}
			dupOnInbound := false
			for i := range doc.rawClients {
				if em := doc.clientHeaderAt(i).Email; em != "" && strings.EqualFold(em, finalClient.Email) {
					dupOnInbound = true
					break
				}
			}
			if dupOnInbound {
				continue
			}
			ssMethod := ""
			if ib.Protocol == model.Shadowsocks {
				ssMethod = doc.topString("method")
			}
			encoded, _, mErr := marshalClientWire(finalClient, ssMethod, now)
			if mErr != nil {
				errs = append(errs, fmt.Errorf("inbound %d: %w", ibId, mErr))
				continue
			}
			doc.hasClients = true
			doc.rawClients = append(doc.rawClients, json.RawMessage(encoded))
			newSettings, eErr := doc.encodeCompact()
			if eErr != nil {
				errs = append(errs, fmt.Errorf("inbound %d: %w", ibId, eErr))
				continue
			}
			prevSettings := ib.Settings
			ibCopy := *ib
			ibCopy.Settings = newSettings
			plans = append(plans, createWritePlan{
				inbound:      &ibCopy,
				prevSettings: prevSettings,
				newSettings:  newSettings,
				client:       finalClient,
				ssMethod:     ssMethod,
			})
			settingsUpdates = append(settingsUpdates, inboundSettingsUpdate{
				inboundId:   ib.Id,
				newSettings: newSettings,
			})
			deltas = append(deltas, inboundClientDelta{
				inboundId: ib.Id,
				protocol:  ib.Protocol,
				nodeID:    ib.NodeID,
				hasMeta:   true,
				changed:   []model.Client{finalClient},
			})
		}

		if len(plans) > 0 {
			if err := inboundSvc.AddClientStat(tx, plans[0].inbound.Id, &plans[0].client); err != nil {
				return err
			}
		}
		if err := commitInboundsSettingsBatch(tx, settingsUpdates); err != nil {
			// A rejected statement returns from the transaction callback before any commit attempt.
			if batch != nil && len(uniqueIDs) > 1 && isCreateBatchConstraint(err) {
				return errFallbackSlowPath
			}
			return err
		}
		if len(deltas) > 0 {
			if err := s.ApplyMultiInboundClientDelta(tx, deltas); err != nil {
				return err
			}
		}

		if expectedNode != nil && len(settingsUpdates) > 0 {
			return (&NodeService{}).MarkNodeDirtyTx(tx, *expectedNode)
		}
		if batch == nil && len(errs) == 0 {
			if client.ClientHostRuleIds != nil {
				if err := tx.Model(&model.ClientRecord{}).
					Where("email = ?", client.Email).
					Update("client_host_rule_ids", model.EncodeClientHostRuleIds(client.ClientHostRuleIds)).Error; err != nil {
					return err
				}
			}
			if limitHwid > 0 || (emailTaken && existing.LimitHwid != limitHwid) {
				if err := s.setClientLimitHwidByEmailTx(tx, client.Email, limitHwid); err != nil {
					return err
				}
			}
		}
		return nil
	}, func() {
		if expectedNode != nil {
			for _, plan := range plans {
				if turn := reserveNodeConfigTurn(*expectedNode, plan.inbound.Id, nodeClientDelta); turn != nil {
					turns[plan.inbound.Id] = turn
				}
			}
		}
	})
	if errors.Is(txErr, errFallbackSlowPath) {
		return false, false, nil
	}
	if txErr != nil {
		var invalid *inboundClientValidationError
		if batch != nil && errors.As(txErr, &invalid) && slices.Contains(uniqueIDs, invalid.inboundID) {
			txErr = fmt.Errorf("inbound %d: %w", invalid.inboundID, txErr)
			if len(uniqueIDs) > 1 {
				return false, true, txErr
			}
		}
		s.recordClientNodeFailure(expectedNode, &txErr)
		return false, true, txErr
	}
	for ibId, next := range nextOrphanOffsets {
		if lk := locks[ibId]; lk != nil {
			lk.orphanOffset = next
		}
	}
	if expectedNode != nil {
		s.queueBatchedNodeCreates(inboundSvc, batch, plans, turns)
		saveErr := errors.Join(errs...)
		s.recordClientNodeFailure(expectedNode, &saveErr)
		return false, true, saveErr
	}
	needRestart := false
	if len(plans) > 0 {
		planIDs := make([]int, len(plans))
		for i := range plans {
			planIDs[i] = plans[i].inbound.Id
		}
		outcomes, panics := fanoutInboundResults(planIDs, localFanoutConcurrency, func(i int) inboundApplyOutcome {
			wp := plans[i]
			rt, push, _, perr := inboundSvc.nodePushPlan(wp.inbound)
			if perr != nil {
				return inboundApplyOutcome{err: fmt.Errorf("inbound %d: %w", wp.inbound.Id, perr)}
			}
			var out inboundApplyOutcome
			if !push {
				out.needRestart = true
			} else if wp.inbound.Protocol == model.MTProto {
				inboundSvc.applyLocalMtproto(wp.inbound.Id)
			} else if wp.inbound.Protocol == model.TUIC {
				inboundSvc.applyLocalTuic(wp.inbound.Id)
			} else if wp.client.Enable {
				// Keep Replace=true so legacy Shadowsocks always pre-removes any stale live
				// registration (e.g., an orphan pruned from settings without a core reload).
				op := runtime.UserAddOp{
					User:    coreUserFromClient(&wp.client, wp.ssMethod),
					Replace: true,
				}
				if localBatchAddUsers(rt, wp.inbound, []runtime.UserAddOp{op}) {
					out.needRestart = true
				}
			}
			return out
		})
		for i, out := range outcomes {
			if panics[i] != nil {
				needRestart = true
				errs = append(errs, panics[i])
				continue
			}
			if out.needRestart {
				needRestart = true
			}
			if out.err != nil {
				errs = append(errs, out.err)
			}
		}
	}
	return needRestart, true, errors.Join(errs...)
}

func (s *ClientService) queueBatchedNodeCreates(inboundSvc *InboundService, batch *createNodeBatch, plans []createWritePlan, turns map[int]*nodeConfigTurn) {
	if len(plans) == 0 {
		return
	}
	rt, push, _, err := inboundSvc.nodePushPlan(plans[0].inbound)
	remote, remoteOK := rt.(*runtime.Remote)
	for _, plan := range plans {
		id := plan.inbound.Id
		turn := turns[id]
		if turn == nil || err != nil || !push || !remoteOK || !plan.client.Enable {
			s.recordClientNodeDeferred(batch.nodeID)
			continue
		}
		client := plan.client
		client = client.ForOtherPanel()
		raw, err := json.Marshal(client)
		if err != nil {
			s.recordClientNodePush(*batch.nodeID, true, runtime.ClientApplyResult{}, err)
			continue
		}
		previous := *plan.inbound
		previous.Settings = plan.prevSettings
		batch.pushes[id].prepare(turn, remote, &previous, plan.inbound, string(raw), plan.pruned)
		delete(turns, id)
	}
}

// getInboundForClientPreparation returns the settings blob only for protocols
// that need it to prepare the client before any writes.
func getInboundForClientPreparation(id int, generateSecret bool) (*model.Inbound, error) {
	protocolsWithSettings := []model.Protocol{model.Shadowsocks, model.AmneziaWG}
	if generateSecret {
		protocolsWithSettings = append(protocolsWithSettings, model.MTProto)
	}
	var inbound model.Inbound
	if err := database.GetDB().Select(
		"id, node_id, protocol, enable, listen, CASE WHEN protocol IN ? THEN settings ELSE '' END AS settings",
		protocolsWithSettings,
	).First(&inbound, id).Error; err != nil {
		return nil, err
	}
	return &inbound, nil
}

// inboundFanoutConcurrency caps how many inbounds one client op applies at
// once, so a client spanning many of them can't start an unbounded RPC burst.
const inboundFanoutConcurrency = 4

// localFanoutConcurrency caps concurrent local-only HTTP/2 gRPC pushes across inbounds.
const localFanoutConcurrency = 16

// inboundApply is one inbound's share of a client op, ready to run.
type inboundApply struct {
	id     int
	nodeID *int
	batch  bool
	run    func() (bool, error)
}

// fanoutInboundApplies runs the applies with the node pushes overlapping, so a
// client spanning several nodes no longer costs one RPC round-trip per node.
func fanoutInboundApplies(applies []inboundApply) (bool, error) {
	var needRestart atomic.Bool
	errs := make([]error, len(applies))
	sem := make(chan struct{}, inboundFanoutConcurrency)
	indices := nodeFairOrder(len(applies), func(i int) *int { return applies[i].nodeID })
	var wg sync.WaitGroup
	for _, i := range indices {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			// Off the request goroutine gin's Recovery no longer covers this,
			// so an unrecovered panic here would take the whole panel down.
			defer func() {
				if r := recover(); r != nil {
					// The apply may already have committed, so ask for the
					// restart the lost return value can no longer report.
					needRestart.Store(true)
					errs[i] = fmt.Errorf("inbound %d: panic: %v", applies[i].id, r)
					logger.Errorf("panic applying client change to inbound %d: %v\n%s", applies[i].id, r, debug.Stack())
				}
			}()
			nr, err := applies[i].run()
			if nr {
				needRestart.Store(true)
			}
			if err != nil {
				if applies[i].batch {
					errs[i] = err
				} else {
					errs[i] = fmt.Errorf("inbound %d: %w", applies[i].id, err)
				}
			}
		}()
	}
	wg.Wait()

	return needRestart.Load(), errors.Join(errs...)
}

func (s *ClientService) fanoutInboundClientAdds(inboundSvc *InboundService, adds []*model.Inbound, bindings *clientAttachBindings) (bool, error) {
	applies := make([]inboundApply, 0, len(adds))
	for _, add := range adds {
		applies = append(applies, inboundApply{id: add.Id, nodeID: add.NodeID, run: func() (bool, error) {
			return s.addInboundClient(inboundSvc, add, true, nil, bindings)
		}})
	}
	return fanoutInboundApplies(applies)
}

// Give each node a turn before admitting a second inbound from any node.
func nodeFairOrder(count int, nodeAt func(int) *int) []int {
	indices := make([]int, count)
	order := make([]int, count)
	seen := make(map[int]int)
	for i := range indices {
		indices[i] = i
		nodeID := 0
		if id := nodeAt(i); id != nil {
			nodeID = *id
		}
		order[i] = seen[nodeID]
		seen[nodeID]++
	}
	slices.SortStableFunc(indices, func(i, k int) int { return order[i] - order[k] })
	return indices
}

func fanoutClientInboundResults[T any](inboundIDs []int, limit int, run func(int) T) ([]T, []error) {
	if limit < 2 || len(inboundIDs) <= limit {
		return fanoutInboundResults(inboundIDs, limit, run)
	}
	db := database.GetDB()
	nodes := make(map[int]*int, len(inboundIDs))
	for _, batch := range chunkInts(inboundIDs, sqlInChunk) {
		var rows []model.Inbound
		if err := db.Select("id", "node_id").Where("id IN ?", batch).Find(&rows).Error; err != nil {
			logger.Warning("Cannot order bulk client applies across nodes:", err)
			return fanoutInboundResults(inboundIDs, limit, run)
		}
		for _, row := range rows {
			nodes[row.Id] = row.NodeID
		}
	}
	return fanoutInboundResults(inboundIDs, limit, run, nodeFairOrder(len(inboundIDs), func(i int) *int {
		return nodes[inboundIDs[i]]
	})...)
}

// fanoutInboundResults runs one job per inbound with overlapping node pushes, so a bulk op costs one round
// trip. Ops that allocate tunnel addresses pass limit 1.
func fanoutInboundResults[T any](inboundIds []int, limit int, run func(i int) T, order ...int) ([]T, []error) {
	if limit < 1 {
		limit = 1
	}
	out := make([]T, len(inboundIds))
	errs := make([]error, len(inboundIds))
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for pos := range inboundIds {
		i := pos
		if len(order) != 0 {
			i = order[pos]
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			// Off the request goroutine gin's Recovery no longer covers this,
			// so an unrecovered panic here would take the whole panel down.
			defer func() {
				if r := recover(); r != nil {
					errs[i] = fmt.Errorf("inbound %d: panic: %v", inboundIds[i], r)
					logger.Errorf("panic applying bulk client change to inbound %d: %v\n%s", inboundIds[i], r, debug.Stack())
				}
			}()
			out[i] = run(i)
		}()
	}
	wg.Wait()
	return out, errs
}

// addFanoutLimit serializes an add that touches a tunnel inbound: overlapping allocations read the same
// used-set and hand out one address twice.
func addFanoutLimit(anyTunnel bool) int {
	if anyTunnel {
		return 1
	}
	return inboundFanoutConcurrency
}

// sortedInboundIds gives the fanout a stable order, so which inbound wins a
// per-email report no longer depends on Go's map iteration order.
func sortedInboundIds[V any](byInbound map[int]V) []int {
	ids := make([]int, 0, len(byInbound))
	for id := range byInbound {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// markInboundNodesDirty makes a half-applied client edit unobservable to a node
// snapshot merge, which skips a node whose config is already flagged dirty.
func markInboundNodesDirty(inboundIds []int) error {
	if len(inboundIds) == 0 {
		return nil
	}
	var nodeIDs []int
	for _, batch := range chunkInts(inboundIds, sqlInChunk) {
		var ids []int
		if err := database.GetDB().Model(&model.Inbound{}).
			Where("id IN ? AND node_id IS NOT NULL", batch).
			Distinct().Pluck("node_id", &ids).Error; err != nil {
			return err
		}
		nodeIDs = append(nodeIDs, ids...)
	}
	if len(nodeIDs) == 0 {
		return nil
	}
	return runSerializedTx(func(tx *gorm.DB) error {
		svc := &NodeService{}
		for _, id := range nodeIDs {
			if err := svc.MarkNodeDirtyTx(tx, id); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *ClientService) fillProtocolDefaults(c *model.Client, ib *model.Inbound) error {
	return s.fillProtocolDefaultsAgainstExisting(c, ib, nil)
}

func (s *ClientService) fillProtocolDefaultsWithIdx(c *model.Client, ib *model.Inbound, idx *fastSettingsIndex) error {
	if idx != nil && ib.Protocol == model.Shadowsocks {
		if c.Password == "" || !validShadowsocksClientKey(idx.topMethod, c.Password) {
			c.Password = randomShadowsocksClientKey(idx.topMethod)
		}
		return nil
	}
	return s.fillProtocolDefaults(c, ib)
}

func (s *ClientService) fillProtocolDefaultsAgainstExisting(c *model.Client, ib *model.Inbound, existing []model.Client, identityEmail ...string) error {
	if err := validateClientKeepAliveAgainstExisting(ib.Protocol, *c, existing, identityEmail...); err != nil {
		return err
	}
	switch ib.Protocol {
	case model.WireGuard:
		c.WireguardDevices = model.CloneWireguardDevices(c.WireguardDevices)
		for i := range c.WireguardDevices {
			if err := defaultWireguardDeviceIdentity(&c.WireguardDevices[i]); err != nil {
				return err
			}
		}
	case model.VMESS, model.VLESS:
		if c.ID == "" {
			c.ID = uuid.NewString()
		}
	case model.Trojan, model.MASQUE:
		if c.Password == "" {
			c.Password = strings.ReplaceAll(uuid.NewString(), "-", "")
		}
	case model.Shadowsocks:
		method := shadowsocksMethodFromSettings(ib.Settings)
		if c.Password == "" || !validShadowsocksClientKey(method, c.Password) {
			c.Password = randomShadowsocksClientKey(method)
		}
	case model.Hysteria:
		if c.Auth == "" {
			c.Auth = strings.ReplaceAll(uuid.NewString(), "-", "")
		}
	case model.MTProto:
		if c.Secret == "" {
			c.Secret = model.GenerateFakeTLSSecret(mtprotoDomainFromSettings(ib.Settings))
		}
	case model.TUIC:
		if err := tuic.ValidateRelayEmail(c.Email); err != nil {
			return err
		}
		if c.ID == "" {
			c.ID = uuid.NewString()
		}
		if c.Password == "" {
			c.Password = strings.ReplaceAll(uuid.NewString(), "-", "")
		}
	case model.OpenVPN:
		if c.ID == "" {
			c.ID = uuid.NewString()
		}
		if c.Password == "" {
			c.Password = strings.ReplaceAll(uuid.NewString(), "-", "")
		}
	}
	return nil
}

// defaultMtprotoDomain is the FakeTLS fronting domain used when an mtproto
// inbound carries no fakeTlsDomain of its own; it mirrors the frontend default.
const defaultMtprotoDomain = "www.cloudflare.com"

// mtprotoDomainFromSettings returns the inbound's FakeTLS domain, or the default when unset, so a generated
// secret always fronts a real hostname.
func mtprotoDomainFromSettings(settings string) string {
	domain := ""
	if settings != "" {
		if d, _, ok := scanTopLevelStringFields(settings, "fakeTlsDomain", ""); ok {
			domain = d
		} else {
			var m map[string]any
			if err := json.Unmarshal([]byte(settings), &m); err == nil {
				domain, _ = m["fakeTlsDomain"].(string)
			}
		}
	}
	domain = strings.TrimSpace(domain)
	if domain == "" {
		return defaultMtprotoDomain
	}
	return domain
}

func clientWithInboundFlow(c model.Client, ib *model.Inbound) model.Client {
	if c.Flow != "" && (ib.DisableFlow || !inboundCanEnableTlsFlow(string(ib.Protocol), ib.StreamSettings, ib.Settings)) {
		c.Flow = ""
	}
	return c
}

func shadowsocksMethodFromSettings(settings string) string {
	if method, _, ok := scanTopLevelStringFields(settings, "method", ""); ok {
		return method
	}
	method, _ := settingsField(settings, "method").(string)
	return method
}

// shadowsocksMethodOf is empty for an inbound of another protocol, which takes any password.
func shadowsocksMethodOf(ib *model.Inbound) string {
	if ib.Protocol != model.Shadowsocks {
		return ""
	}
	return shadowsocksMethodFromSettings(ib.Settings)
}

func randomShadowsocksClientKey(method string) string {
	if n := shadowsocksKeyBytes(method); n > 0 {
		return random.Base64Bytes(n)
	}
	return strings.ReplaceAll(uuid.NewString(), "-", "")
}

func validShadowsocksClientKey(method, key string) bool {
	n := shadowsocksKeyBytes(method)
	if n == 0 {
		return key != ""
	}
	decoded, err := base64.StdEncoding.DecodeString(key)
	if err != nil {
		return false
	}
	return len(decoded) == n
}

func shadowsocksKeyBytes(method string) int {
	switch method {
	case "2022-blake3-aes-128-gcm":
		return 16
	case "2022-blake3-aes-256-gcm", "2022-blake3-chacha20-poly1305":
		return 32
	}
	return 0
}

// validateShadowsocks2022Inbound refuses a method or server key xray-core cannot
// build an inbound from: the core then does not start at all.
func validateShadowsocks2022Inbound(protocol model.Protocol, settings string) error {
	if protocol != model.Shadowsocks {
		return nil
	}
	var parsed struct {
		Method   string `json:"method"`
		Password string `json:"password"`
	}
	if json.Unmarshal([]byte(settings), &parsed) != nil {
		return nil
	}
	n := xray.Shadowsocks2022KeyBytes(parsed.Method)
	if n == 0 {
		return nil
	}
	if xray.Shadowsocks2022NoMultiUser(parsed.Method) {
		return common.NewErrorf("shadowsocks inbound method %s does not support multiple users, use a 2022-blake3-aes method", parsed.Method)
	}
	if !xray.ValidShadowsocks2022Key(parsed.Method, parsed.Password) {
		return common.NewErrorf("shadowsocks inbound password: %s needs a %d-byte key, base64 encoded", parsed.Method, n)
	}
	return nil
}

// normalizeShadowsocksClientKeys regenerates SS-2022 passwords whose length no longer fits settings.method,
// as after a cipher switch; xray rejects such a user. Other settings pass through.
func normalizeShadowsocksClientKeys(settings string) (string, bool) {
	method := shadowsocksMethodFromSettings(settings)
	if shadowsocksKeyBytes(method) == 0 {
		return settings, false
	}
	return rewriteSettingsClients(settings, func(clients []any) bool {
		return regenerateMismatchedShadowsocksKeys(method, clients)
	})
}

func regenerateMismatchedShadowsocksKeys(method string, clients []any) bool {
	if shadowsocksKeyBytes(method) == 0 {
		return false
	}
	changed := false
	for i := range clients {
		c, ok := clients[i].(map[string]any)
		if !ok {
			continue
		}
		if pw, _ := c["password"].(string); validShadowsocksClientKey(method, pw) {
			continue
		}
		c["password"] = randomShadowsocksClientKey(method)
		changed = true
	}
	return changed
}

func applyShadowsocksClientMethod(clients []any, settings map[string]any) {
	method, _ := settings["method"].(string)
	is2022 := strings.HasPrefix(method, "2022-blake3-")
	for i := range clients {
		cm, ok := clients[i].(map[string]any)
		if !ok {
			continue
		}
		if is2022 {
			if _, hasKey := cm["method"]; hasKey {
				delete(cm, "method")
				clients[i] = cm
			}
			continue
		}
		if method == "" {
			continue
		}
		if existing, _ := cm["method"].(string); existing != "" {
			continue
		}
		cm["method"] = method
		clients[i] = cm
	}
}

// clientWithoutPreSharedKey is a client entry that says its preshared key is removed. The field of
// model.Client is left out when it is blank, which reads as "keep the stored one".
type clientWithoutPreSharedKey struct {
	model.Client
	PreSharedKey string `json:"preSharedKey"`
}

// keepUnchangedPeerFields blanks the peer fields that are still those of the record, so each tunnel
// inbound keeps its own. A changed one is meant for the client and reaches them all.
func keepUnchangedPeerFields(updated *model.Client, rec *model.ClientRecord) {
	if updated.PublicKey == rec.PublicKey {
		updated.PublicKey = ""
	}
	if updated.PublicKey == "" && updated.PrivateKey == rec.PrivateKey {
		updated.PrivateKey = ""
	}
	if strings.Join(updated.AllowedIPs, ",") == rec.AllowedIPs {
		updated.AllowedIPs = nil
	}
	if updated.PreSharedKey == rec.PreSharedKey {
		updated.PreSharedKey = ""
	}
	if updated.KeepAlive != nil && *updated.KeepAlive == rec.KeepAlive {
		updated.KeepAlive = nil
	}
}

// changesPeers reports an edit that gives the tunnel peers of a client a key, preshared key or keepalive.
func changesPeers(updated model.Client, scope clientUpdateScope) bool {
	return updated.PublicKey != "" || updated.PrivateKey != "" || updated.PreSharedKey != "" || scope.dropPreSharedKey ||
		updated.KeepAlive != nil
}

// checkSharedAddressEdit refuses a new address for a client on several tunnel inbounds that does not
// say which of them it is for. An address one of them already has is a client sent back unchanged.
func checkSharedAddressEdit(inboundSvc *InboundService, rec *model.ClientRecord, updated model.Client, inboundIDs []int) error {
	if len(updated.AllowedIPsByInbound) > 0 {
		return nil
	}
	wanted, err := normalizeWireguardAllowedIPs(updated.AllowedIPs)
	if err != nil || len(wanted) == 0 {
		return err
	}
	isWanted := func(addresses []string) bool {
		current, err := normalizeWireguardAllowedIPs(addresses)
		return err == nil && slices.Equal(current, wanted)
	}
	if isWanted(strings.Split(rec.AllowedIPs, ",")) {
		return nil
	}
	var inbounds []*model.Inbound
	if err := database.GetDB().Where("id IN ? AND protocol IN ?", inboundIDs, []model.Protocol{model.WireGuard, model.AmneziaWG}).
		Find(&inbounds).Error; err != nil {
		return err
	}
	for _, inbound := range inbounds {
		clients, err := inboundSvc.GetClients(inbound)
		if err != nil {
			return err
		}
		for _, client := range clients {
			if strings.EqualFold(client.Email, rec.Email) && isWanted(client.AllowedIPs) {
				return nil
			}
		}
	}
	return common.NewError("client is on several WireGuard/AmneziaWG inbounds: set allowedIPsByInbound to change the address on one of them")
}

func (s *ClientService) Update(inboundSvc *InboundService, id int, updated model.Client, limitHwid int, inboundFilter ...int) (bool, error) {
	return s.update(inboundSvc, id, updated, limitHwid, clientUpdateScope{inboundIDs: inboundFilter})
}

// clientWithoutInbounds in the inbound ids of an update stands for the client itself, for one that is about
// to leave every inbound the ids do not name.
const clientWithoutInbounds = 0

// clientUpdateScope says how much of a client an update reaches.
type clientUpdateScope struct {
	// inboundIDs take the edit as it is, and empty means all. The others of the client get what it has once for
	// all its inbounds, as the record the core is built from does, and keep what it has of its own on each.
	inboundIDs []int
	// keepFlows: the caller sent no flow, so every inbound keeps its own and an unlinked record
	// keeps its stored one.
	keepFlows bool
	// dropPreSharedKey: a blank preshared key was sent as such, so it is removed and not kept.
	dropPreSharedKey bool
}

// namesInbounds: the edit is for these inbounds alone, which take a peer field as it was sent. The record
// mirrors one tunnel, so a value equal to its own says nothing about the others.
func (scope clientUpdateScope) namesInbounds() bool {
	return len(scope.inboundIDs) > 0 && !slices.Contains(scope.inboundIDs, clientWithoutInbounds)
}

// withValuesOf gives an edit the values a client can have differently on each inbound from the one it has there.
func withValuesOf(own, edited model.Client) model.Client {
	edited.PrivateKey, edited.PublicKey, edited.PreSharedKey = own.PrivateKey, own.PublicKey, own.PreSharedKey
	edited.AllowedIPs, edited.AllowedIPsByInbound, edited.KeepAlive = own.AllowedIPs, nil, own.KeepAlive
	edited.WireguardDevices, edited.WgDeviceLimit = model.CloneWireguardDevices(own.WireguardDevices), own.WgDeviceLimit
	edited.ForwardedPorts = own.ForwardedPorts
	return edited
}

// finishRename carries a client's new name to its inbounds that are still on the old one: those the edit was
// not for, and those where it failed. Record and usage row are one for all, so they would count for nobody.
func (s *ClientService) finishRename(inboundSvc *InboundService, id int, oldEmail string, inboundIDs []int) (bool, error) {
	record, err := s.GetByID(id)
	if err != nil || record.Email == oldEmail {
		return false, err
	}
	inbounds, indexes, err := readInboundsForClientWrite(database.GetDB(), inboundIDs)
	if err != nil {
		return false, err
	}
	var applies []inboundApply
	for _, inboundID := range inboundIDs {
		pos, found := indexes[inboundID].findFoldIndex(oldEmail)
		if !found || indexes[inboundID].spans[pos].email == record.Email {
			continue
		}
		applies = append(applies, inboundApply{id: inboundID, nodeID: inbounds[inboundID].NodeID, run: func() (bool, error) {
			return s.renameInboundClient(inboundSvc, inboundID, oldEmail, record)
		}})
	}
	return fanoutInboundApplies(applies)
}

func (s *ClientService) update(inboundSvc *InboundService, id int, updated model.Client, limitHwid int, scope clientUpdateScope) (bool, error) {
	if s.FromNodeSync {
		updated = updated.ForOtherPanel()
		// A master sends the whole peer, so one without a preshared key has none.
		scope.dropPreSharedKey = updated.PublicKey != "" && updated.PreSharedKey == ""
	}
	keepInboundFlows := scope.keepFlows
	generation := database.ConnectionGeneration()
	existing, err := s.GetByID(id)
	if err != nil {
		return false, err
	}
	defer watchClientChanges(clientChangeSourcePanel, existing.Email).record()
	inboundIds, err := s.GetInboundIdsForRecord(id)
	if err != nil {
		return false, err
	}
	// The rename rewrites the one shared client record, so every node holding
	// this client goes stale — not just the ones an inboundIds filter applies.
	attachedIds := append([]int(nil), inboundIds...)
	// A master sends each inbound its own edit, so its pushes leave the others alone.
	var unnamedIds []int
	if len(scope.inboundIDs) > 0 {
		allow := make(map[int]struct{}, len(scope.inboundIDs))
		for _, fid := range scope.inboundIDs {
			allow[fid] = struct{}{}
		}
		filtered := inboundIds[:0:0]
		for _, ibId := range inboundIds {
			if _, ok := allow[ibId]; ok {
				filtered = append(filtered, ibId)
			} else if !s.FromNodeSync {
				unnamedIds = append(unnamedIds, ibId)
			}
		}
		if len(filtered) == 0 && scope.namesInbounds() {
			return false, fmt.Errorf("%w for email: %s", ErrClientNotInInbound, existing.Email)
		}
		inboundIds = filtered
	}

	if strings.TrimSpace(updated.Email) == "" {
		return false, common.NewError("client email is required")
	}
	if !s.FromNodeSync {
		if err := validateClientEmail(updated.Email); err != nil {
			return false, err
		}
	}
	if err := checkEmailOnInbounds(attachedIds, updated.Email); err != nil {
		return false, err
	}
	if !s.FromNodeSync {
		if err := validateClientSubID(updated.SubID); err != nil {
			return false, err
		}
		if updated.TotalGB < 0 && updated.TotalGB != existing.TotalGB {
			return false, errNegativeQuota
		}
	}
	if err := validateClientRenewal(updated); err != nil {
		return false, err
	}
	if err := validateClientResetMax(updated.ResetMax); err != nil {
		return false, err
	}
	if err := validateClientTrafficReset(updated.TrafficReset, updated.TrafficResetDay); err != nil {
		return false, err
	}
	existingClientsByInbound := make(map[int][]model.Client, len(inboundIds))
	// The record's own value sent back is no edit: each tunnel keeps the one it has.
	if updated.KeepAlive != nil && (s.FromNodeSync || scope.namesInbounds() || *updated.KeepAlive != existing.KeepAlive) {
		for _, inboundID := range inboundIds {
			inbound, getErr := inboundSvc.GetInbound(inboundID)
			if getErr != nil {
				return false, fmt.Errorf("inbound %d: %w", inboundID, getErr)
			}
			clients, getErr := inboundSvc.GetClients(inbound)
			if getErr != nil {
				return false, fmt.Errorf("inbound %d: %w", inboundID, getErr)
			}
			existingClientsByInbound[inboundID] = clients
			if err := validateClientKeepAliveAgainstExisting(inbound.Protocol, updated, clients, existing.Email); err != nil {
				return false, fmt.Errorf("inbound %d: %w", inboundID, err)
			}
		}
	}
	normalizeClientTrafficReset(&updated)
	updated.ClientHostRuleIds = model.NormalizeClientHostRuleIds(updated.ClientHostRuleIds)
	if groupName := strings.TrimSpace(updated.Group); groupName != "" {
		group, err := database.EnsureClientGroup(database.GetDB(), groupName)
		if err != nil {
			return false, err
		}
		updated.Group = group.Name
	}
	if updated.SubID == "" {
		updated.SubID = existing.SubID
	}
	if updated.SubID == "" {
		updated.SubID = uuid.NewString()
	}
	updated.UpdatedAt = time.Now().UnixMilli()
	if updated.CreatedAt == 0 {
		updated.CreatedAt = existing.CreatedAt
	}

	// Keep the credentials a partial update leaves out, or fillProtocolDefaults rotates them. A new value still
	// rotates on purpose.
	if updated.ID == "" {
		updated.ID = existing.UUID
	}
	if updated.Password == "" {
		updated.Password = existing.Password
	}
	if updated.Auth == "" {
		updated.Auth = existing.Auth
	}
	if updated.Secret == "" {
		updated.Secret = existing.Secret
	}

	// A client the quota loop switched off comes back on when this update
	// restores a usable window, as BulkAdjust already does on a renewal (#5619).
	noteSwitch := clientSwitchNote(noteClientSwitch)
	if !updated.Enable && s.renewalReenables(existing.Email, updated.TotalGB, updated.ExpiryTime) {
		updated.Enable = true
		noteSwitch = stampClientSwitch
	}
	if updated.Enable == existing.Enable {
		noteSwitch = nil
	}

	if s.FromNodeSync && updated.Enable != existing.Enable {
		noteSwitch = nil
		if updated.Enable {
			judged := updated
			judged.Email = existing.Email
			kept, undone, err := clientsKeptOff(database.GetDB(), strings.TrimSpace(s.MasterGuid), s.SwitchesKnown, []model.Client{judged})
			if err != nil {
				return false, err
			}
			updated.Enable = len(kept) == 0
			if len(undone) > 0 {
				noteSwitch = noteClientSwitch
			}
		} else {
			defer notePushedSwitchOffs(strings.TrimSpace(s.MasterGuid), []string{updated.Email})
		}
	}

	if updated.Email != existing.Email {
		var collisionCount int64
		spellings := EmailSpellings([]string{updated.Email})
		if err := database.GetDB().Model(&model.ClientRecord{}).
			Where("id <> ? AND (LOWER(email) IN ? OR email IN ?)", id, spellings, spellings).
			Count(&collisionCount).Error; err != nil {
			return false, err
		}
		if collisionCount > 0 {
			return false, common.NewError("Duplicate email:", updated.Email)
		}
	}

	if updated.SubID != existing.SubID {
		var subCollision int64
		if err := database.GetDB().Model(&model.ClientRecord{}).
			Where("sub_id = ? AND id <> ?", updated.SubID, id).
			Count(&subCollision).Error; err != nil {
			return false, err
		}
		if subCollision > 0 {
			return false, common.NewError("Duplicate subId:", updated.SubID)
		}
	}

	var inboundFlows map[int]string
	if keepInboundFlows {
		updated.Flow = existing.Flow
	}
	if keepInboundFlows || len(unnamedIds) > 0 {
		if inboundFlows, err = inboundFlowOverrides(id); err != nil {
			return false, err
		}
	}

	tunnelCount, tcErr := tunnelInboundCount(inboundIds)
	if tcErr != nil {
		return false, tcErr
	}
	if tunnelCount > 1 {
		if err := checkSharedAddressEdit(inboundSvc, existing, updated, inboundIds); err != nil {
			return false, err
		}
	}
	// A master names the peer it wants on this one inbound, whatever the record here says.
	if !scope.namesInbounds() && (tunnelCount > 1 || tunnelCount == 1 && !s.FromNodeSync) {
		keepUnchangedPeerFields(&updated, existing)
		scope.dropPreSharedKey = scope.dropPreSharedKey && existing.PreSharedKey != ""
	}
	if !scope.namesInbounds() && updated.ForwardedPorts != nil && updated.ForwardedPortsSpec() == existing.ForwardedPorts {
		amneziaCount, err := inboundCountOf(inboundIds, model.AmneziaWG)
		if err != nil {
			return false, err
		}
		// Each of several inbounds has its own forwards, which only a changed spec replaces.
		if amneziaCount > 1 {
			updated.ForwardedPorts = nil
		}
	}

	if tunnelCount == 0 && len(inboundIds) > 0 && len(unnamedIds) == 0 && existing.Email != "" && updated.Email == existing.Email {
		if nr, handled, bErr := s.updateBatchedNonTunnel(inboundSvc, id, existing, updated, limitHwid, keepInboundFlows, inboundFlows, inboundIds, attachedIds, noteSwitch); handled {
			return nr, bErr
		}
	}

	forceRuntimeSync := false
	if updated.Enable && existing.Email != "" {
		if lacked, lErr := coreLacksClient(database.GetDB(), existing.Email); lErr == nil && lacked {
			forceRuntimeSync = true
		}
	}

	ownPasswords, err := loadInboundPasswords(database.GetDB(), id)
	if err != nil {
		return false, err
	}
	renamed := existing.Email != "" && updated.Email != existing.Email
	reached := slices.Concat(inboundIds, unnamedIds)
	if renamed {
		reached = attachedIds
	}
	onlyInCore, needRestart, err := s.mendDrift(inboundSvc, existing, reached, generation)
	if err != nil {
		return needRestart, err
	}
	// Built before any inbound is written, as in Create: fillProtocolDefaults
	// mints the shared credentials on the first inbound, later ones reuse them.
	targetIds := slices.Concat(inboundIds, unnamedIds)
	applies := make([]inboundApply, 0, len(targetIds))
	checks := make([]inboundApply, 0, len(targetIds))
	for _, ibId := range targetIds {
		unnamed := slices.Contains(unnamedIds, ibId)
		requestedFlow := updated.Flow
		if keepInboundFlows || unnamed {
			requestedFlow = inboundFlows[ibId]
		}

		var inbound *model.Inbound
		var getErr error
		if requestedFlow == "" && !unnamed {
			inbound, getErr = getInboundForClientPreparation(ibId, updated.Secret == "")
		} else {
			inbound, getErr = inboundSvc.GetInbound(ibId)
		}
		if getErr != nil {
			if errors.Is(getErr, gorm.ErrRecordNotFound) {
				if err := database.GetDB().
					Where("client_id = ? AND inbound_id = ?", id, ibId).
					Delete(&model.ClientInbound{}).Error; err != nil {
					return needRestart, err
				}
				continue
			}
			return needRestart, getErr
		}
		if existing.Email == "" {
			continue
		}
		clientForInbound := updated
		if unnamed {
			clients, err := inboundSvc.GetClients(inbound)
			if err != nil {
				return needRestart, fmt.Errorf("inbound %d: %w", ibId, err)
			}
			existingClientsByInbound[ibId] = clients
			if at := slices.IndexFunc(clients, func(c model.Client) bool { return strings.EqualFold(c.Email, existing.Email) }); at >= 0 {
				clientForInbound = withValuesOf(clients[at], updated)
			}
		}
		if own := ownPasswords[ibId]; unnamed && own != "" {
			clientForInbound.Password = own
		} else {
			s.keepInboundPassword(&clientForInbound, existing.Password, own, shadowsocksMethodOf(inbound))
		}
		if err := s.fillProtocolDefaultsAgainstExisting(&clientForInbound, inbound, existingClientsByInbound[ibId], existing.Email); err != nil {
			return needRestart, err
		}
		propagateMintedCredentials(&updated, clientForInbound)
		if inbound.Protocol == model.WireGuard && tunnelCount > 1 && !unnamed {
			clientForInbound.WireguardDevices = nil
		}
		clientForInbound.Flow = requestedFlow
		isTunnel := inbound.Protocol == model.WireGuard || inbound.Protocol == model.AmneziaWG
		if ips, ok := updated.AllowedIPsByInbound[ibId]; ok && !unnamed {
			clientForInbound.AllowedIPs = ips
		} else if (isTunnel && tunnelCount > 1 && !unnamed) || !addressesFitAmneziaWGInbound(clientForInbound.AllowedIPs, inbound) {
			// Blank keeps the address this inbound has: one address cannot serve two peers, and one
			// from another subnet would leave this peer unreachable.
			clientForInbound.AllowedIPs = nil
		}
		clientForInbound.AllowedIPsByInbound = nil
		if err := validateAmneziaWGClientWrite(inbound, []model.Client{clientForInbound}, existing.Email); err != nil {
			return needRestart, fmt.Errorf("inbound %d: %w", ibId, err)
		}
		var entry any = clientWithInboundFlow(clientForInbound, inbound)
		if isTunnel && scope.dropPreSharedKey && !unnamed {
			entry = clientWithoutPreSharedKey{Client: clientWithInboundFlow(clientForInbound, inbound)}
		}
		settingsPayload, mErr := json.Marshal(map[string][]any{"clients": {entry}})
		if mErr != nil {
			return needRestart, mErr
		}
		data := &model.Inbound{Id: ibId, Settings: string(settingsPayload)}
		checks = append(checks, inboundApply{id: ibId, nodeID: inbound.NodeID, run: func() (_ bool, err error) {
			defer s.recordClientNodeFailure(inbound.NodeID, &err)
			_, err = s.checkInboundClientEdit(inboundSvc, data, existing.Email)
			return false, err
		}})
		applies = append(applies, inboundApply{id: ibId, nodeID: inbound.NodeID, run: func() (bool, error) {
			return s.updateInboundClient(inboundSvc, data, existing.Email, forceRuntimeSync)
		}})
	}
	// With one inbound done and another refusing, saving again would not finish these: the old name is gone,
	// and a peer field that equals the record counts as unchanged.
	if len(checks) > 1 && (renamed || len(unnamedIds) > 0 || changesPeers(updated, scope)) {
		if _, err := fanoutInboundApplies(checks); err != nil {
			return needRestart, err
		}
	}
	// Each apply marks only its OWN node dirty, so between the first and last
	// one a merge could resurrect the pre-edit email as a second client.
	if err := markInboundNodesDirty(attachedIds); err != nil {
		return needRestart, err
	}
	applyRestart, applyErr := fanoutInboundApplies(applies)
	needRestart = needRestart || applyRestart
	// UpdateInboundClient renames the record atomically with each inbound's
	// settings JSON; this direct write only covers an update that reached no inbound.
	if applyErr == nil && updated.Email != existing.Email {
		// Zero rows when the inbound fan-out above already renamed the record and its history.
		applyErr = runSerializedTx(func(tx *gorm.DB) error {
			renamed := tx.Model(&model.ClientRecord{}).
				Where("id = ? AND email = ?", id, existing.Email).
				Update("email", updated.Email)
			if renamed.Error != nil || renamed.RowsAffected == 0 {
				return renamed.Error
			}
			return renameClientHistoryTx(tx, existing.Email, updated.Email, clientChangeSourcePanel, true)
		})
	}
	if renamed {
		renameRestart, renameErr := s.finishRename(inboundSvc, id, existing.Email, attachedIds)
		needRestart = needRestart || renameRestart
		applyErr = errors.Join(applyErr, renameErr)
	}
	if applyErr != nil {
		return needRestart, applyErr
	}
	if !updated.Enable && len(onlyInCore) > 0 {
		noteLocalXrayRevocations(onlyInCore)
		needRestart = true
	}

	if len(inboundIds) == 0 {
		merged := *existing
		merged.Email = updated.Email
		applyClientRecordMerge(&merged, updated.ToRecord())
		if updated.PreSharedKey == "" && !scope.dropPreSharedKey {
			merged.PreSharedKey = existing.PreSharedKey
		}
		keepAliveLegacy, keepAliveRange, keepAliveErr := model.KeepAliveStorage(merged.KeepAlive)
		if keepAliveErr != nil {
			return needRestart, keepAliveErr
		}
		updateFields := map[string]any{
			"sub_id":               merged.SubID,
			"uuid":                 merged.UUID,
			"password":             merged.Password,
			"auth":                 merged.Auth,
			"secret":               merged.Secret,
			"flow":                 merged.Flow,
			"security":             merged.Security,
			"client_host_rule_ids": model.EncodeClientHostRuleIds(merged.ClientHostRuleIds),
			"wg_devices":           encodeWireguardDevices(merged.WireguardDevices),
			"wg_device_limit":      merged.WgDeviceLimit,
			"wg_private_key":       merged.PrivateKey,
			"wg_public_key":        merged.PublicKey,
			"wg_allowed_ips":       merged.AllowedIPs,
			"wg_pre_shared_key":    merged.PreSharedKey,
			"wg_keep_alive":        keepAliveLegacy,
			"wg_keep_alive_range":  keepAliveRange,
			"limit_ip":             merged.LimitIP,
			"total_gb":             merged.TotalGB,
			"expiry_time":          merged.ExpiryTime,
			"tg_id":                merged.TgID,
			"comment":              merged.Comment,
			"reset":                merged.Reset,
			"reset_day":            merged.ResetDay,
			"reset_weekday":        merged.ResetWeekday,
			"reset_max":            merged.ResetMax,
			"traffic_reset":        merged.TrafficReset,
			"traffic_reset_day":    merged.TrafficResetDay,
		}
		provenanceNext := *existing
		transitionExistingClientProvenance(&provenanceNext, *existing, s.effectiveWriteOrigin(), s.MasterGuid, false, true, false)
		if provenanceNext.ReplicaOwnerGuid != existing.ReplicaOwnerGuid || provenanceNext.ReplicaProvenance != existing.ReplicaProvenance {
			updateFields["replica_owner_guid"] = provenanceNext.ReplicaOwnerGuid
			updateFields["replica_provenance"] = provenanceNext.ReplicaProvenance
		}
		if err := database.GetDB().Model(&model.ClientRecord{}).
			Where("id = ?", id).
			Updates(updateFields).Error; err != nil {
			return needRestart, err
		}
		if oldSub := strings.TrimSpace(existing.SubID); oldSub != "" && oldSub != strings.TrimSpace(merged.SubID) {
			if err := runSerializedTx(func(tx *gorm.DB) error { return deleteUnownedOrphanHWIDs(tx, []string{oldSub}) }); err != nil {
				return needRestart, err
			}
		}
		// No inbound left, so UpdateInboundClient never syncs the enforcement row the
		// renewal and auto-disable loops read (#7160).
		if err := inboundSvc.UpdateClientStat(database.GetDB(), merged.Email, merged.ToClient()); err != nil {
			return needRestart, err
		}
	}

	reverseStr := ""
	if updated.Reverse != nil && strings.TrimSpace(updated.Reverse.Tag) != "" {
		if b, mErr := json.Marshal(updated.Reverse); mErr == nil {
			reverseStr = string(b)
		}
	}
	if err := database.GetDB().Model(&model.ClientRecord{}).
		Where("id = ?", id).
		Update("reverse", reverseStr).Error; err != nil {
		return needRestart, err
	}

	// SyncInbound keeps the stored group when the settings carry none, so a node snapshot cannot wipe it. An
	// edit always carries the field, so clearing it is applied here.
	if err := runSerializedTx(func(tx *gorm.DB) error {
		return setClientGroup(tx, id, strings.TrimSpace(updated.Group))
	}); err != nil {
		return needRestart, err
	}

	// The AmneziaWG forwards too: the record merge keeps a stored spec when the settings
	// carry none, so a withdrawal is written here; nil (not sent) leaves it alone.
	if updated.ForwardedPorts != nil {
		if err := database.GetDB().Model(&model.ClientRecord{}).
			Where("id = ?", id).
			UpdateColumn("wg_forwarded_ports", updated.ForwardedPortsSpec()).Error; err != nil {
			return needRestart, err
		}
	}

	// As with the group above: SyncInbound keeps a stored ad-tag, so clearing the override is applied here.
	if err := database.GetDB().Model(&model.ClientRecord{}).
		Where("id = ?", id).
		UpdateColumn("ad_tag", updated.AdTag).Error; err != nil {
		return needRestart, err
	}

	// nil preserves the stored binding, empty clears it.
	if updated.ClientHostRuleIds != nil {
		if err := database.GetDB().Model(&model.ClientRecord{}).
			Where("id = ?", id).
			Update("client_host_rule_ids", model.EncodeClientHostRuleIds(updated.ClientHostRuleIds)).Error; err != nil {
			return needRestart, err
		}
	}

	// The usage row has what this edit wrote, or a cut-off by the limits since then, which has to stand.
	if err := database.GetDB().Model(&model.ClientRecord{}).
		Where("id = ?", id).
		UpdateColumn("enable", gorm.Expr("COALESCE((SELECT ct.enable FROM client_traffics ct WHERE ct.email = clients.email), ?)", updated.Enable)).
		Error; err != nil {
		return needRestart, err
	}
	if noteSwitch != nil {
		if err := noteSwitch(database.GetDB(), []string{updated.Email}, updated.Enable); err != nil {
			return needRestart, err
		}
	}

	if err := s.setClientLimitHwidByEmail(updated.Email, limitHwid); err != nil {
		return needRestart, err
	}

	if err := database.GetDB().Model(&model.ClientRecord{}).
		Where("id = ?", id).
		UpdateColumn("updated_at", time.Now().UnixMilli()).Error; err != nil {
		return needRestart, err
	}
	if !updated.Enable || s.FromNodeSync || (updated.TotalGB == existing.TotalGB && updated.ExpiryTime == existing.ExpiryTime) {
		return needRestart, nil
	}
	cutOff, err := cutOffWhileSaving(updated.Email, existing.TotalGB, existing.ExpiryTime)
	if err != nil || !cutOff {
		return needRestart, err
	}
	restored, err := s.restoreClients(inboundSvc, []string{updated.Email})
	return needRestart || restored, err
}

// clientDrift compares the settings of a client's inbounds with its links and record: lost are those that
// do not hold it, onlyInCore those that have it switched off while the core serves it.
func clientDrift(email string, inboundIDs []int) (lost []int, onlyInCore []*model.Inbound, err error) {
	if email == "" {
		return nil, nil, nil
	}
	db := database.GetDB()
	inbounds, indexes, err := readInboundsForClientWrite(db, inboundIDs)
	if err != nil {
		return nil, nil, err
	}
	for _, id := range inboundIDs {
		inbound, index := inbounds[id], indexes[id]
		if inbound == nil || index == nil {
			continue
		}
		pos, found := index.findFoldIndex(email)
		if !found {
			lost = append(lost, id)
			continue
		}
		if index.spans[pos].enable {
			continue
		}
		served, err := xrayServesAny(db, inbound, []string{email})
		if err != nil {
			return nil, nil, err
		}
		if served {
			onlyInCore = append(onlyInCore, inbound)
		}
	}
	return lost, onlyInCore, nil
}

// mendDrift attaches a client again where the settings lost it, so that an edit finds an entry, and returns
// the inbounds that have it switched off while the core serves it.
func (s *ClientService) mendDrift(inboundSvc *InboundService, existing *model.ClientRecord, inboundIDs []int, generation uint64) ([]*model.Inbound, bool, error) {
	lost, onlyInCore, err := clientDrift(existing.Email, inboundIDs)
	// A node answers its master with an error for a lost one, and gets the whole inbound.
	if err != nil || len(lost) == 0 || s.FromNodeSync {
		return onlyInCore, false, err
	}
	record := *existing
	records := []*model.ClientRecord{&record}
	bindings := newClientAttachBindings(generation, records)
	if bindings.links, err = clientLinksByInbound(existing.Id); err != nil {
		return onlyInCore, false, err
	}
	result, needRestart, err := s.bulkAttachRecords(inboundSvc, records, lost, &BulkAttachResult{}, bindings)
	if err == nil && len(result.Errors) > 0 {
		err = errors.New(strings.Join(result.Errors, "; "))
	}
	return onlyInCore, needRestart, err
}

func clientLinksByInbound(clientID int) (map[int]model.ClientInbound, error) {
	var links []model.ClientInbound
	if err := database.GetDB().Where("client_id = ?", clientID).Find(&links).Error; err != nil {
		return nil, err
	}
	byInbound := make(map[int]model.ClientInbound, len(links))
	for _, link := range links {
		byInbound[link.InboundId] = link
	}
	return byInbound, nil
}

func noteLocalXrayRevocations(inbounds []*model.Inbound) {
	for _, inbound := range inbounds {
		noteLocalXrayRevocation(inbound)
	}
}

type updateWritePlan struct {
	inbound      *model.Inbound
	prevSettings string
	newSettings  string
	oldClient    model.Client
	newClient    model.Client
	ssMethod     string
	changed      bool
}

func mapNumToInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, true
		}
	}
	return 0, false
}

func (s *ClientService) updateBatchedNonTunnel(
	inboundSvc *InboundService,
	id int,
	existing *model.ClientRecord,
	updated model.Client,
	limitHwid int,
	keepInboundFlows bool,
	inboundFlows map[int]string,
	inboundIds []int,
	attachedIds []int,
	noteSwitch clientSwitchNote,
) (bool, bool, error) {
	if !allLocalNonTunnelInbounds(inboundIds) {
		return false, false, nil
	}
	defer InvalidateSubData()
	unlock := lockInboundsSorted(inboundIds)
	defer unlock()

	var plans []updateWritePlan
	var onlyInCore []*model.Inbound
	lackedByCore := false
	nowMs := time.Now().UnixMilli()

	txErr := runSerializedTx(func(tx *gorm.DB) error {
		onlyInCore = nil
		inboundsByID, idxByID, err := loadInboundsForClientWrite(tx, inboundIds)
		if err != nil {
			return err
		}
		for _, ibId := range inboundIds {
			ib := inboundsByID[ibId]
			idx := idxByID[ibId]
			if ib == nil || ib.NodeID != nil || ib.Protocol == model.WireGuard || ib.Protocol == model.AmneziaWG || idx == nil || !idx.canSplice() {
				return errFallbackSlowPath
			}
			if _, found := idx.findFoldIndex(existing.Email); !found {
				return errFallbackSlowPath
			}
		}

		settingsUpdates := make([]inboundSettingsUpdate, 0, len(inboundIds))
		deltas := make([]inboundClientDelta, 0, len(inboundIds))
		plans = make([]updateWritePlan, 0, len(inboundIds))

		for _, ibId := range inboundIds {
			ib := inboundsByID[ibId]
			idx := idxByID[ibId]
			pos, _ := idx.findFoldIndex(existing.Email)
			sp := idx.spans[pos]
			rawSlice := idx.raw[sp.start:sp.end]

			var oldClient model.Client
			if err := json.Unmarshal([]byte(rawSlice), &oldClient); err != nil {
				return errFallbackSlowPath
			}
			var oldClientMap map[string]any
			if err := json.Unmarshal([]byte(rawSlice), &oldClientMap); err != nil {
				return errFallbackSlowPath
			}

			clientForInbound := updated
			if ib.Protocol.HasClientPassword() {
				s.keepInboundPassword(&clientForInbound, existing.Password, oldClient.Password, shadowsocksMethodOf(ib))
			}
			if err := s.fillProtocolDefaultsWithIdx(&clientForInbound, ib, idx); err != nil {
				return err
			}
			propagateMintedCredentials(&updated, clientForInbound)
			if keepInboundFlows {
				clientForInbound.Flow = inboundFlows[ibId]
			}
			clientForInbound = clientWithInboundFlowIdx(clientForInbound, ib, idx)
			if err := validateTuicClientEmails(ib.Protocol, []model.Client{clientForInbound}); err != nil {
				return err
			}
			if err := validateClientRequiredCredentials(ib.Protocol, clientForInbound); err != nil {
				return err
			}
			if clientForInbound.ID != oldClient.ID {
				if err := checkNewClientID(ib.Protocol, clientForInbound); err != nil {
					return err
				}
			}
			if clientForInbound.Flow != oldClient.Flow && !s.FromNodeSync {
				if err := checkNewClientFlow(ib.Protocol, clientForInbound); err != nil {
					return err
				}
			}

			preservedCreated, hasPreservedCreated := oldClientMap["created_at"]
			if hasPreservedCreated {
				if cInt, okNum := mapNumToInt64(preservedCreated); okNum {
					clientForInbound.CreatedAt = cInt
				}
			} else {
				clientForInbound.CreatedAt = nowMs
			}
			if strings.TrimSpace(clientForInbound.SubID) == "" {
				if prevSub, _ := oldClientMap["subId"].(string); strings.TrimSpace(prevSub) != "" {
					clientForInbound.SubID = prevSub
				} else {
					clientForInbound.SubID = random.NumLower(16)
				}
			}

			ssMethod := ""
			if ib.Protocol == model.Shadowsocks {
				ssMethod = idx.topMethod
			}
			encoded, newSpan, mErr := marshalClientWire(clientForInbound, ssMethod, nowMs)
			if mErr != nil {
				return mErr
			}
			var newMap map[string]any
			if err := json.Unmarshal(encoded, &newMap); err != nil {
				return err
			}
			if hasPreservedCreated {
				newMap["created_at"] = preservedCreated
			}
			if !oldClient.Enable && !clientForInbound.Enable {
				served, err := xrayServesAny(tx, ib, []string{existing.Email})
				if err != nil {
					return err
				}
				if served {
					onlyInCore = append(onlyInCore, ib)
				}
			}
			if sameClientConfigExceptUpdatedAt(oldClientMap, newMap) {
				ibCopy := *ib
				plans = append(plans, updateWritePlan{
					inbound:      &ibCopy,
					prevSettings: ib.Settings,
					newSettings:  ib.Settings,
					oldClient:    oldClient,
					newClient:    clientForInbound,
					ssMethod:     ssMethod,
					changed:      false,
				})
				continue
			}

			clientForInbound.UpdatedAt = nowMs
			if hasPreservedCreated {
				if _, okNum := mapNumToInt64(preservedCreated); !okNum {
					newMap["updated_at"] = nowMs
					encoded, mErr = json.Marshal(newMap)
					if mErr != nil {
						return mErr
					}
				}
			}
			newSettings, newIdx, okSplice := idx.spliceReplaceOne(pos, encoded, newSpan, ib.Protocol == model.VLESS)
			if !okSplice {
				return errFallbackSlowPath
			}
			ibCopy := *ib
			ibCopy.Settings = newSettings
			plans = append(plans, updateWritePlan{
				inbound:      &ibCopy,
				prevSettings: ib.Settings,
				newSettings:  newSettings,
				oldClient:    oldClient,
				newClient:    clientForInbound,
				ssMethod:     ssMethod,
				changed:      true,
			})
			settingsUpdates = append(settingsUpdates, inboundSettingsUpdate{
				inboundId:   ib.Id,
				newSettings: newSettings,
				newIdx:      newIdx,
			})
			deltas = append(deltas, inboundClientDelta{
				inboundId: ib.Id,
				protocol:  ib.Protocol,
				nodeID:    ib.NodeID,
				hasMeta:   true,
				changed:   []model.Client{clientForInbound},
			})
		}

		lacked, dErr := coreLacksClient(tx, existing.Email)
		if dErr != nil {
			return dErr
		}
		lackedByCore = lacked

		if err := inboundSvc.UpdateClientStat(tx, existing.Email, &updated); err != nil {
			return err
		}
		if err := commitInboundsSettingsBatch(tx, settingsUpdates); err != nil {
			return err
		}
		if err := s.ApplyMultiInboundClientDelta(tx, deltas); err != nil {
			return err
		}

		if len(attachedIds) > 0 {
			var nodeIDs []int
			for _, batch := range chunkInts(attachedIds, sqlInChunk) {
				var ids []int
				if err := tx.Model(&model.Inbound{}).
					Where("id IN ? AND node_id IS NOT NULL", batch).
					Distinct().Pluck("node_id", &ids).Error; err != nil {
					return err
				}
				nodeIDs = append(nodeIDs, ids...)
			}
			if len(nodeIDs) > 0 {
				nodeSvc := &NodeService{}
				for _, nid := range uniqueInts(nodeIDs) {
					if err := nodeSvc.MarkNodeDirtyTx(tx, nid); err != nil {
						return err
					}
				}
			}
		}

		reverseStr := ""
		if updated.Reverse != nil && strings.TrimSpace(updated.Reverse.Tag) != "" {
			if b, mErr := json.Marshal(updated.Reverse); mErr == nil {
				reverseStr = string(b)
			}
		}
		if err := setClientGroup(tx, id, strings.TrimSpace(updated.Group)); err != nil {
			return err
		}
		recCols := map[string]any{
			"reverse":    reverseStr,
			"ad_tag":     updated.AdTag,
			"enable":     updated.Enable,
			"updated_at": nowMs,
		}
		if updated.ForwardedPorts != nil {
			recCols["wg_forwarded_ports"] = updated.ForwardedPortsSpec()
		}
		if updated.ClientHostRuleIds != nil {
			recCols["client_host_rule_ids"] = model.EncodeClientHostRuleIds(updated.ClientHostRuleIds)
		}
		if err := tx.Model(&model.ClientRecord{}).Where("id = ?", id).Updates(recCols).Error; err != nil {
			return err
		}
		if noteSwitch != nil {
			if err := noteSwitch(tx, []string{updated.Email}, updated.Enable); err != nil {
				return err
			}
		}
		if limitHwid > 0 || existing.LimitHwid != limitHwid {
			if err := s.setClientLimitHwidByEmailTx(tx, updated.Email, limitHwid); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(txErr, errFallbackSlowPath) {
		return false, false, nil
	}
	if txErr != nil {
		return false, true, txErr
	}
	needRestart := len(onlyInCore) > 0
	noteLocalXrayRevocations(onlyInCore)
	activePlans := make([]updateWritePlan, 0, len(plans))
	for i := range plans {
		wp := plans[i]
		if !wp.changed && (!lackedByCore || !wp.newClient.Enable) {
			continue
		}
		if wp.inbound.Protocol != model.MTProto &&
			wp.inbound.Protocol != model.TUIC &&
			wp.oldClient.Enable && wp.newClient.Enable &&
			wp.oldClient.Reverse == nil && wp.newClient.Reverse == nil &&
			!lackedByCore &&
			!clientRuntimeConfigChanged(&wp.oldClient, &wp.newClient) {
			continue
		}
		activePlans = append(activePlans, wp)
	}
	if len(activePlans) == 0 {
		return needRestart, true, nil
	}

	planIDs := make([]int, len(activePlans))
	for i := range activePlans {
		planIDs[i] = activePlans[i].inbound.Id
	}
	var errs []error
	outcomes, panics := fanoutInboundResults(planIDs, localFanoutConcurrency, func(i int) inboundApplyOutcome {
		wp := activePlans[i]
		if virtualtunnel.IsVirtualInboundProtocol(wp.inbound.Protocol) {
			if err := virtualtunnel.ReconcileInbound(wp.inbound.Id); err != nil {
				return inboundApplyOutcome{err: fmt.Errorf("inbound %d: %w", wp.inbound.Id, err)}
			}
			return inboundApplyOutcome{}
		}
		revoking := clientEditRevokesAccess(&wp.oldClient, &wp.newClient)
		rt, push, _, perr := inboundSvc.nodePushPlan(wp.inbound)
		if perr != nil {
			if revoking {
				noteLocalXrayRevocation(wp.inbound)
			}
			return inboundApplyOutcome{err: fmt.Errorf("inbound %d: %w", wp.inbound.Id, perr)}
		}
		var out inboundApplyOutcome
		if !push {
			if revoking {
				noteLocalXrayRevocation(wp.inbound)
			}
			out.needRestart = true
		} else if wp.inbound.Protocol == model.MTProto {
			inboundSvc.applyLocalMtproto(wp.inbound.Id)
		} else if wp.inbound.Protocol == model.TUIC {
			inboundSvc.applyLocalTuic(wp.inbound.Id)
		} else {
			if wp.oldClient.Enable {
				err1 := rt.RemoveUser(context.Background(), wp.inbound, existing.Email)
				if err1 == nil {
					if !wp.newClient.Enable && endDroppedClientSessions(wp.inbound) {
						out.needRestart = true
					}
				} else if !strings.Contains(err1.Error(), fmt.Sprintf("User %s not found.", existing.Email)) {
					if revoking {
						noteLocalXrayRevocation(wp.inbound)
					}
					out.needRestart = true
				}
			}
			if wp.newClient.Enable {
				if err1 := rt.AddUser(context.Background(), wp.inbound, coreUserFromClient(&wp.newClient, wp.ssMethod)); err1 != nil {
					out.needRestart = true
				}
			}
		}
		return out
	})
	for i, out := range outcomes {
		if panics[i] != nil {
			needRestart = true
			errs = append(errs, panics[i])
			continue
		}
		if out.needRestart {
			needRestart = true
		}
		if out.err != nil {
			errs = append(errs, out.err)
		}
	}
	return needRestart, true, errors.Join(errs...)
}

var errClientDeleteIncarnationChanged = errors.New("client changed while deletion was in progress")

func (s *ClientService) Delete(inboundSvc *InboundService, id int, keepTraffic bool) (bool, error) {
	return s.deleteClient(context.Background(), inboundSvc, id, keepTraffic, "", "")
}

func (s *ClientService) deleteClient(ctx context.Context, inboundSvc *InboundService, id int, keepTraffic bool, email, identity string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	existing, err := s.GetByID(id)
	if err != nil {
		return false, err
	}
	if identity != "" && (existing.Email != email || existing.ClientDeleteVersion() != identity) {
		return false, errClientDeleteIncarnationChanged
	}
	target := clientDeleteTarget{id: id, identity: identity, rows: &nodeDeleteIdentities{}}
	tombstoneClientEmail(existing.Email)

	inboundIds, err := s.GetInboundIdsForRecord(id)
	if err != nil {
		withdrawClientTombstones(existing.Email)
		return false, err
	}

	applies := make([]inboundApply, 0, len(inboundIds))
	var delErrs []error
	if existing.Email != "" && len(inboundIds) > 0 {
		nodeByID := make(map[int]*int, len(inboundIds))
		existsByID := make(map[int]struct{}, len(inboundIds))
		for _, batch := range chunkInts(uniqueInts(inboundIds), sqlInChunk) {
			var rows []struct {
				Id     int
				NodeID *int
			}
			if qErr := database.GetDB().Model(&model.Inbound{}).Select("id, node_id").Where("id IN ?", batch).Find(&rows).Error; qErr != nil {
				withdrawClientTombstones(existing.Email)
				return false, qErr
			}
			for _, r := range rows {
				existsByID[r.Id] = struct{}{}
				nodeByID[r.Id] = r.NodeID
			}
		}
		for _, ibId := range inboundIds {
			if _, ok := existsByID[ibId]; !ok {
				continue
			}
			// Delete by email, the stable identity: it removes every matching entry even when
			// the stored credential drifted from the inbound JSON or the email is duplicated.
			applies = append(applies, inboundApply{id: ibId, nodeID: nodeByID[ibId], run: func() (bool, error) {
				nr, delErr := s.delInboundClientByEmail(ctx, inboundSvc, ibId, existing.Email, keepTraffic, true, &target)
				// The client is already absent from this inbound (data drift or a
				// retried delete). Skip it — deletion stays idempotent.
				if errors.Is(delErr, ErrClientNotInInbound) {
					return nr, nil
				}
				return nr, delErr
			}})
		}
	}
	needRestart, applyErr := fanoutInboundApplies(applies)
	if applyErr != nil {
		delErrs = append(delErrs, applyErr)
	}
	// A failed inbound still holds the client, so the record stays for the next delete to retry. The tombstone
	// goes with it, or the next node merge would finish the deletion.
	if len(delErrs) > 0 {
		withdrawClientTombstones(existing.Email)
		return needRestart, errors.Join(delErrs...)
	}
	if identity != "" {
		if needRestart {
			// The caller can schedule the restart while the bound row still carries the UUID.
			withdrawClientTombstones(existing.Email)
			return true, runtime.DeleteInventoryUnavailable
		}
		if err := s.removeBoundVLESSRemnants(ctx, existing, target); err != nil {
			withdrawClientTombstones(existing.Email)
			return false, err
		}
	}

	var promotedReplicaNodes []int
	if err := runSerializedTxThen(func(tx *gorm.DB) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// A later create can commit while this delete's node turn is waiting.
		var current struct {
			ID    int
			SubID string
		}
		if err := tx.Model(&model.ClientRecord{}).Select("id", "sub_id").Where("email = ?", existing.Email).Scan(&current).Error; err != nil {
			return err
		}
		if current.ID == 0 {
			return nil
		}
		if current.ID != id {
			return errClientDeleteIncarnationChanged
		}
		if identity != "" {
			if err := target.check(tx, existing.Email); err != nil {
				return err
			}
		}
		var attached []int
		if err := tx.Table("client_inbounds").
			Joins("JOIN clients ON clients.id = client_inbounds.client_id").
			Joins("JOIN inbounds ON inbounds.id = client_inbounds.inbound_id").
			Where("clients.id = ? OR clients.email = ?", id, existing.Email).
			Limit(1).Pluck("client_inbounds.client_id", &attached).Error; err != nil {
			return err
		}
		if len(attached) != 0 {
			return nil
		}
		var promoteErr error
		promotedReplicaNodes, promoteErr = promoteClientReplicaRetirementsTx(tx, []int{id})
		if promoteErr != nil {
			return promoteErr
		}
		if existing.Email != "" {
			if err := adjustGroupBaselinesForRemovedTraffic(tx, []string{existing.Email}); err != nil {
				return err
			}
		}
		if err := tx.Where("client_id = ?", id).Delete(&model.ClientInbound{}).Error; err != nil {
			return err
		}
		if err := tx.Where("client_id = ?", id).Delete(&model.ClientExternalLink{}).Error; err != nil {
			return err
		}
		res := tx.Delete(&model.ClientRecord{}, id)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return errors.New("client record missing during final deletion")
		}
		if trimmedSubID := strings.TrimSpace(current.SubID); trimmedSubID != "" {
			if err := deleteUnownedOrphanHWIDs(tx, []string{trimmedSubID}); err != nil {
				return err
			}
		}
		if !keepTraffic && existing.Email != "" {
			return deleteFinalOrphanTraffic(tx, []string{existing.Email})
		}
		return nil
	}, func() { NotifyReplicaRetirementsPending(promotedReplicaNodes...) }); err != nil {
		withdrawClientTombstones(existing.Email)
		return needRestart, err
	}
	return needRestart, nil
}

// clientsOnTunnels returns which of the client records are on a WireGuard or AmneziaWG inbound.
func clientsOnTunnels(recordIDs []int) (map[int]bool, error) {
	onTunnel := make(map[int]bool, len(recordIDs))
	for _, batch := range chunkInts(recordIDs, sqlInChunk) {
		var ids []int
		if err := database.GetDB().Model(&model.ClientInbound{}).
			Joins("JOIN inbounds ON inbounds.id = client_inbounds.inbound_id").
			Where("client_inbounds.client_id IN ? AND inbounds.protocol IN ?", batch, []model.Protocol{model.WireGuard, model.AmneziaWG}).
			Distinct().Pluck("client_inbounds.client_id", &ids).Error; err != nil {
			return nil, err
		}
		for _, id := range ids {
			onTunnel[id] = true
		}
	}
	return onTunnel, nil
}

// dropTunnelAddresses clears what a client off every tunnel has left from the last one: nothing
// reserves those addresses any more, so its next inbound assigns free ones.
func dropTunnelAddresses(client *model.Client) {
	client.AllowedIPs = nil
	client.WireguardDevices = model.CloneWireguardDevices(client.WireguardDevices)
	for i := range client.WireguardDevices {
		client.WireguardDevices[i].AllowedIPs = nil
	}
}

// placeTunnelAddresses leaves client the addresses it is to have on inbound: those named for it, or
// its own where they can work. The add assigns one where none is left.
func placeTunnelAddresses(client *model.Client, inbound *model.Inbound) {
	if ips, named := client.AllowedIPsByInbound[inbound.Id]; named {
		client.AllowedIPs = ips
	} else if !addressesFitAmneziaWGInbound(client.AllowedIPs, inbound) {
		client.AllowedIPs = nil
	}
	client.AllowedIPsByInbound = nil
}

// tunnelInboundCount reports how many of inboundIds are WireGuard/AmneziaWG,
// i.e. how many independent peers one shared field set would be written to.
func tunnelInboundCount(inboundIds []int) (int64, error) {
	return inboundCountOf(inboundIds, model.WireGuard, model.AmneziaWG)
}

func inboundCountOf(inboundIds []int, protocols ...model.Protocol) (int64, error) {
	if len(inboundIds) == 0 {
		return 0, nil
	}
	var n int64
	err := database.GetDB().Model(&model.Inbound{}).
		Where("id IN ? AND protocol IN ?", inboundIds, protocols).
		Count(&n).Error
	return n, err
}

// addressesFitAmneziaWGInbound reports whether every address is inside the inbound's own subnets. A peer
// with an address inherited from another inbound could never connect.
func addressesFitAmneziaWGInbound(addrs []string, ib *model.Inbound) bool {
	if ib.Protocol != model.AmneziaWG || len(addrs) == 0 {
		return true
	}
	v4Base, v6Base, err := defaultAmneziaWGSubnetBases(ib.Settings)
	if err != nil {
		return false
	}
	bases := make([]netip.Prefix, 0, 2)
	for _, base := range []string{v4Base, v6Base} {
		if base == "" {
			continue
		}
		prefix, pErr := netip.ParsePrefix(base)
		if pErr != nil {
			return false
		}
		bases = append(bases, prefix)
	}
	for _, a := range addrs {
		host := wireguardHostAddr(a)
		if !host.IsValid() {
			return false
		}
		fits := false
		for _, prefix := range bases {
			if prefix.Contains(host) {
				fits = true
				break
			}
		}
		if !fits {
			return false
		}
	}
	return true
}

// readdable: an email that exists is the same client only to a caller who knows its subscription ID.
func readdable(stored *model.ClientRecord, subID string) bool {
	return stored != nil && stored.SubID != "" && stored.SubID == subID
}

func checkSubIDFree(db *gorm.DB, subID, email string) error {
	if subID == "" {
		return nil
	}
	var taken int64
	if err := db.Model(&model.ClientRecord{}).
		Where("sub_id = ? AND LOWER(email) <> LOWER(?)", subID, email).
		Count(&taken).Error; err != nil {
		return err
	}
	if taken > 0 {
		return common.NewError("subId already in use:", subID)
	}
	return nil
}

// checkInboundsExist names the first inbound that is gone, before anything is written.
func checkInboundsExist(ids []int) error {
	var found []int
	for _, batch := range chunkInts(ids, sqlInChunk) {
		var known []int
		if err := database.GetDB().Model(&model.Inbound{}).Where("id IN ?", batch).Pluck("id", &known).Error; err != nil {
			return err
		}
		found = append(found, known...)
	}
	for _, id := range ids {
		if !slices.Contains(found, id) {
			return fmt.Errorf("inbound %d: %w", id, gorm.ErrRecordNotFound)
		}
	}
	return nil
}

// reuseStored gives a client that is added again what it has: readd saved what the request changes, and
// the links its owner holds go on working. What a master sends stands: only its blanks are filled.
func (s *ClientService) reuseStored(client *model.Client, stored *model.ClientRecord) {
	if !s.FromNodeSync {
		var limitHwid int
		fillAbsentClientFields(stored, client, &limitHwid, payloadKeys{})
	}
	for _, credential := range []struct {
		sent   *string
		stored string
	}{{&client.ID, stored.UUID}, {&client.Auth, stored.Auth}, {&client.Secret, stored.Secret}} {
		if *credential.sent == "" || (!s.FromNodeSync && credential.stored != "") {
			*credential.sent = credential.stored
		}
	}
	client.Password = cmp.Or(client.Password, stored.Password)
}

// reusePassword is the part of reuseStored that depends on the inbound: a Shadowsocks 2022 cipher
// takes only keys of its own size.
func (s *ClientService) reusePassword(client *model.Client, inbound *model.Inbound, stored *model.ClientRecord) {
	if !s.FromNodeSync && validShadowsocksClientKey(shadowsocksMethodOf(inbound), stored.Password) {
		client.Password = stored.Password
	}
}

func propagateMintedCredentials(dst *model.Client, src model.Client) {
	if dst.ID == "" {
		dst.ID = src.ID
	}
	if dst.Password == "" {
		dst.Password = src.Password
	}
	if dst.Auth == "" {
		dst.Auth = src.Auth
	}
	if dst.Secret == "" {
		dst.Secret = src.Secret
	}
	propagateMintedDeviceCredentials(dst.WireguardDevices, src.WireguardDevices)
}

func propagateMintedDeviceCredentials(dst, src []model.WireguardDevice) {
	if len(dst) != len(src) {
		return
	}
	for i := range dst {
		if dst[i].Id == "" {
			dst[i].Id = src[i].Id
		}
		if dst[i].PrivateKey == "" {
			dst[i].PrivateKey = src[i].PrivateKey
		}
		if dst[i].PublicKey == "" {
			dst[i].PublicKey = src[i].PublicKey
		}
		if dst[i].PreSharedKey == "" {
			dst[i].PreSharedKey = src[i].PreSharedKey
		}
	}
}

// Attach applies the client to every requested inbound: one failing inbound no
// longer aborts the others, so the error can name several and needRestart holds.
func (s *ClientService) Attach(inboundSvc *InboundService, id int, inboundIds []int) (bool, error) {
	generation := database.ConnectionGeneration()
	existing, err := s.GetByID(id)
	if err != nil {
		return false, err
	}
	return s.attachRecord(inboundSvc, existing, inboundIds, generation, nil)
}

// newInboundValues is what an attach names for the new inbounds: the values a client can have differently on
// each. The rest is the client's own and comes from its record.
type newInboundValues struct {
	sent model.Client
	keys payloadKeys
}

func (v *newInboundValues) putOn(client *model.Client) {
	if v.keys.has("flow") {
		client.Flow = v.sent.Flow
	}
	if v.sent.PrivateKey != "" || v.sent.PublicKey != "" {
		client.PrivateKey, client.PublicKey = v.sent.PrivateKey, v.sent.PublicKey
	}
	if v.keys.has("preSharedKey") {
		client.PreSharedKey = v.sent.PreSharedKey
	}
	if v.sent.KeepAlive != nil {
		client.KeepAlive = v.sent.KeepAlive
	}
	if v.keys.has("wgDeviceLimit") {
		client.WgDeviceLimit = v.sent.WgDeviceLimit
	}
	client.ForwardedPorts = v.sent.ForwardedPorts
	client.AllowedIPsByInbound = v.sent.AllowedIPsByInbound
}

func (s *ClientService) attachRecord(inboundSvc *InboundService, existing *model.ClientRecord, inboundIds []int, generation uint64, named *newInboundValues) (bool, error) {
	inboundIds = uniqueInts(inboundIds)
	currentIds, err := s.GetInboundIdsForRecord(existing.Id)
	if err != nil {
		return false, err
	}
	have := make(map[int]struct{}, len(currentIds))
	for _, x := range currentIds {
		have[x] = struct{}{}
	}
	targetIDs := make([]int, 0, len(inboundIds))
	for _, ibId := range inboundIds {
		if _, attached := have[ibId]; !attached {
			targetIDs = append(targetIDs, ibId)
		}
	}
	if len(targetIDs) == 0 {
		return false, nil
	}

	clientWire := existing.ToClient()
	flow, ffErr := s.EffectiveFlow(nil, existing.Id)
	if ffErr != nil {
		return false, ffErr
	}
	clientWire.Flow = flow
	clientWire.UpdatedAt = time.Now().UnixMilli()
	// A forward is a listener on the target inbound's host, so only one named for it counts: carried
	// over, it would let a node-reported client choose ports on this host.
	clientWire.ForwardedPorts = nil
	if named != nil {
		named.putOn(clientWire)
	}
	bindings := newClientAttachBindings(generation, []*model.ClientRecord{existing})
	bindings.prepare(clientWire)

	if nr, handled, bErr := s.attachBatchedNonTunnel(inboundSvc, *clientWire, targetIDs, bindings); handled {
		return nr, bErr
	}

	onTunnel, err := clientsOnTunnels([]int{existing.Id})
	if err != nil {
		return false, err
	}
	if !onTunnel[existing.Id] {
		dropTunnelAddresses(clientWire)
	}

	trafficDisabled, _ := isClientTrafficDisabled(database.GetDB(), existing.Email)
	adds := make([]*model.Inbound, 0, len(targetIDs))
	for _, ibId := range targetIDs {
		inbound, getErr := inboundSvc.GetInbound(ibId)
		if getErr != nil {
			return false, fmt.Errorf("inbound %d: %w", ibId, getErr)
		}
		copyClient := *clientWire
		prepareWireguardDeviceAddresses(&copyClient, inbound)
		placeTunnelAddresses(&copyClient, inbound)
		if err := s.fillAttachProtocolDefaults(&copyClient, inbound); err != nil {
			return false, fmt.Errorf("inbound %d: %w", ibId, err)
		}
		propagateMintedCredentials(clientWire, copyClient)
		clientWire.PrivateKey, clientWire.PublicKey = copyClient.PrivateKey, copyClient.PublicKey
		if trafficDisabled {
			copyClient.Enable = false
		}
		settingsPayload, mErr := json.Marshal(map[string][]model.Client{"clients": {copyClient}})
		if mErr != nil {
			return false, fmt.Errorf("inbound %d: %w", ibId, mErr)
		}
		adds = append(adds, &model.Inbound{Id: ibId, Settings: string(settingsPayload), NodeID: inbound.NodeID})
	}
	return s.fanoutInboundClientAdds(inboundSvc, adds, bindings)
}

func (s *ClientService) attachBatchedNonTunnel(inboundSvc *InboundService, client model.Client, targetIDs []int, bindings *clientAttachBindings) (bool, bool, error) {
	if !allLocalNonTunnelInbounds(targetIDs) {
		return false, false, nil
	}
	locks, unlock := lockInboundsSortedWithLocks(targetIDs)
	defer unlock()

	var plans []createWritePlan
	var errs []error
	var nextOrphanOffsets map[int]int
	trafficEnabled := client.Enable
	nowMs := client.UpdatedAt

	txErr := runSerializedTx(func(tx *gorm.DB) error {
		if err := bindings.check(tx, []string{client.Email}); err != nil {
			return err
		}
		inboundsByID, idxByID, err := loadInboundsForClientWrite(tx, targetIDs)
		if err != nil {
			return err
		}
		for _, ibId := range targetIDs {
			ib := inboundsByID[ibId]
			if ib == nil {
				return fmt.Errorf("inbound %d: %w", ibId, gorm.ErrRecordNotFound)
			}
			if ib.NodeID != nil || ib.Protocol == model.WireGuard || ib.Protocol == model.AmneziaWG {
				return errFallbackSlowPath
			}
		}

		var prunedOrphans map[int]bool
		idxByID, nextOrphanOffsets, prunedOrphans, err = compactAddOrphansBatched(tx, idxByID, locks, targetIDs)
		if err != nil {
			return err
		}

		hasTrafficRow := false
		if client.Email != "" {
			var enables []bool
			if err := tx.Model(xray.ClientTraffic{}).Where("email = ?", client.Email).Limit(1).Pluck("enable", &enables).Error; err != nil {
				return err
			}
			if len(enables) > 0 {
				hasTrafficRow = true
				trafficEnabled = enables[0]
			}
		}

		settingsUpdates := make([]inboundSettingsUpdate, 0, len(targetIDs))
		deltas := make([]inboundClientDelta, 0, len(targetIDs))
		for _, ibId := range targetIDs {
			ib := inboundsByID[ibId]
			idx := idxByID[ibId]
			clientForInbound := client
			if err := s.fillProtocolDefaultsWithIdx(&clientForInbound, ib, idx); err != nil {
				return fmt.Errorf("inbound %d: %w", ibId, err)
			}
			propagateMintedCredentials(&client, clientForInbound)
			if err := validateTuicClientEmails(ib.Protocol, []model.Client{clientForInbound}); err != nil {
				return fmt.Errorf("inbound %d: %w", ibId, err)
			}
			finalClient := clientWithInboundFlowIdx(clientForInbound, ib, idx)
			if err := s.validateNewClient(ib.Protocol, finalClient); err != nil {
				errs = append(errs, fmt.Errorf("inbound %d: %w", ibId, err))
				continue
			}

			if idx != nil && idx.canSplice() {
				if idx.hasFoldEmail(finalClient.Email) {
					if prunedOrphans[ibId] {
						settingsUpdates = append(settingsUpdates, inboundSettingsUpdate{
							inboundId:   ib.Id,
							newSettings: idx.raw,
							newIdx:      idx,
						})
					}
					continue
				}
				ssMethod := ""
				if ib.Protocol == model.Shadowsocks {
					ssMethod = idx.topMethod
				}
				encoded, sp, mErr := marshalClientWire(finalClient, ssMethod, nowMs)
				if mErr != nil {
					errs = append(errs, fmt.Errorf("inbound %d: %w", ibId, mErr))
					continue
				}
				newSettings, newIdx := idx.spliceAppend([][]byte{encoded}, []clientSpan{sp})
				prevSettings := ib.Settings
				ibCopy := *ib
				ibCopy.Settings = newSettings
				plans = append(plans, createWritePlan{
					inbound:      &ibCopy,
					prevSettings: prevSettings,
					newSettings:  newSettings,
					client:       finalClient,
					ssMethod:     ssMethod,
				})
				settingsUpdates = append(settingsUpdates, inboundSettingsUpdate{
					inboundId:   ib.Id,
					newSettings: newSettings,
					newIdx:      newIdx,
				})
				deltas = append(deltas, inboundClientDelta{
					inboundId: ib.Id,
					protocol:  ib.Protocol,
					nodeID:    ib.NodeID,
					hasMeta:   true,
					changed:   []model.Client{finalClient},
				})
				continue
			}

			doc, dErr := parseRawSettingsDoc(ib.Settings)
			if dErr != nil {
				errs = append(errs, fmt.Errorf("inbound %d: %w", ibId, dErr))
				continue
			}
			dupOnInbound := false
			for i := range doc.rawClients {
				if em := doc.clientHeaderAt(i).Email; em != "" && strings.EqualFold(em, finalClient.Email) {
					dupOnInbound = true
					break
				}
			}
			if dupOnInbound {
				continue
			}
			ssMethod := ""
			if ib.Protocol == model.Shadowsocks {
				ssMethod = doc.topString("method")
			}
			encoded, _, mErr := marshalClientWire(finalClient, ssMethod, nowMs)
			if mErr != nil {
				errs = append(errs, fmt.Errorf("inbound %d: %w", ibId, mErr))
				continue
			}
			doc.hasClients = true
			doc.rawClients = append(doc.rawClients, json.RawMessage(encoded))
			newSettings, eErr := doc.encodeCompact()
			if eErr != nil {
				errs = append(errs, fmt.Errorf("inbound %d: %w", ibId, eErr))
				continue
			}
			prevSettings := ib.Settings
			ibCopy := *ib
			ibCopy.Settings = newSettings
			plans = append(plans, createWritePlan{
				inbound:      &ibCopy,
				prevSettings: prevSettings,
				newSettings:  newSettings,
				client:       finalClient,
				ssMethod:     ssMethod,
			})
			settingsUpdates = append(settingsUpdates, inboundSettingsUpdate{
				inboundId:   ib.Id,
				newSettings: newSettings,
			})
			deltas = append(deltas, inboundClientDelta{
				inboundId: ib.Id,
				protocol:  ib.Protocol,
				nodeID:    ib.NodeID,
				hasMeta:   true,
				changed:   []model.Client{finalClient},
			})
		}

		if len(plans) > 0 {
			if !hasTrafficRow && plans[0].client.Email != "" {
				if err := inboundSvc.AddClientStat(tx, plans[0].inbound.Id, &plans[0].client); err != nil {
					return err
				}
			}
			if err := commitInboundsSettingsBatch(tx, settingsUpdates); err != nil {
				return err
			}
			if err := s.ApplyMultiInboundClientDelta(tx, deltas); err != nil {
				return err
			}
		} else if len(settingsUpdates) > 0 {
			if err := commitInboundsSettingsBatch(tx, settingsUpdates); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(txErr, errFallbackSlowPath) {
		return false, false, nil
	}
	if txErr != nil {
		return false, true, txErr
	}
	defer InvalidateSubData()
	for ibId, next := range nextOrphanOffsets {
		if lk := locks[ibId]; lk != nil {
			lk.orphanOffset = next
		}
	}
	needRestart := false
	if len(plans) > 0 {
		planIDs := make([]int, len(plans))
		for i := range plans {
			planIDs[i] = plans[i].inbound.Id
		}
		outcomes, panics := fanoutInboundResults(planIDs, localFanoutConcurrency, func(i int) inboundApplyOutcome {
			wp := plans[i]
			rt, push, _, perr := inboundSvc.nodePushPlan(wp.inbound)
			if perr != nil {
				return inboundApplyOutcome{err: fmt.Errorf("inbound %d: %w", wp.inbound.Id, perr)}
			}
			var out inboundApplyOutcome
			if !push {
				out.needRestart = true
			} else if wp.inbound.Protocol == model.MTProto {
				inboundSvc.applyLocalMtproto(wp.inbound.Id)
			} else if wp.inbound.Protocol == model.TUIC {
				inboundSvc.applyLocalTuic(wp.inbound.Id)
			} else if wp.client.Enable && trafficEnabled {
				op := runtime.UserAddOp{
					User:    coreUserFromClient(&wp.client, wp.ssMethod),
					Replace: true,
				}
				if localBatchAddUsers(rt, wp.inbound, []runtime.UserAddOp{op}) {
					out.needRestart = true
				}
			}
			return out
		})
		for i, out := range outcomes {
			if panics[i] != nil {
				needRestart = true
				errs = append(errs, panics[i])
				continue
			}
			if out.needRestart {
				needRestart = true
			}
			if out.err != nil {
				errs = append(errs, out.err)
			}
		}
	}
	return needRestart, true, errors.Join(errs...)
}

func (s *ClientService) CreateOne(inboundSvc *InboundService, inboundId int, client model.Client) (bool, error) {
	return s.Create(inboundSvc, &ClientCreatePayload{
		Client:     client,
		InboundIds: []int{inboundId},
	})
}

func (s *ClientService) DetachByEmail(inboundSvc *InboundService, inboundId int, email string) (bool, error) {
	if email == "" {
		return false, common.NewError("client email is required")
	}
	rec, err := s.GetRecordByEmail(nil, email)
	if err != nil {
		return false, err
	}
	return s.Detach(inboundSvc, rec.Id, []int{inboundId})
}

func (s *ClientService) AttachByEmail(inboundSvc *InboundService, email string, inboundIds []int) (bool, error) {
	return s.AttachByEmailJSON(inboundSvc, email, inboundIds, nil)
}

// AttachByEmailJSON attaches a client with the values its JSON names for the new inbounds, if there is one.
func (s *ClientService) AttachByEmailJSON(inboundSvc *InboundService, email string, inboundIds []int, client []byte) (bool, error) {
	if email == "" {
		return false, common.NewError("client email is required")
	}
	generation := database.ConnectionGeneration()
	rec, err := s.GetRecordByEmail(nil, email)
	if err != nil {
		return false, err
	}
	if len(client) == 0 {
		return s.attachRecord(inboundSvc, rec, inboundIds, generation, nil)
	}
	named := &newInboundValues{keys: clientPayloadKeys(client)}
	if err := json.Unmarshal(client, &named.sent); err != nil {
		return false, err
	}
	return s.attachRecord(inboundSvc, rec, inboundIds, generation, named)
}

func (s *ClientService) DetachByEmailMany(inboundSvc *InboundService, email string, inboundIds []int) (bool, error) {
	if email == "" {
		return false, common.NewError("client email is required")
	}
	rec, err := s.GetRecordByEmail(nil, email)
	if err != nil {
		return false, err
	}
	return s.Detach(inboundSvc, rec.Id, inboundIds)
}

func (s *ClientService) DeleteByEmail(inboundSvc *InboundService, email string, keepTraffic bool) (bool, error) {
	return s.DeleteByEmailContext(context.Background(), inboundSvc, email, keepTraffic)
}

// DeleteByEmailContext checks request cancellation before committing each deletion.
func (s *ClientService) DeleteByEmailContext(ctx context.Context, inboundSvc *InboundService, email string, keepTraffic bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if email == "" {
		return false, common.NewError("client email is required")
	}
	rec, err := s.GetRecordByEmail(nil, email)
	if err == nil {
		return s.deleteClient(ctx, inboundSvc, rec.Id, keepTraffic, "", "")
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return false, err
	}
	return s.deleteLegacyClientByEmail(ctx, inboundSvc, email, keepTraffic, clientDeleteTarget{})
}

// deleteLegacyClientByEmail handles settings-only memberships after the canonical row is gone.
func (s *ClientService) deleteLegacyClientByEmail(ctx context.Context, inboundSvc *InboundService, email string, keepTraffic bool, noClientRecord clientDeleteTarget) (bool, error) {
	inboundIds, idsErr := s.findInboundIdsByClientEmail(database.GetDB().WithContext(ctx), email)
	if idsErr != nil {
		return false, idsErr
	}
	if len(inboundIds) == 0 {
		return false, &clientAlreadyAbsentError{common.NewError(fmt.Sprintf("client %q not found in any inbound or client record", email))}
	}
	applies := make([]inboundApply, 0, len(inboundIds))
	for _, ibId := range inboundIds {
		applies = append(applies, inboundApply{id: ibId, run: func() (bool, error) {
			nr, delErr := s.delInboundClientByEmail(ctx, inboundSvc, ibId, email, keepTraffic, true, &noClientRecord)
			if errors.Is(delErr, ErrClientNotInInbound) {
				return nr, nil
			}
			return nr, delErr
		}})
	}
	needRestart, delErr := fanoutInboundApplies(applies)
	if delErr != nil {
		return needRestart, delErr
	}
	if keepTraffic {
		return needRestart, nil
	}
	return needRestart, runSerializedTx(func(tx *gorm.DB) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var currentID int
		if err := tx.Model(&model.ClientRecord{}).Select("id").Where("email = ?", email).Scan(&currentID).Error; err != nil {
			return err
		}
		if currentID != 0 {
			return errClientDeleteIncarnationChanged
		}
		return deleteFinalOrphanTraffic(tx, []string{email})
	})
}

func (s *ClientService) UpdateByEmail(inboundSvc *InboundService, email string, updated model.Client, limitHwid int, inboundFilter ...int) (bool, error) {
	if email == "" {
		return false, common.NewError("client email is required")
	}
	rec, err := s.GetRecordByEmail(nil, email)
	if err != nil {
		return false, err
	}
	return s.Update(inboundSvc, rec.Id, updated, limitHwid, inboundFilter...)
}

func (s *ClientService) Detach(inboundSvc *InboundService, id int, inboundIds []int) (bool, error) {
	existing, err := s.GetByID(id)
	if err != nil {
		return false, err
	}
	currentIds, err := s.GetInboundIdsForRecord(id)
	if err != nil {
		return false, err
	}
	have := make(map[int]struct{}, len(currentIds))
	for _, x := range currentIds {
		have[x] = struct{}{}
	}

	applies := make([]inboundApply, 0, len(inboundIds))
	if existing.Email != "" {
		targetIDs := make([]int, 0, len(inboundIds))
		for _, ibId := range inboundIds {
			if _, attached := have[ibId]; attached {
				targetIDs = append(targetIDs, ibId)
			}
		}
		if len(targetIDs) > 0 {
			nodeByID := make(map[int]*int, len(targetIDs))
			existsByID := make(map[int]struct{}, len(targetIDs))
			for _, batch := range chunkInts(uniqueInts(targetIDs), sqlInChunk) {
				var rows []struct {
					Id     int
					NodeID *int
				}
				if qErr := database.GetDB().Model(&model.Inbound{}).Select("id, node_id").Where("id IN ?", batch).Find(&rows).Error; qErr != nil {
					return false, qErr
				}
				for _, r := range rows {
					existsByID[r.Id] = struct{}{}
					nodeByID[r.Id] = r.NodeID
				}
			}
			for _, ibId := range targetIDs {
				if _, ok := existsByID[ibId]; !ok {
					return false, gorm.ErrRecordNotFound
				}
				applies = append(applies, inboundApply{id: ibId, nodeID: nodeByID[ibId], run: func() (bool, error) {
					nr, delErr := s.DelInboundClientByEmail(inboundSvc, ibId, existing.Email, true, false)
					if errors.Is(delErr, ErrClientNotInInbound) {
						return nr, nil
					}
					return nr, delErr
				}})
			}
		}
	}
	return fanoutInboundApplies(applies)
}
