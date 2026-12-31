package sub

import (
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/virtualtunnel"
)

// virtualSubscriptionClients returns every client attached to an enabled virtual inbound for usage accounting.
func (s *SubService) virtualSubscriptionClients(subId string) ([]string, bool, error) {
	if strings.TrimSpace(subId) == "" {
		return nil, false, nil
	}
	rows := []struct {
		Email  string
		Enable bool
	}{}
	err := database.GetDB().Table("clients").
		Select("DISTINCT clients.email AS email, clients.enable AS enable").
		Joins("JOIN client_inbounds ON client_inbounds.client_id = clients.id").
		Joins("JOIN inbounds ON inbounds.id = client_inbounds.inbound_id").
		Where("clients.sub_id = ? AND inbounds.enable = ? AND inbounds.exclude_from_sub = ? AND inbounds.protocol IN ?", subId, true, false, virtualtunnel.Protocols).
		Order("clients.email ASC").
		Find(&rows).Error
	if err != nil {
		return nil, false, err
	}
	emails := make([]string, 0, len(rows))
	enabled := false
	for _, row := range rows {
		if row.Email != "" {
			emails = append(emails, row.Email)
		}
		if row.Enable {
			enabled = true
		}
	}
	return emails, enabled, nil
}

// virtualConnections builds the subscription page's VPN tab for enabled clients and inbounds.
func (s *SubService) virtualConnections(subId string) ([]virtualtunnel.ClientConnection, error) {
	if strings.TrimSpace(subId) == "" {
		return []virtualtunnel.ClientConnection{}, nil
	}
	clients := []model.ClientRecord{}
	err := database.GetDB().Where("sub_id = ? AND enable = ?", subId, true).Order("id ASC").Find(&clients).Error
	if err != nil {
		return nil, err
	}
	connections := []virtualtunnel.ClientConnection{}
	for i := range clients {
		inbounds := []model.Inbound{}
		err := database.GetDB().Table("inbounds").
			Select("inbounds.*").
			Joins("JOIN client_inbounds ON client_inbounds.inbound_id = inbounds.id").
			Where("client_inbounds.client_id = ? AND inbounds.enable = ? AND inbounds.exclude_from_sub = ? AND inbounds.protocol IN ?", clients[i].Id, true, false, virtualtunnel.Protocols).
			Order("inbounds.id ASC").
			Find(&inbounds).Error
		if err != nil {
			return nil, err
		}
		for j := range inbounds {
			ib := inbounds[j]
			// Other inbounds resolve a Host address before the inbound's own, so
			// OpenVPN does the same: host, then inbound, then the server address.
			server := virtualtunnel.ResolveServerAddress(&ib, "")
			port := ib.Port
			for _, h := range s.hostsForInbound(&ib) {
				if h.IsDisabled {
					continue
				}
				if addr := strings.TrimSpace(h.Address); addr != "" {
					server = addr
					if h.Port > 0 {
						port = h.Port
					}
					break
				}
			}
			if server == "" {
				server = s.resolveInboundAddress(&ib)
			}
			target := ib
			target.Port = port
			connection, connErr := virtualtunnel.ConnectionFor(&target, *clients[i].ToClient(), server)
			if connErr != nil {
				logger.Warningf("subscription: virtual inbound %d connection details: %v", inbounds[j].Id, connErr)
				continue
			}
			connections = append(connections, connection)
		}
	}
	return connections, nil
}
