package service

import (
	"context"
	"crypto/subtle"
	"errors"
	"slices"
	"strconv"
	"strings"

	googleuuid "github.com/google/uuid"
	xrayuuid "github.com/xtls/xray-core/common/uuid"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func isScopedImportSupportedProtocol(protocol model.Protocol) bool {
	switch protocol {
	case model.VLESS, model.VMESS, model.Trojan, model.Shadowsocks:
		return true
	default:
		return false
	}
}

func scopedImportCredentialColumn(protocol model.Protocol) string {
	switch protocol {
	case model.VLESS, model.VMESS:
		return "uuid"
	case model.Trojan, model.Shadowsocks:
		return "password"
	default:
		return ""
	}
}

func scopedImportIsStandardUUID(s string) bool {
	return len(s) == 36 && s[8] == '-' && s[13] == '-' && s[18] == '-' && s[23] == '-'
}

// scopedImportCandidateCredential validates and canonicalizes a candidate client's
// credential for scoped v1 without rewriting stored values. VLESS/VMess require
// canonical standard RFC-4122 UUIDs; Trojan/Shadowsocks passwords preserve exact
// literal bytes and reject unprovable leading/trailing whitespace.
func scopedImportCandidateCredential(protocol model.Protocol, c model.Client) (string, bool) {
	switch protocol {
	case model.VLESS, model.VMESS:
		if !scopedImportIsStandardUUID(c.ID) {
			return "", false
		}
		u, err := googleuuid.Parse(c.ID)
		if err != nil {
			return "", false
		}
		return u.String(), true
	case model.Trojan, model.Shadowsocks:
		if c.Password == "" || c.Password != strings.TrimSpace(c.Password) {
			return "", false
		}
		return c.Password, true
	default:
		return "", false
	}
}

func scopedImportRecordCredentialCanonical(protocol model.Protocol, rec model.ClientRecord) (string, bool) {
	return scopedImportCandidateCredential(protocol, model.Client{ID: rec.UUID, Password: rec.Password})
}

// scopedImportSemanticCredential maps an existing stored credential into Xray's
// effective credential identity without rewriting it (UUIDv5/case-insensitive UUID
// for VLESS/VMess; exact literal bytes for Trojan/Shadowsocks passwords).
func scopedImportSemanticCredential(protocol model.Protocol, raw string) string {
	switch protocol {
	case model.VLESS, model.VMESS:
		s := strings.TrimSpace(raw)
		if s == "" {
			return ""
		}
		if u, err := xrayuuid.ParseString(s); err == nil {
			return u.String()
		}
		return strings.ToLower(s)
	case model.Trojan, model.Shadowsocks:
		return raw
	default:
		return ""
	}
}

func scopedImportOtherClientSemanticCredential(targetProtocol, otherProtocol model.Protocol, c model.Client) string {
	targetCol := scopedImportCredentialColumn(targetProtocol)
	if targetCol == "" || scopedImportCredentialColumn(otherProtocol) != targetCol {
		return ""
	}
	if targetCol == "uuid" {
		return scopedImportSemanticCredential(otherProtocol, c.ID)
	}
	return scopedImportSemanticCredential(otherProtocol, c.Password)
}

// parseScopedImportRosterClients decodes an inbound's Settings clients for scoped
// independence checks, applying in-memory legacy normalization before failing closed.
func parseScopedImportRosterClients(settings string) ([]model.Client, bool) {
	if strings.TrimSpace(settings) == "" {
		return nil, true
	}
	if clients, err := ParseInboundSettingsClients(settings); err == nil {
		return clients, true
	}
	copyIb := model.Inbound{Settings: settings}
	normalizeLegacyClientSettings(&copyIb)
	if copyIb.Settings != settings {
		if clients, err := ParseInboundSettingsClients(copyIb.Settings); err == nil {
			return clients, true
		}
	}
	return nil, false
}

// hasForeignScopedCredentialMatch checks ClientRecord credential collisions using
// semantic UUID matching for VLESS/VMess and exact case-sensitive matching for passwords.
func hasForeignScopedCredentialMatch(
	tx *gorm.DB,
	protocol model.Protocol,
	creds []string,
	credSet map[string]struct{},
	ownClientIDs map[int]struct{},
) (bool, error) {
	col := scopedImportCredentialColumn(protocol)
	if col == "" || len(creds) == 0 {
		return false, nil
	}
	isForeign := func(id int) bool {
		if ownClientIDs == nil {
			return true
		}
		_, own := ownClientIDs[id]
		return !own
	}
	if col == "password" {
		for _, batch := range chunkStrings(uniqueNonEmptyStrings(creds), sqlInChunk) {
			var ids []int
			if err := tx.Model(&model.ClientRecord{}).Where("password IN ?", batch).Pluck("id", &ids).Error; err != nil {
				return false, err
			}
			for _, id := range ids {
				if isForeign(id) {
					return true, nil
				}
			}
		}
		return false, nil
	}

	// Standard UUIDs: case-insensitive match via LOWER(TRIM(uuid)) IN ?.
	for _, batch := range chunkStrings(uniqueNonEmptyStrings(creds), sqlInChunk) {
		var ids []int
		if err := tx.Model(&model.ClientRecord{}).
			Where("LOWER(TRIM(uuid)) IN ?", batch).
			Pluck("id", &ids).Error; err != nil {
			return false, err
		}
		for _, id := range ids {
			if isForeign(id) {
				return true, nil
			}
		}
	}
	// Non-standard stored UUID strings (32-hex / Xray UUIDv5): resolve semantically in Go.
	var nonStd []struct {
		Id   int
		UUID string
	}
	if err := tx.Model(&model.ClientRecord{}).
		Select("id, uuid").
		Where("uuid <> '' AND LENGTH(TRIM(uuid)) <> 36").
		Find(&nonStd).Error; err != nil {
		return false, err
	}
	for _, row := range nonStd {
		if !isForeign(row.Id) {
			continue
		}
		if sem := scopedImportSemanticCredential(protocol, row.UUID); sem != "" {
			if _, hit := credSet[sem]; hit {
				return true, nil
			}
		}
	}
	return false, nil
}

// GetScopedInboundImportProof verifies in one consistent read-only snapshot that one
// receiver-local inbound is self-contained, locally owned, and free of ambiguity.
func (s *InboundService) GetScopedInboundImportProof(ctx context.Context, userID, inboundID int, tag, expectedRevision string) (*runtime.ScopedInboundImportProof, error) {
	denied := func(reason string) *runtime.ScopedInboundImportProof {
		return &runtime.ScopedInboundImportProof{
			Eligible:  false,
			Reason:    reason,
			InboundID: inboundID,
			Tag:       tag,
		}
	}
	if userID <= 0 || inboundID <= 0 || tag == "" || strings.ContainsRune(tag, 0) || expectedRevision == "" {
		return denied("invalid_request"), nil
	}

	var result *runtime.ScopedInboundImportProof
	dbGen := database.ConnectionGeneration()
	var verifiedGuid string
	db := database.GetDB().WithContext(ctx)
	err := readNodeSnapshot(db, func(tx *gorm.DB) error {
		var guidSetting model.Setting
		if err := tx.Select("value").Where("key = ?", "panelGuid").Take(&guidSetting).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				result = denied("receiver_identity_unavailable")
				return nil
			}
			return err
		}
		receiverGuid := strings.TrimSpace(guidSetting.Value)
		if receiverGuid == "" {
			result = denied("receiver_identity_unavailable")
			return nil
		}
		verifiedGuid = receiverGuid

		// Verify the receiver's live snapshot revision matches the caller's snapshot revision.
		revState, err := loadNodeSnapshotRevisionState(tx, dbGen, userID, receiverGuid, false, nil)
		if err != nil {
			return err
		}
		if subtle.ConstantTimeCompare([]byte(revState.revision), []byte(expectedRevision)) != 1 {
			result = denied("stale_snapshot")
			return nil
		}

		var ib model.Inbound
		if err := tx.Where("id = ? AND user_id = ? AND tag = ?", inboundID, userID, tag).Take(&ib).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				result = denied("inbound_not_found")
				return nil
			}
			return err
		}
		if ib.NodeID != nil {
			result = denied("nonlocal_inbound")
			return nil
		}
		if ib.OriginNodeGuid != "" && ib.OriginNodeGuid != receiverGuid {
			result = denied("nonlocal_inbound")
			return nil
		}
		var fallbackLinks int64
		if err := tx.Model(&model.InboundFallback{}).
			Where("master_id = ? OR child_id = ?", ib.Id, ib.Id).
			Count(&fallbackLinks).Error; err != nil {
			return err
		}
		if fallbackLinks > 0 {
			result = denied("fallback_inbound")
			return nil
		}
		if !isScopedImportSupportedProtocol(ib.Protocol) {
			result = denied("unsupported_protocol")
			return nil
		}
		if oversizeNodeInbound(&ib) != "" {
			result = denied("oversize_inbound")
			return nil
		}
		if err := inboundmove.CheckInboundFence(ctx, tx, ib.Id); err != nil {
			if errors.Is(err, inboundmove.ErrReserved) {
				result = denied("move_in_progress")
				return nil
			}
			return err
		}

		// Load all other receiver inbounds once to verify listener/tag uniqueness and
		// reject any legacy Settings-only sibling membership across all users.
		var others []struct {
			Id       int
			Tag      string
			Protocol model.Protocol
			Port     int
			Listen   string
			Settings string
		}
		if err := tx.Model(&model.Inbound{}).
			Select("id, tag, protocol, port, listen, settings").
			Where("id <> ?", ib.Id).
			Find(&others).Error; err != nil {
			return err
		}
		normListen := strings.TrimSpace(ib.Listen)
		for _, other := range others {
			if other.Tag == ib.Tag {
				result = denied("ambiguous_alias")
				return nil
			}
			if other.Protocol == ib.Protocol && other.Port == ib.Port && strings.TrimSpace(other.Listen) == normListen {
				result = denied("ambiguous_listener")
				return nil
			}
		}

		settingsClients, err := ParseInboundSettingsClients(ib.Settings)
		if err != nil {
			result = denied("malformed_settings")
			return nil
		}
		byExactEmail := make(map[string]model.Client, len(settingsClients))
		byLowerEmail := make(map[string]struct{}, len(settingsClients))
		seenSubIDs := make(map[string]struct{}, len(settingsClients))
		seenCreds := make(map[string]struct{}, len(settingsClients))
		emails := make([]string, 0, len(settingsClients))
		subIDs := make([]string, 0, len(settingsClients))
		creds := make([]string, 0, len(settingsClients))
		for _, sc := range settingsClients {
			if sc.Email == "" || sc.Email != strings.TrimSpace(sc.Email) || validateClientEmail(sc.Email) != nil {
				result = denied("malformed_settings")
				return nil
			}
			lower := strings.ToLower(sc.Email)
			if _, dup := byLowerEmail[lower]; dup {
				result = denied("ambiguous_client_identity")
				return nil
			}
			cred, credOK := scopedImportCandidateCredential(ib.Protocol, sc)
			if !credOK {
				result = denied("malformed_settings")
				return nil
			}
			if _, dup := seenCreds[cred]; dup {
				result = denied("shared_credential")
				return nil
			}
			seenCreds[cred] = struct{}{}
			creds = append(creds, cred)
			if sc.SubID != strings.TrimSpace(sc.SubID) {
				result = denied("malformed_settings")
				return nil
			}
			if len(model.EffectiveClientHostRuleIds(sc)) > 0 {
				result = denied("malformed_hosts")
				return nil
			}
			if sc.SubID != "" {
				if _, dup := seenSubIDs[sc.SubID]; dup {
					result = denied("shared_sub_id")
					return nil
				}
				seenSubIDs[sc.SubID] = struct{}{}
				subIDs = append(subIDs, sc.SubID)
			}
			byExactEmail[sc.Email] = sc
			byLowerEmail[lower] = struct{}{}
			emails = append(emails, sc.Email)
		}

		// Verify 1-to-1 normalized membership parity and strict local/import provenance.
		var normRows []model.ClientRecord
		if err := tx.Table("client_inbounds ci").
			Select("c.id, c.email, c.uuid, c.password, c.auth, c.secret, c.sub_id, c.created_at, c.replica_owner_guid, c.replica_provenance, c.client_host_rule_ids").
			Joins("JOIN clients c ON c.id = ci.client_id").
			Where("ci.inbound_id = ?", ib.Id).
			Order("c.id").
			Find(&normRows).Error; err != nil {
			return err
		}
		if len(normRows) != len(settingsClients) {
			result = denied("incomplete_membership")
			return nil
		}

		normIDs := make([]int, 0, len(normRows))
		normByEmail := make(map[string]model.ClientRecord, len(normRows))
		for _, rec := range normRows {
			sc, ok := byExactEmail[rec.Email]
			if !ok {
				result = denied("incomplete_membership")
				return nil
			}
			if rec.ReplicaOwnerGuid != "" ||
				(rec.ReplicaProvenance != model.ClientReplicaProvenanceLocal && rec.ReplicaProvenance != model.ClientReplicaProvenanceImport) {
				result = denied("unprovable_or_foreign_provenance")
				return nil
			}
			if len(model.NormalizeClientHostRuleIds(rec.ClientHostRuleIds)) > 0 {
				result = denied("malformed_hosts")
				return nil
			}
			recCred, recCredOK := scopedImportRecordCredentialCanonical(ib.Protocol, rec)
			scCred, scCredOK := scopedImportCandidateCredential(ib.Protocol, sc)
			if !recCredOK || !scCredOK || recCred != scCred || rec.SubID != sc.SubID {
				result = denied("divergent_client_record")
				return nil
			}
			if rec.CreatedAt > 0 && sc.CreatedAt > 0 && rec.CreatedAt != sc.CreatedAt {
				result = denied("divergent_client_record")
				return nil
			}
			normIDs = append(normIDs, rec.Id)
			normByEmail[rec.Email] = rec
		}

		// Verify complete 1-to-1 ClientTraffic rows with zero orphaned or missing stats.
		var inboundStats []xray.ClientTraffic
		if err := tx.Where("inbound_id = ?", ib.Id).Find(&inboundStats).Error; err != nil {
			return err
		}
		if len(inboundStats) != len(settingsClients) {
			result = denied("incomplete_membership")
			return nil
		}
		statByEmail := make(map[string]xray.ClientTraffic, len(inboundStats))
		for _, st := range inboundStats {
			if _, ok := byExactEmail[st.Email]; !ok {
				result = denied("incomplete_membership")
				return nil
			}
			statByEmail[st.Email] = st
		}
		if len(statByEmail) != len(settingsClients) {
			result = denied("incomplete_membership")
			return nil
		}

		if len(normIDs) > 0 {
			// Ensure no candidate client belongs to any sibling or unselected inbound on receiver.
			for _, batch := range chunkInts(normIDs, sqlInChunk) {
				var siblingCount int64
				if err := tx.Table("client_inbounds").
					Where("client_id IN ? AND inbound_id <> ?", batch, ib.Id).
					Count(&siblingCount).Error; err != nil {
					return err
				}
				if siblingCount > 0 {
					result = denied("sibling_membership")
					return nil
				}
			}

			// Reject legacy Settings-only sibling occurrences across all other receiver inbounds.
			// Fail closed whenever a sibling's Settings roster cannot be decoded even after legacy normalization.
			for _, other := range others {
				otherClients, ok := parseScopedImportRosterClients(other.Settings)
				if !ok {
					result = denied("malformed_settings")
					return nil
				}
				for _, oc := range otherClients {
					if _, hit := byLowerEmail[strings.ToLower(strings.TrimSpace(oc.Email))]; hit {
						result = denied("sibling_membership")
						return nil
					}
					if oc.SubID != "" {
						if _, hit := seenSubIDs[oc.SubID]; hit {
							result = denied("shared_sub_id")
							return nil
						}
					}
					if c := scopedImportOtherClientSemanticCredential(ib.Protocol, other.Protocol, oc); c != "" {
						if _, hit := seenCreds[c]; hit {
							result = denied("shared_credential")
							return nil
						}
					}
				}
			}

			// Ensure no other ClientRecord on receiver collides on email spelling, SubID, or credential.
			// Filter own client IDs in Go so large inbounds never exceed SQLite's bind-variable limit.
			ownClientIDs := make(map[int]struct{}, len(normIDs))
			for _, id := range normIDs {
				ownClientIDs[id] = struct{}{}
			}
			hasForeignClientID := func(ids []int) bool {
				for _, id := range ids {
					if _, own := ownClientIDs[id]; !own {
						return true
					}
				}
				return false
			}
			spellings := EmailSpellings(emails)
			for _, batch := range chunkStrings(spellings, sqlInChunk) {
				var ids []int
				if err := tx.Model(&model.ClientRecord{}).
					Where("LOWER(email) IN ? OR email IN ?", batch, batch).
					Pluck("id", &ids).Error; err != nil {
					return err
				}
				if hasForeignClientID(ids) {
					result = denied("ambiguous_client_identity")
					return nil
				}
			}
			for _, batch := range chunkStrings(subIDs, sqlInChunk) {
				var ids []int
				if err := tx.Model(&model.ClientRecord{}).
					Where("sub_id IN ?", batch).
					Pluck("id", &ids).Error; err != nil {
					return err
				}
				if hasForeignClientID(ids) {
					result = denied("shared_sub_id")
					return nil
				}
			}
			credMatch, credErr := hasForeignScopedCredentialMatch(tx, ib.Protocol, creds, seenCreds, ownClientIDs)
			if credErr != nil {
				return credErr
			}
			if credMatch {
				result = denied("shared_credential")
				return nil
			}

			// Reject if any candidate email has pending work or former-replica records on receiver.
			for _, table := range []any{
				&model.NodePendingClientDelete{},
				&model.NodePendingReset{},
				&model.NodePendingDepletion{},
				&model.NodePendingReplicaRetirement{},
				&model.NodeClientReplica{},
			} {
				for _, batch := range chunkStrings(spellings, sqlInChunk) {
					var count int64
					if err := tx.Model(table).
						Where("LOWER(email) IN ? OR email IN ?", batch, batch).
						Count(&count).Error; err != nil {
						return err
					}
					if count > 0 {
						result = denied("pending_receiver_work")
						return nil
					}
				}
			}
		}

		// Project target inbound's adoptable host rows in the same read snapshot, verify
		// lossless representability against target's actual persisted rows, and bind digest.
		var targetHosts []*model.Host
		if err := tx.Where("inbound_id = ?", ib.Id).Order("sort_order asc, id asc").Find(&targetHosts).Error; err != nil {
			return err
		}
		var projectedHosts []*model.Host
		var hostDigest string
		if len(targetHosts) > 0 {
			groupIDs := make([]string, 0, len(targetHosts))
			for _, h := range targetHosts {
				if h.GroupId != "" {
					groupIDs = append(groupIDs, h.GroupId)
				}
			}
			relevantHosts := targetHosts
			if uniqGroups := uniqueNonEmptyStrings(groupIDs); len(uniqGroups) > 0 {
				// Receiver-only client-group host bindings are not migrated by inbound host adoption.
				for _, batch := range chunkStrings(uniqGroups, sqlInChunk) {
					var boundCount int64
					if err := tx.Model(&model.HostGroupClientGroup{}).
						Where("host_group_id IN ?", batch).
						Count(&boundCount).Error; err != nil {
						return err
					}
					if boundCount > 0 {
						result = denied("malformed_hosts")
						return nil
					}
				}
				var expanded []*model.Host
				if err := tx.Where("inbound_id = ? OR group_id IN ?", ib.Id, uniqGroups).
					Order("inbound_id asc, sort_order asc, id asc").
					Find(&expanded).Error; err != nil {
					return err
				}
				relevantHosts = expanded
			}
			allGroups := groupHosts(relevantHosts)
			adoptable := adoptableHostGroups(allGroups)
			adoptableSet := make(map[*entity.HostGroup]struct{}, len(adoptable))
			for _, g := range adoptable {
				adoptableSet[g] = struct{}{}
			}
			for _, g := range allGroups {
				if g == nil || !slices.Contains(g.InboundIds, ib.Id) {
					continue
				}
				if _, ok := adoptableSet[g]; !ok {
					result = denied("malformed_hosts")
					return nil
				}
			}
			var skipped int
			projectedHosts, skipped = adoptedHostRows(adoptable, ib.Id, 0, maxAdoptedHostRows)
			if skipped > 0 {
				result = denied("host_budget_exceeded")
				return nil
			}
			// Require exact lossless parity between target's persisted rows and the adoptable projection.
			normalizedRaw := make([]*model.Host, 0, len(targetHosts))
			for _, h := range targetHosts {
				if h == nil {
					continue
				}
				norm := *h
				if norm.GroupId == "" {
					norm.GroupId = "fallback_" + strconv.Itoa(h.Id)
				}
				snis := hostSniPool(norm.Sni, norm.Snis)
				norm.Sni = ""
				if len(snis) > 0 {
					norm.Sni = snis[0]
				}
				norm.Snis = snis
				norm.SniSharedRandom = norm.SniSharedRandom && len(snis) > 1
				norm.RandomCount = clampRandomCount(norm.RandomCount)
				normalizedRaw = append(normalizedRaw, &norm)
			}
			hostDigest = runtime.ComputeScopedImportHostProjectionDigest(projectedHosts)
			rawHostDigest := runtime.ComputeScopedImportHostProjectionDigest(normalizedRaw)
			if len(projectedHosts) != len(normalizedRaw) || hostDigest != rawHostDigest {
				result = denied("malformed_hosts")
				return nil
			}
		}

		proofClients := make([]runtime.ScopedImportProofClient, 0, len(normRows))
		digestClients := make([]runtime.ScopedImportProofDigestClient, 0, len(normRows))
		for _, rec := range normRows {
			st := statByEmail[rec.Email]
			proofClients = append(proofClients, runtime.ScopedImportProofClient{
				Email:     rec.Email,
				CreatedAt: rec.CreatedAt,
				SubID:     rec.SubID,
			})
			digestClients = append(digestClients, runtime.ScopedImportProofDigestClient{
				Email:        rec.Email,
				CreatedAt:    rec.CreatedAt,
				SubID:        rec.SubID,
				Enable:       st.Enable,
				Up:           st.Up,
				Down:         st.Down,
				Total:        st.Total,
				ExpiryTime:   st.ExpiryTime,
				Reset:        st.Reset,
				ResetDay:     st.ResetDay,
				ResetWeekday: st.ResetWeekday,
				ResetMax:     st.ResetMax,
				ResetCount:   st.ResetCount,
			})
		}

		digest := runtime.ComputeScopedInboundProofDigest(runtime.ScopedImportProofDigestInput{
			ReceiverGuid:          receiverGuid,
			InboundID:             ib.Id,
			Tag:                   ib.Tag,
			Enable:                ib.Enable,
			Listen:                ib.Listen,
			Port:                  ib.Port,
			Protocol:              string(ib.Protocol),
			Remark:                ib.Remark,
			Up:                    ib.Up,
			Down:                  ib.Down,
			Total:                 ib.Total,
			ExpiryTime:            ib.ExpiryTime,
			Settings:              ib.Settings,
			StreamSettings:        ib.StreamSettings,
			Sniffing:              ib.Sniffing,
			TrafficReset:          ib.TrafficReset,
			TrafficResetDay:       ib.TrafficResetDay,
			LastTrafficResetTime:  ib.LastTrafficResetTime,
			PreserveClientTraffic: ib.PreservesClientTraffic(),
			ShareAddrStrategy:     ib.ShareAddrStrategy,
			ShareAddr:             ib.ShareAddr,
			SubSortIndex:          ib.SubSortIndex,
			ExcludeFromSub:        ib.ExcludeFromSub,
			DisableFlow:           ib.DisableFlow,
			HostCount:             len(projectedHosts),
			HostDigest:            hostDigest,
			Clients:               digestClients,
		})
		result = &runtime.ScopedInboundImportProof{
			Eligible:         true,
			ReceiverGuid:     receiverGuid,
			InboundID:        ib.Id,
			Tag:              ib.Tag,
			SnapshotRevision: revState.revision,
			ClientCount:      len(proofClients),
			HostCount:        len(projectedHosts),
			MembershipDigest: digest,
			Clients:          proofClients,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if result != nil && result.Eligible && (database.ConnectionGeneration() != dbGen || (verifiedGuid != "" && s.panelGuid() != verifiedGuid)) {
		return denied("stale_snapshot"), nil
	}
	return result, nil
}
