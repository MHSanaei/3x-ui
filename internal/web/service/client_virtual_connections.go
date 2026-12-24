package service

import (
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
		server := virtualtunnel.ResolveServerAddress(&inbounds[i], requestHost)
		connection, connErr := virtualtunnel.ConnectionFor(&inbounds[i], *record.ToClient(), server)
		if connErr != nil {
			return nil, connErr
		}
		connections = append(connections, connection)
	}
	return connections, nil
}
