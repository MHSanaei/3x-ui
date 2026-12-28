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
	ID                     int                             `json:"id" example:"1"`
	Remark                 string                          `json:"remark" example:"VLESS-443"`
	Enable                 bool                            `json:"enable"`
	Port                   int                             `json:"port"`
	Protocol               string                          `json:"protocol"`
	Tag                    string                          `json:"tag"`
	Listen                 string                          `json:"listen"`
	SubSortIndex           int                             `json:"subSortIndex"`
	TrafficReset           string                          `json:"trafficReset"`
	TrafficResetDay        int                             `json:"trafficResetDay"`
	LastResetTime          int64                           `json:"lastTrafficResetTime"`
	ExcludeFromSub         bool                            `json:"excludeFromSub"`
	ShareAddrStrategy      string                          `json:"shareAddrStrategy"`
	ShareAddr              string                          `json:"shareAddr"`
	FallbackParent         *InboundSummaryFallback         `json:"fallbackParent,omitempty"`
	FallbackDefaults       *InboundSummaryFallbackDefaults `json:"fallbackDefaults,omitempty"`
	LegacyFallbackMasterID int                             `json:"legacyFallbackMasterId,omitempty"`
	Network                string                          `json:"network"`
	Security               string                          `json:"security"`
	UDPSupported           bool                            `json:"udpSupported"`
	NodeID                 *int                            `json:"nodeId"`
	OriginNodeGUID         string                          `json:"originNodeGuid"`
	Up                     int64                           `json:"up"`
	Down                   int64                           `json:"down"`
	Total                  int64                           `json:"total"`
	ExpiryTime             int64                           `json:"expiryTime"`
	Counts                 InboundSummaryCounts            `json:"counts"`
	Online                 *int                            `json:"online"`
	TsubasaRunning         *bool                           `json:"tsubasaRunning,omitempty"`
	TsubasaAvailable       *bool                           `json:"tsubasaAvailable,omitempty"`
	TsubasaPortEnd         *int                            `json:"tsubasaPortEnd,omitempty"`
	TsubasaCarryPort       *int                            `json:"tsubasaCarryPort,omitempty"`
	TsubasaCarryPortEnd    *int                            `json:"tsubasaCarryPortEnd,omitempty"`
	OnlineAttribution      string                          `json:"onlineAttribution"`
	ObservedAt             int64                           `json:"observedAt,omitempty"`
	NextRefreshAt          int64                           `json:"nextRefreshAt,omitempty"`
}

type InboundSummaryFallback struct {
	MasterID int    `json:"masterId"`
	Path     string `json:"path"`
}

// InboundSummaryFallbackDefaults provides the match fields used when selecting a child.
type InboundSummaryFallbackDefaults struct {
	Name string `json:"name"`
	ALPN string `json:"alpn"`
	Path string `json:"path"`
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

// FoldedMembership carries a pre-folded email to avoid repeated case-folding across requests.
type FoldedMembership struct {
	Email      string
	LowerEmail string
	Enabled    bool
}

// FoldEmail returns strings.ToLower(email), reusing email directly when already ASCII lowercase.
func FoldEmail(email string) string {
	for i := 0; i < len(email); i++ {
		c := email[i]
		if c >= 0x80 || (c >= 'A' && c <= 'Z') {
			return strings.ToLower(email)
		}
	}
	return email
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
			byEmail[FoldEmail(stats.Email)] = stats
		}
	}
	counts, onlineCount, _ := ObserveIndexed(enabled, memberships, byEmail, online, now, expireDiff, trafficDiff)
	return counts, onlineCount
}

// ObserveIndexed gives the next threshold boundary using traffic indexed by case-folded email.
func ObserveIndexed(enabled bool, memberships []Membership, byEmail map[string]Traffic, online map[string]struct{}, now, expireDiff, trafficDiff int64) (Counts, int, int64) {
	counts := Counts{Total: len(memberships)}
	onlineCount := 0
	var next int64
	for _, client := range memberships {
		stats := byEmail[FoldEmail(client.Email)]
		category, expiring := Classify(enabled, client, stats, now, expireDiff, trafficDiff)
		if enabled && category != "" && category != "depleted" && stats.ExpiryTime > now {
			boundary := stats.ExpiryTime
			if category == "active" && !expiring && expireDiff > 0 {
				boundary = stats.ExpiryTime - expireDiff + 1
			}
			if next == 0 || boundary < next {
				next = boundary
			}
		}
		switch category {
		case "disabled":
			counts.Disabled++
		case "depleted":
			counts.Depleted++
		case "active":
			counts.Active++
			if _, found := online[client.Email]; found {
				onlineCount++
			}
			if expiring {
				counts.Expiring++
			}
		}
	}
	return counts, onlineCount, next
}

// ObserveFolded classifies pre-folded memberships using a zero-copy traffic lookup callback.
func ObserveFolded(enabled bool, memberships []FoldedMembership, lookup func(lowerEmail string) Traffic, online map[string]struct{}, now, expireDiff, trafficDiff int64) (Counts, int, int64) {
	counts := Counts{Total: len(memberships)}
	onlineCount := 0
	var next int64
	for _, client := range memberships {
		var stats Traffic
		if enabled && client.LowerEmail != "" && lookup != nil {
			stats = lookup(client.LowerEmail)
		}
		category, expiring := Classify(enabled, Membership{Email: client.Email, Enabled: client.Enabled}, stats, now, expireDiff, trafficDiff)
		if enabled && category != "" && category != "depleted" && stats.ExpiryTime > now {
			boundary := stats.ExpiryTime
			if category == "active" && !expiring && expireDiff > 0 {
				boundary = stats.ExpiryTime - expireDiff + 1
			}
			if next == 0 || boundary < next {
				next = boundary
			}
		}
		switch category {
		case "disabled":
			counts.Disabled++
		case "depleted":
			counts.Depleted++
		case "active":
			counts.Active++
			if _, found := online[client.Email]; found {
				onlineCount++
			}
			if expiring {
				counts.Expiring++
			}
		}
	}
	return counts, onlineCount, next
}

// Classify keeps missing traffic active unless the inbound or membership is disabled.
func Classify(enabled bool, client Membership, stats Traffic, now, expireDiff, trafficDiff int64) (string, bool) {
	switch {
	case client.Email == "":
		return "", false
	case !enabled:
		return "disabled", false
	}
	usage := float64(stats.Up) + float64(stats.Down)
	if (stats.Total > 0 && usage >= float64(stats.Total)) ||
		(stats.ExpiryTime > 0 && stats.ExpiryTime <= now) {
		return "depleted", false
	}
	if !client.Enabled {
		return "disabled", false
	}
	return "active", (stats.ExpiryTime > 0 && stats.ExpiryTime-now < expireDiff) ||
		(stats.Total > 0 && float64(stats.Total)-usage < float64(trafficDiff))
}
