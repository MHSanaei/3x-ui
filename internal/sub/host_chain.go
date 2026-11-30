package sub

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
)

const hostChainTagPrefix = "host-"

func hostChainTag(groupID string) string { return hostChainTagPrefix + groupID }

// hostChainRef returns the host group id a stream's sockopt.dialerProxy names; any other tag
// belongs to the subscriber's own config and is none of ours. A group id, unlike a row id,
// survives a master adopting a node's hosts.
func hostChainRef(stream map[string]any) (string, bool) {
	sockopt, _ := stream["sockopt"].(map[string]any)
	tag, _ := sockopt["dialerProxy"].(string)
	groupID, ok := strings.CutPrefix(tag, hostChainTagPrefix)
	return groupID, ok && groupID != ""
}

// resolveChainHop finds the usable row of a host group, its inbound, and the client's own
// account there. False means no usable hop: gone, disabled, or the client holds no account on it.
func (s *SubService) resolveChainHop(groupID string, client model.Client) (*model.Host, *model.Inbound, model.Client, bool) {
	db := database.GetDB()
	if db == nil {
		return nil, nil, model.Client{}, false
	}
	var rows []model.Host
	if err := db.Where("group_id = ? AND is_disabled = ?", groupID, false).
		Order("sort_order asc, id asc").Find(&rows).Error; err != nil {
		logger.Warning("SubService - resolveChainHop hosts:", err)
		return nil, nil, model.Client{}, false
	}
	for i := range rows {
		var inbound model.Inbound
		if err := db.First(&inbound, rows[i].InboundId).Error; err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				logger.Warning("SubService - resolveChainHop inbound:", err)
			}
			continue
		}
		if !inbound.Enable {
			continue
		}
		s.projectThroughFallbackMaster(&inbound)
		for _, account := range s.matchingClients(&inbound, client.SubID) {
			if strings.EqualFold(account.Email, client.Email) {
				return &rows[i], &inbound, account, true
			}
		}
	}
	return nil, nil, model.Client{}, false
}

// hostChainOutbounds renders the outbounds a host's dialerProxy dials through, each hop
// tagged host-<groupId>. ok=false drops the endpoint: a chain that cannot be built must not
// fall back to dialing the entry directly.
func (s *SubJsonService) hostChainOutbounds(subReq *SubService, stream map[string]any, client model.Client, host string) (hops []json_util.RawMessage, ok bool) {
	groupID, chained := hostChainRef(stream)
	if !chained {
		return nil, true
	}
	if slices.Contains(subReq.hostChain, groupID) {
		return nil, false
	}
	hopHost, hopInbound, hopClient, found := subReq.resolveChainHop(groupID, client)
	if !found {
		return nil, false
	}
	subReq.hostChain = append(subReq.hostChain, groupID)
	usageShown := maps.Clone(subReq.usageShown)
	defer func() {
		subReq.hostChain = subReq.hostChain[:len(subReq.hostChain)-1]
		subReq.usageShown = usageShown
	}()

	defaultDest := subReq.resolveInboundAddress(hopInbound)
	if defaultDest == "" {
		defaultDest = host
	}
	endpoints := subReq.hostEndpointMaps(hopHost, defaultDest, hopInbound.Port)
	injectExternalProxy(hopInbound, endpoints[:1])
	configs := s.getConfig(subReq, hopInbound, hopClient, host)
	if len(configs) == 0 {
		return nil, false
	}
	return s.hopOutbounds(configs[0], groupID)
}

// hopOutbounds takes a rendered config's own outbounds (its default outbounds trail them)
// and renames the first, the hop itself, to its host tag; later ones are the hop's own hops.
func (s *SubJsonService) hopOutbounds(config json_util.RawMessage, groupID string) ([]json_util.RawMessage, bool) {
	var parsed struct {
		Outbounds []json.RawMessage `json:"outbounds"`
	}
	if err := json.Unmarshal(config, &parsed); err != nil {
		return nil, false
	}
	own := len(parsed.Outbounds) - len(s.defaultOutbounds)
	if own < 1 {
		return nil, false
	}
	var hop map[string]json.RawMessage
	if err := json.Unmarshal(parsed.Outbounds[0], &hop); err != nil {
		return nil, false
	}
	tag, err := json.Marshal(hostChainTag(groupID))
	if err != nil {
		return nil, false
	}
	hop["tag"] = tag
	renamed, err := json.Marshal(hop)
	if err != nil {
		return nil, false
	}
	hops := []json_util.RawMessage{renamed}
	for _, outbound := range parsed.Outbounds[1:own] {
		hops = append(hops, json_util.RawMessage(outbound))
	}
	return hops, true
}
