package service

import (
	"context"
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

// ErrMasterRoutingSuperseded reports a push overtaken by a newer Accept or Remove.
var ErrMasterRoutingSuperseded = errors.New("master routing push superseded by a newer update or removal")

// Pushes from several masters and a local removal change one config; they take turns.
var (
	masterRoutingMu  sync.Mutex
	masterRoutingSeq uint64
	masterRoutingGen = map[string]uint64{}
)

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

// maxMasterRoutingEntries bounds stored DB rows. In-flight requests are
// independent of this limit; node-admin tokens are role-scoped.
const maxMasterRoutingEntries = 64

func isMasterGuidByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '-' || b == '_' || b == '.'
}

func validateMasterGuid(raw string) (string, error) {
	guid := strings.TrimSpace(raw)
	if guid == "" {
		return "", errors.New("masterGuid is required")
	}
	if len(guid) > maxPanelGuidLen {
		return "", errors.New("masterGuid is too long")
	}
	for i := 0; i < len(guid); i++ {
		if !isMasterGuidByte(guid[i]) {
			return "", errors.New("masterGuid contains invalid characters")
		}
	}
	return guid, nil
}

// Accept stores the rules one master wants this panel to run and returns their hash.
// Nothing is stored unless every rule resolves here and the installed core takes them.
func (s *MasterRoutingService) Accept(masterGuid string, raw []byte) (string, error) {
	return s.AcceptContext(context.Background(), masterGuid, raw)
}

// AcceptContext is Accept bounded by ctx while awaiting missing geofile downloads.
func (s *MasterRoutingService) AcceptContext(ctx context.Context, masterGuid string, raw []byte) (string, error) {
	guid, err := validateMasterGuid(masterGuid)
	if err != nil {
		return "", err
	}
	rules, err := ActiveSharedRoutingRules(raw)
	if err != nil {
		return "", err
	}
	if len(rules) == 0 {
		masterRoutingMu.Lock()
		defer masterRoutingMu.Unlock()
		if err := ctx.Err(); err != nil {
			return "", err
		}
		delete(masterRoutingGen, guid)
		return "", s.remove(guid)
	}

	hash := SharedRoutingHash(rules)
	router, err := json.Marshal(map[string]any{"rules": rules})
	if err != nil {
		return "", err
	}
	if err := rejectAdGuardSelectors(router); err != nil {
		return "", err
	}
	if err := xray.ValidateRouting(router); err != nil {
		return "", err
	}
	routerCfg := &xray.Config{RouterConfig: router}

	// Pre-validate under lock, then release it during geofile downloads so slow
	// upstreams cannot block other masters or removals.
	var gen uint64
	if done, err := func() (bool, error) {
		masterRoutingMu.Lock()
		defer masterRoutingMu.Unlock()

		if err := ctx.Err(); err != nil {
			return true, err
		}
		balancers, err := s.resolveTargets(rules)
		if err != nil {
			return true, err
		}
		stored, exists, err := s.checkMasterRoutingCapacity(database.GetDB().WithContext(ctx), guid)
		if err != nil {
			return true, err
		}
		if err := ctx.Err(); err != nil {
			return true, err
		}
		if exists && stored.Hash == hash {
			delete(masterRoutingGen, guid)
			return true, nil
		}
		if len(missingGeofiles(routerCfg)) > 0 {
			masterRoutingSeq++
			gen = masterRoutingSeq
			masterRoutingGen[guid] = gen
			return false, nil
		}
		delete(masterRoutingGen, guid)
		return true, s.commitMasterRoutingLocked(ctx, guid, hash, rules, balancers)
	}(); done {
		if err != nil {
			return "", err
		}
		return hash, nil
	}

	defer func() {
		masterRoutingMu.Lock()
		if masterRoutingGen[guid] == gen {
			delete(masterRoutingGen, guid)
		}
		masterRoutingMu.Unlock()
	}()
	if err := downloadMissingGeofilesContext(ctx, routerCfg); err != nil {
		return "", err
	}

	masterRoutingMu.Lock()
	defer masterRoutingMu.Unlock()

	if err := ctx.Err(); err != nil {
		return "", err
	}
	if masterRoutingGen[guid] != gen {
		return "", ErrMasterRoutingSuperseded
	}

	balancers, err := s.resolveTargets(rules)
	if err != nil {
		return "", err
	}
	stored, exists, err := s.checkMasterRoutingCapacity(database.GetDB().WithContext(ctx), guid)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if exists && stored.Hash == hash {
		return hash, nil
	}
	if err := s.commitMasterRoutingLocked(ctx, guid, hash, rules, balancers); err != nil {
		return "", err
	}
	return hash, nil
}

func (s *MasterRoutingService) checkMasterRoutingCapacity(db *gorm.DB, guid string) (stored model.MasterRouting, exists bool, err error) {
	err = db.Where("master_guid = ?", guid).Take(&stored).Error
	if err == nil {
		return stored, true, nil
	}
	if !database.IsNotFound(err) {
		return model.MasterRouting{}, false, err
	}
	var count int64
	if err := db.Model(&model.MasterRouting{}).Count(&count).Error; err != nil {
		return model.MasterRouting{}, false, err
	}
	if count >= maxMasterRoutingEntries {
		return model.MasterRouting{}, false, fmt.Errorf("master routing limit reached (%d masters)", maxMasterRoutingEntries)
	}
	return model.MasterRouting{}, false, nil
}

func (s *MasterRoutingService) commitMasterRoutingLocked(ctx context.Context, guid, hash string, rules []map[string]any, balancers []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := testRoutingRulesWithCore(rules, balancers); err != nil {
		return fmt.Errorf("the node's Xray refused the rules: %w", err)
	}
	canonical, err := json.Marshal(rules)
	if err != nil {
		return err
	}
	if err := database.GetDB().WithContext(ctx).Save(&model.MasterRouting{MasterGuid: guid, Rules: string(canonical), Hash: hash}).Error; err != nil {
		return err
	}
	s.apply()
	return nil
}

// Remove drops one master's rules; the panel's own admin uses it when that master is gone.
func (s *MasterRoutingService) Remove(masterGuid string) error {
	guid := strings.TrimSpace(masterGuid)
	masterRoutingMu.Lock()
	defer masterRoutingMu.Unlock()
	delete(masterRoutingGen, guid)
	return s.remove(guid)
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
	rules, _ := routing["rules"].([]any)
	usedTags := map[string]bool{}
	for _, raw := range rules {
		if rule, ok := raw.(map[string]any); ok {
			tag, _ := rule["ruleTag"].(string)
			usedTags[tag] = true
		}
	}
	var pushed []any
	for _, row := range rows {
		var masterRules []map[string]any
		if err := json.Unmarshal([]byte(row.Rules), &masterRules); err != nil {
			return nil, fmt.Errorf("routing rules from master %s are unreadable", row.MasterGuid)
		}
		for _, rule := range masterRules {
			// A target deleted here after delivery: the core refuses the whole config for a missing
			// balancer. The rule is left out and the master hears of it at its next verify.
			if kind, tag := missingRoutingTarget(rule, routing, outbounds); kind != "" {
				logger.Warningf("routing rule from master %s skipped: %s %q does not exist on this node", row.MasterGuid, kind, tag)
				continue
			}
			// The core refuses two rules with one ruleTag. It is only a name, so the rule goes on without it.
			if tag, _ := rule["ruleTag"].(string); usedTags[tag] {
				delete(rule, "ruleTag")
			} else if tag != "" {
				usedTags[tag] = true
			}
			pushed = append(pushed, rule)
		}
	}
	if len(pushed) == 0 {
		return routerCfg, nil
	}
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
