package service

import (
	"sync"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
)

type SubLinkProvider interface {
	SubLinksForSubId(host, subId string) ([]string, error)
	HandImportSubLinksForSubId(host, subId string) ([]string, error)
	LinksForClient(host string, inbound *model.Inbound, email string) []string
	LinksForInbounds(host string, inbounds []*model.Inbound) []string
}

// ClientBatchLinkProvider lets LinkProvider render all links for one client
// across multiple inbounds with one host preload and primed client metadata.
type ClientBatchLinkProvider interface {
	LinksForClientInbounds(host string, inbounds []*model.Inbound, rec *model.ClientRecord, flowByInbound map[int]string) []string
}

// ClientTunnelConfig is one client .conf of a WireGuard or AmneziaWG inbound, for one
// device and one advertised address; Endpoint names the Host address, "" the inbound's own.
type ClientTunnelConfig struct {
	InboundId  int    `json:"inboundId" example:"7"`
	DeviceId   string `json:"deviceId" example:"primary"`
	DeviceName string `json:"deviceName" example:"Phone"`
	Enabled    bool   `json:"enabled" example:"true"`
	Endpoint   string `json:"endpoint" example:"edge.example.com:51820"`
	Text       string `json:"text"`
}

// ClientTunnelConfigProvider renders a client's WireGuard and AmneziaWG .conf files.
type ClientTunnelConfigProvider interface {
	TunnelConfigsForClient(host string, inbounds []*model.Inbound, email string) ([]ClientTunnelConfig, error)
}

var (
	subLinkProviderMu         sync.RWMutex
	registeredSubLinkProvider SubLinkProvider
)

func RegisterSubLinkProvider(p SubLinkProvider) {
	subLinkProviderMu.Lock()
	defer subLinkProviderMu.Unlock()
	registeredSubLinkProvider = p
}

// subLinkProvider guards the registry: startup writes it while link requests read it.
func subLinkProvider() SubLinkProvider {
	subLinkProviderMu.RLock()
	defer subLinkProviderMu.RUnlock()
	return registeredSubLinkProvider
}

func (s *InboundService) GetSubLinks(host, subId string) ([]string, error) {
	provider := subLinkProvider()
	if provider == nil {
		return nil, common.NewError("sub link provider not registered")
	}
	return provider.SubLinksForSubId(host, subId)
}

// GetHandImportSubLinks lists the MTProto, WireGuard and AmneziaWG configs of a subscription.
func (s *InboundService) GetHandImportSubLinks(host, subId string) ([]string, error) {
	provider := subLinkProvider()
	if provider == nil {
		return nil, common.NewError("sub link provider not registered")
	}
	return provider.HandImportSubLinksForSubId(host, subId)
}

func (s *InboundService) GetAllInboundLinks(host string, userId int) ([]string, error) {
	provider := subLinkProvider()
	if provider == nil {
		return nil, common.NewError("sub link provider not registered")
	}
	inbounds, err := s.GetInbounds(userId)
	if err != nil {
		return nil, err
	}
	return provider.LinksForInbounds(host, inbounds), nil
}

// GetInboundLinks renders one of the user's inbounds the way GetAllInboundLinks renders them all.
func (s *InboundService) GetInboundLinks(host string, userId, inboundId int) ([]string, error) {
	provider := subLinkProvider()
	if provider == nil {
		return nil, common.NewError("sub link provider not registered")
	}
	db := database.GetDB()
	inbound := &model.Inbound{}
	if err := db.Where("user_id = ?", userId).First(inbound, inboundId).Error; err != nil {
		return nil, err
	}
	inbounds := []*model.Inbound{inbound}
	if err := attachClientStats(db, inbounds); err != nil {
		return nil, err
	}
	return provider.LinksForInbounds(host, inbounds), nil
}

// GetClientTunnelConfigs renders the .conf files of every WireGuard and AmneziaWG inbound the client is on.
func (s *InboundService) GetClientTunnelConfigs(host string, email string) ([]ClientTunnelConfig, error) {
	if email == "" {
		return nil, common.NewError("client email is required")
	}
	provider, ok := subLinkProvider().(ClientTunnelConfigProvider)
	if !ok {
		return nil, common.NewError("tunnel config provider not registered")
	}
	if _, err := s.clientService.GetRecordByEmail(nil, email); err != nil {
		return nil, err
	}
	var inbounds []*model.Inbound
	if err := database.GetDB().Model(&model.Inbound{}).
		Joins("JOIN client_inbounds ON client_inbounds.inbound_id = inbounds.id").
		Joins("JOIN clients ON clients.id = client_inbounds.client_id").
		Where("clients.email = ? AND inbounds.protocol IN ?", email, []model.Protocol{model.WireGuard, model.AmneziaWG}).
		Order("inbounds.id ASC").Find(&inbounds).Error; err != nil {
		return nil, err
	}
	if len(inbounds) == 0 {
		return []ClientTunnelConfig{}, nil
	}
	configs, err := provider.TunnelConfigsForClient(host, inbounds, email)
	if err != nil {
		return nil, err
	}
	if configs == nil {
		configs = []ClientTunnelConfig{}
	}
	return configs, nil
}

func (s *InboundService) GetAllClientLinks(host string, email string) ([]string, error) {
	if email == "" {
		return nil, common.NewError("client email is required")
	}
	provider := subLinkProvider()
	if provider == nil {
		return nil, common.NewError("sub link provider not registered")
	}
	rec, err := s.clientService.GetRecordByEmail(nil, email)
	if err != nil {
		return nil, err
	}
	var linkRows []struct {
		InboundId    int
		FlowOverride string
	}
	if err := database.GetDB().Table("client_inbounds").
		Select("inbound_id, flow_override").
		Where("client_id = ?", rec.Id).
		Order("inbound_id ASC").
		Scan(&linkRows).Error; err != nil {
		return nil, err
	}
	if len(linkRows) == 0 {
		return nil, nil
	}
	inboundIds := make([]int, len(linkRows))
	flowByInbound := make(map[int]string, len(linkRows))
	for i, row := range linkRows {
		inboundIds[i] = row.InboundId
		if row.FlowOverride != "" {
			flowByInbound[row.InboundId] = row.FlowOverride
		}
	}

	batchProvider, canBatch := provider.(ClientBatchLinkProvider)
	if !canBatch {
		fullByID, getErr := s.GetInboundsByIDs(inboundIds)
		if getErr != nil {
			return nil, getErr
		}
		var links []string
		for _, ibId := range inboundIds {
			inbound := fullByID[ibId]
			if inbound == nil {
				return nil, common.NewErrorf("inbound %d not found", ibId)
			}
			links = append(links, provider.LinksForClient(host, inbound, email)...)
		}
		return links, nil
	}

	metas, metaErrs := s.GetInboundMetaBatch(inboundIds)
	for _, ibId := range inboundIds {
		if mErr := metaErrs[ibId]; mErr != nil {
			return nil, mErr
		}
	}

	// WireGuard/AmneziaWG need peer keys and TUIC reads embedded client eligibility/credentials.
	var fullSettingsIDs []int
	for _, ibId := range inboundIds {
		m := metas[ibId]
		if m != nil && (m.Protocol == model.WireGuard || m.Protocol == model.AmneziaWG || m.Protocol == model.TUIC) {
			fullSettingsIDs = append(fullSettingsIDs, ibId)
		}
	}
	var fullInbounds map[int]*model.Inbound
	if len(fullSettingsIDs) > 0 {
		var fErr error
		fullInbounds, fErr = s.GetInboundsByIDs(fullSettingsIDs)
		if fErr != nil {
			return nil, fErr
		}
	}

	inbounds := make([]*model.Inbound, 0, len(inboundIds))
	for _, ibId := range inboundIds {
		if fullIb := fullInbounds[ibId]; fullIb != nil {
			inbounds = append(inbounds, fullIb)
			continue
		}
		inbounds = append(inbounds, metas[ibId].ToInboundShell())
	}

	return batchProvider.LinksForClientInbounds(host, inbounds, rec, flowByInbound), nil
}
