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
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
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
		if err := batch.scopeRemoteRostersTx(tx); err != nil {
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

	activatedEmails := slices.Sorted(maps.Keys(activatedByEmail))
	for _, email := range activatedEmails {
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

	// Map each inbound to only its actually linked winning emails, skipping no-winner inbounds.
	emailsByInbound := make(map[int][]string, len(inboundIDs))
	for _, email := range activatedEmails {
		for _, id := range inboundsByEmail[email] {
			emailsByInbound[id] = append(emailsByInbound[id], email)
		}
	}
	if len(emailsByInbound) == 0 {
		return nil
	}
	targetInboundIDs := slices.Sorted(maps.Keys(emailsByInbound))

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
			targetEmails := emailsByInbound[ib.Id]
			res, err := patchSettingsClientsByEmail(ib.Id, ib.Settings, targetEmails, func(email string, fields map[string]json.RawMessage) (bool, error) {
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
			if errors.Is(err, errMalformedInboundSettings) {
				// Leave damaged settings untouched so one broken inbound cannot poison traffic polling.
				logger.Warningf("adjustTraffics: skipping malformed settings on inbound %d (%v); %d activated client(s) deferred for repair", ib.Id, err, len(targetEmails))
				continue
			}
			if err != nil {
				return fmt.Errorf("patch activated settings for inbound %d: %w", ib.Id, err)
			}
			if res.hasClients && res.matched < len(targetEmails) {
				logger.Warningf("adjustTraffics: inbound %d settings matched %d/%d linked activated client(s)", ib.Id, res.matched, len(targetEmails))
			}
			if !res.changed {
				continue
			}
			if err := tx.Model(&model.Inbound{}).Where("id = ?", ib.Id).Update("settings", res.settings).Error; err != nil {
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

func renewedExpiryChange(email string, ended, next int64) model.ClientChangeLog {
	return model.ClientChangeLog{
		Email: email, Field: "expiry", Source: clientChangeSourceRenew, OldValue: fmt.Sprint(ended), NewValue: fmt.Sprint(next),
	}
}

// recordRenewedPeriodsTx keeps what a renewal is about to clear, so it runs while the traffic rows
// still hold the counters of the period that ended.
func recordRenewedPeriodsTx(tx *gorm.DB, emails []string, changes []model.ClientChangeLog) error {
	if len(emails) == 0 {
		return logClientChangesTx(tx, changes)
	}
	if err := archiveClosedWindowsTx(tx, emails, trafficWindowRenew); err != nil {
		return err
	}
	if err := adjustGroupBaselinesForRemovedTraffic(tx, emails); err != nil {
		return err
	}
	return logClientChangesTx(tx, changes)
}

// Candidates and renewals are not the same set: a skipped candidate keeps its
// counters, so only the clients actually reset may lose their cross-panel rows.
func (s *InboundService) autoRenewClients(tx *gorm.DB, mutationBatch *trafficMutationBatch) (bool, int64, error) {
	// check for time expired
	var traffics []*xray.ClientTraffic
	now := time.Now().Unix() * 1000
	var err error

	// A client only nodes host is renewed here too: left to the node, it was cut off first and the
	// ended deadline pushed over the node's new one. client_inbounds, as inbound_id goes stale.
	err = tx.Model(xray.ClientTraffic{}).
		Where("(reset > 0 or reset_day > 0 or reset_weekday > 0) and expiry_time > 0 and expiry_time <= ?", now).
		// A prepaid plan stops itself: once as many renewals have fired as the
		// operator allowed, the client is left to expire like any other.
		Where("reset_max <= 0 or reset_count < reset_max").
		Where("email NOT IN (?)", tsubasaClientEmails(tx)).
		Where("email IN (?)", tx.Table("client_inbounds ci").
			Select("c.email").
			Joins("JOIN clients c ON c.id = ci.client_id")).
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
	// Chunked to stay under SQLite's bind-variable limit when many inbounds
	// are touched in a single tick.
	for _, batch := range chunkInts(inbound_ids, sqliteMaxVars) {
		var page []*model.Inbound
		if err = tx.Model(model.Inbound{}).Where("id IN ?", batch).Find(&page).Error; err != nil {
			return false, 0, err
		}
		inbounds = append(inbounds, page...)
	}
	// Index the expired traffics by email so each client is an O(1) lookup
	// instead of a linear scan of every expired row (O(clients × expired) per
	// inbound, quadratic at scale). Pointers keep the in-place mutation below.
	trafficByEmail := make(map[string]*xray.ClientTraffic, len(traffics))
	// Judged on the pre-renewal rows, as the shared pointer is enabled while processing
	// the first inbound: only what the lifecycle job switched off comes back.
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
	renewedEmails := make([]string, 0, len(traffics))
	var renewedExpiries []model.ClientChangeLog
	for inbound_index := range inbounds {
		settings := map[string]any{}
		_ = json.Unmarshal([]byte(inbounds[inbound_index].Settings), &settings)
		clients, _ := settings["clients"].([]any)
		if len(clients) == 0 {
			continue
		}
		cipher := ""
		if inbounds[inbound_index].Protocol == model.Shadowsocks {
			cipher, _ = settings["method"].(string)
		}
		for client_index := range clients {
			c, _ := clients[client_index].(map[string]any)
			email, _ := c["email"].(string)
			traffic, ok := trafficByEmail[email]
			if !ok {
				continue
			}
			// One allowance per period, not per tick: a client away for three
			// cycles must not catch up three of them against a prepaid cap.
			newExpiryTime, renewals := catchUpClientRenewal(traffic, now, renewLocation)
			if renewals > 0 {
				renewedExpiries = append(renewedExpiries, renewedExpiryChange(email, traffic.ExpiryTime, newExpiryTime))
				traffic.ExpiryTime = newExpiryTime
				traffic.ResetCount += renewals
			}
			c["expiryTime"] = traffic.ExpiryTime
			if traffic.ExpiryTime <= now {
				// Cap ran out mid-catch-up and the client is still expired: enabling it
				// for disableInvalidClients to undo adds and removes an xray user for nothing.
				clients[client_index] = any(c)
				continue
			}
			if renewals > 0 {
				traffic.Down = 0
				traffic.Up = 0
				traffic.CounterEpoch++
				renewedEmails = append(renewedEmails, email)
			}
			if _, restore := lifecycleDisabled[email]; restore {
				traffic.Enable = true
				c["enable"] = true
				key := inboundClientKey{inboundID: inbounds[inbound_index].Id, email: email}
				if _, planned := clientsToAddSet[key]; !planned {
					clientsToAddSet[key] = struct{}{}
					clientsToAdd = append(clientsToAdd,
						struct {
							inbound model.Inbound
							client  map[string]any
						}{
							inbound: *inbounds[inbound_index],
							client:  apiUserFromClient(c, cipher),
						})
				}
			}
			clients[client_index] = any(c)
		}
		settings["clients"] = clients
		newSettings, err := json.MarshalIndent(settings, "", "  ")
		if err != nil {
			return false, 0, err
		}
		inbounds[inbound_index].Settings = string(newSettings)
	}
	err = saveInChunks(tx, inbounds)
	if err != nil {
		return false, 0, err
	}
	for _, ib := range inbounds {
		if ib == nil {
			continue
		}
		cs, gcErr := s.GetClients(ib)
		if gcErr != nil {
			logger.Warning("autoRenewClients sync clients: GetClients failed", gcErr)
			continue
		}
		if syncErr := s.clientService.SyncInbound(tx, ib.Id, cs); syncErr != nil {
			logger.Warning("autoRenewClients sync clients: SyncInbound failed", syncErr)
		}
	}
	if err = recordRenewedPeriodsTx(tx, renewedEmails, renewedExpiries); err != nil {
		return false, 0, err
	}
	err = saveInChunks(tx, traffics)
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
		if clientToAdd.inbound.NodeID != nil {
			mutationBatch.addNode(*clientToAdd.inbound.NodeID)
			continue
		}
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

// resetUnhostedClientTraffic zeroes a client no inbound holds, so there is no node or core to tell.
func (s *InboundService) resetUnhostedClientTraffic(clientEmail string) error {
	err := submitTrafficWrite(func() error {
		return database.GetDB().Transaction(func(tx *gorm.DB) error {
			if err := rejectTsubasaClients(tx, []string{clientEmail}, errTsubasaTraffic); err != nil {
				return err
			}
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
	return s.resetClientTraffic(id, clientEmail, false)
}

func (s *InboundService) resetClientTraffic(id int, clientEmail string, onSchedule bool) (needRestart bool, err error) {
	local, err := isTsubasaResetTarget(id)
	if err != nil {
		return false, err
	}
	if local {
		if onSchedule || s.FromNodeSync || clientEmail == "" {
			return false, errTsubasaTraffic
		}
		return false, resetTsubasaUsage(id, clientEmail)
	}
	var ownNode *int
	err = submitTrafficWrite(func() error {
		var inner error
		needRestart, ownNode, inner = s.resetClientTrafficLocked(id, clientEmail, onSchedule)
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

func (s *InboundService) resetClientTrafficLocked(id int, clientEmail string, onSchedule bool) (bool, *int, error) {
	needRestart := false
	var reenablePlan *trafficLocalApplyPlan
	var reenableNodeID *int
	// This inbound's stored entry read off and this reset flips it back on,
	// in the same transaction as the zeroing.
	flipStoredEntry := false

	if err := CheckClientTrafficSupport(clientEmail); err != nil {
		return false, nil, err
	}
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
		traffic.CounterEpoch++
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
		if _, err := queueNodeResets(tx, []string{clientEmail}, onSchedule); err != nil {
			return err
		}
		if err := tx.Where("email = ?", clientEmail).Delete(&model.NodeClientTraffic{}).Error; err != nil {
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
	var restore, nodeIDs []int
	err := runSerializedTx(func(tx *gorm.DB) error {
		var err error
		if restore, err = quotaDisabledInboundIDs(tx, time.Now().UnixMilli()); err != nil {
			return err
		}
		if nodeIDs, err = queueNodeInboundResets(tx, 0, false); err != nil {
			return err
		}
		return resetAllTrafficsTx(tx)
	})
	if err != nil {
		return false, err
	}
	// Before an inbound is switched on again: over its old counters the node would switch it off.
	s.deliverNodeResetsNow(nodeIDs)
	needRestart := false
	for _, id := range restore {
		nr, err := s.SetInboundEnable(id, true)
		if err != nil {
			logger.Warning("ResetAllTraffics: re-enable quota-disabled inbound", id, "failed:", err)
			continue
		}
		needRestart = needRestart || nr
	}
	return needRestart, nil
}

func resetAllTrafficsTx(tx *gorm.DB) error {
	now := time.Now().UnixMilli()

	return tx.Model(model.Inbound{}).
		Where("user_id > ? AND protocol <> ?", 0, model.Tsubasa).
		Updates(map[string]any{
			"up":                      0,
			"down":                    0,
			"counter_epoch":           gorm.Expr("counter_epoch + 1"),
			"last_traffic_reset_time": now,
		}).Error
}

// ResetInboundTraffic zeroes one inbound's counters and brings it back when
// its own traffic cap was what switched it off.
func (s *InboundService) ResetInboundTraffic(id int) (bool, error) {
	return s.resetInboundTraffic(id, false)
}

// ResetInboundTrafficOnSchedule is ResetInboundTraffic for the inbound's reset cycle, which its node runs too.
func (s *InboundService) ResetInboundTrafficOnSchedule(id int) (bool, error) {
	return s.resetInboundTraffic(id, true)
}

func (s *InboundService) resetInboundTraffic(id int, onSchedule bool) (bool, error) {
	local, err := isTsubasaResetTarget(id)
	if err != nil {
		return false, err
	}
	if local {
		if onSchedule || s.FromNodeSync {
			return false, errTsubasaTraffic
		}
		return false, resetTsubasaUsage(id, "")
	}
	var quotaOff bool
	var nodeIDs []int
	if err := runSerializedTx(func(tx *gorm.DB) error {
		now := time.Now().UnixMilli()
		var err error
		if err := rejectTsubasaInbound(tx, id, errTsubasaTraffic); err != nil {
			return err
		}
		if quotaOff, err = quotaDisabledInbound(tx, id, now); err != nil {
			return err
		}
		if nodeIDs, err = queueNodeInboundResets(tx, id, onSchedule); err != nil {
			return err
		}
		reset := tx.Model(model.Inbound{}).Where("id = ?", id).
			Updates(map[string]any{"up": 0, "down": 0, "counter_epoch": gorm.Expr("counter_epoch + 1"), "last_traffic_reset_time": now})
		if reset.Error != nil {
			return reset.Error
		}
		if reset.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	}); err != nil {
		return false, err
	}
	// Before the inbound is switched on again: over its old counters the node would switch it off.
	s.deliverNodeResetsNow(nodeIDs)
	if !quotaOff {
		return false, nil
	}
	needRestart, err := s.SetInboundEnable(id, true)
	if err != nil {
		logger.Warning("ResetInboundTraffic: re-enable quota-disabled inbound", id, "failed:", err)
	}
	return needRestart, nil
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
		if err := rejectTsubasaClients(db, []string{email}, errTsubasaTraffic); err != nil {
			return err
		}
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
