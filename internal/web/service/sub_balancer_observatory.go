package service

import (
	"encoding/json"
	"math"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
)

const (
	subBalancerBuiltinObservatoryInterval = "1m"
	subBalancerBuiltinObservatorySampling = 2
	xrayMinObservatoryInterval            = 10 * time.Second
)

// SubBalancerObservatoryConfig is the panel-wide burstObservatory ping config
// emitted into every client-side balancer doc (subJsonObservatory setting).
type SubBalancerObservatoryConfig struct {
	Destination  string `json:"destination"`
	Connectivity string `json:"connectivity"`
	Interval     string `json:"interval"`
	Sampling     int    `json:"sampling"`
	Timeout      string `json:"timeout"`
	HTTPMethod   string `json:"httpMethod"`
}

// DefaultSubBalancerObservatoryConfig is the built-in layer below the panel
// setting and the per-balancer override.
func DefaultSubBalancerObservatoryConfig() SubBalancerObservatoryConfig {
	return SubBalancerObservatoryConfig{
		Destination: "https://www.google.com/generate_204",
		Interval:    subBalancerBuiltinObservatoryInterval,
		Sampling:    subBalancerBuiltinObservatorySampling,
		Timeout:     "5s",
		HTTPMethod:  "HEAD",
	}
}

// ParseSubBalancerObservatoryConfig applies the historical lax panel parsing:
// empty keeps defaults, invalid values fall back with a warning.
func ParseSubBalancerObservatoryConfig(cfg string) SubBalancerObservatoryConfig {
	parsed := DefaultSubBalancerObservatoryConfig()
	if cfg == "" {
		return parsed
	}
	var raw SubBalancerObservatoryConfig
	if err := json.Unmarshal([]byte(cfg), &raw); err != nil {
		logger.Warningf("subJsonObservatory: invalid JSON %q, using defaults: %v", cfg, err)
		return parsed
	}
	if raw.Destination != "" {
		if ValidProbeURL(raw.Destination, false) {
			parsed.Destination = raw.Destination
		} else {
			logger.Warningf("subJsonObservatory: invalid destination %q, keeping default %q", raw.Destination, parsed.Destination)
		}
	}
	if raw.Connectivity != "" {
		if ValidProbeURL(raw.Connectivity, false) {
			parsed.Connectivity = raw.Connectivity
		} else {
			logger.Warningf("subJsonObservatory: invalid connectivity %q, keeping default (skip)", raw.Connectivity)
		}
	}
	if raw.Interval != "" {
		if _, err := time.ParseDuration(raw.Interval); err == nil {
			parsed.Interval = raw.Interval
		} else {
			logger.Warningf("subJsonObservatory: invalid interval %q, keeping default %q", raw.Interval, parsed.Interval)
		}
	}
	if raw.Sampling > 0 {
		parsed.Sampling = raw.Sampling
	}
	if raw.Timeout != "" {
		if _, err := time.ParseDuration(raw.Timeout); err == nil {
			parsed.Timeout = raw.Timeout
		} else {
			logger.Warningf("subJsonObservatory: invalid timeout %q, keeping default %q", raw.Timeout, parsed.Timeout)
		}
	}
	if raw.HTTPMethod == "HEAD" || raw.HTTPMethod == "GET" {
		parsed.HTTPMethod = raw.HTTPMethod
	}
	return parsed
}

// ApplySubBalancerObservatoryOverride applies each valid non-empty override
// field independently and reports which timing fields were applied.
func ApplySubBalancerObservatoryOverride(base SubBalancerObservatoryConfig, o *model.SubBalancerObservatory) (SubBalancerObservatoryConfig, bool, bool) {
	if o == nil {
		return base, false, false
	}
	intervalApplied, samplingApplied := false, false
	if o.Destination != "" && ValidProbeURL(o.Destination, true) {
		base.Destination = o.Destination
	}
	if o.Interval != "" && ValidSubBalancerObservatoryInterval(o.Interval) {
		base.Interval = o.Interval
		intervalApplied = true
	}
	if o.Sampling != 0 && ValidSubBalancerObservatorySampling(o.Sampling) {
		base.Sampling = o.Sampling
		samplingApplied = true
	}
	return base, intervalApplied, samplingApplied
}

// SafeSubBalancerObservatoryTiming mirrors the pinned xray normalization and
// rejects any effective interval*sampling pair that would overflow int64.
func SafeSubBalancerObservatoryTiming(interval string, sampling int) bool {
	d, err := time.ParseDuration(interval)
	if err != nil {
		return false
	}
	if d == 0 {
		d = time.Minute
	} else if d < xrayMinObservatoryInterval {
		d = xrayMinObservatoryInterval
	}
	n := int32(sampling)
	if n <= 0 {
		n = 10
	}
	if d <= 0 || n <= 0 {
		return false
	}
	return int64(d) <= math.MaxInt64/int64(n)
}

// ResolveSubBalancerObservatory returns the effective ping config. An unsafe
// timing override is discarded atomically for an opted-in balancer.
func ResolveSubBalancerObservatory(base SubBalancerObservatoryConfig, o *model.SubBalancerObservatory) SubBalancerObservatoryConfig {
	resolved, intervalApplied, samplingApplied := ApplySubBalancerObservatoryOverride(base, o)
	if o == nil || (!intervalApplied && !samplingApplied) {
		return resolved
	}
	if SafeSubBalancerObservatoryTiming(resolved.Interval, resolved.Sampling) {
		return resolved
	}
	if SafeSubBalancerObservatoryTiming(base.Interval, base.Sampling) {
		resolved.Interval = base.Interval
		resolved.Sampling = base.Sampling
	} else {
		resolved.Interval = subBalancerBuiltinObservatoryInterval
		resolved.Sampling = subBalancerBuiltinObservatorySampling
	}
	return resolved
}

func (s *SubBalancerService) panelObservatoryConfig() (SubBalancerObservatoryConfig, error) {
	raw, err := (&SettingService{}).GetSubJsonObservatory()
	if err != nil {
		return SubBalancerObservatoryConfig{}, err
	}
	return ParseSubBalancerObservatoryConfig(raw), nil
}

func observatoryHasTimingOverride(o *model.SubBalancerObservatory) bool {
	return o != nil && (o.Interval != "" || o.Sampling != 0)
}

func observatoryTimingDetail(intervalApplied, samplingApplied bool) string {
	fields := make([]string, 0, 2)
	if intervalApplied {
		fields = append(fields, "interval")
	}
	if samplingApplied {
		fields = append(fields, "sampling")
	}
	return strings.Join(fields, ",")
}
