package service

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/random"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
)

func propagateMintedRecordCredentials(rec *model.ClientRecord, src model.Client) {
	if rec.UUID == "" {
		rec.UUID = src.ID
	}
	if rec.Password == "" {
		rec.Password = src.Password
	}
	if rec.Auth == "" {
		rec.Auth = src.Auth
	}
	if rec.Secret == "" {
		rec.Secret = src.Secret
	}
	rec.PrivateKey, rec.PublicKey = src.PrivateKey, src.PublicKey
	propagateMintedDeviceCredentials(rec.WireguardDevices, src.WireguardDevices)
}

// BulkAttachResult reports the outcome of a bulk attach across target inbounds.
type BulkAttachResult struct {
	ClientNodeApplyResponse
	Attached []string `json:"attached"`
	Skipped  []string `json:"skipped"`
	Errors   []string `json:"errors"`
}

// BulkAttach attaches existing clients to each target inbound with one AddInboundClient call per target.
// Clients already on a target are reported as skipped.
func (s *ClientService) BulkAttach(inboundSvc *InboundService, emails []string, inboundIds []int) (*BulkAttachResult, bool, error) {
	generation := database.ConnectionGeneration()
	inboundIds = uniqueInts(inboundIds)
	result := &BulkAttachResult{}
	if len(emails) == 0 || len(inboundIds) == 0 {
		return result, false, nil
	}

	uniqueEmails := make([]string, 0, len(emails))
	seenEmail := make(map[string]struct{}, len(emails))
	for _, email := range emails {
		if email == "" {
			continue
		}
		key := strings.ToLower(email)
		if _, ok := seenEmail[key]; ok {
			continue
		}
		seenEmail[key] = struct{}{}
		uniqueEmails = append(uniqueEmails, email)
	}
	recordsByEmail, err := clientRecordsByEmail(nil, uniqueEmails)
	if err != nil {
		return result, false, err
	}
	records := make([]*model.ClientRecord, 0, len(uniqueEmails))
	for _, email := range uniqueEmails {
		rec, ok := recordsByEmail[email]
		if !ok {
			for _, candidate := range recordsByEmail {
				if strings.EqualFold(candidate.Email, email) {
					rec = candidate
					ok = true
					break
				}
			}
		}
		if !ok || rec == nil {
			logAttachError(result, "%s: %v", email, gorm.ErrRecordNotFound)
			continue
		}
		records = append(records, rec)
	}

	return s.bulkAttachRecords(inboundSvc, records, inboundIds, result, newClientAttachBindings(generation, records))
}

func logAttachError(result *BulkAttachResult, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	result.Errors = append(result.Errors, msg)
	logger.Warningf("[BulkAttach] %s", msg)
}

func (s *ClientService) bulkAttachRecords(inboundSvc *InboundService, records []*model.ClientRecord, inboundIds []int, result *BulkAttachResult, bindings *clientAttachBindings) (*BulkAttachResult, bool, error) {
	// Same rule as Attach (#4834): clients.flow is unreliable when a non-flow
	// inbound synced last, so seed from EffectiveFlow before clientWithInboundFlow.
	emailsForFlow := make([]string, 0, len(records))
	for _, rec := range records {
		emailsForFlow = append(emailsForFlow, rec.Email)
	}
	flowsByEmail, err := s.EffectiveFlowsByEmails(nil, emailsForFlow)
	if err != nil {
		return result, false, err
	}

	uniqueIDs := uniqueInts(inboundIds)
	if len(records) > 0 && allLocalNonTunnelInbounds(uniqueIDs) {
		batchedResult, restart, err := s.bulkAttachBatchedNonTunnel(inboundSvc, records, emailsForFlow, flowsByEmail, uniqueIDs, result, bindings)
		if !errors.Is(err, errFallbackSlowPath) {
			return batchedResult, restart, err
		}
	}

	recordIDs := make([]int, 0, len(records))
	for _, rec := range records {
		recordIDs = append(recordIDs, rec.Id)
	}
	onTunnel, err := clientsOnTunnels(recordIDs)
	if err != nil {
		return result, false, err
	}

	needRestart := false
	// Prepared in order first, as in Create: fillProtocolDefaults mints the
	// shared credentials, so only the node pushes below may overlap.
	attachIds := make([]int, 0, len(inboundIds))
	attachClients := make([][]model.Client, 0, len(inboundIds))
	attachAnyTunnel := false
	trafficDisabledByEmail := make(map[string]bool)
	for _, batch := range chunkStrings(emailsForFlow, sqlInChunk) {
		var rows []struct {
			Email  string
			Enable bool
		}
		if err := database.GetDB().Model(xray.ClientTraffic{}).Select("email, enable").Where("email IN ?", batch).Scan(&rows).Error; err == nil {
			for _, r := range rows {
				if !r.Enable {
					trafficDisabledByEmail[r.Email] = true
				}
			}
		}
	}
	// A repeated id used to be caught by the second pass seeing the client
	// already attached; the applies no longer run before the next prep.
	seenInbound := make(map[int]struct{}, len(inboundIds))
	for _, ibId := range inboundIds {
		if _, dup := seenInbound[ibId]; dup {
			continue
		}
		seenInbound[ibId] = struct{}{}
		inbound, err := inboundSvc.GetInbound(ibId)
		if err != nil {
			logAttachError(result, "inbound %d: %v", ibId, err)
			continue
		}
		if inbound.Protocol == model.WireGuard || inbound.Protocol == model.AmneziaWG {
			attachAnyTunnel = true
		}
		existingClients, err := inboundSvc.GetClients(inbound)
		if err != nil {
			logAttachError(result, "inbound %d: %v", ibId, err)
			continue
		}
		have := make(map[string]struct{}, len(existingClients))
		for _, c := range existingClients {
			have[strings.ToLower(c.Email)] = struct{}{}
		}

		clientsToAdd := make([]model.Client, 0, len(records))
		for _, rec := range records {
			if _, attached := have[strings.ToLower(rec.Email)]; attached {
				result.Skipped = append(result.Skipped, rec.Email)
				continue
			}
			client := *rec.ToClient()
			bindings.prepare(&client)
			// Forwards are set per inbound; see Attach.
			client.ForwardedPorts = nil
			if !onTunnel[rec.Id] {
				dropTunnelAddresses(&client)
			}
			prepareWireguardDeviceAddresses(&client, inbound)
			placeTunnelAddresses(&client, inbound)
			if flow, ok := flowsByEmail[rec.Email]; ok && flow != "" {
				client.Flow = flow
			}
			bindings.keepLinked(&client, ibId)
			client.UpdatedAt = time.Now().UnixMilli()
			if err := s.fillAttachProtocolDefaults(&client, inbound); err != nil {
				logAttachError(result, "%s -> inbound %d: %v", rec.Email, ibId, err)
				continue
			}
			propagateMintedRecordCredentials(rec, client)
			if trafficDisabledByEmail[rec.Email] {
				client.Enable = false
			}
			clientsToAdd = append(clientsToAdd, clientWithInboundFlow(client, inbound))
		}

		if len(clientsToAdd) == 0 {
			continue
		}

		attachIds = append(attachIds, ibId)
		attachClients = append(attachClients, clientsToAdd)
	}

	refused := make([]map[int]error, len(attachIds))
	attachResults, attachPanics := fanoutClientInboundResults(attachIds, addFanoutLimit(attachAnyTunnel), func(i int) inboundApplyOutcome {
		var nr bool
		nr, refused[i] = s.addWithoutRefused(inboundSvc, attachIds[i], attachClients[i], func(picked []int) (bool, error) {
			payload, err := json.Marshal(map[string][]model.Client{"clients": pick(attachClients[i], picked)})
			if err != nil {
				return false, err
			}
			return s.addInboundClient(inboundSvc, &model.Inbound{Id: attachIds[i], Settings: string(payload)}, false, nil, bindings)
		})
		return inboundApplyOutcome{needRestart: nr}
	})
	for i, out := range attachResults {
		err := out.err
		if attachPanics[i] != nil {
			// The apply may already have committed, so ask for the restart the
			// lost return value can no longer report.
			needRestart = true
			err = attachPanics[i]
		}
		if err != nil {
			logAttachError(result, "inbound %d: %v", attachIds[i], err)
			continue
		}
		if out.needRestart {
			needRestart = true
		}
		for j, c := range attachClients[i] {
			if err := refused[i][j]; err != nil {
				logAttachError(result, "%s -> inbound %d: %v", c.Email, attachIds[i], err)
				continue
			}
			result.Attached = append(result.Attached, c.Email)
		}
	}

	return result, needRestart, nil
}

func pick[T any](from []T, indexes []int) []T {
	picked := make([]T, len(indexes))
	for i, index := range indexes {
		picked[i] = from[index]
	}
	return picked
}

// addWithoutRefused adds clients through add, which writes all it is given or nothing. A refused batch
// is halved until only the refused clients are left out; those come back by index.
func (s *ClientService) addWithoutRefused(inboundSvc *InboundService, inboundID int, clients []model.Client, add func(picked []int) (bool, error)) (needRestart bool, refused map[int]error) {
	refused = make(map[int]error)
	var poolFull error
	var run func(picked []int)
	run = func(picked []int) {
		if poolFull != nil {
			picked = slices.DeleteFunc(picked, func(i int) bool {
				if len(clients[i].AllowedIPs) > 0 {
					return false
				}
				refused[i] = poolFull
				return true
			})
		}
		if len(picked) == 0 {
			return
		}
		restart, err := add(picked)
		needRestart = needRestart || restart
		if err == nil {
			return
		}
		if len(picked) == 1 {
			refused[picked[0]] = err
			if errors.Is(err, errTunnelPoolFull) && len(clients[picked[0]].AllowedIPs) == 0 {
				poolFull = err
			}
			return
		}
		if len(picked) == len(clients) {
			if err := s.checkInboundTakesWrites(inboundSvc, inboundID); err != nil {
				for _, i := range picked {
					refused[i] = err
				}
				return
			}
		}
		half := len(picked) / 2
		run(picked[:half])
		run(picked[half:])
	}
	all := make([]int, len(clients))
	for i := range all {
		all[i] = i
	}
	run(all)
	return needRestart, refused
}

// checkInboundTakesWrites tells an inbound that refuses every client from one that refuses some: it
// writes the settings back as they are, and takes that back again.
func (s *ClientService) checkInboundTakesWrites(inboundSvc *InboundService, inboundID int) error {
	mutation := beginInboundClientMutation(inboundID)
	defer mutation.close()
	inbound, err := inboundSvc.GetInbound(inboundID)
	if err != nil {
		return err
	}
	if _, err := inboundSvc.GetClients(inbound); err != nil {
		return err
	}
	if _, _, _, err := inboundSvc.nodePushPlan(inbound); err != nil {
		return err
	}
	errTaken := errors.New("taken")
	err = mutation.commit(inbound, nodeClientDelta, func(tx *gorm.DB) error {
		if err := commitInboundClientSettings(tx, inbound, inbound.Settings); err != nil {
			return err
		}
		return errTaken
	})
	if errors.Is(err, errTaken) {
		return nil
	}
	return err
}

func (s *ClientService) bulkAttachBatchedNonTunnel(
	inboundSvc *InboundService,
	records []*model.ClientRecord,
	emailsForFlow []string,
	flowsByEmail map[string]string,
	targetIDs []int,
	result *BulkAttachResult,
	bindings *clientAttachBindings,
) (*BulkAttachResult, bool, error) {
	locks, unlock := lockInboundsSortedWithLocks(targetIDs)
	defer unlock()

	type attachPlan struct {
		inbound      *model.Inbound
		prevSettings string
		newSettings  string
		added        []model.Client
		ssMethod     string
	}
	var plans []attachPlan
	var nextOrphanOffsets map[int]int
	trafficEnableByEmail := make(map[string]bool, len(emailsForFlow))
	nowMs := time.Now().UnixMilli()

	if txErr := runSerializedTx(func(tx *gorm.DB) error {
		if err := bindings.check(tx, emailsForFlow); err != nil {
			return err
		}
		inboundsByID, idxByID, loadErr := loadInboundsForClientWrite(tx, targetIDs)
		if loadErr != nil {
			return perInboundWhenReserved(loadErr)
		}
		for _, ib := range inboundsByID {
			if ib != nil && (ib.NodeID != nil || ib.Protocol == model.WireGuard || ib.Protocol == model.AmneziaWG) {
				return errFallbackSlowPath
			}
		}
		var prunedOrphans map[int]bool
		var cErr error
		idxByID, nextOrphanOffsets, prunedOrphans, cErr = compactAddOrphansBatched(tx, idxByID, locks, targetIDs)
		if cErr != nil {
			return cErr
		}
		gate, gErr := s.newProtocolGate(tx, inboundsByID)
		if gErr != nil {
			return gErr
		}

		for _, batch := range chunkStrings(emailsForFlow, sqlInChunk) {
			var rows []struct {
				Email  string
				Enable bool
			}
			if err := tx.Model(xray.ClientTraffic{}).Select("email, enable").Where("email IN ?", batch).Scan(&rows).Error; err != nil {
				return err
			}
			for _, r := range rows {
				trafficEnableByEmail[r.Email] = r.Enable
			}
		}

		plans = make([]attachPlan, 0, len(targetIDs))
		settingsUpdates := make([]inboundSettingsUpdate, 0, len(targetIDs))
		deltas := make([]inboundClientDelta, 0, len(targetIDs))

		for _, ibId := range targetIDs {
			ib, ok := inboundsByID[ibId]
			if !ok || ib == nil {
				logAttachError(result, "inbound %d: %v", ibId, gorm.ErrRecordNotFound)
				continue
			}
			idx := idxByID[ibId]
			if idx != nil && idx.canSplice() {
				clientsToAdd := make([]model.Client, 0, len(records))
				for _, rec := range records {
					if idx.hasFoldEmail(rec.Email) {
						result.Skipped = append(result.Skipped, rec.Email)
						continue
					}
					client := *rec.ToClient()
					bindings.prepare(&client)
					client.ForwardedPorts = nil
					if flow, hasFlow := flowsByEmail[rec.Email]; hasFlow && flow != "" {
						client.Flow = flow
					}
					bindings.keepLinked(&client, ibId)
					client.UpdatedAt = nowMs
					if err := s.fillProtocolDefaultsWithIdx(&client, ib, idx); err != nil {
						logAttachError(result, "%s -> inbound %d: %v", rec.Email, ibId, err)
						continue
					}
					propagateMintedRecordCredentials(rec, client)
					finalClient := clientWithInboundFlowIdx(client, ib, idx)
					if err := validateClientsRenewal([]model.Client{finalClient}); err != nil {
						logAttachError(result, "%s -> inbound %d: %v", rec.Email, ibId, err)
						continue
					}
					if err := validateTuicClientEmails(ib.Protocol, []model.Client{finalClient}); err != nil {
						logAttachError(result, "%s -> inbound %d: %v", rec.Email, ibId, err)
						continue
					}
					if err := s.validateNewClient(ib.Protocol, finalClient); err != nil {
						logAttachError(result, "%s -> inbound %d: %v", rec.Email, ibId, err)
						continue
					}
					if err := gate.check(ib, finalClient); err != nil {
						logAttachError(result, "%s -> inbound %d: %v", rec.Email, ibId, err)
						continue
					}
					gate.admit(ibId, finalClient)
					clientsToAdd = append(clientsToAdd, finalClient)
				}
				if len(clientsToAdd) == 0 {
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
				encodedList := make([][]byte, 0, len(clientsToAdd))
				spanList := make([]clientSpan, 0, len(clientsToAdd))
				marshalOK := true
				for _, c := range clientsToAdd {
					enc, sp, mErr := marshalClientWire(c, ssMethod, nowMs)
					if mErr != nil {
						logAttachError(result, "inbound %d: %v", ibId, mErr)
						marshalOK = false
						break
					}
					encodedList = append(encodedList, enc)
					spanList = append(spanList, sp)
				}
				if !marshalOK {
					continue
				}
				newSettings, newIdx := idx.spliceAppend(encodedList, spanList)
				prevSettings := ib.Settings
				ibCopy := *ib
				ibCopy.Settings = newSettings
				for i := range clientsToAdd {
					if _, hasRow := trafficEnableByEmail[clientsToAdd[i].Email]; hasRow {
						continue
					}
					if e := inboundSvc.AddClientStat(tx, ib.Id, &clientsToAdd[i]); e != nil {
						return e
					}
					trafficEnableByEmail[clientsToAdd[i].Email] = clientsToAdd[i].Enable
				}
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
					changed:   clientsToAdd,
				})
				plans = append(plans, attachPlan{
					inbound:      &ibCopy,
					prevSettings: prevSettings,
					newSettings:  newSettings,
					added:        clientsToAdd,
					ssMethod:     ssMethod,
				})
				continue
			}

			doc, dErr := parseRawSettingsDoc(ib.Settings)
			if dErr != nil {
				logAttachError(result, "inbound %d: %v", ibId, dErr)
				continue
			}
			have := make(map[string]struct{}, len(doc.rawClients))
			for i := range doc.rawClients {
				if em := doc.clientHeaderAt(i).Email; em != "" {
					have[strings.ToLower(em)] = struct{}{}
				}
			}
			clientsToAdd := make([]model.Client, 0, len(records))
			for _, rec := range records {
				if _, attached := have[strings.ToLower(rec.Email)]; attached {
					result.Skipped = append(result.Skipped, rec.Email)
					continue
				}
				client := *rec.ToClient()
				bindings.prepare(&client)
				client.ForwardedPorts = nil
				if flow, hasFlow := flowsByEmail[rec.Email]; hasFlow && flow != "" {
					client.Flow = flow
				}
				bindings.keepLinked(&client, ibId)
				client.UpdatedAt = nowMs
				if err := s.fillProtocolDefaults(&client, ib); err != nil {
					logAttachError(result, "%s -> inbound %d: %v", rec.Email, ibId, err)
					continue
				}
				propagateMintedRecordCredentials(rec, client)
				finalClient := clientWithInboundFlow(client, ib)
				if err := validateClientsRenewal([]model.Client{finalClient}); err != nil {
					logAttachError(result, "%s -> inbound %d: %v", rec.Email, ibId, err)
					continue
				}
				if err := validateTuicClientEmails(ib.Protocol, []model.Client{finalClient}); err != nil {
					logAttachError(result, "%s -> inbound %d: %v", rec.Email, ibId, err)
					continue
				}
				if err := s.validateNewClient(ib.Protocol, finalClient); err != nil {
					logAttachError(result, "%s -> inbound %d: %v", rec.Email, ibId, err)
					continue
				}
				if err := gate.check(ib, finalClient); err != nil {
					logAttachError(result, "%s -> inbound %d: %v", rec.Email, ibId, err)
					continue
				}
				gate.admit(ibId, finalClient)
				clientsToAdd = append(clientsToAdd, finalClient)
			}
			if len(clientsToAdd) == 0 {
				continue
			}
			ssMethod := ""
			if ib.Protocol == model.Shadowsocks {
				ssMethod = doc.topString("method")
			}
			marshalOK := true
			for _, c := range clientsToAdd {
				enc, _, mErr := marshalClientWire(c, ssMethod, nowMs)
				if mErr != nil {
					logAttachError(result, "inbound %d: %v", ibId, mErr)
					marshalOK = false
					break
				}
				doc.hasClients = true
				doc.rawClients = append(doc.rawClients, json.RawMessage(enc))
			}
			if !marshalOK {
				continue
			}
			newSettings, eErr := doc.encodeCompact()
			if eErr != nil {
				logAttachError(result, "inbound %d: %v", ibId, eErr)
				continue
			}
			prevSettings := ib.Settings
			ibCopy := *ib
			ibCopy.Settings = newSettings
			for i := range clientsToAdd {
				if _, hasRow := trafficEnableByEmail[clientsToAdd[i].Email]; hasRow {
					continue
				}
				if e := inboundSvc.AddClientStat(tx, ib.Id, &clientsToAdd[i]); e != nil {
					return e
				}
				trafficEnableByEmail[clientsToAdd[i].Email] = clientsToAdd[i].Enable
			}
			settingsUpdates = append(settingsUpdates, inboundSettingsUpdate{
				inboundId:   ib.Id,
				newSettings: newSettings,
			})
			deltas = append(deltas, inboundClientDelta{
				inboundId: ib.Id,
				protocol:  ib.Protocol,
				nodeID:    ib.NodeID,
				hasMeta:   true,
				changed:   clientsToAdd,
			})
			plans = append(plans, attachPlan{
				inbound:      &ibCopy,
				prevSettings: prevSettings,
				newSettings:  newSettings,
				added:        clientsToAdd,
				ssMethod:     ssMethod,
			})
		}

		if err := commitInboundsSettingsBatch(tx, settingsUpdates); err != nil {
			return err
		}
		if err := s.ApplyMultiInboundClientDelta(tx, deltas); err != nil {
			return err
		}
		return nil
	}); txErr != nil {
		return result, false, txErr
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
			ap := plans[i]
			rt, push, _, perr := inboundSvc.nodePushPlan(ap.inbound)
			if perr != nil {
				return inboundApplyOutcome{err: perr}
			}
			var out inboundApplyOutcome
			if !push {
				out.needRestart = true
			} else if ap.inbound.Protocol == model.MTProto {
				inboundSvc.applyLocalMtproto(ap.inbound.Id)
			} else if ap.inbound.Protocol == model.TUIC {
				inboundSvc.applyLocalTuic(ap.inbound.Id)
			} else {
				addOps := make([]runtime.UserAddOp, 0, len(ap.added))
				for idx := range ap.added {
					c := &ap.added[idx]
					if !c.Enable || !trafficEnableByEmail[c.Email] {
						continue
					}
					addOps = append(addOps, runtime.UserAddOp{
						User:    coreUserFromClient(c, ap.ssMethod),
						Replace: true,
					})
				}
				if localBatchAddUsers(rt, ap.inbound, addOps) {
					out.needRestart = true
				}
			}
			return out
		})
		for i, out := range outcomes {
			err := out.err
			if panics[i] != nil {
				needRestart = true
				err = panics[i]
			}
			if err != nil {
				logAttachError(result, "inbound %d: %v", plans[i].inbound.Id, err)
				continue
			}
			if out.needRestart {
				needRestart = true
			}
			for _, c := range plans[i].added {
				result.Attached = append(result.Attached, c.Email)
			}
		}
	}

	return result, needRestart, nil
}

// BulkDetachResult reports the outcome of a bulk detach across target inbounds.
type BulkDetachResult struct {
	ClientNodeApplyResponse
	Detached []string `json:"detached"`
	Skipped  []string `json:"skipped"`
	Errors   []string `json:"errors"`
}

// BulkDetach detaches clients from each target inbound; one on none of them is reported as skipped. Records
// stay even when orphaned, as with a single detach.
func (s *ClientService) BulkDetach(inboundSvc *InboundService, emails []string, inboundIds []int) (*BulkDetachResult, bool, error) {
	result := &BulkDetachResult{}
	if len(emails) == 0 || len(inboundIds) == 0 {
		return result, false, nil
	}

	recordErr := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		result.Errors = append(result.Errors, msg)
		logger.Warningf("[BulkDetach] %s", msg)
	}

	requested := make(map[int]struct{}, len(inboundIds))
	for _, id := range inboundIds {
		requested[id] = struct{}{}
	}

	recordsByEmail, err := clientRecordsByEmail(nil, emails)
	if err != nil {
		return result, false, err
	}
	recordIDs := make([]int, 0, len(recordsByEmail))
	for _, rec := range recordsByEmail {
		recordIDs = append(recordIDs, rec.Id)
	}
	linkedTo := make(map[int][]int, len(recordIDs))
	for _, batch := range chunkInts(recordIDs, sqlInChunk) {
		var links []model.ClientInbound
		if err := database.GetDB().Select("client_id", "inbound_id").Where("client_id IN ?", batch).
			Order("inbound_id").Find(&links).Error; err != nil {
			return result, false, err
		}
		for _, link := range links {
			linkedTo[link.ClientId] = append(linkedTo[link.ClientId], link.InboundId)
		}
	}

	recsByInbound := make(map[int][]*model.ClientRecord)
	emailOrder := make([]string, 0, len(emails))
	emailRepr := make(map[string]string, len(emails))
	emailFailed := make(map[string]bool, len(emails))
	seenEmail := make(map[string]struct{}, len(emails))
	for _, email := range emails {
		if email == "" {
			continue
		}
		key := strings.ToLower(email)
		if _, ok := seenEmail[key]; ok {
			continue
		}
		seenEmail[key] = struct{}{}

		rec := recordsByEmail[email]
		if rec == nil {
			recordErr("%s: %v", email, gorm.ErrRecordNotFound)
			continue
		}
		matched := false
		for _, id := range linkedTo[rec.Id] {
			if _, ok := requested[id]; ok {
				recsByInbound[id] = append(recsByInbound[id], rec)
				matched = true
			}
		}
		if !matched {
			result.Skipped = append(result.Skipped, rec.Email)
			continue
		}
		emailOrder = append(emailOrder, key)
		emailRepr[key] = rec.Email
	}

	needRestart := false
	// Ordered and de-duplicated up front: the sequential loop dropped each map
	// entry as it went, which the concurrent applies can no longer do.
	detachIds := make([]int, 0, len(recsByInbound))
	detachRecs := make([][]*model.ClientRecord, 0, len(recsByInbound))
	for _, ibId := range inboundIds {
		recs, ok := recsByInbound[ibId]
		if !ok {
			continue
		}
		delete(recsByInbound, ibId)
		detachIds = append(detachIds, ibId)
		detachRecs = append(detachRecs, recs)
	}
	detachResults, detachPanics := fanoutClientInboundResults(detachIds, inboundFanoutConcurrency, func(i int) inboundApplyOutcome {
		nr, err := s.delInboundClients(inboundSvc, detachIds[i], detachRecs[i], true)
		return inboundApplyOutcome{needRestart: nr, err: err}
	})
	for i, out := range detachResults {
		err := out.err
		if detachPanics[i] != nil {
			// See BulkAttach: a panicking apply may already have committed.
			needRestart = true
			err = detachPanics[i]
		}
		if err != nil {
			recordErr("inbound %d: %v", detachIds[i], err)
			for _, rec := range detachRecs[i] {
				emailFailed[strings.ToLower(rec.Email)] = true
			}
			continue
		}
		if out.needRestart {
			needRestart = true
		}
	}

	for _, key := range emailOrder {
		if emailFailed[key] {
			continue
		}
		result.Detached = append(result.Detached, emailRepr[key])
	}

	return result, needRestart, nil
}

// inboundApplyOutcome carries one inbound's apply result out of the fanout.
type inboundApplyOutcome struct {
	needRestart bool
	err         error
}

// BulkAdjustResult reports changed clients and per-client skip reasons.
// ExternalLinks contains row counts only for append requests.
type BulkAdjustResult struct {
	ClientNodeApplyResponse
	SkippedCount  int                      `json:"skippedCount,omitempty" example:"0"`
	Adjusted      int                      `json:"adjusted" example:"2"`
	Skipped       []BulkAdjustReport       `json:"skipped,omitempty" example:"[]"`
	ExternalLinks *BulkExternalLinksResult `json:"externalLinks,omitempty"`
}

type BulkAdjustReport struct {
	Email  string `json:"email" example:"carol"`
	Reason string `json:"reason" example:"client not found"`
}

type bulkAdjustEntry struct {
	record      *model.ClientRecord
	applyExpiry bool
	newExpiry   int64
	applyTotal  bool
	newTotal    int64
}

// bulkFlowClear is the directive that strips the XTLS flow from every selected
// client. The vision values are the only positive flows xray accepts.
const bulkFlowClear = "none"

var errAdjustClientChanged = errors.New("client changed during the adjustment")

// errAdjustStaleClients rolls an inbound write back so it can run again without the clients that changed.
var errAdjustStaleClients = errors.New("clients of the adjustment changed")

// bulkFlowAllowed is what BulkAdjust accepts as flow; anything else leaves flow untouched. Keep it in sync
// with the dropdown in ClientBulkAdjustModal.tsx.
var bulkFlowAllowed = map[string]struct{}{
	"":                        {},
	bulkFlowClear:             {},
	"xtls-rprx-vision":        {},
	"xtls-rprx-vision-udp443": {},
}

// BulkAdjust shifts expiry and quota, skipping a field that is unlimited (0), and sets flow, HWID limit and
// ad-tag; "none" clears flow or ad-tag. Each inbound's settings are written once.
func (s *ClientService) BulkAdjust(inboundSvc *InboundService, emails []string, addDays int, addBytes int64, flow string, limitHwid *int, adTag string) (BulkAdjustResult, bool, error) {
	return s.bulkAdjust(inboundSvc, emails, nil, addDays, addBytes, flow, limitHwid, adTag)
}

func (s *ClientService) BulkAdjustGroup(inboundSvc *InboundService, scope *GroupBulkScope, addDays int, addBytes int64, flow string, limitHwid *int, adTag string) (BulkAdjustResult, bool, error) {
	operation := *scope
	return s.bulkAdjust(inboundSvc, scope.emails, &operation, addDays, addBytes, flow, limitHwid, adTag)
}

func (s *ClientService) bulkAdjust(inboundSvc *InboundService, emails []string, scope *GroupBulkScope, addDays int, addBytes int64, flow string, limitHwid *int, adTag string) (BulkAdjustResult, bool, error) {
	result := BulkAdjustResult{}
	if len(emails) == 0 {
		return result, false, nil
	}
	flow = strings.TrimSpace(flow)
	if _, ok := bulkFlowAllowed[flow]; !ok {
		flow = "" // ignore unknown directives — "" means "leave flow untouched"
	}
	adTag = strings.TrimSpace(adTag)
	if adTag != "" && adTag != bulkFlowClear && !model.ValidMtprotoAdTag(adTag) {
		return result, false, common.NewError("mtproto client ad tag must be 32 hex characters")
	}
	if limitHwid != nil && *limitHwid < 0 {
		zero := 0
		limitHwid = &zero
	}
	adjustFlow := flow != ""
	adjustHwid := limitHwid != nil
	adjustAdTag := adTag != ""
	if addDays == 0 && addBytes == 0 && !adjustFlow && !adjustHwid && !adjustAdTag {
		return result, false, common.NewError("no adjustment specified")
	}

	addExpiryMs := int64(addDays) * 24 * 60 * 60 * 1000

	cleanEmails := trimmedUniqueEmails(emails)
	if len(cleanEmails) == 0 {
		return result, false, nil
	}
	defer watchClientChanges(clientChangeSourcePanel, cleanEmails...).record()

	db := database.GetDB()

	if scope != nil {
		scope.committedAdjustments = make(map[string]bool)
	}
	recordsByEmail, err := scope.records(db, cleanEmails, false)
	if err != nil {
		return result, false, err
	}
	if scope == nil {
		scope = emailBulkScope(recordsByEmail)
		scope.committedAdjustments = make(map[string]bool)
	}

	skippedReasons := map[string]string{}
	for _, email := range cleanEmails {
		if _, ok := recordsByEmail[email]; !ok {
			skippedReasons[email] = scope.skipReason()
		}
	}

	plan := map[string]*bulkAdjustEntry{}
	for email, rec := range recordsByEmail {
		entry := &bulkAdjustEntry{record: rec}
		if addDays != 0 {
			switch {
			case rec.ExpiryTime == 0:
				if _, exists := skippedReasons[email]; !exists {
					skippedReasons[email] = "unlimited expiry"
				}
			case rec.ExpiryTime > 0:
				next := rec.ExpiryTime + addExpiryMs
				if next <= 0 {
					if _, exists := skippedReasons[email]; !exists {
						skippedReasons[email] = "reduction exceeds remaining time"
					}
				} else {
					entry.applyExpiry = true
					entry.newExpiry = next
				}
			default:
				next := rec.ExpiryTime - addExpiryMs
				if next >= 0 {
					if _, exists := skippedReasons[email]; !exists {
						skippedReasons[email] = "reduction exceeds delay window"
					}
				} else {
					entry.applyExpiry = true
					entry.newExpiry = next
				}
			}
		}
		if addBytes != 0 {
			if rec.TotalGB == 0 {
				if _, exists := skippedReasons[email]; !exists {
					skippedReasons[email] = "unlimited traffic"
				}
			} else {
				next := rec.TotalGB + addBytes
				if next <= 0 {
					if _, exists := skippedReasons[email]; !exists {
						skippedReasons[email] = "reduction exceeds remaining quota"
					}
				} else {
					entry.applyTotal = true
					entry.newTotal = next
				}
			}
		}
		if entry.applyExpiry || entry.applyTotal || adjustFlow || adjustHwid || adjustAdTag {
			plan[email] = entry
		}
	}

	if len(plan) == 0 {
		for email, reason := range skippedReasons {
			result.Skipped = append(result.Skipped, BulkAdjustReport{Email: email, Reason: reason})
		}
		return result, false, nil
	}

	plannedIds := make([]int, 0, len(plan))
	recordIdToEmail := make(map[int]string, len(plan))
	for email, entry := range plan {
		if entry.applyExpiry || entry.applyTotal || adjustFlow || adjustAdTag {
			plannedIds = append(plannedIds, entry.record.Id)
			recordIdToEmail[entry.record.Id] = email
		}
	}

	var mappings []model.ClientInbound
	for _, batch := range chunkInts(plannedIds, sqlInChunk) {
		var rows []model.ClientInbound
		if err := db.Where("client_id IN ?", batch).Find(&rows).Error; err != nil {
			return result, false, err
		}
		mappings = append(mappings, rows...)
	}
	emailsByInbound := map[int][]string{}
	attached := make(map[string]bool, len(plan))
	for _, m := range mappings {
		email, ok := recordIdToEmail[m.ClientId]
		if !ok {
			continue
		}
		attached[email] = true
		emailsByInbound[m.InboundId] = append(emailsByInbound[m.InboundId], email)
	}

	needRestart := false
	flowHonored := map[string]bool{}
	flowIneligible := map[string]bool{}
	adTagHonored := map[string]bool{}
	adTagIneligible := map[string]bool{}
	execFailed := map[string]bool{}
	found := map[string]bool{}
	wasDisabledDepleted := map[string]struct{}{}
	failOn := func(email, reason string) {
		execFailed[email] = true
		if scope.committedAdjustments[email] {
			reason = "adjusted, but not on every inbound: " + reason
		}
		if _, already := skippedReasons[email]; !already {
			skippedReasons[email] = reason
		}
	}
	adjustIds := sortedInboundIds(emailsByInbound)
	adjustResults, adjustPanics := fanoutClientInboundResults(adjustIds, inboundFanoutConcurrency, func(i int) bulkInboundAdjustResult {
		return s.bulkAdjustInboundClients(inboundSvc, adjustIds[i], emailsByInbound[adjustIds[i]], plan, scope, flow, adTag)
	})
	for i, ibRes := range adjustResults {
		if adjustPanics[i] != nil {
			needRestart = true
			for _, email := range emailsByInbound[adjustIds[i]] {
				failOn(email, adjustPanics[i].Error())
			}
			continue
		}
		if ibRes.needRestart {
			needRestart = true
		}
		maps.Copy(wasDisabledDepleted, ibRes.disabledDepleted)
		maps.Copy(found, ibRes.found)
		for email := range ibRes.flowHonored {
			flowHonored[email] = true
		}
		for email := range ibRes.flowIneligible {
			flowIneligible[email] = true
		}
		for email := range ibRes.adTagHonored {
			adTagHonored[email] = true
		}
		for email := range ibRes.adTagIneligible {
			adTagIneligible[email] = true
		}
		for email, reason := range ibRes.perEmailSkipped {
			failOn(email, reason)
		}
		for email, reason := range ibRes.stale {
			// Limits written here and replaced since are the later edit's: nothing is left to adjust.
			if !scope.committedAdjustments[email] || adjustFlow || adjustAdTag {
				failOn(email, reason.Error())
			}
		}
	}
	for email := range attached {
		if !found[email] && !execFailed[email] {
			execFailed[email] = true
			skippedReasons[email] = "Client Not Found In Inbound"
		}
	}

	wantFlow, wantAdTag := "", ""
	if flow != bulkFlowClear {
		wantFlow = flow
	}
	if adTag != bulkFlowClear {
		wantAdTag = strings.ToLower(adTag)
	}

	adjusted := map[string]struct{}{}
	for email := range scope.committedAdjustments {
		adjusted[email] = struct{}{}
	}
	// A client without an inbound has only its record, which no inbound write above has touched.
	applyUnattached := func(tx *gorm.DB, current *model.ClientRecord) error {
		entry := plan[current.Email]
		updates := map[string]any{}
		if entry.applyExpiry {
			updates["expiry_time"] = entry.newExpiry
		}
		if entry.applyTotal {
			updates["total_gb"] = entry.newTotal
		}
		if adjustFlow {
			updates["flow"] = wantFlow
		}
		if adjustAdTag {
			updates["ad_tag"] = wantAdTag
		}
		if len(updates) == 0 {
			return nil
		}
		if (entry.applyTotal && current.TotalGB != entry.record.TotalGB) || (entry.applyExpiry && current.ExpiryTime != entry.record.ExpiryTime) {
			return errAdjustClientChanged
		}
		var links int64
		if err := tx.Model(&model.ClientInbound{}).Where("client_id = ?", current.Id).Count(&links).Error; err != nil {
			return err
		}
		if links > 0 {
			return errAdjustClientChanged
		}
		updates["updated_at"] = time.Now().UnixMilli()
		if err := tx.Model(&model.ClientRecord{}).Where("id = ?", current.Id).UpdateColumns(updates).Error; err != nil {
			return err
		}
		if !entry.applyExpiry && !entry.applyTotal {
			return nil
		}
		off, err := depletedClientEmails(tx, []string{current.Email}, true)
		if err != nil {
			return err
		}
		maps.Copy(wasDisabledDepleted, off)
		return writeBulkAdjustTrafficLimits(tx, []string{current.Email}, plan)
	}
	var candidates []string
	for email := range plan {
		if !execFailed[email] && (!attached[email] || adjustHwid || adTagHonored[email]) {
			candidates = append(candidates, email)
		}
	}
	slices.SortFunc(candidates, func(a, b string) int { return cmp.Compare(scope.ids[a], scope.ids[b]) })
	for _, batch := range chunkStrings(candidates, sqlInChunk) {
		var changed []string
		refused := map[string]string{}
		err := runSerializedTx(func(tx *gorm.DB) error {
			records, err := scope.records(tx, batch, true)
			if err != nil {
				return err
			}
			for _, email := range batch {
				current := records[email]
				if current == nil {
					refused[email] = scope.skipReason()
					continue
				}
				if !attached[email] {
					if err := applyUnattached(tx, current); errors.Is(err, errAdjustClientChanged) {
						refused[email] = err.Error()
						continue
					} else if err != nil {
						return err
					}
				}
				if adjustHwid {
					if err := s.setClientLimitHwidByEmailTx(tx, email, *limitHwid); err != nil {
						return err
					}
				}
				if adTagHonored[email] {
					if err := tx.Model(&model.ClientRecord{}).Where("id = ?", current.Id).
						UpdateColumn("ad_tag", wantAdTag).Error; err != nil {
						return err
					}
				}
				changed = append(changed, email)
			}
			return nil
		})
		if err != nil {
			for _, email := range batch {
				skippedReasons[email] = err.Error()
			}
			continue
		}
		maps.Copy(skippedReasons, refused)
		for _, email := range changed {
			adjusted[email] = struct{}{}
			scope.committedAdjustments[email] = true
		}
	}

	result.Adjusted = len(adjusted)

	for email, reason := range skippedReasons {
		result.Skipped = append(result.Skipped, BulkAdjustReport{Email: email, Reason: reason})
	}
	// Report a flow no inbound could carry only when it was honored nowhere and nothing else was skipped for
	// this client; expiry and total are already applied and counted.
	for email := range flowIneligible {
		if flowHonored[email] {
			continue
		}
		if _, already := skippedReasons[email]; already {
			continue
		}
		result.Skipped = append(result.Skipped, BulkAdjustReport{Email: email, Reason: "flow not supported on inbound"})
	}
	for email := range adTagIneligible {
		if adTagHonored[email] {
			continue
		}
		if _, already := skippedReasons[email]; already {
			continue
		}
		result.Skipped = append(result.Skipped, BulkAdjustReport{Email: email, Reason: "adTag not supported on inbound"})
	}

	if len(wasDisabledDepleted) > 0 {
		stillDepleted, err := depletedClientEmails(db, slices.Collect(maps.Keys(wasDisabledDepleted)), false)
		if err != nil {
			return result, needRestart, err
		}
		reEnable := make([]string, 0, len(wasDisabledDepleted))
		for e := range wasDisabledDepleted {
			_, wasAdjusted := adjusted[e]
			if _, still := stillDepleted[e]; !still && wasAdjusted {
				reEnable = append(reEnable, e)
			}
		}
		if len(reEnable) > 0 {
			enableScope := scope
			if scope.byEmail {
				enableScope = nil // lets the clients of local inbounds take the batched path
			}
			reenabled, nr, err := s.bulkSetEnable(inboundSvc, reEnable, enableScope, true, stampClientSwitch)
			for _, skip := range reenabled.Skipped {
				result.Skipped = append(result.Skipped, BulkAdjustReport(skip))
			}
			needRestart = needRestart || nr
			if err != nil {
				return result, needRestart, err
			}
		}
	}

	return result, needRestart, nil
}

type bulkInboundAdjustResult struct {
	perEmailSkipped  map[string]string
	stale            map[string]error // changed since the plan, so left out of the write
	found            map[string]bool  // in the settings of this inbound
	disabledDepleted map[string]struct{}
	flowHonored      map[string]bool
	// flowIneligible is apart from perEmailSkipped because a flow an inbound cannot carry must not stop the
	// expiry/total write, which would leave the records out of step.
	flowIneligible  map[string]bool
	adTagHonored    map[string]bool
	adTagIneligible map[string]bool
	needRestart     bool
}

// bulkAdjustInboundClients applies the deltas to one inbound's settings. Only node inbounds are pushed: the
// local AddUser payload has no quota or expiry, and enforcement reads ClientTraffic.
func (s *ClientService) bulkAdjustInboundClients(
	inboundSvc *InboundService,
	inboundId int,
	emails []string,
	plan map[string]*bulkAdjustEntry,
	scope *GroupBulkScope,
	flow string,
	adTag string,
) bulkInboundAdjustResult {
	mutation := beginInboundClientMutation(inboundId)
	defer mutation.close()

	stale := map[string]error{}
	for {
		res := s.tryAdjustInboundClients(inboundSvc, mutation, inboundId, emails, plan, scope, flow, adTag)
		if len(res.stale) == 0 {
			res.stale = stale
			return res
		}
		maps.Copy(stale, res.stale)
		emails = slices.DeleteFunc(slices.Clone(emails), func(email string) bool { return res.stale[email] != nil })
	}
}

// tryAdjustInboundClients writes nothing when it returns stale clients.
func (s *ClientService) tryAdjustInboundClients(
	inboundSvc *InboundService,
	mutation *inboundClientMutation,
	inboundId int,
	emails []string,
	plan map[string]*bulkAdjustEntry,
	scope *GroupBulkScope,
	flow string,
	adTag string,
) bulkInboundAdjustResult {
	res := bulkInboundAdjustResult{
		perEmailSkipped: map[string]string{},
		flowHonored:     map[string]bool{},
		flowIneligible:  map[string]bool{},
		adTagHonored:    map[string]bool{},
		adTagIneligible: map[string]bool{},
	}

	oldInbound, err := inboundSvc.GetInbound(inboundId)
	if err != nil {
		logger.Error("Load Old Data Error")
		for _, e := range emails {
			res.perEmailSkipped[e] = err.Error()
		}
		return res
	}

	var settings map[string]any
	if err := json.Unmarshal([]byte(oldInbound.Settings), &settings); err != nil {
		s.recordClientNodeFailure(oldInbound.NodeID, &err)
		for _, e := range emails {
			res.perEmailSkipped[e] = err.Error()
		}
		return res
	}

	// Match by email — the client's stable identity (see Delete). Credentials
	// can drift from the inbound JSON, so they are never used for matching.
	wantedEmails := make(map[string]struct{}, len(emails))
	for _, email := range emails {
		if plan[email] == nil {
			res.perEmailSkipped[email] = "client not found"
			continue
		}
		wantedEmails[email] = struct{}{}
	}

	// Whether a flow fits depends on the inbound, so resolve it once. Clearing is always allowed.
	flowEligible := flow == bulkFlowClear ||
		(!oldInbound.DisableFlow &&
			inboundCanEnableTlsFlow(string(oldInbound.Protocol), oldInbound.StreamSettings, oldInbound.Settings))

	wantAdTag := ""
	if adTag != "" && adTag != bulkFlowClear {
		wantAdTag = strings.ToLower(adTag)
	}

	interfaceClients, _ := settings["clients"].([]any)
	foundEmails := map[string]bool{}
	changedEntries := make([]any, 0, len(wantedEmails))
	flowChanged := false
	adTagChanged := false
	hasInboundChanges := false
	nowMs := time.Now().UnixMilli()
	for i, client := range interfaceClients {
		c, ok := client.(map[string]any)
		if !ok {
			continue
		}
		targetEmail, _ := c["email"].(string)
		if _, want := wantedEmails[targetEmail]; !want || targetEmail == "" {
			continue
		}
		clientChanged := false
		entry := plan[targetEmail]
		if entry.applyExpiry {
			c["expiryTime"] = entry.newExpiry
			clientChanged = true
		}
		if entry.applyTotal {
			c["totalGB"] = entry.newTotal
			clientChanged = true
		}
		if flow != "" {
			if flowEligible {
				want := ""
				if flow != bulkFlowClear {
					want = flow
				}
				if cur, _ := c["flow"].(string); cur != want {
					c["flow"] = want
					flowChanged = true
				}
				res.flowHonored[targetEmail] = true
				clientChanged = true
			} else {
				// Record separately so this never suppresses the expiry/total
				// write for the same client (see flowIneligible doc).
				res.flowIneligible[targetEmail] = true
			}
		}
		if adTag != "" {
			if oldInbound.Protocol == model.MTProto {
				if cur, _ := c["adTag"].(string); cur != wantAdTag {
					c["adTag"] = wantAdTag
					adTagChanged = true
				}
				res.adTagHonored[targetEmail] = true
				clientChanged = true
			} else {
				res.adTagIneligible[targetEmail] = true
			}
		}
		if clientChanged {
			c["updated_at"] = nowMs
			hasInboundChanges = true
			changedEntries = append(changedEntries, c)
		}
		interfaceClients[i] = c
		foundEmails[targetEmail] = true
	}

	res.found = foundEmails
	if len(foundEmails) == 0 || !hasInboundChanges {
		return res
	}

	settings["clients"] = interfaceClients
	newSettings, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		for email := range foundEmails {
			res.perEmailSkipped[email] = err.Error()
		}
		return res
	}
	prevSettings := oldInbound.Settings
	oldInbound.Settings = string(newSettings)

	changedClients, err := settingsEntriesToClients(changedEntries)
	if err != nil {
		for email := range foundEmails {
			res.perEmailSkipped[email] = err.Error()
		}
		return res
	}

	// A flow change rewrites the user's xray config, which UpdateUser does not carry: local inbounds restart,
	// nodes get a full reconcile.
	if flowChanged && oldInbound.NodeID == nil {
		res.needRestart = true
	}

	// Serialize against the traffic poll to avoid the cross-transaction
	// lock-order deadlock on inbounds/client_records (runSerializedTx).
	var limited []string
	var previouslyDepleted map[string]struct{}
	txErr := mutation.commitThen(oldInbound, nodeClientDelta, func(tx *gorm.DB) error {
		records, err := scope.linkedRecords(tx, inboundId, emails)
		if err != nil {
			return err
		}
		res.stale = map[string]error{}
		for _, email := range emails {
			entry, current := plan[email], records[email]
			if current == nil {
				res.stale[email] = scope.staleError()
				continue
			}
			total, expiry := entry.record.TotalGB, entry.record.ExpiryTime
			if scope.committedAdjustments[email] {
				if entry.applyTotal {
					total = entry.newTotal
				}
				if entry.applyExpiry {
					expiry = entry.newExpiry
				}
			}
			if (entry.applyTotal && current.TotalGB != total) || (entry.applyExpiry && current.ExpiryTime != expiry) {
				res.stale[email] = errAdjustClientChanged
			}
		}
		if len(res.stale) > 0 {
			return errAdjustStaleClients
		}
		if err := commitEditedClients(tx, oldInbound, prevSettings, changedClients); err != nil {
			return err
		}
		if err := s.ApplyInboundClientDelta(tx, inboundId, changedClients, nil); err != nil {
			return err
		}
		for email := range foundEmails {
			entry := plan[email]
			if !scope.committedAdjustments[email] && (entry.applyExpiry || entry.applyTotal) {
				limited = append(limited, email)
			}
		}
		if len(limited) == 0 {
			return nil
		}
		// Commit enforcement limits before delivering any runtime changes.
		previouslyDepleted, err = depletedClientEmails(tx, limited, true)
		if err != nil {
			return err
		}
		return writeBulkAdjustTrafficLimits(tx, limited, plan)
	}, func() {
		for email := range foundEmails {
			entry := plan[email]
			if entry.applyExpiry || entry.applyTotal || res.flowHonored[email] || res.adTagHonored[email] {
				scope.committedAdjustments[email] = true
			}
		}
	})
	if errors.Is(txErr, errAdjustStaleClients) {
		return res
	}
	if txErr != nil {
		res.stale = nil
		s.recordClientNodeFailure(oldInbound.NodeID, &txErr)
		for email := range foundEmails {
			if _, skip := res.perEmailSkipped[email]; !skip {
				res.perEmailSkipped[email] = txErr.Error()
			}
		}
	} else {
		res.disabledDepleted = previouslyDepleted
		if adTagChanged && oldInbound.Protocol == model.MTProto && oldInbound.NodeID == nil {
			inboundSvc.applyLocalMtproto(oldInbound.Id)
		}
		if oldInbound.NodeID != nil && !flowChanged && len(foundEmails) <= nodeBulkPushThreshold {
			rt, push, _, perr := inboundSvc.nodePushPlan(oldInbound)
			if perr != nil {
				logger.Warning("BulkAdjust: node runtime lookup after commit failed:", perr)
			} else if push {
				mutation.push(s, rt, oldInbound, func(ctx context.Context, batch *nodeClientBatch) bool {
					for _, updated := range changedClients {
						if !batch.acknowledge(updateUserOn(ctx, rt, oldInbound, updated.Email, updated)) {
							return false
						}
					}
					return true
				})
			}
			if perr != nil || !push {
				s.recordClientNodeDeferred(oldInbound.NodeID)
			}
		} else {
			s.recordClientNodeDeferred(oldInbound.NodeID)
		}
	}

	return res
}

// BulkCreateResult mirrors BulkAdjustResult for the create flow.
type BulkCreateResult struct {
	ClientNodeApplyResponse
	Created int                `json:"created"`
	Skipped []BulkCreateReport `json:"skipped,omitempty"`
}

type BulkCreateReport struct {
	Email  string `json:"email"`
	Reason string `json:"reason"`
}

func (s *ClientService) BulkCreate(inboundSvc *InboundService, payloads []ClientCreatePayload) (BulkCreateResult, bool, error) {
	if slices.ContainsFunc(payloads, func(payload ClientCreatePayload) bool {
		return payload.SubIDPrefix != ""
	}) {
		var err error
		payloads, err = allocateBulkSubIDs(payloads)
		if err != nil {
			return BulkCreateResult{}, false, err
		}
	}
	result, _, needRestart, err := s.bulkCreate(inboundSvc, payloads)
	return result, needRestart, err
}

func allocateBulkSubIDs(payloads []ClientCreatePayload) ([]ClientCreatePayload, error) {
	payloads = slices.Clone(payloads)
	taken := make(map[string]bool, len(payloads))
	for _, item := range payloads {
		if item.Client.SubID != "" {
			if item.SubIDPrefix != "" {
				return nil, common.NewError("subId and subIdPrefix cannot both be set")
			}
			taken[item.Client.SubID] = true
		}
	}
	for i := range payloads {
		prefix := payloads[i].SubIDPrefix
		if prefix == "" {
			continue
		}
		if err := validateClientSubID(prefix); err != nil {
			return nil, err
		}
		for {
			// The prefix is public. Each subscription gets independent secret entropy.
			subID := prefix + "-" + rand.Text()
			if !taken[subID] {
				payloads[i].Client.SubID = subID
				taken[subID] = true
				break
			}
		}
	}
	return payloads, nil
}

// bulkCreate also returns the payload indexes that inserted a new client record; a Created payload
// whose email already existed only reused that client, which an import must never do.
func (s *ClientService) bulkCreate(inboundSvc *InboundService, payloads []ClientCreatePayload) (BulkCreateResult, []int, bool, error) {
	result := BulkCreateResult{}
	if len(payloads) == 0 {
		return result, nil, false, nil
	}

	skip := func(email, reason string) {
		if strings.TrimSpace(email) == "" {
			email = "(missing email)"
		}
		result.Skipped = append(result.Skipped, BulkCreateReport{Email: email, Reason: reason})
	}
	reuseExisting := s.WriteOrigin != ClientWriteOriginLocalImport

	type prepared struct {
		client       model.Client
		rawCreatedAt int64
		inboundIds   []int
		limitHwid    int
		payloadIdx   int
		reused       bool
	}
	batchNow := time.Now().UnixMilli()
	prep := make([]prepared, 0, len(payloads))
	lowerEmails := make([]string, 0, len(payloads))
	emails := make([]string, 0, len(payloads))
	subIDs := make([]string, 0, len(payloads))
	seenEmail := make(map[string]struct{}, len(payloads))
	seenSubID := make(map[string]string, len(payloads))
	allInboundSet := make(map[int]struct{})
	allInboundIDs := make([]int, 0)

	for i := range payloads {
		client := payloads[i].Client
		if err := prepareNewClient(&client); err != nil {
			skip(client.Email, err.Error())
			continue
		}
		email := client.Email
		if len(payloads[i].InboundIds) == 0 {
			skip(email, "at least one inbound is required")
			continue
		}
		// Preserve enable (omit→true in UnmarshalJSON; explicit false kept) (#6478).
		rawCreatedAt := client.CreatedAt
		if client.CreatedAt == 0 {
			client.CreatedAt = batchNow
		}
		client.UpdatedAt = batchNow

		le := strings.ToLower(email)
		if _, dup := seenEmail[le]; dup {
			skip(email, "email already in use: "+email)
			continue
		}
		if owner, ok := seenSubID[client.SubID]; ok && owner != le {
			skip(email, "subId already in use: "+client.SubID)
			continue
		}
		seenEmail[le] = struct{}{}
		seenSubID[client.SubID] = le

		targetIBs := uniqueInts(payloads[i].InboundIds)
		for _, ibId := range targetIBs {
			if _, ok := allInboundSet[ibId]; !ok {
				allInboundSet[ibId] = struct{}{}
				allInboundIDs = append(allInboundIDs, ibId)
			}
		}

		prep = append(prep, prepared{client: client, rawCreatedAt: rawCreatedAt, inboundIds: targetIBs, limitHwid: payloads[i].LimitHwid, payloadIdx: i})
		lowerEmails = append(lowerEmails, le)
		emails = append(emails, email)
		subIDs = append(subIDs, client.SubID)
	}

	if len(prep) == 0 {
		return result, nil, false, nil
	}

	needRestart := false
	if reuseExisting && !s.FromNodeSync {
		stored, err := clientRecordsByFoldedEmail(database.GetDB(), emails...)
		if err != nil {
			return result, nil, false, err
		}
		storedEmails := make([]string, 0, len(stored))
		for _, rec := range stored {
			storedEmails = append(storedEmails, rec.Email)
		}
		flows, err := s.EffectiveFlowsByEmails(nil, storedEmails)
		if err != nil {
			return result, nil, false, err
		}
		kept := 0
		for idx, p := range prep {
			if rec := stored[lowerEmails[idx]]; readdable(rec, p.client.SubID) {
				var restart bool
				p.limitHwid, restart, err = s.readd(inboundSvc, &payloads[p.payloadIdx], &p.client, rec, flows[rec.Email])
				needRestart = needRestart || restart
				if err != nil {
					skip(p.client.Email, err.Error())
					continue
				}
			}
			prep[kept], lowerEmails[kept] = p, lowerEmails[idx]
			kept++
		}
		prep, lowerEmails = prep[:kept], lowerEmails[:kept]
		if kept == 0 {
			return result, nil, needRestart, nil
		}
	}

	// Keep remote node creates on the per-inbound ordered dispatcher (#7314/#7308).
	hasRemoteInbound := false
	for _, batch := range chunkInts(allInboundIDs, sqlInChunk) {
		var remoteCnt int64
		if qErr := database.GetDB().Model(&model.Inbound{}).
			Where("id IN ? AND node_id IS NOT NULL", batch).
			Count(&remoteCnt).Error; qErr != nil {
			hasRemoteInbound = true
			break
		}
		if remoteCnt > 0 {
			hasRemoteInbound = true
			break
		}
	}

	if !hasRemoteInbound {
		defer InvalidateSubData()
		locks, unlock := lockInboundsSortedWithLocks(allInboundIDs)
		defer unlock()

		type bulkCreatePlan struct {
			inbound      *model.Inbound
			prevSettings string
			newSettings  string
			clients      []model.Client
			prepIdxs     []int
			ssMethod     string
		}

		var plans []bulkCreatePlan
		var nextOrphanOffsets map[int]int
		committedClients := make([]model.Client, len(prep))
		failed := make([]bool, len(prep))
		reason := make([]string, len(prep))
		reused := make([]bool, len(prep))

		const lookupChunk = 400
		if txErr := runSerializedTx(func(tx *gorm.DB) error {
			txClients := make([]model.Client, len(prep))
			for idx := range prep {
				txClients[idx] = prep[idx].client
			}
			txFailed := make([]bool, len(prep))
			txReason := make([]string, len(prep))
			txReused := make([]bool, len(prep))
			txExistingLimitHwid := make([]int, len(prep))

			existingByEmail, e := clientRecordsByFoldedEmail(tx, emails...)
			if e != nil {
				return e
			}
			existingSubOwners := make(map[string]map[string]struct{}, len(subIDs))
			for start := 0; start < len(subIDs); start += lookupChunk {
				end := min(start+lookupChunk, len(subIDs))
				var rows []model.ClientRecord
				if e := tx.Where("sub_id IN ?", subIDs[start:end]).Find(&rows).Error; e != nil {
					return e
				}
				for i := range rows {
					owners := existingSubOwners[rows[i].SubID]
					if owners == nil {
						owners = make(map[string]struct{}, 1)
						existingSubOwners[rows[i].SubID] = owners
					}
					owners[strings.ToLower(rows[i].Email)] = struct{}{}
				}
			}

			for idx := range prep {
				le := lowerEmails[idx]
				if rec, ok := existingByEmail[le]; ok {
					if !reuseExisting || !readdable(rec, txClients[idx].SubID) {
						txFailed[idx] = true
						txReason[idx] = "email already in use: " + txClients[idx].Email
						continue
					}
					txReused[idx] = true
					txExistingLimitHwid[idx] = rec.LimitHwid
					txClients[idx].Email = rec.Email
					txClients[idx].CreatedAt = resolveCreateClientCreatedAt(rec.CreatedAt, prep[idx].rawCreatedAt, batchNow, !s.FromNodeSync)
					s.reuseStored(&txClients[idx], rec)
				} else {
					txClients[idx].CreatedAt = resolveCreateClientCreatedAt(0, prep[idx].rawCreatedAt, batchNow, false)
				}
				if owners, ok := existingSubOwners[txClients[idx].SubID]; ok {
					if _, sameOwner := owners[le]; !sameOwner || len(owners) > 1 {
						txFailed[idx] = true
						txReason[idx] = "subId already in use: " + txClients[idx].SubID
						continue
					}
				}
			}

			inboundsByID, idxByID, loadErr := loadInboundsForClientWrite(tx, allInboundIDs)
			if loadErr != nil {
				return perInboundWhenReserved(loadErr)
			}
			for _, ib := range inboundsByID {
				if ib != nil && ib.NodeID != nil {
					return errFallbackSlowPath
				}
			}
			var prunedOrphans map[int]bool
			var cErr error
			idxByID, nextOrphanOffsets, prunedOrphans, cErr = compactAddOrphansBatched(tx, idxByID, locks, allInboundIDs)
			if cErr != nil {
				return cErr
			}
			gate, gErr := s.newProtocolGate(tx, inboundsByID)
			if gErr != nil {
				return gErr
			}

			nowMs := time.Now().UnixMilli()
			var nilPortCtx portConflictContext
			hasNilPortCtx := false

			docCache := make(map[int]*rawSettingsDoc)
			existingInDocCache := make(map[int]map[string]struct{})
			tunnelClientsCache := make(map[int][]model.Client)
			// Read once for the batch, which adds its own as it goes.
			var tunnelClaims []tunnelClaim
			tunnelClaimsLoaded := false

			loadDocInbound := func(ib *model.Inbound) (*rawSettingsDoc, map[string]struct{}, error) {
				if doc, ok := docCache[ib.Id]; ok {
					return doc, existingInDocCache[ib.Id], nil
				}
				doc, dErr := parseRawSettingsDoc(ib.Settings)
				if dErr != nil {
					return nil, nil, dErr
				}
				existingInDoc := make(map[string]struct{}, len(doc.rawClients))
				isTunnel := ib.Protocol == model.WireGuard || ib.Protocol == model.AmneziaWG
				if isTunnel {
					existingClients, gcErr := inboundSvc.GetClients(ib)
					if gcErr != nil {
						return nil, nil, gcErr
					}
					tunnelClientsCache[ib.Id] = existingClients
					for _, ec := range existingClients {
						if ec.Email != "" {
							existingInDoc[strings.ToLower(ec.Email)] = struct{}{}
						}
					}
				} else {
					for i := range doc.rawClients {
						if em := doc.clientHeaderAt(i).Email; em != "" {
							existingInDoc[strings.ToLower(em)] = struct{}{}
						}
					}
				}
				docCache[ib.Id] = doc
				existingInDocCache[ib.Id] = existingInDoc
				return doc, existingInDoc, nil
			}

			type stagedInboundItem struct {
				ibId     int
				client   model.Client
				isSplice bool
				enc      []byte
				sp       clientSpan
				wm       map[string]any
			}

			byInbound := make(map[int][]model.Client)
			idxByInbound := make(map[int][]int)
			spliceEncodedByIb := make(map[int][][]byte)
			spliceSpansByIb := make(map[int][]clientSpan)
			wireMapsByIb := make(map[int][]map[string]any)
			inboundOrder := make([]int, 0, len(allInboundIDs))

			for idx := range prep {
				if txFailed[idx] {
					continue
				}
				candidate := txClients[idx]
				le := strings.ToLower(candidate.Email)

				failClient := func(err error) {
					txFailed[idx] = true
					txReason[idx] = err.Error()
				}

				staged := make([]stagedInboundItem, 0, len(prep[idx].inboundIds))
				clientOK := true
				for _, ibId := range prep[idx].inboundIds {
					ib := inboundsByID[ibId]
					if ib == nil {
						failClient(gorm.ErrRecordNotFound)
						clientOK = false
						break
					}
					isTunnel := ib.Protocol == model.WireGuard || ib.Protocol == model.AmneziaWG
					fIdx := idxByID[ibId]

					clientForInbound := candidate
					if txReused[idx] {
						s.reusePassword(&clientForInbound, ib, existingByEmail[le])
					}
					if !reuseExisting {
						payloads[prep[idx].payloadIdx].PerInbound[ibId].restore(&clientForInbound)
					}
					if err := s.fillProtocolDefaultsWithIdx(&clientForInbound, ib, fIdx); err != nil {
						failClient(err)
						clientOK = false
						break
					}
					propagateMintedCredentials(&candidate, clientForInbound)

					if !isTunnel && fIdx != nil && fIdx.canSplice() {
						if fIdx.hasFoldEmail(clientForInbound.Email) {
							if txReused[idx] {
								continue
							}
							failClient(common.NewError("Duplicate email:", clientForInbound.Email))
							clientOK = false
							break
						}
						c := clientWithInboundFlowIdx(clientForInbound, ib, fIdx)
						if err := validateTuicClientEmails(ib.Protocol, []model.Client{c}); err != nil {
							failClient(err)
							clientOK = false
							break
						}
						if err := s.validateNewClient(ib.Protocol, c); err != nil {
							failClient(err)
							clientOK = false
							break
						}
						if err := gate.check(ib, c); err != nil {
							failClient(err)
							clientOK = false
							break
						}
						ssMethod := ""
						if ib.Protocol == model.Shadowsocks {
							ssMethod = fIdx.topMethod
						}
						enc, sp, mErr := marshalClientWire(c, ssMethod, nowMs)
						if mErr != nil {
							failClient(mErr)
							clientOK = false
							break
						}
						staged = append(staged, stagedInboundItem{
							ibId:     ibId,
							client:   c,
							isSplice: true,
							enc:      enc,
							sp:       sp,
						})
						continue
					}

					_, existingInDoc, docErr := loadDocInbound(ib)
					if docErr != nil {
						failClient(docErr)
						clientOK = false
						break
					}
					if _, exists := existingInDoc[le]; exists {
						if txReused[idx] {
							continue
						}
						failClient(common.NewError("Duplicate email:", clientForInbound.Email))
						clientOK = false
						break
					}
					c := clientWithInboundFlow(clientForInbound, ib)
					c.WireguardDevices = model.CloneWireguardDevices(c.WireguardDevices)
					placeTunnelAddresses(&c, ib)
					if err := validateTuicClientEmails(ib.Protocol, []model.Client{c}); err != nil {
						failClient(err)
						clientOK = false
						break
					}

					b, mErr := json.Marshal(c)
					if mErr != nil {
						failClient(mErr)
						clientOK = false
						break
					}
					var wm map[string]any
					if uErr := json.Unmarshal(b, &wm); uErr != nil {
						failClient(uErr)
						clientOK = false
						break
					}
					if c.CreatedAt > 0 {
						wm["created_at"] = c.CreatedAt
					} else {
						wm["created_at"] = nowMs
					}
					wm["updated_at"] = c.UpdatedAt
					if strings.TrimSpace(c.SubID) == "" {
						wm["subId"] = random.NumLower(16)
					}
					interfaceClients := []any{wm}

					finalClient := c
					if isTunnel {
						existingClients := tunnelClientsCache[ibId]
						if kErr := validateClientsKeepAliveAgainstExisting(ib.Protocol, []model.Client{finalClient}, existingClients); kErr != nil {
							failClient(kErr)
							clientOK = false
							break
						}
						if !tunnelClaimsLoaded {
							var cErr error
							if tunnelClaims, cErr = loadTunnelClaims(tx, inboundSvc, 0); cErr != nil {
								return cErr
							}
							tunnelClaimsLoaded = true
						}
						crossUsed := addressesClaimedElsewhere(tunnelClaims, ib.Id, map[string]struct{}{le: {}})
						if ib.Protocol == model.WireGuard {
							if dErr := defaultWireguardClients(ib.Settings, existingClients, []model.Client{finalClient}, interfaceClients, crossUsed); dErr != nil {
								failClient(dErr)
								clientOK = false
								break
							}
						} else {
							if dErr := defaultAmneziaWGClients(ib.Settings, existingClients, []model.Client{finalClient}, interfaceClients, crossUsed); dErr != nil {
								failClient(dErr)
								clientOK = false
								break
							}
						}
						stamped, sErr := settingsEntriesToClients(interfaceClients)
						if sErr != nil {
							failClient(sErr)
							clientOK = false
							break
						}
						finalClient = stamped[0]
						crossAddrs := make([]string, 0, len(crossUsed))
						for addr := range crossUsed {
							crossAddrs = append(crossAddrs, addr)
						}
						if entry, taken := wireguardAllowedIPsOverlap(model.WireguardAllowedIPs(finalClient), crossAddrs); taken != "" {
							failClient(common.NewError("allowedIPs entry", entry, "overlaps", taken, "used by a client on", crossUsed[taken]))
							clientOK = false
							break
						}
					}
					if err := s.validateNewClient(ib.Protocol, finalClient); err != nil {
						failClient(err)
						clientOK = false
						break
					}
					if err := gate.check(ib, finalClient); err != nil {
						failClient(err)
						clientOK = false
						break
					}
					if err := validateAmneziaWGClientWrite(ib, []model.Client{finalClient}, ""); err != nil {
						failClient(err)
						clientOK = false
						break
					}
					if ib.Protocol == model.AmneziaWG {
						if !hasNilPortCtx {
							var pErr error
							nilPortCtx, pErr = inboundSvc.loadPortConflictContext(tx, nil, 0)
							if pErr != nil {
								failClient(pErr)
								clientOK = false
								break
							}
							hasNilPortCtx = true
						}
						if hit := inboundSvc.checkForwardedPortsConflict(nilPortCtx, finalClient.ForwardedPortsSpec()); hit != "" {
							failClient(common.NewError("amneziawg: forwardedPorts collides with", hit))
							clientOK = false
							break
						}
					}

					staged = append(staged, stagedInboundItem{
						ibId:   ibId,
						client: finalClient,
						wm:     wm,
					})
				}

				if !clientOK {
					continue
				}

				txClients[idx] = candidate
				for _, st := range staged {
					if _, seen := byInbound[st.ibId]; !seen {
						inboundOrder = append(inboundOrder, st.ibId)
					}
					gate.admit(st.ibId, st.client)
					byInbound[st.ibId] = append(byInbound[st.ibId], st.client)
					idxByInbound[st.ibId] = append(idxByInbound[st.ibId], idx)
					if st.isSplice {
						spliceEncodedByIb[st.ibId] = append(spliceEncodedByIb[st.ibId], st.enc)
						spliceSpansByIb[st.ibId] = append(spliceSpansByIb[st.ibId], st.sp)
					} else {
						wireMapsByIb[st.ibId] = append(wireMapsByIb[st.ibId], st.wm)
						if existingInDocCache[st.ibId] != nil {
							existingInDocCache[st.ibId][le] = struct{}{}
						}
						ib := inboundsByID[st.ibId]
						if ib.Protocol == model.WireGuard || ib.Protocol == model.AmneziaWG {
							tunnelClientsCache[st.ibId] = append(tunnelClientsCache[st.ibId], st.client)
							tunnelClaims = append(tunnelClaims, newTunnelClaim(ib, st.client))
						}
					}
				}
			}

			statAdded := make(map[string]bool, len(prep))
			txPlans := make([]bulkCreatePlan, 0, len(inboundOrder))
			settingsUpdates := make([]inboundSettingsUpdate, 0, len(inboundOrder))
			deltas := make([]inboundClientDelta, 0, len(inboundOrder))
			writtenInbounds := make(map[int]struct{}, len(inboundOrder))

			for _, ibId := range inboundOrder {
				ib := inboundsByID[ibId]
				batchClients := byInbound[ibId]
				batchIdxs := idxByInbound[ibId]
				if len(batchClients) == 0 {
					continue
				}
				writtenInbounds[ibId] = struct{}{}

				isTunnel := ib.Protocol == model.WireGuard || ib.Protocol == model.AmneziaWG
				fIdx := idxByID[ibId]
				if !isTunnel && fIdx != nil && fIdx.canSplice() {
					ssMethod := ""
					if ib.Protocol == model.Shadowsocks {
						ssMethod = fIdx.topMethod
					}
					newSettings, newIdx := fIdx.spliceAppend(spliceEncodedByIb[ibId], spliceSpansByIb[ibId])
					prevSettings := ib.Settings
					ibCopy := *ib
					ibCopy.Settings = newSettings
					for i := range batchClients {
						if statAdded[batchClients[i].Email] {
							continue
						}
						if e := inboundSvc.AddClientStat(tx, ib.Id, &batchClients[i]); e != nil {
							return e
						}
						statAdded[batchClients[i].Email] = true
					}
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
						changed:   batchClients,
					})
					txPlans = append(txPlans, bulkCreatePlan{
						inbound:      &ibCopy,
						prevSettings: prevSettings,
						newSettings:  newSettings,
						clients:      batchClients,
						prepIdxs:     batchIdxs,
						ssMethod:     ssMethod,
					})
					continue
				}

				doc := docCache[ibId]
				wireMaps := wireMapsByIb[ibId]
				ssMethod := ""
				if ib.Protocol == model.Shadowsocks {
					ssMethod = doc.topString("method")
					applyShadowsocksMethodToClientMaps(wireMaps, ssMethod)
				}
				if err := doc.appendMaps(wireMaps); err != nil {
					return err
				}
				newSettings, eErr := doc.encodeCompact()
				if eErr != nil {
					return eErr
				}
				prevSettings := ib.Settings
				ibCopy := *ib
				ibCopy.Settings = newSettings

				for i := range batchClients {
					if statAdded[batchClients[i].Email] {
						continue
					}
					if e := inboundSvc.AddClientStat(tx, ib.Id, &batchClients[i]); e != nil {
						return e
					}
					statAdded[batchClients[i].Email] = true
				}
				settingsUpdates = append(settingsUpdates, inboundSettingsUpdate{
					inboundId:   ib.Id,
					newSettings: newSettings,
				})
				deltas = append(deltas, inboundClientDelta{
					inboundId: ib.Id,
					protocol:  ib.Protocol,
					nodeID:    ib.NodeID,
					hasMeta:   true,
					changed:   batchClients,
				})
				txPlans = append(txPlans, bulkCreatePlan{
					inbound:      &ibCopy,
					prevSettings: prevSettings,
					newSettings:  newSettings,
					clients:      batchClients,
					prepIdxs:     batchIdxs,
					ssMethod:     ssMethod,
				})
			}

			for ibId := range prunedOrphans {
				if _, written := writtenInbounds[ibId]; written {
					continue
				}
				if fIdx := idxByID[ibId]; fIdx != nil {
					settingsUpdates = append(settingsUpdates, inboundSettingsUpdate{
						inboundId:   ibId,
						newSettings: fIdx.raw,
						newIdx:      fIdx,
					})
				}
			}

			if e := commitInboundsSettingsBatch(tx, settingsUpdates); e != nil {
				return e
			}
			if e := s.ApplyMultiInboundClientDelta(tx, deltas); e != nil {
				return e
			}

			for idx := range prep {
				if txFailed[idx] {
					continue
				}
				if prep[idx].client.ClientHostRuleIds != nil {
					if err := tx.Model(&model.ClientRecord{}).
						Where("email = ?", txClients[idx].Email).
						Update("client_host_rule_ids", model.EncodeClientHostRuleIds(prep[idx].client.ClientHostRuleIds)).Error; err != nil {
						return err
					}
				}
			}

			// Savepoint each HWID trim so one failure rolls back only that client's limit.
			hwidN := 0
			for idx := range prep {
				if txFailed[idx] {
					continue
				}
				if prep[idx].limitHwid > 0 || (txReused[idx] && txExistingLimitHwid[idx] != prep[idx].limitHwid) {
					hwidN++
					spName := fmt.Sprintf("bulk_create_hwid_%d", hwidN)
					if spErr := tx.SavePoint(spName).Error; spErr != nil {
						return spErr
					}
					if err := s.setClientLimitHwidByEmailTx(tx, txClients[idx].Email, prep[idx].limitHwid); err != nil {
						_ = tx.RollbackTo(spName).Error
						txFailed[idx] = true
						txReason[idx] = err.Error()
						continue
					}
				}
			}

			plans = txPlans
			committedClients = txClients
			failed = txFailed
			reason = txReason
			reused = txReused
			return nil
		}); txErr != nil {
			if !errors.Is(txErr, errFallbackSlowPath) {
				return result, nil, needRestart, txErr
			}
			// The per-inbound fallback takes these same locks itself.
			unlock()
		} else {
			for ibId, next := range nextOrphanOffsets {
				if lk := locks[ibId]; lk != nil {
					lk.orphanOffset = next
				}
			}
			unsaved := slices.Clone(failed)
			if len(plans) > 0 {
				planIDs := make([]int, len(plans))
				for i := range plans {
					planIDs[i] = plans[i].inbound.Id
				}
				createResults, createPanics := fanoutInboundResults(planIDs, localFanoutConcurrency, func(i int) inboundApplyOutcome {
					wp := plans[i]
					rt, push, _, perr := inboundSvc.nodePushPlan(wp.inbound)
					if perr != nil {
						return inboundApplyOutcome{err: perr}
					}
					var out inboundApplyOutcome
					if !push {
						out.needRestart = true
						return out
					}
					switch wp.inbound.Protocol {
					case model.MTProto:
						inboundSvc.applyLocalMtproto(wp.inbound.Id)
					case model.AmneziaWG:
						inboundSvc.applyLocalAmneziaWG(wp.inbound.Id)
					case model.TUIC:
						inboundSvc.applyLocalTuic(wp.inbound.Id)
					default:
						batchOps := make([]runtime.UserAddOp, 0, len(wp.clients))
						for idx := range wp.clients {
							c := &wp.clients[idx]
							if len(c.Email) == 0 {
								out.needRestart = true
								continue
							}
							if !c.Enable {
								continue
							}
							batchOps = append(batchOps, runtime.UserAddOp{
								User:    coreUserFromClient(c, wp.ssMethod),
								Replace: true,
							})
						}
						if localBatchAddUsers(rt, wp.inbound, batchOps) {
							out.needRestart = true
						}
					}
					return out
				})
				for i, out := range createResults {
					e := out.err
					if createPanics[i] != nil {
						needRestart = true
						e = createPanics[i]
					}
					if e != nil {
						for _, idx := range plans[i].prepIdxs {
							failed[idx] = true
							if reason[idx] == "" {
								reason[idx] = e.Error()
							}
						}
						continue
					}
					if out.needRestart {
						needRestart = true
					}
				}
			}

			inserted := make([]int, 0, len(prep))
			for idx := range prep {
				if !unsaved[idx] && !reused[idx] {
					inserted = append(inserted, prep[idx].payloadIdx)
				}
				if failed[idx] {
					skip(committedClients[idx].Email, reason[idx])
					continue
				}
				result.Created++
			}
			return result, inserted, needRestart, nil
		}
	}

	db := database.GetDB()
	const lookupChunk = 400
	existingByEmail, err := clientRecordsByFoldedEmail(db, emails...)
	if err != nil {
		return result, nil, needRestart, err
	}
	existingSubOwner := make(map[string]string, len(subIDs))
	for start := 0; start < len(subIDs); start += lookupChunk {
		end := min(start+lookupChunk, len(subIDs))
		var rows []model.ClientRecord
		if e := db.Where("sub_id IN ?", subIDs[start:end]).Find(&rows).Error; e != nil {
			return result, nil, needRestart, e
		}
		for i := range rows {
			existingSubOwner[rows[i].SubID] = strings.ToLower(rows[i].Email)
		}
	}

	inboundCache := make(map[int]*model.Inbound)
	getIb := func(id int) (*model.Inbound, error) {
		if ib, ok := inboundCache[id]; ok {
			return ib, nil
		}
		ib, e := inboundSvc.GetInbound(id)
		if e != nil {
			return nil, e
		}
		inboundCache[id] = ib
		return ib, nil
	}

	byInbound := make(map[int][]model.Client)
	idxByInbound := make(map[int][]int)
	inboundOrder := make([]int, 0)
	failed := make([]bool, len(prep))
	reason := make([]string, len(prep))
	createAnyTunnel := false

	for idx := range prep {
		le := strings.ToLower(prep[idx].client.Email)
		if rec, ok := existingByEmail[le]; ok {
			if !reuseExisting || !readdable(rec, prep[idx].client.SubID) {
				failed[idx] = true
				reason[idx] = "email already in use: " + prep[idx].client.Email
				continue
			}
			prep[idx].reused = true
			if !s.FromNodeSync {
				prep[idx].client.Email = rec.Email
			}
			prep[idx].client.CreatedAt = resolveCreateClientCreatedAt(rec.CreatedAt, prep[idx].rawCreatedAt, batchNow, !s.FromNodeSync)
			s.reuseStored(&prep[idx].client, rec)
		} else {
			prep[idx].client.CreatedAt = resolveCreateClientCreatedAt(0, prep[idx].rawCreatedAt, batchNow, false)
		}
		if owner, ok := existingSubOwner[prep[idx].client.SubID]; ok && owner != le {
			failed[idx] = true
			reason[idx] = "subId already in use: " + prep[idx].client.SubID
			continue
		}

		perInbound := make([]model.Client, 0, len(prep[idx].inboundIds))
		ok := true
		for _, ibId := range prep[idx].inboundIds {
			ib, e := getIb(ibId)
			if e != nil {
				failed[idx] = true
				reason[idx] = e.Error()
				ok = false
				break
			}
			if ib.Protocol == model.WireGuard || ib.Protocol == model.AmneziaWG {
				createAnyTunnel = true
			}
			c := prep[idx].client
			if prep[idx].reused {
				s.reusePassword(&c, ib, existingByEmail[le])
			}
			if !reuseExisting {
				payloads[prep[idx].payloadIdx].PerInbound[ibId].restore(&c)
			}
			if e := s.fillProtocolDefaults(&c, ib); e != nil {
				failed[idx] = true
				reason[idx] = e.Error()
				ok = false
				break
			}
			propagateMintedCredentials(&prep[idx].client, c)
			placeTunnelAddresses(&c, ib)
			perInbound = append(perInbound, clientWithInboundFlow(c, ib))
		}
		if !ok {
			continue
		}
		for pos, ibId := range prep[idx].inboundIds {
			if _, seen := byInbound[ibId]; !seen {
				inboundOrder = append(inboundOrder, ibId)
			}
			byInbound[ibId] = append(byInbound[ibId], perInbound[pos])
			idxByInbound[ibId] = append(idxByInbound[ibId], idx)
		}
	}

	saved := make([]bool, len(prep))
	refused := make([]map[int]error, len(inboundOrder))
	createResults, createPanics := fanoutClientInboundResults(inboundOrder, addFanoutLimit(createAnyTunnel), func(i int) inboundApplyOutcome {
		ibId := inboundOrder[i]
		rawCreated := make([]int64, len(idxByInbound[ibId]))
		for j, prepIdx := range idxByInbound[ibId] {
			rawCreated[j] = prep[prepIdx].rawCreatedAt
		}
		var nr bool
		nr, refused[i] = s.addWithoutRefused(inboundSvc, ibId, byInbound[ibId], func(picked []int) (bool, error) {
			payload, e := json.Marshal(map[string][]model.Client{"clients": pick(byInbound[ibId], picked)})
			if e != nil {
				return false, e
			}
			return s.addInboundClientWithCreated(inboundSvc, &model.Inbound{Id: ibId, Settings: string(payload)}, false, nil, nil, pick(rawCreated, picked), batchNow)
		})
		return inboundApplyOutcome{needRestart: nr}
	})
	refuse := func(idx int, e error) {
		failed[idx] = true
		if reason[idx] == "" {
			reason[idx] = e.Error()
		}
	}
	for i, out := range createResults {
		e := out.err
		if createPanics[i] != nil {
			// See BulkAttach: a panicking apply may already have committed.
			needRestart = true
			e = createPanics[i]
		}
		if e != nil {
			for _, idx := range idxByInbound[inboundOrder[i]] {
				refuse(idx, e)
			}
			continue
		}
		for j, idx := range idxByInbound[inboundOrder[i]] {
			if e := refused[i][j]; e != nil {
				refuse(idx, e)
			} else {
				saved[idx] = true
			}
		}
		if out.needRestart {
			needRestart = true
		}
	}

	inserted := make([]int, 0, len(prep))
	for idx := range prep {
		email := prep[idx].client.Email
		if !saved[idx] {
			skip(email, reason[idx])
			continue
		}
		if !prep[idx].reused {
			inserted = append(inserted, prep[idx].payloadIdx)
		}
		limitErr := s.setClientLimitHwidByEmail(email, prep[idx].limitHwid)
		switch {
		case failed[idx]:
			skip(email, "created, but not on every inbound: "+reason[idx])
		case limitErr != nil:
			skip(email, limitErr.Error())
		default:
			result.Created++
		}
	}
	return result, inserted, needRestart, nil
}

func (s *ClientService) DelDepleted(inboundSvc *InboundService) (int, bool, error) {
	db := database.GetDB()
	now := time.Now().UnixMilli()
	depletedClause := depletedClientsClause

	var rows []xray.ClientTraffic
	if err := db.Where(depletedClause, now).Find(&rows).Error; err != nil {
		return 0, false, err
	}
	if len(rows) == 0 {
		return 0, false, nil
	}

	seen := make(map[string]struct{}, len(rows))
	emails := make([]string, 0, len(rows))
	// BulkDelete trims each email, so a padded usage row would resolve to the client it resembles.
	for _, r := range rows {
		if r.Email == "" || r.Email != strings.TrimSpace(r.Email) {
			continue
		}
		if _, ok := seen[r.Email]; ok {
			continue
		}
		seen[r.Email] = struct{}{}
		emails = append(emails, r.Email)
	}
	if len(emails) == 0 {
		return 0, false, nil
	}

	res, needRestart, err := s.BulkDelete(inboundSvc, emails, false)
	if err != nil {
		return res.Deleted, needRestart, err
	}
	return res.Deleted, needRestart, nil
}

type BulkSetEnableResult struct {
	ClientNodeApplyResponse
	Changed int                   `json:"changed"`
	Skipped []BulkSetEnableReport `json:"skipped,omitempty"`
}

type BulkSetEnableReport struct {
	Email  string `json:"email"`
	Reason string `json:"reason"`
}

// BulkSetEnable switches clients as this panel's own admin does.
func (s *ClientService) BulkSetEnable(inboundSvc *InboundService, emails []string, enable bool) (BulkSetEnableResult, bool, error) {
	return s.bulkSetEnable(inboundSvc, emails, nil, enable, noteClientSwitch)
}

// restoreClients switches clients on again that only their limits had cut off.
func (s *ClientService) restoreClients(inboundSvc *InboundService, emails []string) (bool, error) {
	_, needRestart, err := s.bulkSetEnable(inboundSvc, emails, nil, true, stampClientSwitch)
	return needRestart, err
}

func (s *ClientService) bulkSetEnable(inboundSvc *InboundService, emails []string, scope *GroupBulkScope, enable bool,
	noteSwitch clientSwitchNote,
) (BulkSetEnableResult, bool, error) {
	result := BulkSetEnableResult{}

	cleanEmails := trimmedUniqueEmails(emails)
	if len(cleanEmails) == 0 {
		return result, false, nil
	}
	defer watchClientChanges(clientChangeSourcePanel, cleanEmails...).record()

	db := database.GetDB()

	recordsByEmail, err := scope.records(db, cleanEmails, false)
	if err != nil {
		return result, false, err
	}

	skippedReasons := map[string]string{}
	for _, email := range cleanEmails {
		if _, ok := recordsByEmail[email]; !ok {
			skippedReasons[email] = scope.skipReason()
		}
	}

	clientIds := make([]int, 0, len(recordsByEmail))
	recordIdToEmail := make(map[int]string, len(recordsByEmail))
	for _, r := range recordsByEmail {
		clientIds = append(clientIds, r.Id)
		recordIdToEmail[r.Id] = r.Email
	}

	emailsByInbound := map[int][]string{}
	if len(clientIds) > 0 {
		var mappings []model.ClientInbound
		for _, batch := range chunkInts(clientIds, sqlInChunk) {
			var rows []model.ClientInbound
			if err := db.Where("client_id IN ?", batch).Find(&rows).Error; err != nil {
				return result, false, err
			}
			mappings = append(mappings, rows...)
		}
		for _, m := range mappings {
			email, ok := recordIdToEmail[m.ClientId]
			if !ok {
				continue
			}
			emailsByInbound[m.InboundId] = append(emailsByInbound[m.InboundId], email)
		}
	}

	// Xray reads its users from the records. One that flips while the settings of a local inbound lack the
	// client, or had it switched so already, reaches the core only with a new config.
	changedOn := make(map[int][]string)
	coreMissedSwitch := func() bool {
		metas, _ := inboundSvc.GetInboundMetaBatch(slices.Collect(maps.Keys(emailsByInbound)))
		missed := false
		for id, linked := range emailsByInbound {
			meta := metas[id]
			if meta == nil || meta.NodeID != nil || servedOutsideXray(meta.Protocol) {
				continue
			}
			changed := make(map[string]bool, len(changedOn[id]))
			for _, email := range changedOn[id] {
				changed[email] = true
			}
			if slices.ContainsFunc(linked, func(email string) bool { return !changed[email] && recordsByEmail[email].Enable != enable }) {
				missed = true
				if !enable {
					noteLocalXrayRevocation(meta.ToInboundShell())
				}
			}
		}
		return missed
	}

	enableIds := sortedInboundIds(emailsByInbound)
	hasRemoteEnable := false
	for _, batch := range chunkInts(enableIds, sqlInChunk) {
		var remoteCnt int64
		if qErr := db.Model(&model.Inbound{}).
			Where("id IN ? AND node_id IS NOT NULL", batch).
			Count(&remoteCnt).Error; qErr != nil {
			hasRemoteEnable = true
			break
		}
		if remoteCnt > 0 {
			hasRemoteEnable = true
			break
		}
	}
	// Frozen group operations recheck both client identity and links as they write.
	if scope == nil && !hasRemoteEnable {
		if nr, handled, bErr := s.bulkSetEnableBatchedLocal(inboundSvc, enableIds, emailsByInbound, recordsByEmail, skippedReasons, enable, noteSwitch, changedOn, &result); handled {
			return result, bErr == nil && coreMissedSwitch() || nr, bErr
		}
	}

	needRestart := false
	switched := make(map[string]bool)
	enableResults, enablePanics := fanoutClientInboundResults(enableIds, inboundFanoutConcurrency, func(i int) bulkSetEnableInboundResult {
		return s.bulkSetEnableInboundClients(inboundSvc, enableIds[i], emailsByInbound[enableIds[i]], scope, enable)
	})
	for i, ibRes := range enableResults {
		if enablePanics[i] != nil {
			needRestart = true
			for _, email := range emailsByInbound[enableIds[i]] {
				if _, already := skippedReasons[email]; !already {
					skippedReasons[email] = enablePanics[i].Error()
				}
			}
			continue
		}
		if ibRes.needRestart {
			needRestart = true
		}
		for email, reason := range ibRes.perEmailSkipped {
			if _, already := skippedReasons[email]; !already {
				skippedReasons[email] = reason
			}
		}
		for _, email := range ibRes.switched {
			switched[email] = true
		}
		changedOn[enableIds[i]] = ibRes.changed
	}

	switchedEmails := emailsToSwitch(recordsByEmail, skippedReasons, switched)

	var trafficErr error
	if len(switchedEmails) > 0 {
		now := time.Now().UnixMilli()
		trafficErr = runSerializedTx(func(tx *gorm.DB) error {
			if scope != nil {
				current, err := scope.records(tx, switchedEmails, true)
				if err != nil {
					return err
				}
				switchedEmails = slices.DeleteFunc(switchedEmails, func(email string) bool {
					if current[email] != nil {
						return false
					}
					skippedReasons[email] = scope.skipReason()
					return true
				})
			}
			if e := switchClientRows(tx, switchedEmails, enable, now); e != nil {
				return e
			}
			return noteSwitch(tx, switchedEmails, enable)
		})
	}
	// Sidecars serve by the traffic rows, so push them only after the rows flip;
	// a push before it left a bulk-enabled client off until the reconcile job.
	for i, ibRes := range enableResults {
		if enablePanics[i] == nil && ibRes.sidecar != "" {
			applyBulkSidecar(inboundSvc, enableIds[i], ibRes.sidecar)
		}
	}
	if trafficErr != nil {
		return result, needRestart, trafficErr
	}

	result.report(switchedEmails, skippedReasons)
	return result, coreMissedSwitch() || needRestart, nil
}

// emailsToSwitch returns the clients whose usage row and record follow the switch: those nothing went
// wrong for, and those at least one inbound took it for. Left behind, a row would undo that inbound.
func emailsToSwitch(records map[string]*model.ClientRecord, skipped map[string]string, switched map[string]bool) []string {
	emails := make([]string, 0, len(records))
	for email := range records {
		if _, failed := skipped[email]; !failed || switched[email] {
			emails = append(emails, email)
		}
	}
	return emails
}

func switchClientRows(tx *gorm.DB, emails []string, enable bool, now int64) error {
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		if err := tx.Model(xray.ClientTraffic{}).Where("email IN ?", batch).Update("enable", enable).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.ClientRecord{}).Where("email IN ?", batch).
			Updates(map[string]any{"enable": enable, "updated_at": now}).Error; err != nil {
			return err
		}
	}
	return nil
}

func (r *BulkSetEnableResult) report(switched []string, skipped map[string]string) {
	for _, email := range switched {
		if _, failed := skipped[email]; !failed {
			r.Changed++
		}
	}
	for email, reason := range skipped {
		r.Skipped = append(r.Skipped, BulkSetEnableReport{Email: email, Reason: reason})
	}
}

func (s *ClientService) bulkSetEnableBatchedLocal(
	inboundSvc *InboundService,
	enableIds []int,
	emailsByInbound map[int][]string,
	recordsByEmail map[string]*model.ClientRecord,
	skippedReasons map[string]string,
	enable bool,
	noteSwitch clientSwitchNote,
	changedOn map[int][]string,
	result *BulkSetEnableResult,
) (bool, bool, error) {
	defer InvalidateSubData()
	unlock := lockInboundsSorted(enableIds)
	defer unlock()

	type changedClient struct {
		email     string
		wasEnable bool
		client    model.Client
	}
	type enableInboundPlan struct {
		inbound      *model.Inbound
		prevSettings string
		newSettings  string
		cipher       string
		changed      []changedClient
	}

	var enablePlans []enableInboundPlan
	var switchedEmails []string
	nowMs := time.Now().UnixMilli()

	txErr := runSerializedTx(func(tx *gorm.DB) error {
		var (
			inboundsByID map[int]*model.Inbound
			idxMap       map[int]*fastSettingsIndex
		)
		if len(enableIds) > 0 {
			var lErr error
			inboundsByID, idxMap, lErr = loadInboundsForClientWrite(tx, enableIds)
			if lErr != nil {
				return perInboundWhenReserved(lErr)
			}
			for _, ib := range inboundsByID {
				if ib != nil && ib.NodeID != nil {
					return errFallbackSlowPath
				}
			}
		}

		switched := make(map[string]bool)
		enablePlans = make([]enableInboundPlan, 0, len(enableIds))
		settingsUpdates := make([]inboundSettingsUpdate, 0, len(enableIds))
		deltas := make([]inboundClientDelta, 0, len(enableIds))

		for _, ibId := range enableIds {
			ibEmails := emailsByInbound[ibId]
			oldInbound, ok := inboundsByID[ibId]
			if !ok || oldInbound == nil {
				for _, e := range ibEmails {
					if _, already := skippedReasons[e]; !already {
						skippedReasons[e] = gorm.ErrRecordNotFound.Error()
					}
				}
				continue
			}

			var (
				cipher        string
				changed       []changedClient
				changedModels []model.Client
				newSettings   string
				newIdx        *fastSettingsIndex
			)

			idx := idxMap[ibId]
			if idx != nil && idx.canSplice() {
				if oldInbound.Protocol == model.Shadowsocks {
					cipher = idx.topMethod
				}
				seenInIb := make(map[string]struct{}, len(ibEmails))
				replacements := make([]clientReplacement, 0, len(ibEmails))
				for _, email := range ibEmails {
					if _, dup := seenInIb[email]; dup {
						continue
					}
					seenInIb[email] = struct{}{}
					// An inbound whose settings lack the client has nothing to switch.
					for _, pos := range idx.findExactPositions(email) {
						sp := idx.spans[pos]
						if sp.enable == enable {
							switched[email] = true
							continue
						}
						encoded, _, newClient, newSpan, patched, pErr := patchClientSlice(idx.raw[sp.start:sp.end], nowMs, func(entry map[string]any) (bool, error) {
							entry["enable"] = enable
							return true, nil
						})
						if pErr != nil {
							if _, already := skippedReasons[email]; !already {
								skippedReasons[email] = pErr.Error()
							}
							continue
						}
						if !patched {
							continue
						}
						newClient.Email = email
						newClient.Enable = enable
						replacements = append(replacements, clientReplacement{
							pos:     pos,
							encoded: encoded,
							span:    newSpan,
						})
						changed = append(changed, changedClient{email: email, wasEnable: sp.enable, client: newClient})
						changedModels = append(changedModels, newClient)
					}
				}
				if len(changed) == 0 {
					continue
				}
				var spliced bool
				newSettings, newIdx, spliced = idx.spliceReplaceMany(replacements, false)
				if !spliced {
					for _, ch := range changed {
						if _, already := skippedReasons[ch.email]; !already {
							skippedReasons[ch.email] = "failed to update inbound settings"
						}
					}
					continue
				}
			} else {
				doc, dErr := parseRawSettingsDoc(oldInbound.Settings)
				if dErr != nil {
					for _, e := range ibEmails {
						if _, already := skippedReasons[e]; !already {
							skippedReasons[e] = dErr.Error()
						}
					}
					continue
				}
				if !doc.hasClients {
					for _, e := range ibEmails {
						if _, already := skippedReasons[e]; !already {
							skippedReasons[e] = "invalid clients format in inbound settings"
						}
					}
					continue
				}

				wanted := make(map[string]struct{}, len(ibEmails))
				for _, email := range ibEmails {
					wanted[email] = struct{}{}
				}
				if oldInbound.Protocol == model.Shadowsocks {
					cipher = doc.topString("method")
				}

				for i := range doc.rawClients {
					hdr := doc.clientHeaderAt(i)
					email := hdr.Email
					if _, want := wanted[email]; !want || email == "" {
						continue
					}
					prev := hdr.Enable
					if prev == enable {
						switched[email] = true
						continue
					}
					entry, mErr := doc.clientMapAt(i)
					if mErr != nil {
						if _, already := skippedReasons[email]; !already {
							skippedReasons[email] = mErr.Error()
						}
						continue
					}
					entry["enable"] = enable
					entry["updated_at"] = nowMs
					if rErr := doc.replaceAt(i, entry); rErr != nil {
						if _, already := skippedReasons[email]; !already {
							skippedReasons[email] = rErr.Error()
						}
						continue
					}
					var parsed model.Client
					_ = json.Unmarshal(doc.rawClients[i], &parsed)
					parsed.Email = email
					parsed.Enable = enable
					changed = append(changed, changedClient{email: email, wasEnable: prev, client: parsed})
					changedModels = append(changedModels, parsed)
				}

				if len(changed) == 0 {
					continue
				}

				var eErr error
				newSettings, eErr = doc.encodeCompact()
				if eErr != nil {
					for _, ch := range changed {
						if _, already := skippedReasons[ch.email]; !already {
							skippedReasons[ch.email] = eErr.Error()
						}
					}
					continue
				}
			}

			for _, ch := range changed {
				switched[ch.email] = true
			}
			settingsUpdates = append(settingsUpdates, inboundSettingsUpdate{
				inboundId:   oldInbound.Id,
				newSettings: newSettings,
				newIdx:      newIdx,
			})
			deltas = append(deltas, inboundClientDelta{
				inboundId: oldInbound.Id,
				protocol:  oldInbound.Protocol,
				nodeID:    oldInbound.NodeID,
				hasMeta:   true,
				changed:   changedModels,
			})

			ibCopy := *oldInbound
			ibCopy.Settings = newSettings
			enablePlans = append(enablePlans, enableInboundPlan{
				inbound:      &ibCopy,
				prevSettings: oldInbound.Settings,
				newSettings:  newSettings,
				cipher:       cipher,
				changed:      changed,
			})
		}

		if e := commitInboundsSettingsBatch(tx, settingsUpdates); e != nil {
			return e
		}
		if e := s.ApplyMultiInboundClientDelta(tx, deltas); e != nil {
			return e
		}

		switchedEmails = emailsToSwitch(recordsByEmail, skippedReasons, switched)
		if e := switchClientRows(tx, switchedEmails, enable, nowMs); e != nil {
			return e
		}
		return noteSwitch(tx, switchedEmails, enable)
	})
	if errors.Is(txErr, errFallbackSlowPath) {
		return false, false, nil
	}
	if txErr != nil {
		return false, true, txErr
	}
	for i := range enablePlans {
		for _, ch := range enablePlans[i].changed {
			changedOn[enablePlans[i].inbound.Id] = append(changedOn[enablePlans[i].inbound.Id], ch.email)
		}
	}
	needRestart := false
	if len(enablePlans) > 0 {
		planIDs := make([]int, len(enablePlans))
		for i := range enablePlans {
			planIDs[i] = enablePlans[i].inbound.Id
		}
		outcomes, panics := fanoutInboundResults(planIDs, localFanoutConcurrency, func(i int) inboundApplyOutcome {
			ep := enablePlans[i]
			rt, push, _, perr := inboundSvc.nodePushPlan(ep.inbound)
			if perr != nil {
				if !enable {
					for _, ch := range ep.changed {
						if ch.wasEnable {
							noteLocalXrayRevocation(ep.inbound)
							break
						}
					}
				}
				return inboundApplyOutcome{err: perr}
			}
			var out inboundApplyOutcome
			if !push {
				if !enable {
					for _, ch := range ep.changed {
						if ch.wasEnable {
							noteLocalXrayRevocation(ep.inbound)
							break
						}
					}
				}
				out.needRestart = true
				return out
			}
			switch ep.inbound.Protocol {
			case model.MTProto:
				inboundSvc.applyLocalMtproto(ep.inbound.Id)
			case model.AmneziaWG:
				inboundSvc.applyLocalAmneziaWG(ep.inbound.Id)
			case model.TUIC:
				inboundSvc.applyLocalTuic(ep.inbound.Id)
			default:
				if enable {
					ops := make([]runtime.UserAddOp, len(ep.changed))
					for idx := range ep.changed {
						ops[idx] = runtime.UserAddOp{
							User:    coreUserFromClient(&ep.changed[idx].client, ep.cipher),
							Replace: true,
						}
					}
					if localBatchAddUsers(rt, ep.inbound, ops) {
						out.needRestart = true
					}
				} else {
					removeEmails := make([]string, 0, len(ep.changed))
					for _, ch := range ep.changed {
						if ch.wasEnable {
							removeEmails = append(removeEmails, ch.email)
						}
					}
					removedAny, nr := localBatchRemoveUsers(rt, ep.inbound, removeEmails)
					if nr || (removedAny && endDroppedClientSessions(ep.inbound)) {
						out.needRestart = true
					}
				}
			}
			return out
		})
		for i, out := range outcomes {
			if panics[i] != nil {
				needRestart = true
				for _, ch := range enablePlans[i].changed {
					if _, already := skippedReasons[ch.email]; !already {
						skippedReasons[ch.email] = panics[i].Error()
					}
				}
				continue
			}
			if out.needRestart {
				needRestart = true
			}
			if out.err != nil {
				for _, ch := range enablePlans[i].changed {
					if _, already := skippedReasons[ch.email]; !already {
						skippedReasons[ch.email] = out.err.Error()
					}
				}
			}
		}
	}

	result.report(switchedEmails, skippedReasons)
	return needRestart, true, nil
}

type bulkSetEnableInboundResult struct {
	perEmailSkipped map[string]string
	switched        []string // took the switch here, or already stood that way
	changed         []string // those among switched whose settings changed
	needRestart     bool
	sidecar         model.Protocol // local sidecar inbound to push after the traffic rows
}

func applyBulkSidecar(inboundSvc *InboundService, inboundId int, protocol model.Protocol) {
	defer lockInbound(inboundId).Unlock()
	inboundSvc.applyLocalSidecar(inboundId, protocol)
}

func (s *ClientService) bulkSetEnableInboundClients(inboundSvc *InboundService, inboundId int, emails []string, scope *GroupBulkScope, enable bool) bulkSetEnableInboundResult {
	res := bulkSetEnableInboundResult{perEmailSkipped: map[string]string{}}

	mutation := beginInboundClientMutation(inboundId)
	defer mutation.close()

	oldInbound, err := inboundSvc.GetInbound(inboundId)
	if err != nil {
		for _, e := range emails {
			res.perEmailSkipped[e] = err.Error()
		}
		return res
	}

	var settings map[string]any
	if err := json.Unmarshal([]byte(oldInbound.Settings), &settings); err != nil {
		s.recordClientNodeFailure(oldInbound.NodeID, &err)
		for _, e := range emails {
			res.perEmailSkipped[e] = err.Error()
		}
		return res
	}

	wanted := make(map[string]struct{}, len(emails))
	for _, email := range emails {
		wanted[email] = struct{}{}
	}

	cipher := ""
	if oldInbound.Protocol == model.Shadowsocks {
		cipher, _ = settings["method"].(string)
	}

	type changedClient struct {
		email     string
		wasEnable bool
		client    model.Client
	}
	var changed []changedClient
	nowMs := time.Now().UnixMilli()

	interfaceClients, _ := settings["clients"].([]any)
	for i, c := range interfaceClients {
		entry, ok := c.(map[string]any)
		if !ok {
			continue
		}
		email, _ := entry["email"].(string)
		if _, want := wanted[email]; !want || email == "" {
			continue
		}
		prev, _ := entry["enable"].(bool)
		if prev == enable {
			res.switched = append(res.switched, email)
			continue
		}
		entry["enable"] = enable
		entry["updated_at"] = nowMs
		interfaceClients[i] = entry
		// Built from the inbound JSON, the per-inbound source of truth, so a remote UpdateUser never zeroes fields
		// from drifted ClientRecord columns (#4628, #4792).
		var parsed model.Client
		if b, mErr := json.Marshal(entry); mErr == nil {
			_ = json.Unmarshal(b, &parsed)
		}
		parsed.Email = email
		parsed.Enable = enable
		changed = append(changed, changedClient{email: email, wasEnable: prev, client: parsed})
	}

	if len(changed) == 0 {
		return res
	}

	settings["clients"] = interfaceClients
	newSettings, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		for _, ch := range changed {
			res.perEmailSkipped[ch.email] = err.Error()
		}
		return res
	}
	prevSettings := oldInbound.Settings
	oldInbound.Settings = string(newSettings)

	rt, push, _, perr := inboundSvc.nodePushPlan(oldInbound)
	if perr != nil {
		for _, ch := range changed {
			res.perEmailSkipped[ch.email] = perr.Error()
		}
		return res
	}
	if oldInbound.NodeID != nil && push && len(changed) > nodeBulkPushThreshold {
		push = false
	}

	changedClients := make([]model.Client, len(changed))
	for i := range changed {
		changedClients[i] = changed[i].client
	}

	txErr := mutation.commit(oldInbound, nodeClientDelta, func(tx *gorm.DB) error {
		if _, err := scope.inboundRecords(tx, inboundId, emails); err != nil {
			return err
		}
		if e := commitEditedClients(tx, oldInbound, prevSettings, changedClients); e != nil {
			return e
		}
		for i := range changed {
			changed[i].client = changedClients[i]
		}
		return s.ApplyInboundClientDelta(tx, inboundId, changedClients, nil)
	})
	if txErr != nil {
		if !errors.Is(txErr, errGroupSelectionStale) {
			s.recordClientNodeFailure(oldInbound.NodeID, &txErr)
		}
		for _, ch := range changed {
			res.perEmailSkipped[ch.email] = txErr.Error()
		}
		return res
	}
	for _, ch := range changed {
		res.changed = append(res.changed, ch.email)
	}
	res.switched = append(res.switched, res.changed...)

	if oldInbound.NodeID == nil {
		if !push {
			if !enable {
				for _, ch := range changed {
					if ch.wasEnable {
						noteLocalXrayRevocation(oldInbound)
						break
					}
				}
			}
			res.needRestart = true
		} else if servedOutsideXray(oldInbound.Protocol) {
			res.sidecar = oldInbound.Protocol
		} else if enable {
			addOps := make([]runtime.UserAddOp, len(changed))
			for i := range changed {
				addOps[i] = runtime.UserAddOp{
					User:    coreUserFromClient(&changed[i].client, cipher),
					Replace: true,
				}
			}
			if localBatchAddUsers(rt, oldInbound, addOps) {
				res.needRestart = true
			}
		} else {
			removeEmails := make([]string, 0, len(changed))
			for _, ch := range changed {
				if ch.wasEnable {
					removeEmails = append(removeEmails, ch.email)
				}
			}
			removedAny, nr := localBatchRemoveUsers(rt, oldInbound, removeEmails)
			if nr || (removedAny && endDroppedClientSessions(oldInbound)) {
				res.needRestart = true
			}
		}
	} else if push {
		mutation.push(s, rt, oldInbound, func(ctx context.Context, batch *nodeClientBatch) bool {
			for _, ch := range changed {
				updated := ch.client
				updated.UpdatedAt = nowMs
				if !batch.acknowledge(updateUserOn(ctx, rt, oldInbound, ch.email, updated)) {
					return false
				}
			}
			return advancePushedInbound(ctx, rt, prevSettings, string(newSettings), oldInbound, batch)
		})
	} else {
		s.recordClientNodeDeferred(oldInbound.NodeID)
	}

	return res
}

// Lock the relevant clients before calling this. The email uniquely identifies the traffic row.
func writeBulkAdjustTrafficLimits(tx *gorm.DB, emails []string, plan map[string]*bulkAdjustEntry) error {
	for _, batch := range chunkStrings(emails, sqlInChunk/3) {
		var expiryArgs, totalArgs []any
		var expiryCases, totalCases strings.Builder
		for _, email := range batch {
			entry := plan[email]
			if entry.applyExpiry {
				expiryCases.WriteString(" WHEN ? THEN CAST(? AS BIGINT)")
				expiryArgs = append(expiryArgs, email, entry.newExpiry)
			}
			if entry.applyTotal {
				totalCases.WriteString(" WHEN ? THEN CAST(? AS BIGINT)")
				totalArgs = append(totalArgs, email, entry.newTotal)
			}
		}
		values := make(map[string]any, 2)
		if len(expiryArgs) != 0 {
			values["expiry_time"] = gorm.Expr("CASE email"+expiryCases.String()+" ELSE expiry_time END", expiryArgs...)
		}
		if len(totalArgs) != 0 {
			values["total"] = gorm.Expr("CASE email"+totalCases.String()+" ELSE total END", totalArgs...)
		}
		if err := tx.Model(xray.ClientTraffic{}).Where("email IN ?", batch).UpdateColumns(values).Error; err != nil {
			return err
		}
	}
	return nil
}
