// Package inboundsummary contains the initial UI-only inbound summary contract.
package inboundsummary

import "strings"

// Counts mirrors the current Inbounds rollup. Expiring is a subset of Active.
type Counts struct {
	Total    int `json:"total"`
	Active   int `json:"active"`
	Disabled int `json:"disabled"`
	Depleted int `json:"depleted"`
	Expiring int `json:"expiring"`
}

// Row is deliberately independent of the full inbound/settings model.
// Online is nil when an observation is not available or complete.
type Row struct {
	ID                int    `json:"id"`
	Remark            string `json:"remark"`
	Enable            bool   `json:"enable"`
	Port              int    `json:"port"`
	Protocol          string `json:"protocol"`
	NodeID            *int   `json:"nodeId"`
	OriginNodeGUID    string `json:"originNodeGuid"`
	Up                int64  `json:"up"`
	Down              int64  `json:"down"`
	Total             int64  `json:"total"`
	ExpiryTime        int64  `json:"expiryTime"`
	Counts            Counts `json:"counts"`
	Online            *int   `json:"online"`
	OnlineAttribution string `json:"onlineAttribution"`
}

type Membership struct {
	Email   string
	Enabled bool
}

type Traffic struct {
	Email       string
	Total       int64
	Up          int64
	Down        int64
	ExpiryTime  int64
}

// Rollup is a pure reference implementation for the normalized SQL projection.
// Supply authoritative traffic after sibling backfill and fresh global overlay.
// All times are Unix milliseconds; thresholds are milliseconds and bytes.
func Rollup(enabled bool, memberships []Membership, traffic []Traffic, now, expireDiff, trafficDiff int64) Counts {
	counts := Counts{Total: len(memberships)}
	byEmail := make(map[string]Traffic, len(traffic))
	for _, stats := range traffic {
		if stats.Email != "" {
			byEmail[strings.ToLower(stats.Email)] = stats
		}
	}
	for _, client := range memberships {
		if client.Email == "" {
			continue
		}
		if !enabled {
			counts.Disabled++
			continue
		}
		stats, found := byEmail[strings.ToLower(client.Email)]
		// Nonnegative counters are assumed; avoid overflowing up+down.
		exhausted := found && stats.Total > 0 && (stats.Up >= stats.Total || stats.Down >= stats.Total-stats.Up)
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
		if found && ((stats.ExpiryTime > 0 && stats.ExpiryTime-now < expireDiff) ||
			(stats.Total > 0 && stats.Total-stats.Up-stats.Down < trafficDiff)) {
			counts.Expiring++
		}
	}
	return counts
}
