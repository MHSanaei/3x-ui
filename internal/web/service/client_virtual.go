package service

import (
	"errors"
	"fmt"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/virtualtunnel"
)

// allVirtualTunnelInbounds reports whether every requested id is a local VPN inbound.
func allVirtualTunnelInbounds(ids []int) bool {
	if len(ids) == 0 {
		return false
	}
	var rows []model.Inbound
	if err := database.GetDB().Select("id", "protocol").Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return false
	}
	if len(rows) != len(uniqueInts(ids)) {
		return false
	}
	for i := range rows {
		if !virtualtunnel.IsVirtualInboundProtocol(rows[i].Protocol) {
			return false
		}
	}
	return true
}

// createVirtualInboundClients adds client rows and links for VPN inbounds without touching the
// Xray settings JSON: these daemons read their credentials from the clients table instead.
func (s *ClientService) createVirtualInboundClients(client model.Client, payload *ClientCreatePayload, now int64, limitHwid int) (bool, error) {
	deltas := make([]inboundClientDelta, 0, len(payload.InboundIds))
	for _, ibID := range payload.InboundIds {
		inbound := &model.Inbound{}
		if err := database.GetDB().Select("id", "protocol", "settings").First(inbound, ibID).Error; err != nil {
			return false, err
		}
		if !virtualtunnel.IsVirtualInboundProtocol(inbound.Protocol) {
			return false, errors.New("mixed virtual and Xray inbounds in one client are not supported")
		}
		forInbound := client
		if err := s.fillProtocolDefaults(&forInbound, inbound); err != nil {
			return false, fmt.Errorf("inbound %d: %w", ibID, err)
		}
		propagateMintedCredentials(&client, forInbound)
		if err := validateClientRequiredCredentials(inbound.Protocol, forInbound); err != nil {
			return false, fmt.Errorf("inbound %d: %w", ibID, err)
		}
		deltas = append(deltas, inboundClientDelta{
			inboundId: ibID,
			protocol:  inbound.Protocol,
			hasMeta:   true,
			changed:   []model.Client{forInbound},
		})
	}
	if err := runSerializedTx(func(tx *gorm.DB) error {
		if err := s.syncInboundDeltas(tx, deltas, false, nil); err != nil {
			return err
		}
		for _, ibID := range payload.InboundIds {
			if err := (&InboundService{}).AddClientStat(tx, ibID, &client); err != nil {
				return err
			}
		}
		if limitHwid > 0 {
			if err := s.setClientLimitHwidByEmailTx(tx, client.Email, limitHwid); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return false, err
	}
	for _, ibID := range payload.InboundIds {
		if err := virtualtunnel.RefreshInbound(ibID); err != nil {
			return false, errors.Join(err, fmt.Errorf("client saved but inbound %d did not reload: %w", ibID, err))
		}
	}
	return false, nil
}

// RefreshInboundClients reloads the daemon configuration for every enabled virtual tunnel.
func (s *ClientService) RefreshVirtualInbounds(ids []int) error {
	var errs []error
	for _, id := range ids {
		if err := virtualtunnel.RefreshInbound(id); err != nil {
			errs = append(errs, fmt.Errorf("inbound %d: %w", id, err))
		}
	}
	return errors.Join(errs...)
}
