package service

import (
	"errors"
	"strings"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
)

var ErrInboundDeleteFence = errors.New("inbound remark deferred: receiver scope is ambiguous or contains a pending client")

// ReconcileInboundRemark checks both stored forms of membership in the same
// writer turn as the remark update. It never rebuilds an inbound's runtime.
func (s *InboundService) ReconcileInboundRemark(userID, id int, tag, remark string, emails []string) error {
	if len(emails) == 0 || len(emails) > wirecodec.MaxDeleteFenceEmails || tag == "" {
		return ErrInboundDeleteFence
	}
	protected := make(map[string]bool, len(emails))
	for _, email := range emails {
		email = strings.ToLower(strings.TrimSpace(email))
		if email == "" {
			return ErrInboundDeleteFence
		}
		protected[email] = true
	}
	changed := false
	return runSerializedTxThen(func(tx *gorm.DB) error {
		var inbound model.Inbound
		if err := tx.Select("id", "settings", "remark").Where("id = ? AND user_id = ? AND tag = ? AND node_id IS NULL AND protocol <> ?", id, userID, tag, model.Tsubasa).Take(&inbound).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrInboundDeleteFence
			}
			return err
		}
		if inbound.Remark == remark {
			return nil
		}
		if err := inboundmove.CheckInboundFence(tx.Statement.Context, tx, inbound.Id); err != nil {
			return err
		}
		clients, err := ParseInboundSettingsClients(inbound.Settings)
		if err != nil {
			return ErrInboundDeleteFence
		}
		for _, client := range clients {
			if protected[strings.ToLower(strings.TrimSpace(client.Email))] {
				return ErrInboundDeleteFence
			}
		}
		folded := make([]string, 0, len(protected))
		for email := range protected {
			folded = append(folded, email)
		}
		var blocked bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM client_inbounds
			JOIN clients ON clients.id = client_inbounds.client_id
			WHERE client_inbounds.inbound_id = ? AND LOWER(TRIM(clients.email)) IN ?)`, id, folded).Scan(&blocked).Error; err != nil {
			return err
		}
		if blocked {
			return ErrInboundDeleteFence
		}
		changed = true
		return tx.Model(&inbound).UpdateColumn("remark", remark).Error
	}, func() {
		if changed {
			InvalidateSubData()
		}
	})
}
