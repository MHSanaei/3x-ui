package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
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
		if err := tx.Select("id", "settings", "remark").Where("id = ? AND user_id = ? AND tag = ? AND node_id IS NULL", id, userID, tag).Take(&inbound).Error; err != nil {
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

// Reconciliation during a pending delete can repair independent remarks.
// Full inbound payloads and sweeps remain deferred until deletion is proved.
func (s *InboundService) reconcilePendingInboundRemarks(ctx context.Context, rt *runtime.Remote, n *model.Node, fences nodeMoveFences) error {
	db := database.GetDB().WithContext(ctx)
	var emails []string
	if err := db.Model(&model.NodePendingClientDelete{}).Where("node_id = ?", n.Id).
		Limit(wirecodec.MaxDeleteFenceEmails+1).Pluck("email", &emails).Error; err != nil {
		return err
	}
	if len(emails) == 0 || len(emails) > wirecodec.MaxDeleteFenceEmails {
		logger.Debugf("node_id=%d scoped remark repair deferred: pending scope unavailable or too large", n.Id)
		return nil
	}
	supported, err := rt.SupportsScopedInboundRemark(ctx)
	if err != nil {
		return err
	}
	if !supported {
		logger.Debugf("node_id=%d scoped remark repair deferred: receiver upgrade required", n.Id)
		return nil
	}
	options, err := rt.ListInboundOptions(ctx)
	if err != nil {
		return err
	}
	var desired []model.Inbound
	if err := db.Select("id", "tag", "remark", "origin_node_guid", "port", "protocol", "listen").Where("node_id = ?", n.Id).Find(&desired).Error; err != nil {
		return err
	}
	unmanaged := unmanagedTagPredicate(n)
	prefix := nodeTagPrefix(&n.Id)
	var errs []error
	for _, inbound := range desired {
		if unmanaged(inbound.Tag) || fences.protectsInbound(&inbound) {
			continue
		}
		matches := make([]runtime.RemoteInboundOption, 0, 1)
		for _, opt := range options {
			if strings.TrimPrefix(opt.Tag, prefix) == strings.TrimPrefix(inbound.Tag, prefix) {
				matches = append(matches, opt)
			}
		}
		if len(matches) == 0 && n.Guid != "" && inbound.OriginNodeGuid == n.Guid {
			for _, opt := range options {
				if opt.Port == inbound.Port && opt.Protocol == inbound.Protocol && strings.TrimSpace(opt.Listen) == strings.TrimSpace(inbound.Listen) {
					matches = append(matches, opt)
				}
			}
		}
		if len(matches) != 1 || fences.protectsRemote(matches[0]) || matches[0].Remark == inbound.Remark {
			continue
		}
		if err := rt.ReconcileInboundRemark(ctx, matches[0], inbound.Remark, emails); err != nil {
			errs = append(errs, fmt.Errorf("reconcile inbound remark %q: %w", inbound.Tag, err))
		}
	}
	return errors.Join(errs...)
}
