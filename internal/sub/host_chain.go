package sub

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
)

const hostChainTagPrefix = "host-"

func hostChainTag(hostID int) string { return hostChainTagPrefix + strconv.Itoa(hostID) }

// hostChainRef returns the host id a stream's sockopt.dialerProxy names; any other tag
// belongs to the subscriber's own config and is none of ours.
func hostChainRef(stream map[string]any) (int, bool) {
	sockopt, _ := stream["sockopt"].(map[string]any)
	tag, _ := sockopt["dialerProxy"].(string)
	digits, ok := strings.CutPrefix(tag, hostChainTagPrefix)
	if !ok {
		return 0, false
	}
	id, err := strconv.Atoi(digits)
	if err != nil || id <= 0 || hostChainTag(id) != tag {
		return 0, false
	}
	return id, true
}

// resolveChainHop finds the host a dialerProxy points at, its inbound, and the client's own
// account there. False means no usable hop: gone, disabled, or the client holds no account on it.
func (s *SubService) resolveChainHop(hostID int, client model.Client) (*model.Host, *model.Inbound, model.Client, bool) {
	db := database.GetDB()
	if db == nil {
		return nil, nil, model.Client{}, false
	}
	var hop model.Host
	if err := db.First(&hop, hostID).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			logger.Warning("SubService - resolveChainHop host:", err)
		}
		return nil, nil, model.Client{}, false
	}
	if hop.IsDisabled {
		return nil, nil, model.Client{}, false
	}
	var inbound model.Inbound
	if err := db.First(&inbound, hop.InboundId).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			logger.Warning("SubService - resolveChainHop inbound:", err)
		}
		return nil, nil, model.Client{}, false
	}
	if !inbound.Enable {
		return nil, nil, model.Client{}, false
	}
	s.projectThroughFallbackMaster(&inbound)
	for _, account := range s.matchingClients(&inbound, client.SubID) {
		if strings.EqualFold(account.Email, client.Email) {
			return &hop, &inbound, account, true
		}
	}
	return nil, nil, model.Client{}, false
}

// hostChainOutbounds renders the outbounds a host's dialerProxy dials through, each hop
// tagged host-<id>. ok=false drops the endpoint: a chain that cannot be built must not
// fall back to dialing the entry directly.
func (s *SubJsonService) hostChainOutbounds(subReq *SubService, stream map[string]any, client model.Client, host string) (hops []json_util.RawMessage, ok bool) {
	hostID, chained := hostChainRef(stream)
	if !chained {
		return nil, true
	}
	if slices.Contains(subReq.hostChain, hostID) {
		return nil, false
	}
	hopHost, hopInbound, hopClient, found := subReq.resolveChainHop(hostID, client)
	if !found {
		return nil, false
	}
	subReq.hostChain = append(subReq.hostChain, hostID)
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
	return s.hopOutbounds(configs[0], hostID)
}

// hopOutbounds takes a rendered config's own outbounds (its default outbounds trail them)
// and renames the first, the hop itself, to its host tag; later ones are the hop's own hops.
func (s *SubJsonService) hopOutbounds(config json_util.RawMessage, hostID int) ([]json_util.RawMessage, bool) {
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
	tag, err := json.Marshal(hostChainTag(hostID))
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
