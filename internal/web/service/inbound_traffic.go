package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Keep auto-renew clients (#6239) and non-expired quota-depleted clients whose
// traffic resets on schedule (#7634), checked via client_inbounds.
const depletedClientsClause = "reset = 0 and reset_day = 0 and reset_weekday = 0 and (" +
	"(expiry_time > 0 and expiry_time <= ?) or (" +
	"total > 0 and up + down >= total" +
	" and not exists (select 1 from clients c where c.email = client_traffics.email and c.traffic_reset is not null and c.traffic_reset <> '' and c.traffic_reset <> 'never')" +
	" and not exists (select 1 from clients c join client_inbounds ci on ci.client_id = c.id join inbounds i on i.id = ci.inbound_id where c.email = client_traffics.email and i.traffic_reset is not null and i.traffic_reset <> '' and i.traffic_reset <> 'never' and coalesce(i.preserve_client_traffic, false) = false)" +
	"))"

func (s *InboundService) AddTraffic(inboundTraffics []*xray.Traffic, clientTraffics []*xray.ClientTraffic) (bool, bool, error) {
	return s.AddTrafficContext(context.Background(), inboundTraffics, clientTraffics)
}

func (s *InboundService) AddTrafficContext(ctx context.Context, inboundTraffics []*xray.Traffic, clientTraffics []*xray.ClientTraffic) (bool, bool, error) {
	return s.addTrafficContext(ctx, func(tx *gorm.DB) error {
		return s.accountInboundTraffic(tx, inboundTraffics, clientTraffics)
	})
}

func (s *InboundService) addTraffic(account func(*gorm.DB) error) (needRestart bool, clientsDisabled bool, err error) {
	return s.addTrafficContext(context.Background(), account)
}

func (s *InboundService) addTrafficContext(ctx context.Context, account func(*gorm.DB) error) (needRestart bool, clientsDisabled bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err = ctx.Err(); err != nil {
		return false, false, err
	}
	var remotePlans []trafficInboundUpdatePlan
	var remoteTurns []*nodeConfigTurn
	var renewed []string
	committed := false
	// The periodic poll takes the background lane: an operator's save or reset
	// queued while a poll runs must not sit behind the next merge batch.
	err = submitTrafficWriteContext(ctx, func() error {
		if err := database.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := database.LockPostgresWriter(tx); err != nil {
				return err
			}
			return account(tx)
		}); err != nil {
			return err
		}
		// safeApply can recover a panic during maintenance after accounting committed.
		committed = true
		var inner error
		needRestart, clientsDisabled, remotePlans, renewed, inner = s.maintainTrafficLockedContext(ctx)
		if inner == nil {
			remoteTurns = reserveTrafficRemoteTurns(remotePlans)
		}
		return inner
	}, true)
	if err != nil {
		if committed {
			logger.Warning("traffic lifecycle maintenance failed after traffic commit:", err)
			err = nil
		}
		return
	}
	defer func() {
		for _, turn := range remoteTurns {
			if turn != nil {
				turn.release()
			}
		}
	}()
	s.resetMtprotoClientQuotas(renewed)
	// Off the serial writer: a hanging node must not stall traffic accounting.
	needRestart = s.applyTrafficRemotePlans(remotePlans, remoteTurns) || needRestart
	dispatchRemoteDepletion()
	return
}

func (s *InboundService) accountInboundTraffic(tx *gorm.DB, inboundTraffics []*xray.Traffic, clientTraffics []*xray.ClientTraffic) error {
	if err := s.addInboundTraffic(tx, inboundTraffics); err != nil {
		return err
	}
	return s.addClientTraffic(tx, clientTraffics)
}

func (s *InboundService) maintainTrafficLockedContext(ctx context.Context) (bool, bool, []trafficInboundUpdatePlan, []string, error) {
	var (
		needRestart          bool
		clientsDisabled      bool
		disabledClientsCount int64
	)
	restartRemote, settingErr := (&SettingService{}).GetRestartXrayOnClientDepleted()
	if settingErr != nil {
		logger.Warning("get RestartXrayOnClientDepleted failed:", settingErr)
	}
	batch := newTrafficMutationBatch()
	err := database.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := database.LockPostgresWriter(tx); err != nil {
			return err
		}
		needRestart0, count, err := s.autoRenewClients(tx, batch)
		if err != nil {
			return fmt.Errorf("renew clients: %w", err)
		}
		if count > 0 {
			logger.Debugf("%v clients renewed", count)
		}

		needRestart1, count, nodeIDs, err := s.disableInvalidClients(tx, batch)
		if err != nil {
			return fmt.Errorf("disable invalid clients: %w", err)
		}
		if count > 0 {
			logger.Debugf("%v clients disabled", count)
			disabledClientsCount = count
		}

		needRestart2, count, err := s.disableInvalidInbounds(tx, batch)
		if err != nil {
			return fmt.Errorf("disable invalid inbounds: %w", err)
		}
		if count > 0 {
			logger.Debugf("%v inbounds disabled", count)
		}
		if err := batch.markNodesTx(tx); err != nil {
			return err
		}
		needRestart = needRestart0 || needRestart1 || needRestart2
		clientsDisabled = disabledClientsCount > 0
		if restartRemote && len(nodeIDs) > 0 {
			if err := queueRemoteDepletion(tx, nodeIDs); err != nil {
				return fmt.Errorf("queue remote depletion: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return false, false, nil, nil, err
	}
	needRestart = needRestart || s.applyTrafficMutationBatch(batch)
	if clientsDisabled {
		queueLocalDepletionRestart(batch)
	}
	return needRestart, clientsDisabled, batch.remotePlans, batch.renewedEmails, nil
}

func (s *InboundService) addInboundTraffic(tx *gorm.DB, traffics []*xray.Traffic) error {
	if len(traffics) == 0 {
		return nil
	}

	var err error

	for _, traffic := range traffics {
		if traffic == nil || !traffic.IsInbound || (traffic.Up == 0 && traffic.Down == 0) {
			continue
		}
		err = tx.Model(&model.Inbound{}).Where("tag = ? AND node_id IS NULL", traffic.Tag).
			Updates(map[string]any{
				"up":   gorm.Expr(database.ClampedAddExpr("up"), traffic.Up),
				"down": gorm.Expr(database.ClampedAddExpr("down"), traffic.Down),
			}).Error
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *InboundService) addClientTraffic(tx *gorm.DB, traffics []*xray.ClientTraffic) (err error) {
	if len(traffics) == 0 {
		return nil
	}
	traffics, err = canonicalizeClientTraffic(tx, traffics)
	if err != nil {
		return fmt.Errorf("resolve client traffic identities: %w", err)
	}

	var (
		activeEmails  []string
		idleEmails    []string
		activeByEmail map[string]*xray.ClientTraffic
	)
	for _, traffic := range traffics {
		if traffic.Up != 0 || traffic.Down != 0 {
			activeEmails = append(activeEmails, traffic.Email)
			if activeByEmail == nil {
				activeByEmail = make(map[string]*xray.ClientTraffic)
			}
			activeByEmail[traffic.Email] = traffic
			continue
		}
		idleEmails = append(idleEmails, traffic.Email)
	}
	dbClientTraffics := make([]*xray.ClientTraffic, 0, len(activeEmails))
	// Observed 0/0 rows can still start a negative delayed-start expiry (#7536);
	// scope every idle chunk directly so unrelated dormant rows are never scanned.
	for _, batch := range chunkStrings(idleEmails, sqlInChunk) {
		var page []*xray.ClientTraffic
		if err = tx.Model(xray.ClientTraffic{}).
			Where("email IN ? AND expiry_time < 0", batch).
			Find(&page).Error; err != nil {
			return err
		}
		dbClientTraffics = append(dbClientTraffics, page...)
	}
	// Match purely by email. client_traffics is email-keyed (one shared row per
	// email regardless of how many inbounds the client is attached to), and these
	// emails come from the local xray's report, so they always belong to a client
	// attached to a local inbound. The old `inbound_id NOT IN (node inbounds)`
	// filter dropped the local traffic of a client attached to both a node and the
	// mother inbound whenever the node inbound happened to be attached first — its
	// shared row then carried the node inbound's id (AddClientStat used to use
	// OnConflict DoNothing and never refreshed it; it now refreshes inbound_id on
	// conflict, but this filter was removed rather than relying on that ordering).
	for _, batch := range chunkStrings(activeEmails, sqlInChunk) {
		var page []*xray.ClientTraffic
		if err = tx.Model(xray.ClientTraffic{}).Where("email IN ?", batch).Find(&page).Error; err != nil {
			return err
		}
		dbClientTraffics = append(dbClientTraffics, page...)
	}

	// Avoid empty slice error
	if len(dbClientTraffics) == 0 {
		return nil
	}
	// One id order across the chunks keeps the row UPDATEs below lock-compatible.
	slices.SortFunc(dbClientTraffics, func(a, b *xray.ClientTraffic) int { return cmp.Compare(a.Id, b.Id) })

	now := time.Now().UnixMilli()
	// Atomic per-row UPDATE avoids read-modify-write races and keeps lock order stable.
	for _, ct := range dbClientTraffics {
		t, ok := activeByEmail[ct.Email]
		if !ok || (t.Up == 0 && t.Down == 0) {
			continue
		}
		if err = tx.Exec(
			fmt.Sprintf(
				`UPDATE client_traffics SET up = %s, down = %s, last_online = %s WHERE email = ?`,
				database.ClampedAddExpr("up"),
				database.ClampedAddExpr("down"),
				database.GreatestExpr("last_online", "?"),
			),
			t.Up, t.Down, now, ct.Email,
		).Error; err != nil {
			return fmt.Errorf("update traffic for %s: %w", ct.Email, err)
		}
	}

	return s.adjustTraffics(tx, dbClientTraffics, now)
}

func canonicalizeClientTraffic(tx *gorm.DB, traffics []*xray.ClientTraffic) ([]*xray.ClientTraffic, error) {
	byEmail := make(map[string]*xray.ClientTraffic, len(traffics))
	for _, traffic := range traffics {
		if traffic == nil {
			continue
		}
		email := traffic.Email
		if traffic.TuicTrafficID > 0 {
			var owner xray.ClientTraffic
			err := tx.Select("email").Where("id = ?", traffic.TuicTrafficID).Take(&owner).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			email = owner.Email
		}
		current := byEmail[email]
		if current == nil {
			copy := *traffic
			copy.Email = email
			copy.TuicUUID = ""
			copy.TuicInboundId = 0
			byEmail[email] = &copy
			continue
		}
		current.Up += traffic.Up
		current.Down += traffic.Down
		current.Enable = current.Enable || traffic.Enable
	}
	result := make([]*xray.ClientTraffic, 0, len(byEmail))
	for _, traffic := range byEmail {
		result = append(result, traffic)
	}
	return result, nil
}

// linkedInboundsByEmail maps each email to its linked inbound IDs and returns the
// deduplicated sorted inbound ID list in one chunked join.
func linkedInboundsByEmail(tx *gorm.DB, emails []string) (map[string][]int, []int, error) {
	byEmail := make(map[string][]int, len(emails))
	var allIDs []int
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var rows []struct {
			Email     string `gorm:"column:email"`
			InboundID int    `gorm:"column:inbound_id"`
		}
		if err := tx.Table("client_inbounds").
			Select("DISTINCT clients.email AS email, client_inbounds.inbound_id AS inbound_id").
			Joins("JOIN clients ON clients.id = client_inbounds.client_id").
			Where("clients.email IN ?", batch).
			Scan(&rows).Error; err != nil {
			return nil, nil, err
		}
		for _, r := range rows {
			byEmail[r.Email] = append(byEmail[r.Email], r.InboundID)
			allIDs = append(allIDs, r.InboundID)
		}
	}
	ids := uniqueInts(allIDs)
	slices.Sort(ids)
	return byEmail, ids, nil
}

// reservedMoveInbounds identifies which inbound IDs currently hold an active move reservation,
// fast-pathing the common unreserved case with one batched check per chunk.
func reservedMoveInbounds(ctx context.Context, tx *gorm.DB, inboundIDs []int) (map[int]bool, error) {
	var reserved map[int]bool
	for _, batch := range chunkInts(inboundIDs, sqlInChunk) {
		err := inboundmove.CheckInboundFences(ctx, tx, batch)
		if err == nil {
			continue
		}
		if !errors.Is(err, inboundmove.ErrReserved) {
			return nil, err
		}
		for _, id := range batch {
			err := inboundmove.CheckInboundFence(ctx, tx, id)
			if errors.Is(err, inboundmove.ErrReserved) {
				if reserved == nil {
					reserved = make(map[int]bool)
				}
				reserved[id] = true
				continue
			}
			if err != nil {
				return nil, err
			}
		}
	}
	return reserved, nil
}

// adjustTraffics converts negative delayed-start expiries into absolute deadlines
// and projects only those affected identities to clients and linked inbounds.
func (s *InboundService) adjustTraffics(tx *gorm.DB, dbClientTraffics []*xray.ClientTraffic, now int64) error {
	candidateExpiryByEmail := make(map[string]int64)
	for _, ct := range dbClientTraffics {
		if ct.ExpiryTime < 0 {
			candidateExpiryByEmail[ct.Email] = now - ct.ExpiryTime
		}
	}
	if len(candidateExpiryByEmail) == 0 {
		return nil
	}

	// Resolve linked inbounds first so detached clients never start their period early.
	candidateEmails := slices.Sorted(maps.Keys(candidateExpiryByEmail))
	inboundsByEmail, inboundIDs, err := linkedInboundsByEmail(tx, candidateEmails)
	if err != nil {
		return err
	}
	if len(inboundIDs) == 0 {
		return nil
	}

	// Persist conditional transitions first in sorted email order so one deadline wins.
	activatedByEmail := make(map[string]int64, len(inboundsByEmail))
	var contestedEmails []string
	for _, email := range candidateEmails {
		if len(inboundsByEmail[email]) == 0 {
			continue
		}
		deadline := candidateExpiryByEmail[email]
		res := tx.Exec(
			`UPDATE client_traffics SET expiry_time = ? WHERE email = ? AND expiry_time < 0`,
			deadline, email,
		)
		if res.Error != nil {
			return fmt.Errorf("update expiry time for %s: %w", email, res.Error)
		}
		if res.RowsAffected > 0 {
			activatedByEmail[email] = deadline
		} else {
			contestedEmails = append(contestedEmails, email)
		}
	}
	if len(contestedEmails) > 0 {
		periods, err := runningPeriods(tx, contestedEmails)
		if err != nil {
			return err
		}
		for email, period := range periods {
			if period.ExpiryTime > 0 {
				activatedByEmail[email] = period.ExpiryTime
			}
		}
	}
	if len(activatedByEmail) == 0 {
		return nil
	}

	for _, ct := range dbClientTraffics {
		if deadline, ok := activatedByEmail[ct.Email]; ok {
			ct.ExpiryTime = deadline
		}
	}

	ctx := tx.Statement.Context
	if ctx == nil {
		ctx = context.Background()
	}
	reservedInbounds, err := reservedMoveInbounds(ctx, tx, inboundIDs)
	if err != nil {
		return err
	}

	activatedEmails := slices.Sorted(maps.Keys(activatedByEmail))
	for _, email := range activatedEmails {
		// Move snapshots digest attached client rows; defer until the reservation clears.
		if slices.ContainsFunc(inboundsByEmail[email], func(id int) bool { return reservedInbounds[id] }) {
			continue
		}
		deadline := activatedByEmail[email]
		if err := tx.Model(&model.ClientRecord{}).
			Where("email = ? AND expiry_time <> ?", email, deadline).
			UpdateColumns(map[string]any{
				"expiry_time": deadline,
				"updated_at":  gorm.Expr(database.GreatestExpr("updated_at", "?"), now),
			}).Error; err != nil {
			return fmt.Errorf("update activated client %s: %w", email, err)
		}
	}

	targetInboundIDs := make([]int, 0, len(inboundIDs))
	for _, id := range inboundIDs {
		if !reservedInbounds[id] {
			targetInboundIDs = append(targetInboundIDs, id)
		}
	}
	if len(targetInboundIDs) == 0 {
		return nil
	}

	lifted := false
	for _, batch := range chunkInts(targetInboundIDs, sqlInChunk) {
		var inbounds []*model.Inbound
		if err := tx.Model(&model.Inbound{}).
			Select("id", "settings").
			Where("id IN ?", batch).
			Order("id").
			Find(&inbounds).Error; err != nil {
			return err
		}
		for _, ib := range inbounds {
			newSettings, changed, err := patchSettingsClientsByEmail(ib.Id, ib.Settings, activatedEmails, func(email string, fields map[string]json.RawMessage) (bool, error) {
				deadline, ok := activatedByEmail[email]
				if !ok {
					return false, nil
				}
				if cur, hasCur := parseJSONInt64(fields["expiryTime"]); hasCur && cur == deadline {
					return false, nil
				}
				fields["expiryTime"] = json.RawMessage(strconv.FormatInt(deadline, 10))
				fields["updated_at"] = json.RawMessage(strconv.FormatInt(now, 10))
				return true, nil
			})
			if err != nil {
				return fmt.Errorf("patch activated settings for inbound %d: %w", ib.Id, err)
			}
			if !changed {
				continue
			}
			if err := tx.Model(&model.Inbound{}).Where("id = ?", ib.Id).Update("settings", newSettings).Error; err != nil {
				return err
			}
			lifted = true
		}
	}
	if lifted {
		InvalidateSubData()
	}
	return nil
}

// coreUserFromClient is the account map the runtime AddUser expects; WireGuard
// peers fail it without publicKey/allowedIPs, and a failed add restarts Xray.
func coreUserFromClient(c *model.Client, cipher string) map[string]any {
	return map[string]any{
		"email":            c.Email,
		"id":               c.ID,
		"auth":             c.Auth,
		"security":         c.Security,
		"flow":             c.Flow,
		"password":         c.Password,
		"cipher":           cipher,
		"publicKey":        c.PublicKey,
		"allowedIPs":       c.AllowedIPs,
		"preSharedKey":     c.PreSharedKey,
		"keepAlive":        keepAliveStr(c.KeepAliveSeconds()),
		"reverse":          c.Reverse,
		"wireguardDevices": c.WireguardDevices,
	}
}

// apiUserFromClient prepares a stored client object for the runtime AddUser
// call. The copy matters twice over: the stored object keeps being mutated and
// marshalled back into the inbound's settings, which must not gain an API-only
// key, and shadowsocks clients carry no cipher of their own — it lives on the
// inbound, and without it the API cannot tell which of xray's two shadowsocks
// account types the running inbound expects.
func apiUserFromClient(client map[string]any, cipher string) map[string]any {
	user := maps.Clone(client)
	if user == nil {
		user = map[string]any{}
	}
	if cipher != "" {
		user["cipher"] = cipher
	}
	// Stored JSON holds keepAlive as a number; the core's builder takes a string.
	if seconds, ok := user["keepAlive"].(float64); ok {
		user["keepAlive"] = keepAliveStr(int(seconds))
	}
	return user
}

// linkedInboundIDs returns the inbounds the named clients are attached to, each once: an inbound
// hosting many of them must not be read and saved again for every chunk of emails.
func linkedInboundIDs(tx *gorm.DB, emails []string) ([]int, error) {
	var linked []int
	for _, batch := range chunkStrings(emails, sqliteMaxVars) {
		var ids []int
		if err := tx.Table("client_inbounds").
			Joins("JOIN clients ON clients.id = client_inbounds.client_id").
			Where("clients.email IN ?", batch).
			Distinct().
			Pluck("client_inbounds.inbound_id", &ids).Error; err != nil {
			return nil, err
		}
		linked = append(linked, ids...)
	}
	return uniqueInts(linked), nil
}

// Candidates and renewals are not the same set: a skipped candidate keeps its
// counters, so only the clients actually reset may lose their cross-panel rows.
func (s *InboundService) autoRenewClients(tx *gorm.DB, mutationBatch *trafficMutationBatch) (bool, int64, error) {
	// check for time expired
	var traffics []*xray.ClientTraffic
	now := time.Now().Unix() * 1000
	var err error

	// Filter to clients that have at least one local inbound. Using
	// client_traffics.inbound_id is wrong: it goes stale after an inbound is
	// deleted/recreated and always points to the first inbound the client was
	// attached to, so it could be a node inbound even when the client also has
	// local inbounds. The email-based join through client_inbounds is authoritative.
	err = tx.Model(xray.ClientTraffic{}).
		Where("(reset > 0 or reset_day > 0 or reset_weekday > 0) and expiry_time > 0 and expiry_time <= ?", now).
		// A prepaid plan stops itself: once as many renewals have fired as the
		// operator allowed, the client is left to expire like any other.
		Where("reset_max <= 0 or reset_count < reset_max").
		Where("email IN (?)", tx.Table("client_inbounds ci").
			Select("c.email").
			Joins("JOIN clients c ON c.id = ci.client_id").
			Joins("JOIN inbounds i ON i.id = ci.inbound_id").
			Where("i.node_id IS NULL")).
		Find(&traffics).Error
	if err != nil {
		return false, 0, err
	}
	// return if there is no client to renew
	if len(traffics) == 0 {
		return false, 0, nil
	}

	renewLocation, locErr := (&SettingService{}).GetTimeLocation()
	if locErr != nil || renewLocation == nil {
		// Falling back to UTC keeps renewals happening; the alternative is
		// skipping them entirely because a setting could not be read.
		logger.Warning("autoRenewClients: could not read the panel time zone, using UTC:", locErr)
		renewLocation = time.UTC
	}

	var inbound_ids []int
	var inbounds []*model.Inbound
	needRestart := false
	type inboundClientKey struct {
		inboundID int
		email     string
	}
	var clientsToAdd []struct {
		inbound model.Inbound
		client  map[string]any
	}
	clientsToAddSet := make(map[inboundClientKey]struct{})

	// Resolve the inbounds to renew through the client_inbounds link rather than
	// client_traffics.inbound_id, which goes stale after an inbound is deleted and
	// recreated and would otherwise skip the renew entirely.
	renewEmails := make([]string, 0, len(traffics))
	for _, traffic := range traffics {
		renewEmails = append(renewEmails, traffic.Email)
	}
	if inbound_ids, err = linkedInboundIDs(tx, renewEmails); err != nil {
		return false, 0, err
	}
	slices.Sort(inbound_ids)
	// Chunked in id order to stay under bind-variable limits and keep lock order stable.
	for _, batch := range chunkInts(inbound_ids, sqlInChunk) {
		var page []*model.Inbound
		if err = tx.Model(model.Inbound{}).Where("id IN ?", batch).Order("id").Find(&page).Error; err != nil {
			return false, 0, err
		}
		inbounds = append(inbounds, page...)
	}
	trafficByEmail := make(map[string]*xray.ClientTraffic, len(traffics))
	// Judged on pre-renewal rows: only clients the lifecycle job switched off come back.
	var switchedOff []xray.ClientTraffic
	for i := range traffics {
		trafficByEmail[traffics[i].Email] = traffics[i]
		if !traffics[i].Enable {
			switchedOff = append(switchedOff, *traffics[i])
		}
	}
	lifecycleDisabled, err := lifecycleDisabledEmails(tx, switchedOff)
	if err != nil {
		return false, 0, err
	}
	type clientRenewalUpdate struct {
		expiryTime int64
		restore    bool
	}
	updatedClients := make(map[string]clientRenewalUpdate, len(traffics))
	renewedEmails := make([]string, 0, len(traffics))
	var renewedExpiries []model.ClientChangeLog
	settingsUpdated := false
	for _, ib := range inbounds {
		if ib == nil {
			continue
		}
		var (
			cipherLoaded bool
			cipher       string
			localAdds    []map[string]any
			markRemote   bool
		)
		newSettings, changed, err := patchSettingsClientsByEmail(ib.Id, ib.Settings, renewEmails, func(email string, fields map[string]json.RawMessage) (bool, error) {
			traffic, ok := trafficByEmail[email]
			if !ok {
				return false, nil
			}
			// One allowance per period, not per tick: cap-bounded catch-up stops cleanly.
			newExpiryTime, renewals := catchUpClientRenewal(traffic, now, renewLocation)
			if renewals > 0 {
				renewedExpiries = append(renewedExpiries, model.ClientChangeLog{
					Email: email, Field: "expiry", Source: clientChangeSourceRenew,
					OldValue: fmt.Sprint(traffic.ExpiryTime), NewValue: fmt.Sprint(newExpiryTime),
				})
				traffic.ExpiryTime = newExpiryTime
				traffic.ResetCount += renewals
			}
			entryChanged := false
			if cur, hasCur := parseJSONInt64(fields["expiryTime"]); !hasCur || cur != traffic.ExpiryTime {
				fields["expiryTime"] = json.RawMessage(strconv.FormatInt(traffic.ExpiryTime, 10))
				entryChanged = true
			}
			if renewals > 0 {
				upd := updatedClients[email]
				upd.expiryTime = traffic.ExpiryTime
				updatedClients[email] = upd
			}
			if traffic.ExpiryTime <= now {
				return entryChanged, nil
			}
			if renewals > 0 {
				traffic.Down = 0
				traffic.Up = 0
				renewedEmails = append(renewedEmails, email)
			}
			if _, restore := lifecycleDisabled[email]; restore {
				traffic.Enable = true
				upd := updatedClients[email]
				upd.expiryTime = traffic.ExpiryTime
				upd.restore = true
				updatedClients[email] = upd
				var curEnable bool
				if json.Unmarshal(fields["enable"], &curEnable) != nil || !curEnable {
					fields["enable"] = json.RawMessage("true")
					entryChanged = true
				}
				key := inboundClientKey{inboundID: ib.Id, email: email}
				if _, planned := clientsToAddSet[key]; !planned {
					clientsToAddSet[key] = struct{}{}
					if ib.NodeID != nil {
						markRemote = true
					} else {
						if ib.Protocol == model.Shadowsocks && !cipherLoaded {
							cipher = inboundShadowsocksMethod(string(ib.Protocol), ib.Settings)
							cipherLoaded = true
						}
						encoded, mErr := json.Marshal(fields)
						if mErr != nil {
							return false, mErr
						}
						var clientMap map[string]any
						if uErr := json.Unmarshal(encoded, &clientMap); uErr != nil {
							return false, uErr
						}
						localAdds = append(localAdds, apiUserFromClient(clientMap, cipher))
					}
				}
			}
			return entryChanged, nil
		})
		if err != nil {
			return false, 0, err
		}
		if changed {
			ib.Settings = newSettings
			if err := tx.Model(&model.Inbound{}).Where("id = ?", ib.Id).Update("settings", newSettings).Error; err != nil {
				return false, 0, err
			}
			settingsUpdated = true
		}
		if markRemote && ib.NodeID != nil {
			mutationBatch.addNode(*ib.NodeID)
		}
		for _, clientMap := range localAdds {
			clientsToAdd = append(clientsToAdd, struct {
				inbound model.Inbound
				client  map[string]any
			}{
				inbound: *ib,
				client:  clientMap,
			})
		}
	}
	if settingsUpdated {
		InvalidateSubData()
	}
	for _, email := range slices.Sorted(maps.Keys(updatedClients)) {
		upd := updatedClients[email]
		cols := map[string]any{"expiry_time": upd.expiryTime}
		if upd.restore {
			cols["enable"] = true
		}
		if err := tx.Model(&model.ClientRecord{}).Where("email = ?", email).UpdateColumns(cols).Error; err != nil {
			return false, 0, err
		}
	}
	// The rows still hold the counters of the window this renewal closes.
	if err = archiveClosedWindowsTx(tx, renewedEmails, trafficWindowRenew); err != nil {
		return false, 0, err
	}
	if err = logClientChangesTx(tx, renewedExpiries); err != nil {
		return false, 0, err
	}
	updatedTraffics := make([]*xray.ClientTraffic, 0, len(updatedClients))
	for _, tr := range traffics {
		if _, ok := updatedClients[tr.Email]; ok {
			updatedTraffics = append(updatedTraffics, tr)
		}
	}
	err = saveInChunks(tx, updatedTraffics)
	if err != nil {
		return false, 0, err
	}
	// A renewed client starts a fresh quota window: drop the cross-panel rows
	// too, or the stale pushed totals would re-deplete it immediately.
	if err = clearGlobalTraffic(tx, renewedEmails...); err != nil {
		return false, 0, err
	}
	if err = closeNodePeriods(tx, renewedEmails, 0); err != nil {
		return false, 0, err
	}
	mutationBatch.renewedEmails = append(mutationBatch.renewedEmails, renewedEmails...)
	for _, clientToAdd := range clientsToAdd {
		mutationBatch.localPlans = append(mutationBatch.localPlans, trafficLocalApplyPlan{
			action: trafficAddUser, inbound: clientToAdd.inbound, client: clientToAdd.client,
		})
	}
	return needRestart, int64(len(renewedEmails)), nil
}

// AddClientStat inserts a per-client accounting row, or refreshes the
// config-derived columns on an email conflict. Xray reports traffic per
// email, so the surviving row also acts as the shared accumulator for
// inbounds that re-use the same identity — every call for that identity
// (one per attached inbound) carries the same enable/expiry/reset/total,
// so re-asserting them here is idempotent for that legitimate case.
//
// The conflict path matters on its own for a second reason: an inbound
// delete detaches its clients (InboundService.DelInbound) without deleting
// their client_traffics row, by design — mirroring ClientService.Detach,
// which intentionally leaves a fully-detached client's row in place so a
// later Attach can resume it with its accumulated traffic intact. If that
// same email is instead reused for a freshly (re)created client, the new
// config's enable/expiry/reset/total must win over whatever the orphaned
// row still holds; DoNothing left them stale indefinitely (#5958).
//
// up/down are deliberately excluded from the refresh: they are the
// accumulated traffic totals, and zeroing them here would erase real usage
// every time an existing, actively-used client is attached to one more
// inbound. One tradeoff this does not resolve: a genuinely new client that
// happens to reuse an orphaned email still inherits that row's leftover
// up/down, since nothing at this call site can tell the two cases apart.
func (s *InboundService) AddClientStat(tx *gorm.DB, inboundId int, client *model.Client) error {
	if err := validateClientRenewal(*client); err != nil {
		return err
	}
	clientTraffic := xray.ClientTraffic{
		InboundId:    inboundId,
		Email:        client.Email,
		Total:        client.TotalGB,
		ExpiryTime:   client.ExpiryTime,
		Enable:       client.Enable,
		Reset:        client.Reset,
		ResetDay:     client.ResetDay,
		ResetWeekday: client.ResetWeekday,
		ResetMax:     client.ResetMax,
	}
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "email"}},
		DoUpdates: clause.AssignmentColumns([]string{"inbound_id", "total", "expiry_time", "enable", "reset", "reset_day", "reset_weekday", "reset_max"}),
	}).Create(&clientTraffic).Error
}

func (s *InboundService) UpdateClientStat(tx *gorm.DB, email string, client *model.Client) error {
	if err := validateClientRenewal(*client); err != nil {
		return err
	}
	// Compare the persisted row atomically so an unchanged inbound can still repair drift.
	return tx.Model(xray.ClientTraffic{}).
		Where("email = ?", email).
		Where(`(email, enable, expiry_time, reset, reset_day, reset_max, reset_weekday, total)
			IS DISTINCT FROM (?, ?, ?, ?, ?, ?, ?, ?)`,
			client.Email, client.Enable, client.ExpiryTime, client.Reset, client.ResetDay,
			client.ResetMax, client.ResetWeekday, client.TotalGB).
		Updates(map[string]any{
			"enable":        client.Enable,
			"email":         client.Email,
			"total":         client.TotalGB,
			"expiry_time":   client.ExpiryTime,
			"reset":         client.Reset,
			"reset_day":     client.ResetDay,
			"reset_weekday": client.ResetWeekday,
			"reset_max":     client.ResetMax,
		}).Error
}

// storedClientLifecycle is the part of a client_traffics row its client's settings
// decide. A nil field is a NULL, which no configured value equals.
type storedClientLifecycle struct {
	Email        string
	Enable       *bool
	ExpiryTime   *int64
	Total        *int64
	Reset        *int
	ResetDay     *int
	ResetMax     *int
	ResetWeekday *int
}

func (row *storedClientLifecycle) holds(client *model.Client) bool {
	return row.Enable != nil && *row.Enable == client.Enable &&
		row.ExpiryTime != nil && *row.ExpiryTime == client.ExpiryTime &&
		row.Total != nil && *row.Total == client.TotalGB &&
		row.Reset != nil && *row.Reset == client.Reset &&
		row.ResetDay != nil && *row.ResetDay == client.ResetDay &&
		row.ResetMax != nil && *row.ResetMax == client.ResetMax &&
		row.ResetWeekday != nil && *row.ResetWeekday == client.ResetWeekday
}

// updateDriftedClientStats reads the rows a chunk at a time and rewrites only those that
// differ: one statement per kept client made saving a 100k-client inbound take a minute.
func (s *InboundService) updateDriftedClientStats(tx *gorm.DB, emails []string, clients map[string]*model.Client) error {
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var rows []storedClientLifecycle
		if err := tx.Model(xray.ClientTraffic{}).
			Select("email", "enable", "expiry_time", "total", "reset", "reset_day", "reset_max", "reset_weekday").
			Where("email IN ?", batch).
			Find(&rows).Error; err != nil {
			return err
		}
		for i := range rows {
			client := clients[rows[i].Email]
			if client == nil || rows[i].holds(client) {
				continue
			}
			if err := s.UpdateClientStat(tx, rows[i].Email, client); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *InboundService) DelClientStat(tx *gorm.DB, email string) error {
	if err := adjustGroupBaselinesForRemovedTraffic(tx, []string{email}); err != nil {
		return err
	}
	if err := tx.Where("email = ?", email).Delete(xray.ClientTraffic{}).Error; err != nil {
		return err
	}
	if err := clearGlobalTraffic(tx, email); err != nil {
		return err
	}
	return tx.Where("email = ?", email).Delete(&model.NodeClientTraffic{}).Error
}

func (s *InboundService) ResetClientTrafficByEmail(clientEmail string) error {
	err := submitTrafficWrite(func() error {
		return database.GetDB().Transaction(func(tx *gorm.DB) error {
			if err := adjustGroupBaselinesForRemovedTraffic(tx, []string{clientEmail}); err != nil {
				return err
			}
			keepOff, err := handDisabledEmails(tx, []string{clientEmail})
			if err != nil {
				return err
			}
			if _, err := zeroClientTraffics(tx, []string{clientEmail}, keepOff); err != nil {
				return err
			}
			if err := clearGlobalTraffic(tx, clientEmail); err != nil {
				return err
			}
			return tx.Where("email = ?", clientEmail).Delete(&model.NodeClientTraffic{}).Error
		})
	})
	if err == nil {
		s.resetMtprotoClientQuota(clientEmail)
	}
	return err
}

func (s *InboundService) ResetClientTraffic(id int, clientEmail string) (needRestart bool, err error) {
	var ownNode *int
	err = submitTrafficWrite(func() error {
		var inner error
		needRestart, ownNode, inner = s.resetClientTrafficLocked(id, clientEmail)
		return inner
	})
	if err == nil {
		s.resetMtprotoClientQuota(clientEmail)
		// Siblings on other nodes are delivered by their own inbound's reset.
		if ownNode != nil {
			s.deliverNodeResetsNow([]int{*ownNode})
		}
	}
	return
}

func (s *InboundService) resetClientTrafficLocked(id int, clientEmail string) (bool, *int, error) {
	needRestart := false
	var reenablePlan *trafficLocalApplyPlan
	var reenableNodeID *int
	// This inbound's stored entry read off and this reset flips it back on,
	// in the same transaction as the zeroing.
	flipStoredEntry := false

	traffic, err := s.GetClientTrafficByEmail(clientEmail)
	if err != nil {
		return false, nil, err
	}
	keepOff, err := handDisabledEmails(database.GetDB(), []string{clientEmail})
	if err != nil {
		return false, nil, err
	}
	handDisabled := len(keepOff) > 0
	inbound, err := s.GetInbound(id)
	if err != nil {
		return false, nil, err
	}
	clients, err := s.GetClients(inbound)
	if err != nil {
		return false, nil, err
	}
	// Check each stored entry: the first reset already enables the shared
	// row. A row-only check would leave sibling inbounds disabled.
	entry := (*model.Client)(nil)
	for i := range clients {
		if clients[i].Email == clientEmail {
			entry = &clients[i]
			break
		}
	}
	if entry != nil && !handDisabled && (!entry.Enable || (traffic != nil && !traffic.Enable)) {
		flipStoredEntry = true
		cipher := ""
		if string(inbound.Protocol) == "shadowsocks" {
			var oldSettings map[string]any
			err = json.Unmarshal([]byte(inbound.Settings), &oldSettings)
			if err != nil {
				return false, nil, err
			}
			cipher, _ = oldSettings["method"].(string)
		}
		if inbound.NodeID != nil {
			reenableNodeID = inbound.NodeID
		} else {
			reenablePlan = &trafficLocalApplyPlan{action: trafficAddUser, inbound: *inbound, client: coreUserFromClient(entry, cipher)}
		}
	}

	if traffic != nil {
		traffic.Up = 0
		traffic.Down = 0
		traffic.Enable = !handDisabled
	}

	db := database.GetDB()
	now := time.Now().UnixMilli()
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := adjustGroupBaselinesForRemovedTraffic(tx, []string{clientEmail}); err != nil {
			return err
		}
		if err := archiveClosedWindowsTx(tx, []string{clientEmail}, trafficWindowReset); err != nil {
			return err
		}
		if traffic != nil {
			if err := tx.Save(traffic).Error; err != nil {
				return err
			}
		}
		if err := clearGlobalTraffic(tx, clientEmail); err != nil {
			return err
		}
		if err := tx.Where("email = ?", clientEmail).Delete(&model.NodeClientTraffic{}).Error; err != nil {
			return err
		}
		if _, err := queueNodeResets(tx, []string{clientEmail}); err != nil {
			return err
		}
		if err := tx.Model(model.Inbound{}).
			Where("id = ?", id).
			Update("last_traffic_reset_time", now).Error; err != nil {
			return err
		}
		if flipStoredEntry {
			// Restore quota-disabled entries with the counters; an operator
			// disable has already been excluded.
			if err := s.markClientEnabledInSettings(tx, id, clientEmail); err != nil {
				return err
			}
			if err := tx.Model(&model.ClientRecord{}).Where("email = ?", clientEmail).
				Updates(map[string]any{"enable": true, "updated_at": now}).Error; err != nil {
				return err
			}
		}
		if reenableNodeID != nil {
			return (&NodeService{}).MarkNodeDirtyTx(tx, *reenableNodeID)
		}
		if inbound.NodeID != nil {
			return (&NodeService{}).MarkNodeDirtyTx(tx, *inbound.NodeID)
		}
		return nil
	}); err != nil {
		return false, nil, err
	}
	if flipStoredEntry {
		// The entry left the subscription in its disabled state; a just
		// re-enabled client must not keep missing from it.
		InvalidateSubData()
	}

	if reenablePlan != nil {
		// The batch routes MTProto/AmneziaWG/TUIC to their own reconcilers; their
		// AddUser is a no-op, so a quota-disabled peer would never come back.
		needRestart = s.applyTrafficMutationBatch(&trafficMutationBatch{localPlans: []trafficLocalApplyPlan{*reenablePlan}})
	}

	return needRestart, inbound.NodeID, nil
}

// ResetAllTraffics zeroes every inbound's counters and brings back the inbounds a traffic
// cap switched off; left off, every client on them would stay dead.
func (s *InboundService) ResetAllTraffics() (bool, error) {
	var restore []int
	err := submitTrafficWrite(func() error {
		db := database.GetDB()
		var err error
		restore, err = quotaDisabledInboundIDs(db, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		return s.resetAllTrafficsLocked()
	})
	if err != nil {
		return false, err
	}
	needRestart := false
	for _, id := range restore {
		nr, err := s.SetInboundEnable(id, true)
		if err != nil {
			logger.Warning("ResetAllTraffics: re-enable quota-disabled inbound", id, "failed:", err)
			continue
		}
		needRestart = needRestart || nr
	}
	s.propagateResetAllTrafficsToNodes()
	return needRestart, nil
}

func (s *InboundService) resetAllTrafficsLocked() error {
	db := database.GetDB()
	now := time.Now().UnixMilli()

	return db.Model(model.Inbound{}).
		Where("user_id > ?", 0).
		Updates(map[string]any{
			"up":                      0,
			"down":                    0,
			"last_traffic_reset_time": now,
		}).Error
}

// propagateResetAllTrafficsToNodes tells every node to zero its own counters.
// Kept OUT of the traffic-writer transaction: each remote call can block up to
// remoteHTTPTimeout, and holding the single serial writer across N such calls
// stalls traffic accounting and drops the deltas of every concurrent poll.
func (s *InboundService) propagateResetAllTrafficsToNodes() {
	nodes, err := (&NodeService{}).ListOperational()
	if err != nil {
		return
	}
	ids := make([]int, len(nodes))
	for i, node := range nodes {
		ids[i] = node.Id
	}
	fanoutInboundResults(ids, nodeFanoutConcurrency, func(i int) struct{} {
		if rt, err := runtime.GetManager().RuntimeFor(&ids[i]); err == nil {
			if e := rt.ResetAllTraffics(context.Background()); e != nil {
				logger.Warning("ResetAllTraffics: remote propagation to", rt.Name(), "failed:", e)
			}
		}
		return struct{}{}
	})
}

// ResetInboundTraffic zeroes one inbound's counters and brings it back when
// its own traffic cap was what switched it off.
func (s *InboundService) ResetInboundTraffic(id int) (bool, error) {
	var inbound *model.Inbound
	var quotaOff bool
	if err := submitTrafficWrite(func() error {
		db := database.GetDB()
		var err error
		quotaOff, err = quotaDisabledInbound(db, id, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		if err := db.Model(model.Inbound{}).Where("id = ?", id).
			Updates(map[string]any{"up": 0, "down": 0}).Error; err != nil {
			return err
		}
		inbound, err = s.GetInbound(id)
		if err != nil {
			return err
		}
		return nil
	}); err != nil {
		return false, err
	}
	needRestart := false
	if quotaOff {
		nr, err := s.SetInboundEnable(id, true)
		if err != nil {
			logger.Warning("ResetInboundTraffic: re-enable quota-disabled inbound", id, "failed:", err)
		}
		needRestart = needRestart || nr
	}
	if inbound != nil && inbound.NodeID != nil {
		if rt, rterr := s.runtimeFor(inbound); rterr == nil {
			if e := rt.ResetInboundTraffic(context.Background(), inbound); e != nil {
				logger.Warning("ResetInboundTraffic: remote propagation to", rt.Name(), "failed:", e)
			}
		} else {
			logger.Warning("ResetInboundTraffic: runtime lookup failed:", rterr)
		}
	}
	return needRestart, nil
}

func (s *InboundService) DelDepletedClients(id int) (err error) {
	var deletedInbounds []model.Inbound
	var invalidatedIDs []int
	err = runSerializedTx(func(tx *gorm.DB) error {
		// Collect depleted emails globally — a shared-email row owned by one
		// inbound depletes every sibling that lists the email.
		now := time.Now().Unix() * 1000
		depletedClause := depletedClientsClause
		var depletedRows []xray.ClientTraffic
		if err := tx.Model(xray.ClientTraffic{}).
			Where(depletedClause, now).
			Find(&depletedRows).Error; err != nil {
			return err
		}
		if len(depletedRows) == 0 {
			return nil
		}

		depletedEmails := make(map[string]struct{}, len(depletedRows))
		for _, r := range depletedRows {
			if r.Email == "" {
				continue
			}
			depletedEmails[strings.ToLower(r.Email)] = struct{}{}
		}
		if len(depletedEmails) == 0 {
			return nil
		}

		var inbounds []*model.Inbound
		inboundQuery := tx.Model(model.Inbound{})
		if id >= 0 {
			inboundQuery = inboundQuery.Where("id = ?", id)
		}
		if err := inboundQuery.Find(&inbounds).Error; err != nil {
			return err
		}

		for _, inbound := range inbounds {
			var settings map[string]any
			if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
				return err
			}
			rawClients, ok := settings["clients"].([]any)
			if !ok {
				continue
			}
			newClients := make([]any, 0, len(rawClients))
			removed := 0
			for _, client := range rawClients {
				c, ok := client.(map[string]any)
				if !ok {
					newClients = append(newClients, client)
					continue
				}
				email, _ := c["email"].(string)
				if _, isDepleted := depletedEmails[strings.ToLower(email)]; isDepleted {
					removed++
					continue
				}
				newClients = append(newClients, client)
			}
			if removed == 0 {
				continue
			}
			if len(newClients) == 0 {
				deletedInbounds = append(deletedInbounds, *inbound)
				invalidatedIDs = append(invalidatedIDs, inbound.Id)
				if err := s.deleteInboundRow(tx, inbound.Id); err != nil {
					return err
				}
				if inbound.NodeID != nil {
					if err := (&NodeService{}).MarkNodeDirtyTx(tx, *inbound.NodeID); err != nil {
						return err
					}
				}
				continue
			}
			settings["clients"] = newClients
			ns, mErr := json.MarshalIndent(settings, "", "  ")
			if mErr != nil {
				return mErr
			}
			inbound.Settings = string(ns)
			if err := tx.Save(inbound).Error; err != nil {
				return err
			}
			invalidatedIDs = append(invalidatedIDs, inbound.Id)
			survivingClients, gcErr := s.GetClients(inbound)
			if gcErr != nil {
				return gcErr
			}
			if err := s.clientService.SyncInbound(tx, inbound.Id, survivingClients); err != nil {
				return err
			}
			if inbound.NodeID != nil {
				if err := (&NodeService{}).MarkNodeDirtyTx(tx, *inbound.NodeID); err != nil {
					return err
				}
			}
		}

		// Drop now-orphaned rows. With id >= 0, a row is safe to drop only when
		// no out-of-scope inbound still references the email.
		if id < 0 {
			return tx.Where(depletedClause, now).Delete(xray.ClientTraffic{}).Error
		}
		rowEmails := make([]string, 0, len(depletedRows))
		for _, r := range depletedRows {
			if r.Email != "" {
				rowEmails = append(rowEmails, r.Email)
			}
		}
		emailExpr := database.JSONFieldText("client.value", "email")
		stillQuery := fmt.Sprintf(
			"SELECT DISTINCT %s %s WHERE LOWER(%s) IN ? OR %s IN ?",
			emailExpr,
			database.JSONClientsFromInbound(),
			emailExpr,
			emailExpr,
		)
		stillSet := make(map[string]struct{}, len(rowEmails))
		for _, batch := range chunkStrings(EmailSpellings(rowEmails), sqlInChunk) {
			var stillReferenced []string
			if err := tx.Raw(stillQuery, batch, batch).Scan(&stillReferenced).Error; err != nil {
				return err
			}
			for _, e := range stillReferenced {
				stillSet[strings.ToLower(e)] = struct{}{}
			}
		}
		toDelete := make([]string, 0, len(rowEmails))
		for _, e := range rowEmails {
			if _, kept := stillSet[strings.ToLower(e)]; !kept {
				toDelete = append(toDelete, e)
			}
		}
		for _, batch := range chunkStrings(EmailSpellings(toDelete), sqlInChunk) {
			if err := tx.Where("LOWER(email) IN ? OR email IN ?", batch, batch).Delete(xray.ClientTraffic{}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, ibID := range invalidatedIDs {
		InvalidateInboundSettingsCache(ibID)
	}
	for i := range deletedInbounds {
		inbound := &deletedInbounds[i]
		if rt, rtErr := s.runtimeFor(inbound); rtErr != nil {
			logger.Warning("DelDepletedClients: runtime lookup failed after commit:", rtErr)
		} else if rtErr = rt.DelInbound(context.Background(), inbound); rtErr != nil && !xray.HandlerRemovalConfirmed(rtErr) {
			logger.Warning("DelDepletedClients: runtime cleanup failed after commit:", rtErr)
		}
		if inbound.Tag != "" {
			if _, syncErr := (&XraySettingService{}).RemoveInboundTagReferences(inbound.Tag); syncErr != nil {
				logger.Warning("DelDepletedClients: routing cleanup failed after commit:", syncErr)
			}
		}
	}
	return nil
}

// ClientsTable migrates legacy JSON at startup; normal writes synchronize these
// records. Never fall back to settings JSON, which can retain stale ownership.
func (s *InboundService) GetClientTrafficTgBot(tgId int64) ([]*xray.ClientTraffic, error) {
	if tgId <= 0 {
		return nil, nil
	}
	type row struct {
		xray.ClientTraffic
		ClientEnable bool
		ClientUUID   string
		ClientSubID  string
	}
	var rows []row
	err := database.GetDB().Table("clients").
		Select("client_traffics.*, clients.enable AS client_enable, clients.uuid AS client_uuid, clients.sub_id AS client_sub_id").
		Joins("JOIN client_traffics ON client_traffics.email = clients.email").
		Where("clients.tg_id = ?", tgId).
		Where("EXISTS (SELECT 1 FROM client_inbounds JOIN inbounds ON inbounds.id = client_inbounds.inbound_id WHERE client_inbounds.client_id = clients.id)").
		Order("clients.id ASC").
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	traffics := make([]*xray.ClientTraffic, 0, len(rows))
	for i := range rows {
		traffic := &rows[i].ClientTraffic
		traffic.Enable = rows[i].ClientEnable
		traffic.UUID = rows[i].ClientUUID
		traffic.SubId = rows[i].ClientSubID
		traffics = append(traffics, traffic)
	}
	return traffics, nil
}

// BumpClientsLastOnline sets client_traffics.last_online to now for the given
// emails. Used in online-API mode for clients that hold a live connection but
// moved no bytes this poll — the traffic path (addClientTraffic) only bumps
// last_online on a non-zero delta, so idle-but-connected clients would
// otherwise show a stale "last online" while being reported online.
func (s *InboundService) BumpClientsLastOnline(emails []string) error {
	return s.BumpClientsLastOnlineContext(context.Background(), emails)
}

func (s *InboundService) BumpClientsLastOnlineContext(ctx context.Context, emails []string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	uniq := uniqueNonEmptyStrings(emails)
	if len(uniq) == 0 {
		return nil
	}
	now := time.Now().UnixMilli()
	return submitTrafficWriteContext(ctx, func() error {
		return database.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := database.LockPostgresWriter(tx); err != nil {
				return err
			}
			for _, batch := range chunkStrings(uniq, sqliteMaxVars) {
				if err := tx.Model(xray.ClientTraffic{}).Where("email IN ?", batch).Update("last_online", now).Error; err != nil {
					return err
				}
			}
			return nil
		})
	}, true)
}

func (s *InboundService) GetActiveClientTraffics(emails []string) ([]*xray.ClientTraffic, error) {
	uniq := uniqueNonEmptyStrings(emails)
	if len(uniq) == 0 {
		return nil, nil
	}
	db := database.GetDB()
	traffics := make([]*xray.ClientTraffic, 0, len(uniq))
	for _, batch := range chunkStrings(uniq, sqliteMaxVars) {
		var page []*xray.ClientTraffic
		if err := db.Model(xray.ClientTraffic{}).Where("email IN ?", batch).Find(&page).Error; err != nil {
			return nil, err
		}
		traffics = append(traffics, page...)
	}
	overlayGlobalTraffic(db, traffics)
	return traffics, nil
}

// GetAllClientTraffics returns the full set of client_traffics rows so the
// websocket broadcasters can ship a complete snapshot every cycle. A pure
// delta path silently dropped the per-client section whenever no client moved
// bytes in the cycle or a node sync failed, leaving client rows in the UI
// stuck at stale numbers — so small installs broadcast this snapshot, and only
// above the traffic job's snapshot threshold (where the marshaled snapshot
// would exceed the hub's payload cap and be dropped wholesale) does the job
// fall back to active-row deltas.
func (s *InboundService) GetAllClientTraffics() ([]*xray.ClientTraffic, error) {
	db := database.GetDB()
	var traffics []*xray.ClientTraffic
	if err := db.Model(xray.ClientTraffic{}).Find(&traffics).Error; err != nil {
		return nil, err
	}
	overlayGlobalTraffic(db, traffics)
	return traffics, nil
}

func (s *InboundService) CountClientTraffics() (int64, error) {
	db := database.GetDB()
	var count int64
	err := db.Model(xray.ClientTraffic{}).Count(&count).Error
	return count, err
}

type InboundTrafficSummary struct {
	Id     int   `json:"id" example:"1"`
	Up     int64 `json:"up" example:"1048576"`
	Down   int64 `json:"down" example:"2097152"`
	Total  int64 `json:"total" example:"10737418240"`
	Enable bool  `json:"enable" example:"true"`
}

func (s *InboundService) GetInboundsTrafficSummary() ([]InboundTrafficSummary, error) {
	db := database.GetDB()
	var summaries []InboundTrafficSummary
	if err := db.Model(&model.Inbound{}).
		Select("id, up, down, total, enable").
		Find(&summaries).Error; err != nil {
		return nil, err
	}
	return summaries, nil
}

func (s *InboundService) GetClientTrafficByEmail(email string) (traffic *xray.ClientTraffic, err error) {
	db := database.GetDB()
	var traffics []*xray.ClientTraffic
	if err := db.Model(xray.ClientTraffic{}).Where("email = ?", email).Find(&traffics).Error; err != nil {
		logger.Warningf("Error retrieving ClientTraffic with email %s: %v", email, err)
		return nil, err
	}
	if len(traffics) == 0 {
		return nil, nil
	}
	overlayGlobalTraffic(db, traffics)
	t := traffics[0]

	if rec, rErr := s.clientService.GetRecordByEmail(db, email); rErr == nil && rec != nil {
		c := rec.ToClient()
		t.UUID = c.ID
		t.SubId = c.SubID
		return t, nil
	}

	t2, client, err := s.GetClientByEmail(email)
	if err != nil {
		logger.Warningf("Error retrieving ClientTraffic with email %s: %v", email, err)
		return nil, err
	}
	if t2 != nil && client != nil {
		t2.UUID = client.ID
		t2.SubId = client.SubID
		return t2, nil
	}
	return nil, nil
}

func (s *InboundService) UpdateClientTrafficByEmail(email string, upload int64, download int64) error {
	return submitTrafficWrite(func() error {
		db := database.GetDB()
		err := db.Model(xray.ClientTraffic{}).
			Where("email = ?", email).
			Updates(map[string]any{
				"up":   upload,
				"down": download,
			}).Error
		if err != nil {
			logger.Warningf("Error updating ClientTraffic with email %s: %v", email, err)
		}
		return err
	})
}
