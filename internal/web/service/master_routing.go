package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// MasterRoutingService keeps the routing rules that master panels send to this panel.
type MasterRoutingService struct {
	xrayService XrayService
}

// Pushes from several masters and a local removal change one config; they take turns.
var masterRoutingMu sync.Mutex

// testRoutingRulesWithCore is replaced in tests that run without an Xray binary.
var testRoutingRulesWithCore = routingRulesCoreTest

func (s *MasterRoutingService) List() ([]model.MasterRouting, error) {
	return masterRoutingRows(database.GetDB())
}

func masterRoutingRows(db *gorm.DB) ([]model.MasterRouting, error) {
	var rows []model.MasterRouting
	err := db.Order("master_guid").Find(&rows).Error
	return rows, err
}

// Accept stores the rules one master wants this panel to run and returns their hash.
// Nothing is stored unless every rule resolves here and the installed core takes them.
func (s *MasterRoutingService) Accept(masterGuid string, raw []byte) (string, error) {
	guid := strings.TrimSpace(masterGuid)
	if guid == "" {
		return "", errors.New("masterGuid is required")
	}
	if len(guid) > maxPanelGuidLen {
		return "", errors.New("masterGuid is too long")
	}
	rules, err := ActiveSharedRoutingRules(raw)
	if err != nil {
		return "", err
	}
	masterRoutingMu.Lock()
	defer masterRoutingMu.Unlock()
	if len(rules) == 0 {
		return "", s.remove(guid)
	}
	balancers, err := s.resolveTargets(rules)
	if err != nil {
		return "", err
	}
	hash := SharedRoutingHash(rules)
	db := database.GetDB()
	var stored model.MasterRouting
	err = db.Where("master_guid = ?", guid).Take(&stored).Error
	if err != nil && !database.IsNotFound(err) {
		return "", err
	}
	if err == nil && stored.Hash == hash {
		return hash, nil
	}
	// A database the rules name is downloaded first, as it is for the node's own config.
	router, err := json.Marshal(map[string]any{"rules": rules})
	if err != nil {
		return "", err
	}
	if err := downloadMissingGeofiles(&xray.Config{RouterConfig: router}); err != nil {
		return "", err
	}
	if err := testRoutingRulesWithCore(rules, balancers); err != nil {
		return "", fmt.Errorf("the node's Xray refused the rules: %w", err)
	}
	canonical, err := json.Marshal(rules)
	if err != nil {
		return "", err
	}
	if err := db.Save(&model.MasterRouting{MasterGuid: guid, Rules: string(canonical), Hash: hash}).Error; err != nil {
		return "", err
	}
	s.apply()
	return hash, nil
}

// Remove drops one master's rules; the panel's own admin uses it when that master is gone.
func (s *MasterRoutingService) Remove(masterGuid string) error {
	masterRoutingMu.Lock()
	defer masterRoutingMu.Unlock()
	return s.remove(strings.TrimSpace(masterGuid))
}

func (s *MasterRoutingService) remove(guid string) error {
	result := database.GetDB().Where("master_guid = ?", guid).Delete(&model.MasterRouting{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected > 0 {
		s.apply()
	}
	return nil
}

func (s *MasterRoutingService) apply() {
	xrayState.noteConfigChange()
	s.xrayService.ReconcileNow()
}

// resolveTargets refuses rules whose outbound or balancer this panel does not have, and
// returns the balancers the rules name so the core test can stand them in.
func (s *MasterRoutingService) resolveTargets(rules []map[string]any) ([]string, error) {
	cfg, err := s.xrayService.GetRedactedXrayConfig()
	if err != nil {
		return nil, err
	}
	routing := map[string]any{}
	if len(cfg.RouterConfig) > 0 {
		if err := json.Unmarshal(cfg.RouterConfig, &routing); err != nil {
			return nil, err
		}
	}
	var balancers []string
	for _, rule := range rules {
		if kind, tag := missingRoutingTarget(rule, routing, cfg.OutboundConfigs); kind != "" {
			return nil, fmt.Errorf("%s %q does not exist on this node", kind, tag)
		}
		if outbound, _ := rule["outboundTag"].(string); outbound == "" {
			tag, _ := rule["balancerTag"].(string)
			balancers = append(balancers, tag)
		}
	}
	return balancers, nil
}

// missingRoutingTarget names the outbound or balancer a rule routes to when this panel
// does not have it. The core reads outboundTag first, so a balancerTag beside it is unused.
func missingRoutingTarget(rule, routing map[string]any, outbounds json_util.RawMessage) (kind, tag string) {
	if tag, _ := rule["outboundTag"].(string); tag != "" {
		if outboundTagExists(outbounds, tag) {
			return "", ""
		}
		return "outbound", tag
	}
	tag, _ = rule["balancerTag"].(string)
	if routingTagIsBalancer(routing, tag) {
		return "", ""
	}
	return "balancer", tag
}

// routingRulesCoreTest runs the installed core on the rules alone, so its answer
// names the rule at fault and cannot quote this panel's inbounds or credentials.
func routingRulesCoreTest(rules []map[string]any, balancers []string) error {
	const stubOutbound = "shared-routing-test"
	routing := map[string]any{"rules": rules}
	if len(balancers) > 0 {
		stubs := make([]any, 0, len(balancers))
		for _, tag := range balancers {
			stubs = append(stubs, map[string]any{"tag": tag, "selector": []string{stubOutbound}})
		}
		routing["balancers"] = stubs
	}
	router, err := json.Marshal(routing)
	if err != nil {
		return err
	}
	err = xray.CheckConfig(xray.GetBinaryPath(), &xray.Config{
		LogConfig:       json_util.RawMessage(`{"loglevel":"none"}`),
		OutboundConfigs: json_util.RawMessage(`[{"protocol":"freedom","tag":"` + stubOutbound + `"}]`),
		RouterConfig:    router,
	})
	if err == nil {
		return nil
	}
	reason := err.Error()
	if _, after, found := strings.Cut(reason, "Failed to start: "); found {
		reason = after
	}
	if _, after, found := strings.Cut(reason, "] > "); found {
		reason = after
	}
	return errors.New(strings.TrimSpace(reason))
}

// mergeMasterRouting places the masters' rules right after the stats rule and ahead of
// this panel's own rules; with no master rule the section is returned byte for byte.
func mergeMasterRouting(routerCfg, outbounds json_util.RawMessage, rows []model.MasterRouting) (json_util.RawMessage, error) {
	if len(rows) == 0 {
		return routerCfg, nil
	}
	routing := map[string]any{}
	if len(routerCfg) > 0 {
		if err := json.Unmarshal(routerCfg, &routing); err != nil {
			return nil, err
		}
	}
	if routing == nil {
		routing = map[string]any{}
	}
	var pushed []any
	for _, row := range rows {
		var rules []map[string]any
		if err := json.Unmarshal([]byte(row.Rules), &rules); err != nil {
			return nil, fmt.Errorf("routing rules from master %s are unreadable", row.MasterGuid)
		}
		for _, rule := range rules {
			// A target deleted here after delivery: the core refuses the whole config for a missing
			// balancer. The rule is left out and the master hears of it at its next verify.
			if kind, tag := missingRoutingTarget(rule, routing, outbounds); kind != "" {
				logger.Warningf("routing rule from master %s skipped: %s %q does not exist on this node", row.MasterGuid, kind, tag)
				continue
			}
			pushed = append(pushed, rule)
		}
	}
	if len(pushed) == 0 {
		return routerCfg, nil
	}
	rules, _ := routing["rules"].([]any)
	at := 0
	for i, raw := range rules {
		if rule, ok := raw.(map[string]any); ok && isApiRule(rule) {
			at = i + 1
			break
		}
	}
	merged := make([]any, 0, len(rules)+len(pushed))
	merged = append(merged, rules[:at]...)
	merged = append(merged, pushed...)
	merged = append(merged, rules[at:]...)
	routing["rules"] = merged
	return json.Marshal(routing)
}
