package service

import (
	"maps"
	"slices"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"

	"gorm.io/gorm"
)

// rosterCredential is what a renamed client keeps: the protocol's own secret.
func rosterCredential(protocol model.Protocol, c model.Client) string {
	switch protocol {
	case model.Trojan, model.Shadowsocks, model.MASQUE:
		return c.Password
	case model.Hysteria:
		return c.Auth
	case model.WireGuard, model.AmneziaWG:
		return c.PublicKey
	case model.MTProto:
		return c.Secret
	default:
		return c.ID
	}
}

// keepUnremovedClients adds back to a master's scoped push the stored clients of
// other owners that it neither lists nor removed, and names them as retained.
func (s *InboundService) keepUnremovedClients(tx *gorm.DB, inbound, stored *model.Inbound, fields map[string]any,
	storedClients, pushed []model.Client,
) ([]model.Client, map[string]struct{}, error) {
	listed := make(map[string]struct{}, len(pushed)+len(inbound.RemovedClients))
	credentials := make(map[string]struct{}, len(pushed))
	for _, c := range pushed {
		listed[strings.TrimSpace(c.Email)] = struct{}{}
		credentials[rosterCredential(inbound.Protocol, c)] = struct{}{}
	}
	for _, email := range inbound.RemovedClients {
		listed[email] = struct{}{}
	}
	delete(credentials, "")
	retained := make(map[string]struct{})
	for _, c := range storedClients {
		email := strings.TrimSpace(c.Email)
		if _, ok := listed[email]; ok || email == "" {
			continue
		}
		if _, renamed := credentials[rosterCredential(inbound.Protocol, c)]; !renamed {
			retained[email] = struct{}{}
		}
	}
	if len(retained) == 0 {
		return pushed, nil, nil
	}

	if guid := strings.TrimSpace(s.MasterGuid); guid != "" {
		for _, batch := range chunkStrings(slices.Collect(maps.Keys(retained)), sqlInChunk) {
			var own []string
			if err := tx.Model(&model.ClientRecord{}).Where("email IN ? AND replica_owner_guid = ?", batch, guid).
				Pluck("email", &own).Error; err != nil {
				return nil, nil, err
			}
			for _, email := range own {
				delete(retained, email)
			}
		}
	}
	if len(retained) == 0 {
		return pushed, nil, nil
	}

	storedFields, _ := settingsObject(stored.Settings)
	storedEntries, _ := storedFields["clients"].([]any)
	kept := make([]any, 0, len(retained))
	added := make(map[string]struct{}, len(retained))
	for _, entry := range storedEntries {
		_, email := clientEntryEmail(entry)
		email = strings.TrimSpace(email)
		if _, ok := retained[email]; !ok {
			continue
		}
		if _, dup := added[email]; !dup {
			added[email] = struct{}{}
			kept = append(kept, entry)
		}
	}
	// The push's own clients were fitted to its method and flow setting before this.
	method, _ := fields["method"].(string)
	regenerateMismatchedShadowsocksKeys(method, kept)
	if inbound.DisableFlow {
		clearClientFlows(kept)
	}
	entries, _ := fields["clients"].([]any)
	fields["clients"] = append(slices.Clip(entries), kept...)
	settings, err := encodeSettings(fields)
	if err != nil {
		return nil, nil, err
	}
	inbound.Settings = settings
	merged, err := ParseInboundSettingsClients(settings)
	return merged, retained, err
}
