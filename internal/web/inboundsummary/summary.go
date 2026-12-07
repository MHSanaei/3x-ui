// Package inboundsummary contains the UI-only inbound summary contract.
package inboundsummary

import "strings"

// InboundSummaryCounts mirrors the current Inbounds rollup. Expiring is a subset of Active.
type InboundSummaryCounts struct {
	Total    int `json:"total"`
	Active   int `json:"active"`
	Disabled int `json:"disabled"`
	Depleted int `json:"depleted"`
	Expiring int `json:"expiring"`
}

// InboundSummaryRow is independent of the full inbound settings model.
// Online is nil when an observation is not available or complete.
type InboundSummaryRow struct {
	ID                int                     `json:"id" example:"1"`
	Remark            string                  `json:"remark" example:"VLESS-443"`
	Enable            bool                    `json:"enable"`
	Port              int                     `json:"port"`
	Protocol          string                  `json:"protocol"`
	Tag               string                  `json:"tag"`
	Listen            string                  `json:"listen"`
	SubSortIndex      int                     `json:"subSortIndex"`
	TrafficReset      string                  `json:"trafficReset"`
	TrafficResetDay   int                     `json:"trafficResetDay"`
	LastResetTime     int64                   `json:"lastTrafficResetTime"`
	ExcludeFromSub    bool                    `json:"excludeFromSub"`
	ShareAddrStrategy string                  `json:"shareAddrStrategy"`
	ShareAddr         string                  `json:"shareAddr"`
	FallbackParent    *InboundSummaryFallback `json:"fallbackParent,omitempty"`
	Network           string                  `json:"network"`
	Security          string                  `json:"security"`
	UDPSupported      bool                    `json:"udpSupported"`
	NodeID            *int                    `json:"nodeId"`
	OriginNodeGUID    string                  `json:"originNodeGuid"`
	Up                int64                   `json:"up"`
	Down              int64                   `json:"down"`
	Total             int64                   `json:"total"`
	ExpiryTime        int64                   `json:"expiryTime"`
	Counts            InboundSummaryCounts    `json:"counts"`
	Online            *int                    `json:"online"`
	OnlineAttribution string                  `json:"onlineAttribution"`
}

type InboundSummaryFallback struct {
	MasterID int    `json:"masterId"`
	Path     string `json:"path"`
}

// Counts and Row keep domain call sites concise while the schema names identify the endpoint.
type (
	Counts = InboundSummaryCounts
	Row    = InboundSummaryRow
)

type Membership struct {
	Email   string `json:"email"`
	Enabled bool   `json:"enable"`
}

type Traffic struct {
	Email      string
	Total      int64
	Up         int64
	Down       int64
	ExpiryTime int64
}

// Rollup applies legacy badge precedence after sibling backfill and the global overlay.
// Times are Unix milliseconds; thresholds are milliseconds and bytes.
func Rollup(enabled bool, memberships []Membership, traffic []Traffic, now, expireDiff, trafficDiff int64) Counts {
	counts, _ := RollupOnline(enabled, memberships, traffic, nil, now, expireDiff, trafficDiff)
	return counts
}

func RollupOnline(enabled bool, memberships []Membership, traffic []Traffic, online map[string]struct{}, now, expireDiff, trafficDiff int64) (Counts, int) {
	byEmail := make(map[string]Traffic, len(traffic))
	for _, stats := range traffic {
		if stats.Email != "" {
			byEmail[strings.ToLower(stats.Email)] = stats
		}
	}
	return RollupIndexed(enabled, memberships, byEmail, online, now, expireDiff, trafficDiff)
}

// RollupIndexed consumes traffic indexed by case-folded email.
func RollupIndexed(enabled bool, memberships []Membership, byEmail map[string]Traffic, online map[string]struct{}, now, expireDiff, trafficDiff int64) (Counts, int) {
	counts := Counts{Total: len(memberships)}
	onlineCount := 0
	for _, client := range memberships {
		if client.Email == "" {
			continue
		}
		if !enabled {
			counts.Disabled++
			continue
		}
		stats, found := byEmail[strings.ToLower(client.Email)]
		// Use the same numeric representation as the legacy JavaScript counter arithmetic.
		usage := float64(stats.Up) + float64(stats.Down)
		exhausted := found && stats.Total > 0 && usage >= float64(stats.Total)
		expired := found && stats.ExpiryTime > 0 && stats.ExpiryTime <= now
		if expired || exhausted {
			counts.Depleted++
			continue
		}
		if !client.Enabled {
			counts.Disabled++
			continue
		}
		counts.Active++
		if _, found := online[client.Email]; found {
			onlineCount++
		}
		if found && ((stats.ExpiryTime > 0 && stats.ExpiryTime-now < expireDiff) ||
			(stats.Total > 0 && float64(stats.Total)-usage < float64(trafficDiff))) {
			counts.Expiring++
		}
	}
	return counts, onlineCount
}
