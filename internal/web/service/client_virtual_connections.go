package service

import (
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/virtualtunnel"
)

// VirtualConnections returns the connection details for every virtual inbound attached to one client.
func (s *ClientService) VirtualConnections(email, requestHost string) ([]virtualtunnel.ClientConnection, error) {
	record, err := s.GetRecordByEmail(nil, email)
	if err != nil {
		return nil, err
	}
	inbounds := []model.Inbound{}
	err = database.GetDB().Table("inbounds").
		Select("inbounds.*").
		Joins("JOIN client_inbounds ON client_inbounds.inbound_id = inbounds.id").
		Where("client_inbounds.client_id = ? AND inbounds.protocol IN ?", record.Id, virtualtunnel.Protocols).
		Order("inbounds.id ASC").
		Find(&inbounds).Error
	if err != nil {
		return nil, err
	}
	connections := make([]virtualtunnel.ClientConnection, 0, len(inbounds))
	for i := range inbounds {
		ib := inbounds[i]
		// Host first, then the inbound's own address, then the request host —
		// the same order every other inbound uses to pick its endpoint.
		server := virtualtunnel.ResolveServerAddress(&ib, "")
		port := ib.Port
		var hosts []model.Host
		if err := database.GetDB().
			Where("inbound_id = ? AND is_disabled = ?", ib.Id, false).
			Order("sort_order asc, id asc").
			Find(&hosts).Error; err != nil {
			return nil, err
		}
		for _, h := range hosts {
			if addr := strings.TrimSpace(h.Address); addr != "" {
				server = addr
				if h.Port > 0 {
					port = h.Port
				}
				break
			}
		}
		if server == "" {
			server = strings.TrimSpace(requestHost)
		}
		target := ib
		target.Port = port
		connection, connErr := virtualtunnel.ConnectionFor(&target, *record.ToClient(), server)
		if connErr != nil {
			return nil, connErr
		}
		connections = append(connections, connection)
	}
	return connections, nil
}
