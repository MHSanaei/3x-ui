package service

import (
	"math"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
)

var subBalancerStrategies = map[string]struct{}{
	"leastLoad":  {},
	"leastPing":  {},
	"random":     {},
	"roundRobin": {},
}

// SubBalancerService manages client-side JSON-subscription balancers; rows
// are read per request by internal/sub, so mutations need no xray restart.
type SubBalancerService struct{}

func (s *SubBalancerService) validate(b *model.SubBalancer) error {
	b.Remark = strings.TrimSpace(b.Remark)
	if b.Remark == "" {
		return common.NewError("balancer remark is required")
	}
	if len(b.Remark) > 256 {
		return common.NewError("balancer remark too long (max 256)")
	}
	if b.Strategy == "" {
		b.Strategy = "random"
	}
	if _, ok := subBalancerStrategies[b.Strategy]; !ok {
		return common.NewError("invalid balancer strategy:", b.Strategy)
	}
	if len(b.InboundIds) == 0 {
		return common.NewError("balancer must select at least one inbound")
	}
	if err := s.validateWeights(b); err != nil {
		return err
	}
	if err := s.validateObservatory(b); err != nil {
		return err
	}
	if b.SortOrder < 1 {
		b.SortOrder = 1
	}
	return nil
}

// validateWeights rejects weights xray cannot honor (non-positive, outside
// float32 range, non-leastLoad strategy) and drops stray inbound ids.
func (s *SubBalancerService) validateWeights(b *model.SubBalancer) error {
	if len(b.MemberWeights) == 0 {
		b.MemberWeights = nil
		return nil
	}
	if b.Strategy != "leastLoad" {
		return common.NewError("balancer weights only apply to the leastLoad strategy")
	}
	cleaned := make(map[int]float64, len(b.MemberWeights))
	for id, weight := range b.MemberWeights {
		if !slices.Contains(b.InboundIds, id) {
			continue
		}
		// xray decodes costs as float32; out-of-range values make it reject the
		// whole config, and underflow decays to the tag-digit fallback weight.
		if weight <= 0 || weight > math.MaxFloat32 || weight < math.SmallestNonzeroFloat32 {
			return common.NewError("balancer member weights must be a positive float32 value")
		}
		cleaned[id] = weight
	}
	if len(cleaned) == 0 {
		cleaned = nil
	}
	b.MemberWeights = cleaned
	return nil
}

// SubBalancerMinObservatoryInterval is the shortest per-balancer probe interval:
// an anti-flapping floor for client devices, well above xray's own 10s clamp.
const SubBalancerMinObservatoryInterval = 60 * time.Second

// SubBalancerMaxObservatorySampling is a policy cap on the per-balancer probe
// count; 1000 is not an int32 limit.
const SubBalancerMaxObservatorySampling = 1000

// ValidProbeURL accepts absolute http(s) URLs; requireHost also rejects
// hostless forms ("http://", "http:opaque") - override only, the panel setting stays lax.
func ValidProbeURL(raw string, requireHost bool) bool {
	u, err := url.Parse(raw)
	if err != nil || u == nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	return !requireHost || (u.Hostname() != "" && u.Opaque == "")
}

// ValidSubBalancerObservatoryInterval is the strict interval check of a
// per-balancer override; stored rows bypassing validate are held to it too.
func ValidSubBalancerObservatoryInterval(s string) bool {
	d, err := time.ParseDuration(s)
	return err == nil && d >= SubBalancerMinObservatoryInterval
}

// ValidSubBalancerObservatorySampling is the sampling range validate enforces
// and the renderer holds stored rows to.
func ValidSubBalancerObservatorySampling(n int) bool {
	return n >= 1 && n <= SubBalancerMaxObservatorySampling
}

// validateObservatory rejects an override the renderer would have to drop
// field by field, and normalizes an all-empty one to nil.
func (s *SubBalancerService) validateObservatory(b *model.SubBalancer) error {
	o := b.Observatory
	if o == nil {
		return nil
	}
	o.Destination = strings.TrimSpace(o.Destination)
	o.Interval = strings.TrimSpace(o.Interval)
	if o.Destination == "" && o.Interval == "" && o.Sampling == 0 {
		b.Observatory = nil
		return nil
	}
	if b.Strategy != "leastPing" && b.Strategy != "leastLoad" {
		return common.NewError("balancer observatory only applies to the leastPing/leastLoad strategy")
	}
	if o.Destination != "" && !ValidProbeURL(o.Destination, true) {
		return common.NewError("balancer observatory destination must be an absolute http(s) URL with a host")
	}
	if o.Interval != "" && !ValidSubBalancerObservatoryInterval(o.Interval) {
		return common.NewError("balancer observatory interval must be a duration of at least 60s")
	}
	if o.Sampling != 0 && !ValidSubBalancerObservatorySampling(o.Sampling) {
		return common.NewError("balancer observatory sampling must be between 1 and 1000")
	}
	if observatoryHasTimingOverride(o) {
		panel, err := s.panelObservatoryConfig()
		if err != nil {
			return common.NewError("balancer observatory cannot be validated against the panel setting:", err)
		}
		resolved, _, _ := ApplySubBalancerObservatoryOverride(panel, o)
		if !SafeSubBalancerObservatoryTiming(resolved.Interval, resolved.Sampling) {
			return common.NewError("balancer observatory interval and sampling together exceed the client timer range")
		}
	}
	return nil
}

// List returns all balancers in subscription order.
func (s *SubBalancerService) List() ([]*model.SubBalancer, error) {
	var balancers []*model.SubBalancer
	err := database.GetDB().Model(&model.SubBalancer{}).
		Order("sort_order asc, id asc").Find(&balancers).Error
	return balancers, err
}

func (s *SubBalancerService) Get(id int) (*model.SubBalancer, error) {
	var balancer model.SubBalancer
	if err := database.GetDB().First(&balancer, id).Error; err != nil {
		return nil, err
	}
	return &balancer, nil
}

func (s *SubBalancerService) Create(balancer *model.SubBalancer) (*model.SubBalancer, error) {
	if err := s.validate(balancer); err != nil {
		return nil, err
	}
	if err := database.GetDB().Create(balancer).Error; err != nil {
		return nil, err
	}
	return balancer, nil
}

func (s *SubBalancerService) Update(id int, balancer *model.SubBalancer, enabled *bool) (*model.SubBalancer, error) {
	if err := s.validate(balancer); err != nil {
		return nil, err
	}
	current, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	current.Remark = balancer.Remark
	current.Strategy = balancer.Strategy
	current.InboundIds = balancer.InboundIds
	current.MemberWeights = balancer.MemberWeights
	current.Observatory = balancer.Observatory
	current.SortOrder = balancer.SortOrder
	if enabled != nil {
		current.Enabled = *enabled
	}
	if err := database.GetDB().Save(current).Error; err != nil {
		return nil, err
	}
	return current, nil
}

func (s *SubBalancerService) Delete(id int) error {
	res := database.GetDB().Delete(&model.SubBalancer{}, id)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return common.NewError("sub balancer not found")
	}
	return nil
}
