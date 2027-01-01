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
	LinksForClientInbounds(host string, inbounds []*model.Inbound, rec *model.ClientRecord, memberships map[int]model.ClientInbound) []string
}

// TunnelEndpoint is one address of a tunnel config the panel builds for a client, with what its host
// overrides there.
type TunnelEndpoint struct {
	Dest          string   `json:"dest" example:"edge.example.com"`
	Port          int      `json:"port" example:"443"`
	Remark        string   `json:"remark,omitempty"`
	Sni           string   `json:"sni,omitempty"`
	KeepSniBlank  bool     `json:"keepSniBlank,omitempty"`
	Alpn          []string `json:"alpn,omitempty"`
	AllowInsecure bool     `json:"allowInsecure,omitempty"`
	FinalMask     string   `json:"finalMask,omitempty"`
}

// TunnelEndpointProvider lists the hosts the subscription of a client uses on each tunnel inbound: none
// for an inbound closed to it, no entry for one that has no hosts.
type TunnelEndpointProvider interface {
	TunnelEndpointsForClient(host string, inbounds []*model.Inbound, rec *model.ClientRecord) (map[int][]TunnelEndpoint, error)
}

// PeerEndpointProvider prepares one tunnel inbound and lists, by email, the hosts that the rules of its
// clients choose there. A client without such a rule has no entry: it uses the hosts of the inbound.
type PeerEndpointProvider interface {
	RuledPeerEndpoints(host string, inbound *model.Inbound) func(clients []model.Client) (map[string][]TunnelEndpoint, error)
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

// GetClientTunnelEndpoints returns the hosts of the client on the WireGuard, AmneziaWG and TUIC inbounds
// among inboundIds, keyed by inbound.
func (s *InboundService) GetClientTunnelEndpoints(host string, rec *model.ClientRecord, inboundIds []int) (map[int][]TunnelEndpoint, error) {
	provider, ok := subLinkProvider().(TunnelEndpointProvider)
	if !ok {
		return nil, nil
	}
	metas, errs := s.GetInboundMetaBatch(inboundIds)
	var tunnels []*model.Inbound
	for _, id := range inboundIds {
		if err := errs[id]; err != nil {
			return nil, err
		}
		meta := metas[id]
		if meta == nil {
			continue
		}
		switch meta.Protocol {
		case model.WireGuard, model.AmneziaWG, model.TUIC:
			tunnels = append(tunnels, meta.ToInboundShell())
		}
	}
	if len(tunnels) == 0 {
		return nil, nil
	}
	return provider.TunnelEndpointsForClient(host, tunnels, rec)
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
	var linkRows []model.ClientInbound
	if err := database.GetDB().
		Select("inbound_id", "flow_override", "password").
		Where("client_id = ?", rec.Id).
		Order("inbound_id ASC").
		Find(&linkRows).Error; err != nil {
		return nil, err
	}
	if len(linkRows) == 0 {
		return nil, nil
	}
	inboundIds := make([]int, len(linkRows))
	memberships := make(map[int]model.ClientInbound, len(linkRows))
	for i, row := range linkRows {
		inboundIds[i] = row.InboundId
		memberships[row.InboundId] = row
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

	return batchProvider.LinksForClientInbounds(host, inbounds, rec, memberships), nil
}
