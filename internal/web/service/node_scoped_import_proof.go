package service

import (
	"context"
	"crypto/subtle"
	"errors"
	"strings"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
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

func scopedImportClientCredential(protocol model.Protocol, c model.Client) string {
	switch protocol {
	case model.VLESS, model.VMESS:
		return strings.TrimSpace(c.ID)
	case model.Trojan, model.Shadowsocks:
		return strings.TrimSpace(c.Password)
	default:
		return ""
	}
}

func scopedImportRecordCredential(protocol model.Protocol, rec model.ClientRecord) string {
	switch protocol {
	case model.VLESS, model.VMESS:
		return strings.TrimSpace(rec.UUID)
	case model.Trojan, model.Shadowsocks:
		return strings.TrimSpace(rec.Password)
	default:
		return ""
	}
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
			cred := scopedImportClientCredential(ib.Protocol, sc)
			if cred == "" {
				result = denied("malformed_settings")
				return nil
			}
			if _, dup := seenCreds[cred]; dup {
				result = denied("shared_credential")
				return nil
			}
			seenCreds[cred] = struct{}{}
			creds = append(creds, cred)
			if sub := strings.TrimSpace(sc.SubID); sub != "" {
				if _, dup := seenSubIDs[sub]; dup {
					result = denied("shared_sub_id")
					return nil
				}
				seenSubIDs[sub] = struct{}{}
				subIDs = append(subIDs, sub)
			}
			byExactEmail[sc.Email] = sc
			byLowerEmail[lower] = struct{}{}
			emails = append(emails, sc.Email)
		}

		// Verify 1-to-1 normalized membership parity and strict local/import provenance.
		var normRows []model.ClientRecord
		if err := tx.Table("client_inbounds ci").
			Select("c.id, c.email, c.uuid, c.password, c.auth, c.secret, c.sub_id, c.created_at, c.replica_owner_guid, c.replica_provenance").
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
			if scopedImportRecordCredential(ib.Protocol, rec) != scopedImportClientCredential(ib.Protocol, sc) ||
				strings.TrimSpace(rec.SubID) != strings.TrimSpace(sc.SubID) {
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
			for _, other := range others {
				if other.Settings == "" {
					continue
				}
				otherClients, parseErr := ParseInboundSettingsClients(other.Settings)
				if parseErr != nil {
					// If another inbound's Settings cannot be parsed, check raw string conservatively.
					lowerRaw := strings.ToLower(other.Settings)
					for lower := range byLowerEmail {
						if strings.Contains(lowerRaw, lower) {
							result = denied("sibling_membership")
							return nil
						}
					}
					continue
				}
				for _, oc := range otherClients {
					if _, hit := byLowerEmail[strings.ToLower(strings.TrimSpace(oc.Email))]; hit {
						result = denied("sibling_membership")
						return nil
					}
					if sub := strings.TrimSpace(oc.SubID); sub != "" {
						if _, hit := seenSubIDs[sub]; hit {
							result = denied("shared_sub_id")
							return nil
						}
					}
					if c := scopedImportClientCredential(other.Protocol, oc); c != "" {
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
			credCol := "uuid"
			if ib.Protocol == model.Trojan || ib.Protocol == model.Shadowsocks {
				credCol = "password"
			}
			for _, batch := range chunkStrings(creds, sqlInChunk) {
				var ids []int
				if err := tx.Model(&model.ClientRecord{}).
					Where(credCol+" IN ?", batch).
					Pluck("id", &ids).Error; err != nil {
					return err
				}
				if hasForeignClientID(ids) {
					result = denied("shared_credential")
					return nil
				}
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

		var hostCount int64
		if err := tx.Model(&model.Host{}).Where("inbound_id = ?", ib.Id).Count(&hostCount).Error; err != nil {
			return err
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
			HostCount:             int(hostCount),
			Clients:               digestClients,
		})
		result = &runtime.ScopedInboundImportProof{
			Eligible:         true,
			ReceiverGuid:     receiverGuid,
			InboundID:        ib.Id,
			Tag:              ib.Tag,
			SnapshotRevision: revState.revision,
			ClientCount:      len(proofClients),
			HostCount:        int(hostCount),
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
