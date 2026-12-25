package service

import (
	"encoding/json"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inboundsummary"
)

type summaryStreamPath struct {
	Path string `json:"path"`
}

type summaryStreamSettings struct {
	Network     string            `json:"network"`
	Security    string            `json:"security"`
	WS          summaryStreamPath `json:"wsSettings"`
	HTTPUpgrade summaryStreamPath `json:"httpupgradeSettings"`
	XHTTP       summaryStreamPath `json:"xhttpSettings"`
	TLS         struct {
		ServerName string `json:"serverName"`
		ALPN       []any  `json:"alpn"`
	} `json:"tlsSettings"`
}

func (stream summaryStreamSettings) fallbackDefaults() *inboundsummary.InboundSummaryFallbackDefaults {
	defaults := inboundsummary.InboundSummaryFallbackDefaults{Name: stream.TLS.ServerName}
	var protocols int
	for _, value := range stream.TLS.ALPN {
		if protocol, ok := value.(string); ok {
			defaults.ALPN = protocol
			protocols++
		}
	}
	if protocols != 1 {
		defaults.ALPN = ""
	}
	switch stream.Network {
	case "ws":
		defaults.Path = stream.WS.Path
	case "grpc":
		defaults.ALPN = "h2"
	case "httpupgrade":
		defaults.Path = stream.HTTPUpgrade.Path
	case "xhttp":
		defaults.Path = stream.XHTTP.Path
	}
	if defaults == (inboundsummary.InboundSummaryFallbackDefaults{}) {
		return nil
	}
	return &defaults
}

func summaryFallbackSockets(raw json.RawMessage) []string {
	// Legacy fallback destinations may also be numeric ports.
	var rules []struct {
		Destination any `json:"dest"`
	}
	if json.Unmarshal(raw, &rules) != nil {
		return nil
	}
	var sockets []string
	for _, rule := range rules {
		if listen, ok := rule.Destination.(string); ok && strings.HasPrefix(listen, "@") {
			sockets = append(sockets, listen)
		}
	}
	return sockets
}

type summaryFallbackSocket struct {
	nodeID int
	listen string
}

func inboundSummaryNode(ib *model.Inbound) int {
	if ib.NodeID == nil {
		return 0
	}
	return *ib.NodeID
}

// Match the first TCP master in list order on the child's hosting node.
func inboundSummaryLegacyMasters(inbounds []*model.Inbound, projections []*inboundSummaryProjection) map[summaryFallbackSocket][]int {
	masters := make(map[summaryFallbackSocket][]int)
	for i, ib := range inbounds {
		proj := projections[i]
		if proj == nil || len(proj.fallbackSockets) == 0 {
			continue
		}
		var stream struct {
			Network string `json:"network"`
		}
		_ = json.Unmarshal([]byte(ib.StreamSettings), &stream)
		if stream.Network != "tcp" {
			continue
		}
		for _, socket := range proj.fallbackSockets {
			key := summaryFallbackSocket{inboundSummaryNode(ib), socket}
			masters[key] = append(masters[key], ib.Id)
		}
	}
	return masters
}
