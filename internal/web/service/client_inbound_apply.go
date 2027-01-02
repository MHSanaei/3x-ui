package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawg"
	"github.com/mhsanaei/3x-ui/v3/internal/amneziawgkern"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/random"
	"github.com/mhsanaei/3x-ui/v3/internal/virtualtunnel"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
)

// droppedClientSessionsSupportsTargetedCutoff reports whether the running core can cut this inbound's sessions.
var droppedClientSessionsSupportsTargetedCutoff = func(inbound *model.Inbound) bool {
	process := currentXrayProcess()
	if !processSupportsTargetedCutoff(process) {
		return false
	}
	return runningInboundSupportsTargetedCutoffForCore(process.GetConfig(), inbound.Tag, processHasBroadTargetedCutoff(process))
}

// endDroppedClientSessions is what restartXrayOnClientDisable asks for once the API removed a
// client: a core before 26.12.22 drops the credential only, so the restart is queued here.
func endDroppedClientSessions(inbound *model.Inbound) bool {
	if inbound != nil && inbound.NodeID == nil && (inbound.Protocol != model.MTProto || mtprotoRoutesThroughXray(inbound)) {
		xrayState.noteConfigChange()
	}
	if inbound != nil && inbound.NodeID == nil && droppedClientSessionsSupportsTargetedCutoff(inbound) {
		return false
	}
	on := restartAfterClientRemoval()
	if on && removalLeavesXraySessions(inbound) {
		markSessionDropPending()
	}
	return on
}

func restartAfterClientRemoval() bool {
	on, err := (&SettingService{}).GetRestartXrayOnClientDisable()
	if err != nil {
		logger.Warning("get RestartXrayOnClientDisable failed:", err)
	}
	return on
}

func clientReverseTag(r *model.ClientReverse) string {
	if r == nil {
		return ""
	}
	return r.Tag
}

func wireguardDevicesEqual(a, b []model.WireguardDevice) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Id != b[i].Id ||
			a[i].Name != b[i].Name ||
			a[i].Enable != b[i].Enable ||
			a[i].PrivateKey != b[i].PrivateKey ||
			a[i].PublicKey != b[i].PublicKey ||
			a[i].PreSharedKey != b[i].PreSharedKey ||
			!slices.Equal(a[i].AllowedIPs, b[i].AllowedIPs) {
			return false
		}
	}
	return true
}

// clientRuntimeConfigChanged reports whether any field read by coreUserFromClient
// or the client's enabled state changed between oldClient and newClient.
func clientRuntimeConfigChanged(oldClient, newClient *model.Client) bool {
	return oldClient.Enable != newClient.Enable ||
		oldClient.Email != newClient.Email ||
		oldClient.ID != newClient.ID ||
		oldClient.Security != newClient.Security ||
		oldClient.Flow != newClient.Flow ||
		oldClient.Auth != newClient.Auth ||
		oldClient.Password != newClient.Password ||
		oldClient.PublicKey != newClient.PublicKey ||
		!slices.Equal(oldClient.AllowedIPs, newClient.AllowedIPs) ||
		oldClient.PreSharedKey != newClient.PreSharedKey ||
		oldClient.KeepAliveSeconds() != newClient.KeepAliveSeconds() ||
		clientReverseTag(oldClient.Reverse) != clientReverseTag(newClient.Reverse) ||
		!wireguardDevicesEqual(oldClient.WireguardDevices, newClient.WireguardDevices)
}

func clientEditRevokesAccess(oldClient, newClient *model.Client) bool {
	return oldClient.Enable && (!newClient.Enable || clientRuntimeConfigChanged(oldClient, newClient))
}

func isClientTrafficDisabled(db *gorm.DB, email string) (bool, error) {
	if email == "" {
		return false, nil
	}
	var enables []bool
	if err := db.Model(xray.ClientTraffic{}).Where("email = ?", email).Limit(1).Pluck("enable", &enables).Error; err != nil {
		return false, err
	}
	return len(enables) > 0 && !enables[0], nil
}

// coreLacksClient reports a client the core was built without, as its record or its usage row is off. An edit
// of several inbounds asks before the first is written, which switches both on for all.
func coreLacksClient(db *gorm.DB, email string) (bool, error) {
	if disabled, err := isClientTrafficDisabled(db, email); disabled || err != nil {
		return disabled, err
	}
	var off int64
	err := db.Model(&model.ClientRecord{}).Where("email = ? AND enable = ?", email, false).Count(&off).Error
	return off > 0, err
}

func localBatchAddUsers(rt runtime.Runtime, ib *model.Inbound, ops []runtime.UserAddOp) bool {
	if len(ops) == 0 {
		return false
	}
	needRestart := false
	if batchRt, ok := rt.(runtime.UserBatchRuntime); ok {
		for _, err1 := range batchRt.AddUsers(context.Background(), ib, ops) {
			if err1 != nil {
				logger.Debug("Error in adding client on", rt.Name(), ":", err1)
				needRestart = true
			}
		}
		return needRestart
	}
	for _, op := range ops {
		if err1 := rt.AddUser(context.Background(), ib, op.User); err1 != nil {
			logger.Debug("Error in adding client on", rt.Name(), ":", err1)
			needRestart = true
		}
	}
	return needRestart
}

func localBatchRemoveUsers(rt runtime.Runtime, ib *model.Inbound, emails []string) (removedAny bool, needRestart bool) {
	if len(emails) == 0 {
		return false, false
	}
	if batchRt, ok := rt.(runtime.UserBatchRuntime); ok && len(emails) > 1 {
		for i, err1 := range batchRt.RemoveUsers(context.Background(), ib, emails) {
			if err1 == nil {
				removedAny = true
			} else if !strings.Contains(err1.Error(), fmt.Sprintf("User %s not found.", emails[i])) {
				logger.Debug("Error in removing client on", rt.Name(), ":", err1)
				needRestart = true
			}
		}
		if needRestart {
			noteLocalXrayRevocation(ib)
		}
		return removedAny, needRestart
	}
	for _, email := range emails {
		err1 := rt.RemoveUser(context.Background(), ib, email)
		if err1 == nil {
			removedAny = true
		} else if !strings.Contains(err1.Error(), fmt.Sprintf("User %s not found.", email)) {
			logger.Debug("Error in removing client on", rt.Name(), ":", err1)
			needRestart = true
		}
	}
	if needRestart {
		noteLocalXrayRevocation(ib)
	}
	return removedAny, needRestart
}

// xrayServesAny reports whether the core of this panel serves one of the clients on the inbound. It reads
// its users from the links and records, which can hold a client the settings have lost or switched off.
func xrayServesAny(tx *gorm.DB, inbound *model.Inbound, emails []string) (bool, error) {
	if inbound.NodeID != nil || servedOutsideXray(inbound.Protocol) {
		return false, nil
	}
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var served int64
		if err := tx.Table("client_inbounds ci").Joins("JOIN clients c ON c.id = ci.client_id").
			Where("ci.inbound_id = ? AND c.email IN ? AND c.enable = ?", inbound.Id, batch, true).
			Where("NOT EXISTS (SELECT 1 FROM client_traffics ct WHERE ct.email = c.email AND ct.enable = ?)", false).
			Count(&served).Error; err != nil {
			return false, err
		}
		if served > 0 {
			return true, nil
		}
	}
	return false, nil
}

func validateAmneziaWGClientWrite(inbound *model.Inbound, clients []model.Client, previousEmail string) error {
	if inbound.Protocol != model.AmneziaWG {
		return nil
	}
	var settings amneziawg.InboundSettings
	if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
		return fmt.Errorf("amneziawg: invalid settings: %w", err)
	}
	for _, client := range clients {
		for _, value := range []struct{ field, value string }{
			{"email", client.Email},
			{"publicKey", client.PublicKey},
			{"preSharedKey", client.PreSharedKey},
		} {
			if err := amneziawg.ValidateConfigValue(value.field, value.value); err != nil {
				return fmt.Errorf("amneziawg: client %q: %w", client.Email, err)
			}
		}
		for _, allowedIP := range client.AllowedIPs {
			if err := amneziawg.ValidateConfigValue("allowedIPs", allowedIP); err != nil {
				return fmt.Errorf("amneziawg: client %q: %w", client.Email, err)
			}
		}
	}
	if settings.Server == nil || !settings.Server.KernelMode {
		return nil
	}
	inst := amneziawg.Instance{Listen: inbound.Listen, IPv6Enabled: settings.Server.IPv6Enabled}
	v4Base, _, err := defaultAmneziaWGSubnetBases(inbound.Settings)
	if err != nil {
		return err
	}
	inst.Address = []string{v4Base}
	for _, client := range clients {
		inst.Peers = append(inst.Peers, amneziawg.Peer{
			Email: client.Email, AllowedIPs: client.AllowedIPs, ForwardedPorts: client.ForwardedPortsSpec(),
		})
	}
	if err := amneziawgkern.ValidateInstanceFeatures(inst, settings.Server.RouteThroughXray); err != nil {
		return err
	}
	if !inbound.Enable {
		return nil
	}
	inst.Peers = nil
	for _, client := range clients {
		if !client.Enable {
			continue
		}
		allowedIPs := client.AllowedIPs
		for _, old := range settings.Clients {
			if previousEmail == "" || !strings.EqualFold(old.Email, previousEmail) {
				continue
			}
			if len(allowedIPs) == 0 {
				allowedIPs = old.AllowedIPs
			}
			// Preserve legacy addresses on active peers; validate newly added
			// addresses, or every address when enabling a disabled peer.
			if old.Enable {
				allowedIPs = slices.DeleteFunc(slices.Clone(allowedIPs), func(ip string) bool {
					return slices.Contains(old.AllowedIPs, ip)
				})
			}
			break
		}
		inst.Peers = append(inst.Peers, amneziawg.Peer{Email: client.Email, AllowedIPs: allowedIPs})
	}
	return amneziawgkern.ValidatePeerSubnets(inst)
}

func sameClientConfigExceptUpdatedAt(a, b map[string]any) bool {
	aa := maps.Clone(a)
	bb := maps.Clone(b)
	delete(aa, "updated_at")
	delete(bb, "updated_at")
	an, aerr := json.Marshal(aa)
	bn, berr := json.Marshal(bb)
	return aerr == nil && berr == nil && string(an) == string(bn)
}

// advancePushedInbound advances volatile and durable baselines only when the
// exact pre-edit state is proven; persistence failure clears volatile skip.
func advancePushedInbound(ctx context.Context, rt runtime.Runtime, prevSettings, pushedSettings string, ib *model.Inbound, batch *nodeClientBatch) bool {
	rem, ok := rt.(*runtime.Remote)
	if !ok {
		return true
	}
	prev := *ib
	prev.Settings = prevSettings
	pushed := *ib
	pushed.Settings = pushedSettings
	if !rem.AdvancePushedInbound(&prev, &pushed) {
		return true
	}
	if ib.NodeID == nil {
		return true
	}
	nodeID := *ib.NodeID
	guard := deliveredFingerprintGuard{inboundID: ib.Id, nodeID: nodeID, generation: batch.generation, remote: rem}
	prevFP := runtime.InboundWireFingerprint(&prev, nodeID)
	nextFP := runtime.InboundWireFingerprint(&pushed, nodeID)
	if err := advanceInboundDeliveredFingerprint(ctx, guard, prevFP, nextFP); err != nil {
		rem.ForgetPushedInbound(ib.Tag)
		logger.Warningf("client push baseline advance failed for node %d inbound %d: %v", nodeID, ib.Id, err)
		return false
	}
	return true
}

// delInboundClients removes several clients from one inbound in one pass, with the semantics of
// DelInboundClientByEmail. needRestart is the OR across all removals.
func (s *ClientService) delInboundClients(inboundSvc *InboundService, inboundId int, recs []*model.ClientRecord, keepTraffic bool) (restartNeeded bool, saveErr error) {
	defer InvalidateSubData()
	if len(recs) == 0 {
		return false, nil
	}
	mutation := beginInboundClientMutation(inboundId)
	defer mutation.close()

	oldInbound, err := inboundSvc.GetInbound(inboundId)
	if err != nil {
		logger.Error("Load Old Data Error")
		return false, err
	}
	defer s.recordClientNodeFailure(oldInbound.NodeID, &saveErr)

	// Match by email — the client's stable identity (see Delete). Removes every
	// entry carrying a wanted email, independent of credential drift.
	wanted := make(map[string]struct{}, len(recs))
	for _, rec := range recs {
		if rec.Email != "" {
			wanted[rec.Email] = struct{}{}
		}
	}

	wantedEmails := slices.Sorted(maps.Keys(wanted))

	type removedClient struct {
		email      string
		needApiDel bool
	}
	db := database.GetDB()
	var removed []removedClient
	var newSettingsStr string
	if fastRaw, fastRemoved, ok := removeClientsFast(db, inboundId, oldInbound.Settings, wanted); ok {
		if len(fastRemoved) == 0 {
			return s.unlinkAbsentClients(oldInbound, wantedEmails, nil)
		}
		removed = make([]removedClient, len(fastRemoved))
		for i, r := range fastRemoved {
			removed[i] = removedClient{email: r.email, needApiDel: r.enable}
		}
		newSettingsStr = fastRaw
	} else {
		var settings map[string]any
		if err := json.Unmarshal([]byte(oldInbound.Settings), &settings); err != nil {
			return false, err
		}
		interfaceClients, ok := settings["clients"].([]any)
		if !ok {
			return false, common.NewError("invalid clients format in inbound settings")
		}
		removed = make([]removedClient, 0, len(wanted))
		newClients := make([]any, 0, len(interfaceClients))
		for _, client := range interfaceClients {
			c, ok := client.(map[string]any)
			if !ok {
				newClients = append(newClients, client)
				continue
			}
			email, _ := c["email"].(string)
			if _, hit := wanted[email]; hit && email != "" {
				enable, _ := c["enable"].(bool)
				removed = append(removed, removedClient{email: email, needApiDel: enable})
				continue
			}
			newClients = append(newClients, client)
		}
		if len(removed) == 0 {
			return s.unlinkAbsentClients(oldInbound, wantedEmails, nil)
		}
		newClients = compactOrphans(db, newClients)
		if newClients == nil {
			newClients = []any{}
		}
		settings["clients"] = newClients
		encoded, err := json.MarshalIndent(settings, "", "  ")
		if err != nil {
			return false, err
		}
		newSettingsStr = string(encoded)
	}

	prevSettings := oldInbound.Settings
	oldInbound.Settings = newSettingsStr
	newSettings := []byte(newSettingsStr)

	var sharedSet map[string]bool
	if !keepTraffic {
		removedEmails := make([]string, 0, len(removed))
		for _, r := range removed {
			if r.email != "" {
				removedEmails = append(removedEmails, r.email)
			}
		}
		var sharedErr error
		sharedSet, sharedErr = inboundSvc.emailsUsedByOtherInbounds(db, removedEmails, inboundId)
		if sharedErr != nil {
			return false, sharedErr
		}
	}

	needRestart := false

	// Read each client's live state before the DB write (DelClientStat would
	// erase the enable flag we need to decide on a runtime removal).
	type delTarget struct {
		email       string
		emailShared bool
		notDepleted bool
		needApiDel  bool
	}
	usageOn := make(map[string]bool, len(removed))
	for _, batch := range chunkStrings(wantedEmails, sqlInChunk) {
		var emails []string
		if err := db.Model(xray.ClientTraffic{}).Where("email IN ? AND enable = ?", batch, true).Pluck("email", &emails).Error; err != nil {
			logger.Error("Get stats error")
			return needRestart, err
		}
		for _, email := range emails {
			usageOn[email] = true
		}
	}
	targets := make([]delTarget, 0, len(removed))
	onlyInCore := maps.Clone(wanted)
	for _, r := range removed {
		email := r.email
		emailShared := sharedSet[strings.ToLower(strings.TrimSpace(email))]
		targets = append(targets, delTarget{email: email, emailShared: emailShared, notDepleted: usageOn[email], needApiDel: r.needApiDel})
		if r.needApiDel {
			delete(onlyInCore, email)
		}
	}
	staleCore := false

	// Persist the batch deletion atomically, serialized against the traffic poll
	// to avoid the cross-transaction lock-order deadlock (runSerializedTx).
	if txErr := mutation.commit(oldInbound, nodeClientDelta, func(tx *gorm.DB) error {
		var err error
		if staleCore, err = xrayServesAny(tx, oldInbound, slices.Collect(maps.Keys(onlyInCore))); err != nil {
			return err
		}
		var purgeIPs []string
		for _, t := range targets {
			if t.emailShared || keepTraffic {
				continue
			}
			purgeIPs = append(purgeIPs, t.email)
			if len(t.email) > 0 {
				if e := inboundSvc.DelClientStat(tx, t.email); e != nil {
					logger.Error("Delete stats Data Error")
					return e
				}
			}
		}
		if e := inboundSvc.delClientIPsByEmails(tx, purgeIPs); e != nil {
			return e
		}
		if e := commitInboundClientSettings(tx, oldInbound, prevSettings); e != nil {
			return e
		}
		// The links go with or without an entry in the settings, see unlinkAbsentClients.
		return s.ApplyInboundClientDelta(tx, inboundId, nil, wantedEmails)
	}); txErr != nil {
		return needRestart, txErr
	}
	if staleCore {
		noteLocalXrayRevocation(oldInbound)
		needRestart = true
	}

	if oldInbound.NodeID != nil {
		rt, push, _, perr := inboundSvc.nodePushPlan(oldInbound)
		if perr != nil {
			logger.Warning("Node client detach deferred:", perr)
			s.recordClientNodeDeferred(oldInbound.NodeID)
			return needRestart, nil
		}
		if push && len(targets) <= nodeBulkPushThreshold {
			mutation.push(s, rt, oldInbound, func(ctx context.Context, batch *nodeClientBatch) bool {
				for _, target := range targets {
					if target.email == "" {
						continue
					}
					if !batch.acknowledge(rt.DeleteUser(ctx, oldInbound, target.email)) {
						return false
					}
				}
				return advancePushedInbound(ctx, rt, prevSettings, string(newSettings), oldInbound, batch)
			})
		} else {
			s.recordClientNodeDeferred(oldInbound.NodeID)
		}
		return needRestart, nil
	}

	if servedOutsideXray(oldInbound.Protocol) {
		inboundSvc.applyLocalSidecar(oldInbound.Id, oldInbound.Protocol)
		return needRestart, nil
	}

	removeEmails := make([]string, 0, len(targets))
	for _, t := range targets {
		if t.email != "" && t.needApiDel && t.notDepleted {
			removeEmails = append(removeEmails, t.email)
		}
	}
	if len(removeEmails) > 0 {
		rt, rterr := inboundSvc.runtimeFor(oldInbound)
		if rterr != nil {
			noteLocalXrayRevocation(oldInbound)
			needRestart = true
		} else {
			removedAny, nr := localBatchRemoveUsers(rt, oldInbound, removeEmails)
			if nr || (removedAny && endDroppedClientSessions(oldInbound)) {
				needRestart = true
			}
		}
	}

	return needRestart, nil
}

// otherTunnelAllowedIPs maps every address claimed on another WireGuard/AmneziaWG inbound to its holder,
// disabled ones included. selfEmails skips this identity, which may reuse its own address.
func (s *ClientService) otherTunnelAllowedIPs(db *gorm.DB, inboundSvc *InboundService, excludeID int, selfEmails map[string]struct{}) (map[string]string, error) {
	claims, err := loadTunnelClaims(db, inboundSvc, excludeID)
	if err != nil {
		return nil, err
	}
	return addressesClaimedElsewhere(claims, excludeID, selfEmails), nil
}

// tunnelClaim is the addresses one client has on one WireGuard/AmneziaWG inbound.
type tunnelClaim struct {
	inboundID    int
	inboundLabel string
	email        string // lower case
	addresses    []string
}

func newTunnelClaim(ib *model.Inbound, client model.Client) tunnelClaim {
	name := ib.Remark
	if name == "" {
		name = ib.Tag
	}
	return tunnelClaim{
		inboundID:    ib.Id,
		inboundLabel: fmt.Sprintf("inbound '%s' (#%d)", name, ib.Id),
		email:        strings.ToLower(client.Email),
		addresses:    model.WireguardAllowedIPs(client),
	}
}

func addressesClaimedElsewhere(claims []tunnelClaim, inboundID int, selfEmails map[string]struct{}) map[string]string {
	used := make(map[string]string)
	for _, claim := range claims {
		if _, self := selfEmails[claim.email]; self || claim.inboundID == inboundID {
			continue
		}
		for _, addr := range claim.addresses {
			used[addr] = claim.inboundLabel
		}
	}
	return used
}

// loadTunnelClaims reads the claims of every tunnel inbound but excludeID; 0 excludes none.
func loadTunnelClaims(db *gorm.DB, inboundSvc *InboundService, excludeID int) ([]tunnelClaim, error) {
	var inbounds []*model.Inbound
	err := db.Model(model.Inbound{}).
		Where("protocol IN ? AND id != ?", []model.Protocol{model.WireGuard, model.AmneziaWG}, excludeID).
		Find(&inbounds).Error
	if err != nil {
		return nil, err
	}
	var claims []tunnelClaim
	for _, ib := range inbounds {
		clients, cErr := inboundSvc.GetClients(ib)
		if cErr != nil {
			continue
		}
		for _, c := range clients {
			claims = append(claims, newTunnelClaim(ib, c))
		}
	}
	return claims, nil
}

// checkAddedTunnelAddresses refuses an address an edit gives a client while a client of another
// tunnel inbound has it. One the client already had passes: an old overlap must not block other edits.
func (s *ClientService) checkAddedTunnelAddresses(db *gorm.DB, inboundSvc *InboundService, inboundID int, email string, wanted, stored []string) error {
	if normalized, err := normalizeWireguardAllowedIPs(stored); err == nil {
		stored = normalized
	}
	added := slices.DeleteFunc(slices.Clone(wanted), func(address string) bool { return slices.Contains(stored, address) })
	if len(added) == 0 {
		return nil
	}
	used, err := s.otherTunnelAllowedIPs(db, inboundSvc, inboundID, map[string]struct{}{strings.ToLower(email): {}})
	if err != nil {
		return err
	}
	if entry, taken := wireguardAllowedIPsOverlap(added, slices.Collect(maps.Keys(used))); taken != "" {
		return common.NewError("allowedIPs entry", entry, "overlaps", taken, "used by a client on", used[taken])
	}
	return nil
}

// checkEmailsExistAgainstIdentities names a client whose email is another client's: the same one has the same
// subscription. What master, the panel these come from, put here itself stays its own whatever it changes.
func checkEmailsExistAgainstIdentities(clients []model.Client, existing map[string]existingClientIdentity, master string) string {
	seen := make(map[string]string, len(clients))
	for _, client := range clients {
		if client.Email == "" {
			continue
		}
		key := strings.ToLower(client.Email)
		if prev, ok := seen[key]; ok {
			if prev != client.SubID || client.SubID == "" {
				return client.Email
			}
			continue
		}
		seen[key] = client.SubID
		if rec, ok := existing[key]; ok {
			if !rec.Ambiguous && master != "" && rec.Owner == master && rec.Email == client.Email {
				continue
			}
			if rec.Ambiguous || client.SubID == "" || rec.SubID == "" || rec.SubID != client.SubID {
				return client.Email
			}
		}
	}
	return ""
}

func (s *ClientService) checkEmailsExistForClients(inboundSvc *InboundService, clients []model.Client, master string) (string, error) {
	identities, err := inboundSvc.emailIdentitiesForClients(clients)
	if err != nil {
		return "", err
	}
	return checkEmailsExistAgainstIdentities(clients, identities, master), nil
}

// normalizeReusedInboundAddClientsTx revalidates reuse inside tx and aligns
// canonical email and CreatedAt across Settings JSON, delta, and wire payload.
func normalizeReusedInboundAddClientsTx(tx *gorm.DB, clients []model.Client, interfaceClients []any, addedClients []model.Client, rawCreated []int64, nowTs int64) (bool, error) {
	existingByEmail, err := loadExistingClientIdentities(tx, addedClients)
	if err != nil {
		return false, err
	}
	if existEmail := checkEmailsExistAgainstIdentities(addedClients, existingByEmail, ""); existEmail != "" {
		return false, common.NewError("Duplicate email:", existEmail)
	}
	changed := false
	for i := range addedClients {
		if addedClients[i].Email == "" {
			continue
		}
		rec, ok := existingByEmail[strings.ToLower(addedClients[i].Email)]
		requested := addedClients[i].CreatedAt
		if i < len(rawCreated) {
			requested = rawCreated[i]
		}
		nextCreated := resolveCreateClientCreatedAt(rec.CreatedAt, requested, nowTs, ok)
		nextEmail := addedClients[i].Email
		if ok {
			nextEmail = rec.Email
		}
		emailChanged := nextEmail != addedClients[i].Email
		createdChanged := nextCreated != addedClients[i].CreatedAt
		if !emailChanged && !createdChanged {
			continue
		}
		addedClients[i].Email = nextEmail
		addedClients[i].CreatedAt = nextCreated
		if i < len(clients) {
			clients[i].Email = nextEmail
			clients[i].CreatedAt = nextCreated
		}
		if i < len(interfaceClients) {
			if cm, ok := interfaceClients[i].(map[string]any); ok {
				if emailChanged {
					cm["email"] = nextEmail
				}
				if createdChanged {
					cm["created_at"] = nextCreated
				}
				interfaceClients[i] = cm
			}
		}
		changed = true
	}
	return changed, nil
}

func (s *ClientService) AddInboundClient(inboundSvc *InboundService, data *model.Inbound) (restartNeeded bool, saveErr error) {
	return s.addInboundClient(inboundSvc, data, false, nil, nil)
}

func (s *ClientService) addInboundClient(inboundSvc *InboundService, data *model.Inbound, gateFlow bool, queued *queuedClientCreate, bindings *clientAttachBindings) (restartNeeded bool, saveErr error) {
	return s.addInboundClientWithCreated(inboundSvc, data, gateFlow, queued, bindings, nil, 0)
}

func (s *ClientService) addInboundClientWithCreated(inboundSvc *InboundService, data *model.Inbound, gateFlow bool, queued *queuedClientCreate, bindings *clientAttachBindings, requestedCreated []int64, defaultNow int64) (restartNeeded bool, saveErr error) {
	if bindings == nil {
		defer InvalidateSubData()
	}
	mutation := beginInboundClientMutation(data.Id)
	defer mutation.close()

	clients, err := inboundSvc.GetClients(data)
	if err != nil {
		return false, err
	}
	if err := validateClientsRenewal(clients); err != nil {
		return false, err
	}
	oldInbound, err := inboundSvc.GetInbound(data.Id)
	if err != nil {
		return false, err
	}
	if err := validateVlessTestseed(string(oldInbound.Protocol), data.Settings); err != nil {
		return false, err
	}
	existingClients, err := inboundSvc.GetClients(oldInbound)
	if err != nil {
		return false, err
	}
	if err := validateClientsKeepAliveAgainstExisting(oldInbound.Protocol, clients, existingClients); err != nil {
		return false, err
	}

	var settings map[string]any
	err = json.Unmarshal([]byte(data.Settings), &settings)
	if err != nil {
		return false, err
	}

	rawCreated := make([]int64, len(clients))
	if len(requestedCreated) == len(clients) {
		copy(rawCreated, requestedCreated)
	} else {
		for i := range clients {
			rawCreated[i] = clients[i].CreatedAt
		}
	}
	interfaceClients := settings["clients"].([]any)
	nowTs := defaultNow
	if nowTs == 0 {
		nowTs = time.Now().UnixMilli()
	}
	for i := range interfaceClients {
		if cm, ok := interfaceClients[i].(map[string]any); ok {
			// Create and attach filter flow against the locked inbound snapshot.
			if gateFlow && i < len(clients) && clients[i].Flow != "" && clientWithInboundFlow(clients[i], oldInbound).Flow == "" {
				clients[i].Flow = ""
				delete(cm, "flow")
			}
			rawCreated, hasCreated := cm["created_at"]
			if !hasCreated || rawCreated == nil || (i < len(clients) && clients[i].CreatedAt == 0) {
				cm["created_at"] = nowTs
				if i < len(clients) {
					clients[i].CreatedAt = nowTs
				}
			}
			cm["updated_at"] = nowTs
			if i < len(clients) {
				clients[i].UpdatedAt = nowTs
			}
			existingSub, _ := cm["subId"].(string)
			if strings.TrimSpace(existingSub) == "" {
				generatedSub := random.NumLower(16)
				cm["subId"] = generatedSub
				if i < len(clients) {
					clients[i].SubID = generatedSub
				}
			} else if i < len(clients) {
				clients[i].SubID = existingSub
			}
			interfaceClients[i] = cm
		}
	}
	// Explicit attachment binds each existing row in its write transaction.
	// The add-by-email preflight cannot recognize that row's missing legacy SubID.
	if bindings == nil {
		existEmail, err := s.checkEmailsExistForClients(inboundSvc, clients, s.pushingMaster())
		if err != nil {
			return false, err
		}
		if existEmail != "" {
			return false, common.NewError("Duplicate email:", existEmail)
		}
	}

	defer s.recordClientNodeFailure(oldInbound.NodeID, &saveErr)
	if err := validateTuicClientEmails(oldInbound.Protocol, clients); err != nil {
		return false, err
	}

	// checkEmailsExistForClients exempts a matching subId, so a retried or raced add would duplicate the email
	// here (#5770). clients and interfaceClients stay index-aligned.
	if len(existingClients) > 0 && len(clients) > 0 {
		existingEmails := make(map[string]struct{}, len(existingClients))
		for _, c := range existingClients {
			if c.Email != "" {
				existingEmails[strings.ToLower(c.Email)] = struct{}{}
			}
		}
		keptClients := make([]model.Client, 0, len(clients))
		keptWire := make([]any, 0, len(interfaceClients))
		keptRawCreated := make([]int64, 0, len(rawCreated))
		for i, c := range clients {
			if c.Email != "" {
				if _, dup := existingEmails[strings.ToLower(c.Email)]; dup {
					continue
				}
			}
			keptClients = append(keptClients, c)
			if i < len(interfaceClients) {
				keptWire = append(keptWire, interfaceClients[i])
			}
			if i < len(rawCreated) {
				keptRawCreated = append(keptRawCreated, rawCreated[i])
			}
		}
		if len(keptClients) == 0 {
			return false, nil
		}
		clients = keptClients
		interfaceClients = keptWire
		rawCreated = keptRawCreated
	}

	var selfEmails map[string]struct{}
	if oldInbound.Protocol == model.WireGuard || oldInbound.Protocol == model.AmneziaWG {
		selfEmails = make(map[string]struct{}, len(clients))
		for _, c := range clients {
			if c.Email != "" {
				selfEmails[strings.ToLower(c.Email)] = struct{}{}
			}
		}
		crossUsed, cErr := s.otherTunnelAllowedIPs(database.GetDB(), inboundSvc, oldInbound.Id, selfEmails)
		if cErr != nil {
			return false, cErr
		}
		if oldInbound.Protocol == model.WireGuard {
			if dErr := defaultWireguardClients(oldInbound.Settings, existingClients, clients, interfaceClients, crossUsed); dErr != nil {
				return false, dErr
			}
		}
		if oldInbound.Protocol == model.AmneziaWG {
			if dErr := defaultAmneziaWGClients(oldInbound.Settings, existingClients, clients, interfaceClients, crossUsed); dErr != nil {
				return false, dErr
			}
		}
	}
	if err := validateAmneziaWGClientWrite(oldInbound, clients, ""); err != nil {
		return false, err
	}

	var portCtx portConflictContext
	if oldInbound.Protocol == model.AmneziaWG {
		portCtx, err = inboundSvc.loadPortConflictContext(database.GetDB(), oldInbound.NodeID, oldInbound.Id)
		if err != nil {
			return false, err
		}
	}
	for _, client := range clients {
		if err := s.validateNewClient(oldInbound.Protocol, client); err != nil {
			return false, err
		}
		if oldInbound.Protocol == model.AmneziaWG {
			if hit := inboundSvc.checkForwardedPortsConflict(portCtx, client.ForwardedPortsSpec()); hit != "" {
				return false, common.NewError("amneziawg: forwardedPorts collides with", hit)
			}
		}
	}

	var oldSettings map[string]any
	err = json.Unmarshal([]byte(oldInbound.Settings), &oldSettings)
	if err != nil {
		return false, err
	}

	if oldInbound.Protocol == model.Shadowsocks {
		applyShadowsocksClientMethod(interfaceClients, oldSettings)
	}

	oldClients, _ := oldSettings["clients"].([]any)
	oldSettings["clients"] = append(oldClients, interfaceClients...)

	newSettings, err := json.MarshalIndent(oldSettings, "", "  ")
	if err != nil {
		return false, err
	}

	prevSettings := oldInbound.Settings
	oldInbound.Settings = string(newSettings)

	// From the stamped wire entries, not from clients: created_at / updated_at /
	// subId are written onto interfaceClients above, after clients was parsed.
	addedClients, err := settingsEntriesToClients(interfaceClients)
	if err != nil {
		return false, err
	}

	needRestart := false
	nextOrphanOffset := mutation.lock.orphanOffset
	prunedOrphans := false

	rt, push, _, perr := inboundSvc.nodePushPlan(oldInbound)
	if perr != nil {
		return false, perr
	}

	// Persist client stats + inbound atomically, serialized against the traffic
	// poll to avoid the cross-transaction lock-order deadlock (runSerializedTx).
	write := func(tx *gorm.DB) error {
		// lockInbound is per-inbound, so the pre-tx cross-inbound checks race
		// concurrent writers on other inbounds — re-run them in here (#6225).
		if oldInbound.Protocol == model.WireGuard || oldInbound.Protocol == model.AmneziaWG {
			crossUsed, cErr := s.otherTunnelAllowedIPs(tx, inboundSvc, oldInbound.Id, selfEmails)
			if cErr != nil {
				return cErr
			}
			crossAddrs := make([]string, 0, len(crossUsed))
			for addr := range crossUsed {
				crossAddrs = append(crossAddrs, addr)
			}
			for i := range clients {
				if entry, taken := wireguardAllowedIPsOverlap(model.WireguardAllowedIPs(clients[i]), crossAddrs); taken != "" {
					return common.NewError("allowedIPs entry", entry, "overlaps", taken, "used by a client on", crossUsed[taken])
				}
			}
		}
		if oldInbound.Protocol == model.AmneziaWG {
			txPortCtx, pErr := inboundSvc.loadPortConflictContext(tx, oldInbound.NodeID, oldInbound.Id)
			if pErr != nil {
				return pErr
			}
			for i := range clients {
				if hit := inboundSvc.checkForwardedPortsConflict(txPortCtx, clients[i].ForwardedPortsSpec()); hit != "" {
					return common.NewError("amneziawg: forwardedPorts collides with", hit)
				}
			}
		}
		if bindings == nil && !s.FromNodeSync {
			normalized, nErr := normalizeReusedInboundAddClientsTx(tx, clients, interfaceClients, addedClients, rawCreated, nowTs)
			if nErr != nil {
				return nErr
			}
			if normalized {
				oldSettings["clients"] = append(append([]any(nil), oldClients...), interfaceClients...)
				updatedSettings, mErr := json.MarshalIndent(oldSettings, "", "  ")
				if mErr != nil {
					return mErr
				}
				newSettings = updatedSettings
				oldInbound.Settings = string(updatedSettings)
			}
		}
		// Confirm absence in the writer so an earlier committed re-add survives.
		compacted, next, err := compactAddOrphans(tx, oldClients, mutation.lock.orphanOffset)
		if err != nil {
			return err
		}
		nextOrphanOffset = next
		if len(compacted) != len(oldClients) {
			oldSettings["clients"] = append(compacted, interfaceClients...)
			repaired, err := json.MarshalIndent(oldSettings, "", "  ")
			if err != nil {
				return err
			}
			oldInbound.Settings = string(repaired)
			prunedOrphans = true
		}
		for i := range clients {
			if len(clients[i].Email) == 0 {
				continue
			}
			if e := inboundSvc.AddClientStat(tx, data.Id, &clients[i]); e != nil {
				return e
			}
		}
		if e := commitInboundClientSettings(tx, oldInbound, prevSettings); e != nil {
			return e
		}
		if err := s.ApplyInboundClientDelta(tx, oldInbound.Id, addedClients, nil); err != nil {
			return err
		}
		if bindings != nil && push && oldInbound.NodeID != nil {
			// Only a sync of the node can tell whose version of a client is newer, that here or the one there.
			joins, err := anyRunsElsewhereOnNode(tx, *oldInbound.NodeID, oldInbound.Id, addedClients)
			if err != nil {
				return err
			}
			push = !joins
		}
		return nil
	}
	var txErr error
	if bindings == nil {
		txErr = mutation.commit(oldInbound, nodeClientDelta, write)
	} else {
		txErr = bindings.commit(mutation, oldInbound, addedClients, write)
	}
	if txErr != nil {
		return false, txErr
	}
	if bindings != nil {
		defer InvalidateSubData()
	}
	mutation.lock.orphanOffset = nextOrphanOffset

	// Apply to the running runtime after commit — outside the serialized writer
	// so a slow node call can't stall traffic accounting.
	if oldInbound.NodeID == nil {
		if !push {
			needRestart = true
		} else if oldInbound.Protocol == model.MTProto {
			inboundSvc.applyLocalMtproto(oldInbound.Id)
		} else if oldInbound.Protocol == model.AmneziaWG {
			inboundSvc.applyLocalAmneziaWG(oldInbound.Id)
		} else if oldInbound.Protocol == model.TUIC {
			inboundSvc.applyLocalTuic(oldInbound.Id)
		} else if virtualtunnel.IsVirtualInboundProtocol(oldInbound.Protocol) {
			if err := virtualtunnel.ReconcileInbound(oldInbound.Id); err != nil {
				return needRestart, err
			}
		} else {
			cipher := ""
			if oldInbound.Protocol == model.Shadowsocks {
				cipher, _ = oldSettings["method"].(string)
			}
			addOps := make([]runtime.UserAddOp, 0, len(clients))
			for i := range clients {
				if len(clients[i].Email) == 0 {
					needRestart = true
					continue
				}
				if !clients[i].Enable {
					continue
				}
				addOps = append(addOps, runtime.UserAddOp{
					User:    coreUserFromClient(&clients[i], cipher),
					Replace: true,
				})
			}
			if localBatchAddUsers(rt, oldInbound, addOps) {
				needRestart = true
			}
		}
	} else if push && len(clients) <= nodeBulkPushThreshold {
		if remote, ok := rt.(*runtime.Remote); ok && queued != nil && len(clients) == 1 {
			if mutation.turn == nil || !clients[0].Enable {
				s.recordClientNodeDeferred(oldInbound.NodeID)
			} else {
				mutation.unlock()
				client := clients[0]
				// Create already selected the effective addresses for this inbound.
				client = client.ForOtherPanel()
				raw, err := json.Marshal(client)
				if err != nil {
					s.recordClientNodePush(*oldInbound.NodeID, true, runtime.ClientApplyResult{}, err)
					return needRestart, nil
				}
				previous := *oldInbound
				previous.Settings = prevSettings
				pushed := *oldInbound
				// The add RPC omits unrelated settings merged by the write transaction.
				pushed.Settings = string(newSettings)
				queued.prepare(mutation.turn, remote, &previous, &pushed, string(raw), prunedOrphans)
				mutation.turn = nil
			}
			return needRestart, nil
		}
		mutation.push(s, rt, oldInbound, func(ctx context.Context, batch *nodeClientBatch) bool {
			for _, client := range clients {
				// Older nodes coerce enable=true. Reconcile the rest of this batch.
				if !client.Enable {
					return false
				}
				if !batch.acknowledge(rt.AddClient(ctx, oldInbound, client)) {
					return false
				}
			}
			// AddClient only pushed the new clients. Reconcile any orphan removals.
			if !prunedOrphans {
				return advancePushedInbound(ctx, rt, prevSettings, string(newSettings), oldInbound, batch)
			}
			return false
		})
	} else {
		s.recordClientNodeDeferred(oldInbound.NodeID)
	}

	return needRestart, nil
}

// sentBlankPreSharedKey reports an entry that removes its preshared key; one without the field keeps it.
func sentBlankPreSharedKey(entries []any) bool {
	if len(entries) == 0 {
		return false
	}
	entry, _ := entries[0].(map[string]any)
	key, sent := entry["preSharedKey"].(string)
	return sent && key == ""
}

func (s *ClientService) UpdateInboundClient(inboundSvc *InboundService, data *model.Inbound, oldEmail string) (restartNeeded bool, saveErr error) {
	return s.updateInboundClient(inboundSvc, data, oldEmail, false)
}

// inboundClientEdit is an edit of one client on one inbound that passed every check, ready to be written.
type inboundClientEdit struct {
	inbound        *model.Inbound
	clients        []model.Client
	oldClients     []model.Client
	index          int
	oldEmail       string
	entries        []any
	checkAddresses bool
}

// checkInboundClientEdit judges an edit and fills in what it leaves out, writing nothing. A refusal comes
// with the edit too once its inbound is known, for the node that is to be named.
func (s *ClientService) checkInboundClientEdit(inboundSvc *InboundService, data *model.Inbound, oldEmail string) (edit *inboundClientEdit, err error) {
	clients, err := inboundSvc.GetClients(data)
	if err != nil {
		return nil, err
	}
	if err := validateClientsRenewal(clients); err != nil {
		return nil, err
	}
	oldInbound, err := inboundSvc.GetInbound(data.Id)
	if err != nil {
		return nil, err
	}
	if err := validateVlessTestseed(string(oldInbound.Protocol), data.Settings); err != nil {
		return nil, err
	}
	var settings map[string]any
	err = json.Unmarshal([]byte(data.Settings), &settings)
	if err != nil {
		return nil, err
	}

	interfaceClients := settings["clients"].([]any)

	edit = &inboundClientEdit{inbound: oldInbound}
	if err := validateTuicClientEmails(oldInbound.Protocol, clients); err != nil {
		return edit, err
	}

	oldClients, err := inboundSvc.GetClients(oldInbound)
	if err != nil {
		return edit, err
	}
	// A virtual inbound keeps its clients in the normalized tables only; its
	// settings JSON carries no clients array (every entry there is an orphan).
	virtualInbound := virtualtunnel.IsVirtualInboundProtocol(oldInbound.Protocol)
	if virtualInbound {
		oldClients, err = inboundSvc.ListClientsForInbound(oldInbound.Id)
		if err != nil {
			return edit, err
		}
	}
	for i, client := range clients {
		identityEmail := client.Email
		if i == 0 {
			identityEmail = oldEmail
		}
		if err := validateClientKeepAliveAgainstExisting(oldInbound.Protocol, client, oldClients, identityEmail); err != nil {
			return edit, fmt.Errorf("client %q: %w", client.Email, err)
		}
	}

	newClientId := ""
	switch oldInbound.Protocol {
	case "trojan", "masque":
		newClientId = clients[0].Password
	case "shadowsocks":
		newClientId = clients[0].Email
	case "hysteria":
		newClientId = clients[0].Auth
	case "wireguard", "amneziawg":
		newClientId = clients[0].Email
	case "mtproto":
		newClientId = clients[0].Email
	default:
		newClientId = clients[0].ID
	}

	// Matched by email only: credentials can drift from the inbound JSON.
	clientIndex := -1
	for index, oldClient := range oldClients {
		if strings.EqualFold(oldClient.Email, oldEmail) {
			oldEmail = oldClient.Email
			clientIndex = index
			break
		}
	}

	if oldInbound.Protocol != model.OpenVPN && newClientId == "" {
		return edit, common.NewError("empty client ID")
	}
	if clientIndex == -1 {
		return edit, common.NewError("client not found by email")
	}
	if strings.TrimSpace(clients[0].Email) == "" {
		return edit, common.NewError("client email is required")
	}
	if oldInbound.Protocol == model.MTProto && clients[0].AdTag != "" && !model.ValidMtprotoAdTag(clients[0].AdTag) {
		return edit, common.NewError("mtproto client ad tag must be 32 hex characters")
	}

	if !strings.EqualFold(clients[0].Email, oldEmail) {
		existEmail, err := s.checkEmailsExistForClients(inboundSvc, clients, "")
		if err != nil {
			return edit, err
		}
		if existEmail != "" {
			return edit, common.NewError("Duplicate email:", existEmail)
		}
	}

	if clients[0].ID != oldClients[clientIndex].ID {
		if err := checkNewClientID(oldInbound.Protocol, clients[0]); err != nil {
			return edit, err
		}
	}
	if clients[0].Flow != oldClients[clientIndex].Flow && !s.FromNodeSync {
		if err := checkNewClientFlow(oldInbound.Protocol, clients[0]); err != nil {
			return edit, err
		}
	}

	// An edit never rotates tunnel keys: what the payload leaves out is carried forward, except the public
	// half of a new private key.
	if (oldInbound.Protocol == model.WireGuard || oldInbound.Protocol == model.AmneziaWG) && clientIndex >= 0 && clientIndex < len(oldClients) {
		old := oldClients[clientIndex]
		if clients[0].WireguardDevices == nil {
			clients[0].WireguardDevices = model.CloneWireguardDevices(old.WireguardDevices)
		}
		if clients[0].WgDeviceLimit == 0 {
			clients[0].WgDeviceLimit = old.WgDeviceLimit
		}
		if clients[0].PublicKey == "" {
			if clients[0].PrivateKey == "" || clients[0].PrivateKey == old.PrivateKey {
				clients[0].PublicKey = old.PublicKey
			} else if err := defaultTunnelPeerKeypair(&clients[0]); err != nil {
				return edit, err
			}
		}
		if clients[0].PrivateKey == "" {
			clients[0].PrivateKey = old.PrivateKey
		}
		if len(clients[0].AllowedIPs) == 0 {
			clients[0].AllowedIPs = old.AllowedIPs
		} else {
			normalized, nErr := normalizeWireguardAllowedIPs(clients[0].AllowedIPs)
			if nErr != nil {
				return edit, nErr
			}
			if len(normalized) == 0 {
				clients[0].AllowedIPs = old.AllowedIPs
			} else {
				peers := make([]string, 0, len(oldClients))
				for i := range oldClients {
					if i == clientIndex {
						continue
					}
					peers = append(peers, model.WireguardAllowedIPs(oldClients[i])...)
				}
				if entry, taken := wireguardAllowedIPsOverlap(withoutKeptDefaultRoutes(normalized, old.AllowedIPs), peers); taken != "" {
					return edit, common.NewError("wireguard: allowedIPs entry", entry, "overlaps", taken, "used by another client")
				}
				clients[0].AllowedIPs = normalized
			}
		}
		if clients[0].PreSharedKey == "" && !sentBlankPreSharedKey(interfaceClients) {
			clients[0].PreSharedKey = old.PreSharedKey
		}
		if clients[0].KeepAlive == nil {
			clients[0].KeepAlive = old.KeepAlive
		}
		// AWG partial edits (nil: the field was not sent) keep the stored spec; "" withdraws it.
		if oldInbound.Protocol == model.AmneziaWG && clients[0].ForwardedPorts == nil {
			clients[0].ForwardedPorts = old.ForwardedPorts
		}
	}
	// What a master sends was checked there, against more inbounds than this panel knows.
	checkAddresses := !s.FromNodeSync && (oldInbound.Protocol == model.WireGuard || oldInbound.Protocol == model.AmneziaWG)
	if checkAddresses {
		if err := s.checkAddedTunnelAddresses(database.GetDB(), inboundSvc, oldInbound.Id, oldEmail, clients[0].AllowedIPs, oldClients[clientIndex].AllowedIPs); err != nil {
			return edit, err
		}
	}
	if oldInbound.Protocol == model.WireGuard {
		crossUsed, err := s.otherTunnelAllowedIPs(database.GetDB(), inboundSvc, oldInbound.Id, map[string]struct{}{strings.ToLower(oldEmail): {}})
		if err != nil {
			return edit, err
		}
		peers := make([]model.Client, 0, len(oldClients))
		for i := range oldClients {
			if i != clientIndex {
				peers = append(peers, oldClients[i])
			}
		}
		if err := validateWireguardDevices(oldInbound.Settings, peers, &clients[0], crossUsed); err != nil {
			return edit, err
		}
		old := oldClients[clientIndex]
		if clients[0].PublicKey != old.PublicKey || clients[0].PreSharedKey != old.PreSharedKey {
			if err := checkWireguardPeer(clients[0]); err != nil {
				return edit, err
			}
		}
	}
	if err := validateAmneziaWGClientWrite(oldInbound, clients, oldEmail); err != nil {
		return edit, err
	}
	if oldInbound.Protocol == model.AmneziaWG {
		portCtx, err := inboundSvc.loadPortConflictContext(database.GetDB(), oldInbound.NodeID, oldInbound.Id)
		if err != nil {
			return edit, err
		}
		if hit := inboundSvc.checkForwardedPortsConflict(portCtx, clients[0].ForwardedPortsSpec()); hit != "" {
			return edit, common.NewError("amneziawg: forwardedPorts collides with", hit)
		}
	}

	edit.clients, edit.oldClients, edit.index, edit.oldEmail = clients, oldClients, clientIndex, oldEmail
	edit.entries, edit.checkAddresses = interfaceClients, checkAddresses
	return edit, nil
}

func (s *ClientService) updateInboundClient(inboundSvc *InboundService, data *model.Inbound, oldEmail string, forceRuntimeSync bool) (restartNeeded bool, saveErr error) {
	defer InvalidateSubData()
	mutation := beginInboundClientMutation(data.Id)
	defer mutation.close()

	edit, err := s.checkInboundClientEdit(inboundSvc, data, oldEmail)
	if edit != nil {
		defer s.recordClientNodeFailure(edit.inbound.NodeID, &saveErr)
	}
	if err != nil {
		return false, err
	}
	oldInbound, clients, oldClients, clientIndex := edit.inbound, edit.clients, edit.oldClients, edit.index
	interfaceClients, checkAddresses := edit.entries, edit.checkAddresses
	oldEmail = edit.oldEmail
	virtualInbound := virtualtunnel.IsVirtualInboundProtocol(oldInbound.Protocol)

	var oldSettings map[string]any
	err = json.Unmarshal([]byte(oldInbound.Settings), &oldSettings)
	if err != nil {
		return false, err
	}
	settingsClients, _ := oldSettings["clients"].([]any)
	var preservedCreated any
	var preservedSubID string
	var oldClientMap map[string]any
	if clientIndex >= 0 && clientIndex < len(settingsClients) {
		if oldMap, ok := settingsClients[clientIndex].(map[string]any); ok {
			oldClientMap = oldMap
			if v, ok2 := oldMap["created_at"]; ok2 {
				preservedCreated = v
			}
			preservedSubID, _ = oldMap["subId"].(string)
		}
	}
	// The normalized record is the only place a virtual inbound can preserve
	// created_at/subId from — there is no matching entry in the settings blob.
	if virtualInbound && clientIndex >= 0 && clientIndex < len(oldClients) {
		if oldClients[clientIndex].CreatedAt > 0 {
			preservedCreated = oldClients[clientIndex].CreatedAt
		}
		preservedSubID = oldClients[clientIndex].SubID
	}
	if oldInbound.Protocol == model.Shadowsocks {
		applyShadowsocksClientMethod(interfaceClients, oldSettings)
	}
	if len(interfaceClients) > 0 {
		if newMap, ok := interfaceClients[0].(map[string]any); ok {
			if preservedCreated == nil {
				preservedCreated = time.Now().UnixMilli()
			}
			newMap["created_at"] = preservedCreated
			newSub, _ := newMap["subId"].(string)
			if strings.TrimSpace(newSub) == "" {
				if strings.TrimSpace(preservedSubID) != "" {
					newMap["subId"] = preservedSubID
				} else {
					newMap["subId"] = random.NumLower(16)
				}
			}
			if v, ok2 := newMap["subId"].(string); ok2 {
				clients[0].SubID = v
			}
			if oldInbound.Protocol == model.WireGuard || oldInbound.Protocol == model.AmneziaWG {
				newMap["privateKey"] = clients[0].PrivateKey
				newMap["publicKey"] = clients[0].PublicKey
				newMap["allowedIPs"] = clients[0].AllowedIPs
				if oldInbound.Protocol == model.WireGuard {
					newMap["wireguardDevices"] = clients[0].WireguardDevices
					newMap["wgDeviceLimit"] = clients[0].WgDeviceLimit
				}
				if clients[0].PreSharedKey != "" {
					newMap["preSharedKey"] = clients[0].PreSharedKey
				} else {
					delete(newMap, "preSharedKey")
				}
				if clients[0].KeepAlive != nil {
					newMap["keepAlive"] = clients[0].KeepAlive
				}
				if oldInbound.Protocol == model.AmneziaWG && clients[0].ForwardedPortsSpec() != "" {
					newMap["forwardedPorts"] = clients[0].ForwardedPortsSpec()
				}
			}
			// Withdrawn forwards are stored as no spec at all, whatever the protocol.
			if clients[0].ForwardedPortsSpec() == "" {
				delete(newMap, "forwardedPorts")
			}
			if oldClientMap != nil && sameClientConfigExceptUpdatedAt(oldClientMap, newMap) {
				if v, ok2 := oldClientMap["updated_at"]; ok2 {
					newMap["updated_at"] = v
				} else {
					delete(newMap, "updated_at")
				}
			} else {
				newMap["updated_at"] = time.Now().UnixMilli()
			}
			interfaceClients[0] = newMap
		}
	}
	if !virtualInbound {
		settingsClients[clientIndex] = interfaceClients[0]
		oldSettings["clients"] = settingsClients
	}

	if oldInbound.Protocol == model.VLESS {
		hasVisionFlow := false
		for _, c := range settingsClients {
			cm, ok := c.(map[string]any)
			if !ok {
				continue
			}
			if flow, _ := cm["flow"].(string); flow == "xtls-rprx-vision" {
				hasVisionFlow = true
				break
			}
		}
		if !hasVisionFlow {
			delete(oldSettings, "testseed")
		}
	}

	prevSettings := oldInbound.Settings
	var newSettings []byte
	if virtualInbound {
		// Virtual inbound settings hold no client list, so the blob stays as it
		// is and the normalized-table delta below is the entire write.
		newSettings = []byte(prevSettings)
	} else {
		newSettings, err = json.MarshalIndent(oldSettings, "", "  ")
		if err != nil {
			return false, err
		}
	}

	// From the stamped wire entry, not from clients[0]: created_at, the
	// preserved subId and the WireGuard carry-forward land on interfaceClients.
	changedClients, err := settingsEntriesToClients(interfaceClients[:1])
	if err != nil {
		return false, err
	}

	if !virtualInbound && string(newSettings) == oldInbound.Settings {
		return s.followUnchangedSettings(inboundSvc, oldInbound, changedClients, forceRuntimeSync)
	}

	oldInbound.Settings = string(newSettings)
	var detachEmails []string
	if len(oldEmail) > 0 && oldEmail != clients[0].Email {
		detachEmails = []string{oldEmail}
	}

	needRestart := false

	// Resolved before the DB write, so a failed node-state lookup aborts the update with nothing committed.
	var rt runtime.Runtime
	var push bool
	if len(oldEmail) > 0 {
		var perr error
		rt, push, _, perr = inboundSvc.nodePushPlan(oldInbound)
		if perr != nil {
			return false, perr
		}
	}

	lackedByCore := false
	// Persist client stats + inbound atomically, serialized against the traffic
	// poll to avoid the cross-transaction lock-order deadlock (runSerializedTx).
	if txErr := mutation.commit(oldInbound, nodeClientDelta, func(tx *gorm.DB) error {
		// Same re-check-inside-the-writer rule as AddInboundClient (#6225):
		// the pre-tx pass can race a concurrent writer on another inbound.
		if checkAddresses {
			if err := s.checkAddedTunnelAddresses(tx, inboundSvc, oldInbound.Id, oldEmail, clients[0].AllowedIPs, oldClients[clientIndex].AllowedIPs); err != nil {
				return err
			}
		}
		if oldInbound.Protocol == model.WireGuard {
			crossUsed, err := s.otherTunnelAllowedIPs(tx, inboundSvc, oldInbound.Id, map[string]struct{}{strings.ToLower(oldEmail): {}})
			if err != nil {
				return err
			}
			others := make([]model.Client, 0, len(oldClients))
			for i := range oldClients {
				if i != clientIndex {
					others = append(others, oldClients[i])
				}
			}
			if err := validateWireguardDevices(oldInbound.Settings, others, &clients[0], crossUsed); err != nil {
				return err
			}
		}
		if oldInbound.Protocol == model.AmneziaWG {
			txPortCtx, pErr := inboundSvc.loadPortConflictContext(tx, oldInbound.NodeID, oldInbound.Id)
			if pErr != nil {
				return pErr
			}
			if hit := inboundSvc.checkForwardedPortsConflict(txPortCtx, clients[0].ForwardedPortsSpec()); hit != "" {
				return common.NewError("amneziawg: forwardedPorts collides with", hit)
			}
		}
		if !forceRuntimeSync && oldInbound.NodeID == nil && len(oldEmail) > 0 && oldClients[clientIndex].Enable && clients[0].Enable {
			lacked, dErr := coreLacksClient(tx, oldEmail)
			if dErr != nil {
				return dErr
			}
			lackedByCore = lacked
		}
		if e := commitEditedClients(tx, oldInbound, prevSettings, changedClients); e != nil {
			return e
		}
		clients[0].Enable, clients[0].ExpiryTime = changedClients[0].Enable, changedClients[0].ExpiryTime
		if len(clients[0].Email) > 0 {
			if len(oldEmail) > 0 {
				emailUnchanged := strings.EqualFold(oldEmail, clients[0].Email)
				targetExists := int64(0)
				if !emailUnchanged {
					if e := tx.Model(xray.ClientTraffic{}).Where("email = ?", clients[0].Email).Count(&targetExists).Error; e != nil {
						return e
					}
				}
				if emailUnchanged || targetExists == 0 {
					if e := inboundSvc.UpdateClientStat(tx, oldEmail, &clients[0]); e != nil {
						return e
					}
					if e := inboundSvc.UpdateClientIPs(tx, oldEmail, clients[0].Email); e != nil {
						return e
					}
				} else {
					stillUsed, sErr := inboundSvc.emailUsedByOtherInbounds(tx, oldEmail, data.Id)
					if sErr != nil {
						return sErr
					}
					if !stillUsed {
						if e := inboundSvc.DelClientStat(tx, oldEmail); e != nil {
							return e
						}
						if e := inboundSvc.DelClientIPs(tx, oldEmail); e != nil {
							return e
						}
					}
					if e := inboundSvc.UpdateClientStat(tx, clients[0].Email, &clients[0]); e != nil {
						return e
					}
				}
			} else {
				if e := inboundSvc.AddClientStat(tx, data.Id, &clients[0]); e != nil {
					return e
				}
			}
		} else {
			stillUsed, sErr := inboundSvc.emailUsedByOtherInbounds(tx, oldEmail, data.Id)
			if sErr != nil {
				return sErr
			}
			if !stillUsed {
				if e := inboundSvc.DelClientStat(tx, oldEmail); e != nil {
					return e
				}
				if e := inboundSvc.DelClientIPs(tx, oldEmail); e != nil {
					return e
				}
			}
		}

		// Renamed in the transaction of the settings JSON, so SyncInbound never sees only one of them. Compared by
		// bytes: a case-only edit must rename too, or a duplicate row appears.
		if len(oldEmail) > 0 && oldEmail != clients[0].Email {
			var renameTaken int64
			if e := tx.Model(&model.ClientRecord{}).Where("email = ?", clients[0].Email).Count(&renameTaken).Error; e != nil {
				return e
			}
			if renameTaken == 0 {
				if e := tx.Model(&model.ClientRecord{}).Where("email = ?", oldEmail).Update("email", clients[0].Email).Error; e != nil {
					return e
				}
				if e := renameClientHistoryTx(tx, oldEmail, clients[0].Email, clientChangeSourcePanel, false); e != nil {
					return e
				}
			}
		}
		// detachEmails covers the rename the guard above refused: the old record
		// keeps this inbound's link otherwise, which the full sync used to drop.
		if err := s.ApplyInboundClientDelta(tx, oldInbound.Id, changedClients, detachEmails); err != nil {
			return err
		}
		return nil
	}); txErr != nil {
		return false, txErr
	}

	// Apply to the running runtime after the DB is committed — outside the
	// serialized writer so a slow node call can't stall traffic accounting.
	if len(oldEmail) > 0 {
		needRestart = s.serveEditedClient(inboundSvc, servedClientEdit{
			mutation: mutation, rt: rt, push: push, inbound: oldInbound, prevSettings: prevSettings, newSettings: string(newSettings),
			oldEmail: oldEmail, was: &oldClients[clientIndex], now: &clients[0], reload: lackedByCore || forceRuntimeSync,
		})
	} else {
		s.recordClientNodeDeferred(oldInbound.NodeID)
		logger.Debug("Client old email not found")
		needRestart = true
	}

	return needRestart, nil
}

// servedClientEdit is the committed edit of one client on one inbound, still to reach what serves it.
type servedClientEdit struct {
	mutation                  *inboundClientMutation
	rt                        runtime.Runtime
	push                      bool
	inbound                   *model.Inbound
	prevSettings, newSettings string
	oldEmail                  string
	was, now                  *model.Client
	// reload replaces the user in the core even where nothing it reads has changed.
	reload bool
}

func (s *ClientService) serveEditedClient(inboundSvc *InboundService, edit servedClientEdit) (needRestart bool) {
	inbound, rt, was, now := edit.inbound, edit.rt, edit.was, edit.now
	if inbound.NodeID != nil {
		if !edit.push {
			s.recordClientNodeDeferred(inbound.NodeID)
			return false
		}
		edit.mutation.push(s, rt, inbound, func(ctx context.Context, batch *nodeClientBatch) bool {
			if !batch.acknowledge(updateUserOn(ctx, rt, inbound, edit.oldEmail, *now)) {
				return false
			}
			// A node up to v3.13.5 keeps a preshared key the update leaves out, so the whole inbound follows.
			if was.PreSharedKey != "" && now.PreSharedKey == "" {
				return false
			}
			return advancePushedInbound(ctx, rt, edit.prevSettings, edit.newSettings, inbound, batch)
		})
		return false
	}
	if virtualtunnel.IsVirtualInboundProtocol(inbound.Protocol) {
		if err := virtualtunnel.ReconcileInbound(inbound.Id, edit.oldEmail); err != nil {
			logger.Warningf("virtual tunnel %d reconcile failed: %v", inbound.Id, err)
		}
		return false
	}
	revoking := clientEditRevokesAccess(was, now)
	if !edit.push {
		if revoking {
			noteLocalXrayRevocation(inbound)
		}
		return true
	}
	switch inbound.Protocol {
	case model.MTProto:
		inboundSvc.applyLocalMtproto(inbound.Id)
		return false
	case model.AmneziaWG:
		inboundSvc.applyLocalAmneziaWG(inbound.Id)
		return false
	case model.TUIC:
		inboundSvc.applyLocalTuic(inbound.Id)
		return false
	}
	// Skip no-op RemoveUser + AddUser when no Xray-visible field changed and
	// the client was already enabled in both settings and client_traffics.
	if was.Enable && now.Enable && was.Reverse == nil && now.Reverse == nil && !edit.reload && !clientRuntimeConfigChanged(was, now) {
		return false
	}
	if was.Enable {
		err := rt.RemoveUser(context.Background(), inbound, edit.oldEmail)
		if err == nil {
			logger.Debug("Old client deleted on", rt.Name(), ":", edit.oldEmail)
			// The API removal is enough only while the client is re-added; a
			// dropped one ends its session only through a restart.
			if !now.Enable && endDroppedClientSessions(inbound) {
				needRestart = true
			}
		} else if strings.Contains(err.Error(), fmt.Sprintf("User %s not found.", edit.oldEmail)) {
			logger.Debug("User is already deleted. Nothing to do more...")
		} else {
			logger.Debug("Error in deleting client on", rt.Name(), ":", err)
			if revoking {
				noteLocalXrayRevocation(inbound)
			}
			needRestart = true
		}
	}
	if now.Enable {
		err := rt.AddUser(context.Background(), inbound, coreUserFromClient(now, shadowsocksMethodOf(inbound)))
		if err == nil {
			logger.Debug("Client edited on", rt.Name(), ":", now.Email)
		} else {
			logger.Debug("Error in adding client on", rt.Name(), ":", err)
			needRestart = true
		}
	}
	return needRestart
}

// renameInboundClient gives a client its new name on an inbound that is still on the old one. Record and
// usage row have the name already, and the rest of the inbound's entry stays as it is.
func (s *ClientService) renameInboundClient(inboundSvc *InboundService, inboundID int, oldEmail string, record *model.ClientRecord) (needRestart bool, saveErr error) {
	newEmail := record.Email
	defer InvalidateSubData()
	mutation := beginInboundClientMutation(inboundID)
	defer mutation.close()
	inbound, err := inboundSvc.GetInbound(inboundID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	defer s.recordClientNodeFailure(inbound.NodeID, &saveErr)
	var settings map[string]any
	if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
		return false, err
	}
	entries, _ := settings["clients"].([]any)
	var entry map[string]any
	for _, candidate := range entries {
		if client, email := clientEntryEmail(candidate); strings.EqualFold(email, oldEmail) {
			entry, oldEmail = client, email
			break
		}
	}
	if entry == nil || oldEmail == newEmail {
		return false, nil
	}
	was, err := settingsEntriesToClients([]any{entry})
	if err != nil {
		return false, err
	}
	entry["email"], entry["updated_at"] = newEmail, time.Now().UnixMilli()
	now, err := settingsEntriesToClients([]any{entry})
	if err != nil {
		return false, err
	}
	newSettings, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return false, err
	}
	rt, push, _, err := inboundSvc.nodePushPlan(inbound)
	if err != nil {
		return false, err
	}
	prevSettings := inbound.Settings
	inbound.Settings = string(newSettings)
	if err := mutation.commit(inbound, nodeClientDelta, func(tx *gorm.DB) error {
		if err := commitEditedClients(tx, inbound, prevSettings, now); err != nil || inbound.NodeID == nil {
			return err
		}
		return recordRosterChanges(tx, []rosterChange{{inboundID: inbound.Id, removedEmails: []string{oldEmail}, wanted: []int{record.Id}}})
	}); err != nil {
		return false, err
	}
	return s.serveEditedClient(inboundSvc, servedClientEdit{
		mutation: mutation, rt: rt, push: push, inbound: inbound, prevSettings: prevSettings, newSettings: string(newSettings),
		oldEmail: oldEmail, was: &was[0], now: &now[0],
	}), nil
}

// followUnchangedSettings gives the record and the usage row of a client what the settings already had: the
// core is served by the record, so an edit that changes nothing here can still have to change those.
func (s *ClientService) followUnchangedSettings(inboundSvc *InboundService, inbound *model.Inbound, edited []model.Client, lackedByCore bool) (needRestart bool, err error) {
	err = runSerializedTx(func(tx *gorm.DB) error {
		var current string
		if err := tx.Model(&model.Inbound{}).Where("id = ?", inbound.Id).Select("settings").Take(&current).Error; err != nil {
			return err
		}
		if err := followTrafficTick(inbound.Settings, current, edited); err != nil {
			return err
		}
		if err := inboundSvc.UpdateClientStat(tx, edited[0].Email, &edited[0]); err != nil {
			return err
		}
		if err := s.ApplyInboundClientDelta(tx, inbound.Id, edited, nil); err != nil || !lackedByCore {
			return err
		}
		var err error
		needRestart, err = xrayServesAny(tx, inbound, []string{edited[0].Email})
		return err
	})
	return needRestart, err
}

func (s *ClientService) DelInboundClientByEmail(inboundSvc *InboundService, inboundId int, email string, keepTraffic bool, fullDelete bool) (restartNeeded bool, saveErr error) {
	return s.delInboundClientByEmail(context.Background(), inboundSvc, inboundId, email, keepTraffic, fullDelete, nil)
}

// unlinkAbsentClients drops the links of clients the settings of their inbound do not hold: nothing else
// would ever take them off it. Xray serves them by those links, so it needs a new config then.
func (s *ClientService) unlinkAbsentClients(inbound *model.Inbound, emails []string, check func(tx *gorm.DB) error) (needRestart bool, err error) {
	err = runSerializedTx(func(tx *gorm.DB) (err error) {
		if check != nil {
			if err := check(tx); err != nil {
				return err
			}
		}
		if needRestart, err = xrayServesAny(tx, inbound, emails); err != nil {
			return err
		}
		return s.ApplyInboundClientDelta(tx, inbound.Id, nil, emails)
	})
	if err != nil {
		return false, err
	}
	if needRestart {
		noteLocalXrayRevocation(inbound)
	}
	return needRestart, nil
}

// deleteAbsentClient answers for a client the settings of its inbound do not hold.
func (s *ClientService) deleteAbsentClient(inbound *model.Inbound, email string, target *clientDeleteTarget) (needRestart bool, err error) {
	if target == nil || target.id != 0 {
		needRestart, err = s.unlinkAbsentClients(inbound, []string{email}, func(tx *gorm.DB) error {
			if target == nil {
				return nil
			}
			return target.check(tx, email)
		})
		if err != nil {
			return false, err
		}
	}
	return needRestart, fmt.Errorf("%w for email: %s", ErrClientNotInInbound, email)
}

func (s *ClientService) delInboundClientByEmail(ctx context.Context, inboundSvc *InboundService, inboundId int, email string, keepTraffic, fullDelete bool, target *clientDeleteTarget) (restartNeeded bool, saveErr error) {
	defer InvalidateSubData()
	mutation := beginInboundClientMutation(inboundId)
	defer mutation.close()

	oldInbound, err := inboundSvc.GetInbound(inboundId)
	if err != nil {
		logger.Error("Load Old Data Error")
		return false, err
	}
	defer s.recordClientNodeFailure(oldInbound.NodeID, &saveErr)
	boundLegacy := target != nil && target.id == 0 && target.identity != ""
	if boundLegacy && oldInbound.NodeID != nil {
		return false, runtime.DeleteLegacyMembership
	}

	db := database.GetDB()
	needApiDel := false
	var newSettingsStr string
	usedFast := false
	if !boundLegacy {
		if fastRaw, fastRemoved, ok := removeClientsFast(db, inboundId, oldInbound.Settings, map[string]struct{}{email: {}}); ok {
			if len(fastRemoved) == 0 && (!fullDelete || oldInbound.NodeID == nil) {
				return s.deleteAbsentClient(oldInbound, email, target)
			}
			for _, r := range fastRemoved {
				if r.enable {
					needApiDel = true
				}
			}
			newSettingsStr = fastRaw
			usedFast = true
		}
	}
	if !usedFast {
		settings, err := parseRawSettingsDoc(oldInbound.Settings)
		if err != nil {
			return false, err
		}
		if settings.rawClients == nil {
			return false, common.NewError("invalid clients format in inbound settings")
		}
		type storedClient struct {
			raw   json.RawMessage
			email string
		}
		var newClients []storedClient
		found := false
		for i, raw := range settings.rawClients {
			if len(raw) == 0 || raw[0] != '{' {
				newClients = append(newClients, storedClient{raw: raw})
				continue
			}
			hdr := settings.clientHeaderAt(i)
			if hdr.Email == email {
				if boundLegacy {
					// The inbound lock protects the raw credentials until the settings commit.
					var legacy model.Client
					if json.Unmarshal(raw, &legacy) != nil || legacy.CreatedAt <= 0 || legacy.ToRecord().ClientDeleteVersion() != target.identity {
						return false, runtime.DeleteLegacyMembership
					}
				}
				found = true
				needApiDel = needApiDel || hdr.Enable
			} else {
				newClients = append(newClients, storedClient{raw: raw, email: hdr.Email})
			}
		}
		if !found && (!fullDelete || oldInbound.NodeID == nil) {
			return s.deleteAbsentClient(oldInbound, email, target)
		}
		if !boundLegacy {
			newClients = compactOrphansByEmail(db, newClients, func(c storedClient) string { return c.email })
		}
		settings.rawClients = settings.rawClients[:0]
		for _, c := range newClients {
			settings.rawClients = append(settings.rawClients, c.raw)
		}
		encoded, err := settings.encodeCompact()
		if err != nil {
			return false, err
		}
		newSettingsStr = encoded
	}

	prevSettings := oldInbound.Settings
	oldInbound.Settings = newSettingsStr
	newSettings := []byte(newSettingsStr)

	emailShared, err := inboundSvc.emailUsedByOtherInbounds(db, email, inboundId)
	if err != nil {
		return false, err
	}

	needRestart := false

	// Decide what to delete and the push plan before the serialized DB write —
	// these are reads, and nodePushPlan failing should abort before committing.
	delStat := false
	if len(email) > 0 && !emailShared && !keepTraffic {
		traffic, tErr := inboundSvc.GetClientTrafficByEmail(email)
		if tErr != nil {
			return false, tErr
		}
		delStat = traffic != nil
	}

	// The runtime user belongs to this inbound's tag and email, so a sibling inbound that still carries the
	// email must not keep it here.
	var rt runtime.Runtime
	var push bool
	if len(email) > 0 && (oldInbound.NodeID != nil || needApiDel) && !virtualtunnel.IsVirtualInboundProtocol(oldInbound.Protocol) {
		r, p, _, perr := inboundSvc.nodePushPlan(oldInbound)
		if perr != nil {
			return false, perr
		}
		rt, push = r, p
	}

	// Persist the deletion atomically, serialized against the traffic poll to
	// avoid the cross-transaction lock-order deadlock (runSerializedTx).
	var pending []model.NodePendingClientDelete
	staleCore := false
	work := nodeClientDelta
	var rowIdentities map[string][]string
	if fullDelete {
		work = nodeFullClientDelete
		if oldInbound.NodeID != nil {
			rowIdentities = inboundRowDeleteIdentities(inboundId, prevSettings, []string{email})
		}
	}
	if txErr := mutation.commit(oldInbound, work, func(tx *gorm.DB) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if target != nil {
			if err := target.check(tx, email); err != nil {
				return err
			}
		}
		if !needApiDel {
			var err error
			if staleCore, err = xrayServesAny(tx, oldInbound, []string{email}); err != nil {
				return err
			}
		}
		if !emailShared && !keepTraffic {
			if e := inboundSvc.DelClientIPs(tx, email); e != nil {
				logger.Error("Error in delete client IPs")
				return e
			}
		}
		if delStat {
			if e := inboundSvc.DelClientStat(tx, email); e != nil {
				logger.Error("Delete stats Data Error")
				return e
			}
		}
		if e := commitInboundClientSettings(tx, oldInbound, prevSettings); e != nil {
			return e
		}
		if err := s.ApplyInboundClientDelta(tx, inboundId, nil, []string{email}); err != nil {
			return err
		}
		if fullDelete {
			// Gathered inside the writer, so the inbound that commits last sees its siblings.
			if target != nil && oldInbound.NodeID != nil {
				rowIdentities = target.rows.add(*oldInbound.NodeID, []string{email}, rowIdentities)
			}
			pending, err = queueNodeClientDeletes(tx, oldInbound.NodeID, []string{email}, rowIdentities)
			return err
		}
		return nil
	}); txErr != nil {
		return false, txErr
	}

	// After commit and outside the serialized writer, so a slow node cannot stall traffic accounting. The user
	// goes from this inbound's runtime even when the email stays on another.
	if len(email) > 0 {
		if oldInbound.NodeID == nil {
			if oldInbound.Protocol == model.MTProto {
				// mtg serves the full secret set, so any delete re-applies it; removing the last client stops the sidecar.
				inboundSvc.applyLocalMtproto(oldInbound.Id)
			} else if oldInbound.Protocol == model.AmneziaWG {
				// Same reasoning as MTProto above: the interface config is
				// regenerated from the full peer set, so any delete re-applies it.
				inboundSvc.applyLocalAmneziaWG(oldInbound.Id)
			} else if oldInbound.Protocol == model.TUIC {
				inboundSvc.applyLocalTuic(oldInbound.Id)
			} else if virtualtunnel.IsVirtualInboundProtocol(oldInbound.Protocol) {
				if err := virtualtunnel.ReconcileInbound(oldInbound.Id, email); err != nil {
					logger.Warningf("virtual tunnel %d reconcile failed: %v", oldInbound.Id, err)
				}
			} else if staleCore {
				noteLocalXrayRevocation(oldInbound)
				needRestart = true
			} else if needApiDel {
				// Local inbound: a disabled client isn't in the running Xray, so only
				// a live one (needApiDel) needs an API removal.
				if !push {
					noteLocalXrayRevocation(oldInbound)
					needRestart = true
				} else if err1 := rt.RemoveUser(context.Background(), oldInbound, email); err1 == nil {
					logger.Debug("Client deleted on", rt.Name(), ":", email)
					needRestart = endDroppedClientSessions(oldInbound)
				} else if strings.Contains(err1.Error(), fmt.Sprintf("User %s not found.", email)) {
					logger.Debug("User is already deleted. Nothing to do more...")
				} else {
					logger.Debug("Error in deleting client on", rt.Name(), ":", email)
					noteLocalXrayRevocation(oldInbound)
					needRestart = true
				}
			}
		} else {
			// Sent for disabled clients too, or the node's snapshot brings them back. A full delete must remove the
			// node's client record, not only detach it (#5797).
			if push {
				mutation.push(s, rt, oldInbound, func(ctx context.Context, batch *nodeClientBatch) bool {
					if fullDelete {
						complete := len(pending) > 0
						for _, row := range pending {
							result, attempted, err := applyNodeClientDelete(ctx, rt, row)
							if !batch.acknowledge(result, err) {
								return false
							}
							complete = complete && attempted
						}
						return complete
					}
					if !batch.acknowledge(rt.DeleteUser(ctx, oldInbound, email)) {
						return false
					}
					return advancePushedInbound(ctx, rt, prevSettings, string(newSettings), oldInbound, batch)
				})
			} else {
				s.recordClientNodeDeferred(oldInbound.NodeID)
			}
		}
	}

	return needRestart, nil
}

func (s *ClientService) SetClientTelegramUserID(inboundSvc *InboundService, trafficId int, tgId int64) (bool, error) {
	traffic, inboundID, err := inboundSvc.getClientInboundIDByTrafficID(trafficId)
	if err != nil {
		return false, err
	}
	if inboundID == 0 {
		return false, common.NewError("Inbound Not Found For Traffic ID:", trafficId)
	}

	// On every attached inbound: a sibling left holding the old tgId hands it
	// back to the client record on its next SyncInbound (#5039).
	return s.applyClientFieldByEmail(inboundSvc, traffic.Email, func(c map[string]any) {
		c["tgId"] = tgId
	})
}

func (s *ClientService) CheckIsEnabledByEmail(inboundSvc *InboundService, clientEmail string) (bool, error) {
	// The client's own row answers without loading and parsing its whole
	// inbound; legacy clients never normalized into `clients` fall through.
	if rec, rErr := s.GetRecordByEmail(nil, clientEmail); rErr == nil && rec != nil {
		return rec.Enable, nil
	}

	_, inbound, err := inboundSvc.GetClientInboundByEmail(clientEmail)
	if err != nil {
		return false, err
	}
	if inbound == nil {
		return false, common.NewError("Inbound Not Found For Email:", clientEmail)
	}

	clients, err := inboundSvc.GetClients(inbound)
	if err != nil {
		return false, err
	}

	isEnable := false

	for _, client := range clients {
		if client.Email == clientEmail {
			isEnable = client.Enable
			break
		}
	}

	return isEnable, err
}

func (s *ClientService) ToggleClientEnableByEmail(inboundSvc *InboundService, clientEmail string) (bool, bool, error) {
	current, err := s.CheckIsEnabledByEmail(inboundSvc, clientEmail)
	if err != nil {
		return false, false, err
	}
	target := !current
	needRestart, err := s.applyClientFieldByEmail(inboundSvc, clientEmail, func(c map[string]any) {
		c["enable"] = target
	})
	if err == nil {
		err = noteClientSwitch(database.GetDB(), []string{clientEmail}, target)
	}
	if err != nil {
		return false, needRestart, err
	}
	return target, needRestart, nil
}

func (s *ClientService) SetClientEnableByEmail(inboundSvc *InboundService, clientEmail string, enable bool) (bool, bool, error) {
	current, err := s.CheckIsEnabledByEmail(inboundSvc, clientEmail)
	if err != nil {
		return false, false, err
	}
	if current == enable {
		return false, false, nil
	}
	needRestart, err := s.applyClientFieldByEmail(inboundSvc, clientEmail, func(c map[string]any) {
		c["enable"] = enable
	})
	if err == nil {
		err = noteClientSwitch(database.GetDB(), []string{clientEmail}, enable)
	}
	if err != nil {
		return false, needRestart, err
	}
	return true, needRestart, nil
}

// applyClientFieldByEmail mutates one client on every inbound it is on: a stale sibling
// would hand the old value back to the client record on its next SyncInbound (#5039).
func (s *ClientService) applyClientFieldByEmail(inboundSvc *InboundService, clientEmail string, mutate func(c map[string]any)) (bool, error) {
	defer watchClientChanges(clientChangeSourceTgbot, clientEmail).record()
	generation := database.ConnectionGeneration()
	inboundIds, err := s.GetInboundIdsForEmail(database.GetDB(), clientEmail)
	if err != nil {
		return false, err
	}
	linked := len(inboundIds) > 0
	if !linked {
		// Legacy fallback for clients that only live in the inbound JSON and
		// were never normalized into client_inbounds.
		_, inbound, gErr := inboundSvc.GetClientInboundByEmail(clientEmail)
		if gErr != nil {
			return false, gErr
		}
		if inbound == nil {
			return false, common.NewError("Inbound Not Found For Email:", clientEmail)
		}
		inboundIds = []int{inbound.Id}
	}

	edits := make(map[int]*clientFieldEdit, len(inboundIds))
	var drifted []int
	for _, ibId := range inboundIds {
		edit, eErr := readClientFieldEdit(inboundSvc, ibId, clientEmail)
		if eErr != nil {
			return false, eErr
		}
		edits[ibId] = edit
		if linked && !edit.servesClient() {
			drifted = append(drifted, ibId)
		}
	}
	needRestart := false
	var onlyInCore []*model.Inbound
	if len(drifted) > 0 {
		rec, rErr := s.GetRecordByEmail(nil, clientEmail)
		if rErr != nil {
			return false, rErr
		}
		if onlyInCore, needRestart, err = s.mendDrift(inboundSvc, rec, drifted, generation); err != nil {
			return needRestart, err
		}
		for _, ibId := range drifted {
			if edits[ibId], err = readClientFieldEdit(inboundSvc, ibId, clientEmail); err != nil {
				return needRestart, err
			}
		}
		// The record and the core have it on, so that is what the field is changed on.
		for _, inbound := range onlyInCore {
			for _, entry := range edits[inbound.Id].entries {
				entry["enable"] = true
			}
		}
	}

	forceRuntimeSync := false
	if lacked, lErr := coreLacksClient(database.GetDB(), clientEmail); lErr == nil && lacked {
		forceRuntimeSync = true
	}

	switchedOff := false
	// Built before any inbound is written, as in Update: only the applies
	// overlap, so one node's round-trip no longer waits on the previous one.
	applies := make([]inboundApply, 0, len(inboundIds))
	for _, ibId := range inboundIds {
		edit := edits[ibId]
		if len(edit.entries) == 0 {
			continue
		}
		for _, entry := range edit.entries {
			mutate(entry)
			entry["updated_at"] = time.Now().UnixMilli()
		}
		switchedOff = switchedOff || !edit.servesClient()
		// UpdateInboundClient takes a single-client payload and splices it back into the full list itself.
		edit.settings["clients"] = edit.entries
		modifiedSettings, mErr := json.MarshalIndent(edit.settings, "", "  ")
		if mErr != nil {
			return needRestart, mErr
		}
		data := &model.Inbound{Id: ibId, Settings: string(modifiedSettings)}
		applies = append(applies, inboundApply{id: ibId, run: func() (bool, error) {
			return s.updateInboundClient(inboundSvc, data, clientEmail, forceRuntimeSync)
		}})
	}

	if len(applies) == 0 {
		return needRestart, common.NewError("Client Not Found For Email:", clientEmail)
	}
	nr, applyErr := fanoutInboundApplies(applies)
	if applyErr == nil && switchedOff && len(onlyInCore) > 0 {
		noteLocalXrayRevocations(onlyInCore)
		nr = true
	}
	return needRestart || nr, applyErr
}

// clientFieldEdit is what a by-email setter changes on one inbound: the entries of the client there.
type clientFieldEdit struct {
	settings map[string]any
	entries  []map[string]any
}

func readClientFieldEdit(inboundSvc *InboundService, inboundID int, clientEmail string) (*clientFieldEdit, error) {
	settings, err := clientSettingsForEdit(inboundSvc, inboundID, clientEmail)
	if err != nil {
		return nil, err
	}
	edit := &clientFieldEdit{settings: settings}
	clients, _ := settings["clients"].([]any)
	for _, client := range clients {
		if entry, ok := client.(map[string]any); ok && entry["email"] == clientEmail {
			edit.entries = append(edit.entries, entry)
		}
	}
	return edit, nil
}

func (e *clientFieldEdit) servesClient() bool {
	return slices.ContainsFunc(e.entries, func(entry map[string]any) bool { return entry["enable"] == true })
}

// storedClientEntry has the database single out one client's entry so the rest of the
// client array never reaches the panel. Anything but exactly one readable entry is not ok.
func storedClientEntry(db *gorm.DB, inboundID int, email string) (string, bool) {
	query := fmt.Sprintf("SELECT %s AS entry %s WHERE inbounds.id = ? AND %s = ? LIMIT 2",
		database.JSONValueText("client.value"), database.JSONClientsFromInbound(),
		database.JSONFieldText("client.value", "email"))
	var entries []string
	if err := db.Raw(query, inboundID, email).Scan(&entries).Error; err != nil || len(entries) != 1 {
		return "", false
	}
	return entries[0], true
}

// clientSettingsForEdit returns the settings a by-email setter patches: only the
// client's own entry when the database can single it out, the whole blob otherwise.
func clientSettingsForEdit(inboundSvc *InboundService, inboundID int, clientEmail string) (map[string]any, error) {
	if stored, ok := storedClientEntry(database.GetDB(), inboundID, clientEmail); ok {
		var entry map[string]any
		if json.Unmarshal([]byte(stored), &entry) == nil {
			return map[string]any{"clients": []any{entry}}, nil
		}
	}
	inbound, err := inboundSvc.GetInbound(inboundID)
	if err != nil {
		return nil, err
	}
	var settings map[string]any
	if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
		return nil, err
	}
	return settings, nil
}

func (s *ClientService) ResetClientIpLimitByEmail(inboundSvc *InboundService, clientEmail string, count int) (bool, error) {
	return s.applyClientFieldByEmail(inboundSvc, clientEmail, func(c map[string]any) {
		c["limitIp"] = count
	})
}

// renewalReenableFor projects the post-renewal limits for a single-field
// renewal (nil side keeps the stored limit; no row means no quota state).
func (s *ClientService) renewalReenableFor(email string, setExpiry *int64, setTotal *int64) bool {
	total, expiry, ok := storedTrafficLimits(email)
	if !ok {
		return false
	}
	if setExpiry != nil {
		expiry = *setExpiry
	}
	if setTotal != nil {
		total = *setTotal
	}
	return s.renewalReenables(email, total, expiry)
}

func (s *ClientService) ResetClientExpiryTimeByEmail(inboundSvc *InboundService, clientEmail string, expiry_time int64) (bool, error) {
	reenable := s.renewalReenableFor(clientEmail, &expiry_time, nil)
	return s.applyClientFieldByEmail(inboundSvc, clientEmail, func(c map[string]any) {
		c["expiryTime"] = expiry_time
		if reenable {
			// A renewed client that the quota loop had switched off comes back
			// with the renewal instead of waiting for a manual enable (#5619).
			c["enable"] = true
		}
	})
}

func (s *ClientService) ResetClientTrafficLimitByEmail(inboundSvc *InboundService, clientEmail string, totalGB int) (bool, error) {
	if totalGB < 0 {
		return false, common.NewError("totalGB must be >= 0")
	}
	newTotal := int64(totalGB) * 1024 * 1024 * 1024
	reenable := s.renewalReenableFor(clientEmail, nil, &newTotal)
	return s.applyClientFieldByEmail(inboundSvc, clientEmail, func(c map[string]any) {
		c["totalGB"] = newTotal
		if reenable {
			c["enable"] = true
		}
	})
}
