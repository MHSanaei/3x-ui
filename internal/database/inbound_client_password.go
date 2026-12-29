package database

import (
	"encoding/json"
	"log"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
)

type inboundClientPassword struct {
	ClientID int
	Email    string
	// Shared is the client's one password, Own what the membership has.
	Shared, Own string
}

// fillInboundClientPasswords gives each membership the password its inbound serves the client with. Older builds
// change that password without telling the membership, so this runs at every start.
func fillInboundClientPasswords(db *gorm.DB) error {
	var inbounds []model.Inbound
	if err := db.Select("id", "tag", "node_id", "protocol", "settings").
		Where("protocol IN ?", []model.Protocol{model.Trojan, model.Shadowsocks, model.TUIC, model.MASQUE}).
		Order("id").Find(&inbounds).Error; err != nil {
		return err
	}
	for i := range inbounds {
		if err := db.Transaction(func(tx *gorm.DB) error { return fillPasswordsOf(tx, &inbounds[i]) }); err != nil {
			return err
		}
	}
	return nil
}

func fillPasswordsOf(tx *gorm.DB, inbound *model.Inbound) error {
	var settings map[string]any
	if json.Unmarshal([]byte(inbound.Settings), &settings) != nil {
		return nil
	}
	entries, _ := settings["clients"].([]any)
	if len(entries) == 0 {
		return nil
	}
	var rows []inboundClientPassword
	if err := tx.Table("client_inbounds").
		Select("client_inbounds.client_id, clients.email, clients.password AS shared, client_inbounds.password AS own").
		Joins("JOIN clients ON clients.id = client_inbounds.client_id").
		Where("client_inbounds.inbound_id = ?", inbound.Id).Scan(&rows).Error; err != nil {
		return err
	}
	members := make(map[string]inboundClientPassword, len(rows))
	for _, row := range rows {
		members[row.Email] = row
	}

	// The core was given the shared password at every start and TUIC the entry's, whatever the other one said.
	servesShared := inbound.NodeID == nil && inbound.Protocol != model.TUIC
	method, _ := settings["method"].(string)
	var asShared []int
	healed := 0
	for _, raw := range entries {
		entry, _ := raw.(map[string]any)
		email, _ := entry["email"].(string)
		password, _ := entry["password"].(string)
		member, ok := members[strings.TrimSpace(email)]
		if !ok || member.Own == password && password != "" {
			continue
		}
		if member.Own == "" && servesShared && password != member.Shared && member.Shared != "" &&
			(inbound.Protocol != model.Shadowsocks || xray.Shadowsocks2022KeyBytes(method) == 0 || xray.ValidShadowsocks2022Key(method, member.Shared)) {
			password, entry["password"] = member.Shared, member.Shared
			healed++
		}
		if password == member.Shared {
			asShared = append(asShared, member.ClientID)
			continue
		}
		if err := tx.Model(&model.ClientInbound{}).Where("inbound_id = ? AND client_id = ?", inbound.Id, member.ClientID).
			UpdateColumn("password", password).Error; err != nil {
			return err
		}
	}
	for start := 0; start < len(asShared); start += 400 {
		if err := tx.Model(&model.ClientInbound{}).
			Where("inbound_id = ? AND client_id IN ?", inbound.Id, asShared[start:min(start+400, len(asShared))]).
			UpdateColumn("password", tx.Model(&model.ClientRecord{}).Select("password").Where("clients.id = client_inbounds.client_id")).Error; err != nil {
			return err
		}
	}
	if healed == 0 {
		return nil
	}
	rewritten, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	log.Printf("Inbound %q: %d client(s) keep the password the core has served them with", inbound.Tag, healed)
	return tx.Model(&model.Inbound{}).Where("id = ?", inbound.Id).UpdateColumn("settings", string(rewritten)).Error
}
