package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const sharedRoutingSettingKey = "nodeRoutingRules"

// Stored in a node's RoutingError beside the node's own free-text refusals.
const (
	RoutingErrorUnsupported = "unsupported"
	RoutingErrorForbidden   = "forbidden"
)

// routingHashUnconfirmed stands in for the hash until a node first answers a push: it may
// hold the rules already, so they still have to be taken back.
const routingHashUnconfirmed = "unconfirmed"

// SharedRouting is the rule list this panel keeps on the nodes it selects. Hash names
// the enabled rules and is what a node's routingHash is compared with.
type SharedRouting struct {
	Rules   json.RawMessage `json:"rules" example:"[{\"type\":\"field\",\"comment\":\"Block ads\",\"domain\":[\"geosite:category-ads-all\"],\"outboundTag\":\"blocked\"}]"`
	Hash    string          `json:"hash" example:"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"`
	NodeIds []int           `json:"nodeIds" example:"[1,2]"`
}

// MasterRoutingAck is a node's answer to a routing push: the hash it now holds.
type MasterRoutingAck struct {
	Hash string `json:"hash" example:"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"`
}

// sharedRoutingRemote is the part of a node runtime that delivery needs.
type sharedRoutingRemote interface {
	SupportsMasterRouting(ctx context.Context) (bool, error)
	PushRoutingRules(ctx context.Context, masterGuid string, rules []map[string]any) (string, error)
}

func (s *NodeService) GetSharedRouting() (*SharedRouting, error) {
	raw, err := getStringSetting(database.GetDB(), sharedRoutingSettingKey)
	if err != nil {
		return nil, err
	}
	active, err := ActiveSharedRoutingRules([]byte(raw))
	if err != nil {
		return nil, err
	}
	shared := &SharedRouting{Rules: json.RawMessage(raw), Hash: SharedRoutingHash(active), NodeIds: []int{}}
	err = database.GetDB().Model(&model.Node{}).Where("shared_routing = ?", true).Order("id").Pluck("id", &shared.NodeIds).Error
	return shared, err
}

// SharedRoutingPolicy returns the rules a selected node must hold, and their hash.
func (s *NodeService) SharedRoutingPolicy() ([]map[string]any, string, error) {
	raw, err := getStringSetting(database.GetDB(), sharedRoutingSettingKey)
	if err != nil {
		return nil, "", err
	}
	active, err := ActiveSharedRoutingRules([]byte(raw))
	return active, SharedRoutingHash(active), err
}

// SaveSharedRouting stores the rule list and the set of nodes that must hold it. The
// sync job delivers it and removes it from the nodes that left the set.
func (s *NodeService) SaveSharedRouting(rules json.RawMessage, nodeIDs []int) (*SharedRouting, error) {
	active, err := ActiveSharedRoutingRules(rules)
	if err != nil {
		return nil, err
	}
	// Checked here and not on read: a rule stored before these checks must stay loadable to be fixed.
	enabled, err := json.Marshal(active)
	if err != nil {
		return nil, err
	}
	if err := rejectAdGuardSelectors(enabled); err != nil {
		return nil, err
	}
	routing, err := json.Marshal(map[string]any{"rules": rules})
	if err != nil {
		return nil, err
	}
	if err := xray.ValidateRouting(routing); err != nil {
		return nil, err
	}
	selected := slices.Compact(slices.Sorted(slices.Values(nodeIDs)))
	err = database.GetDB().Transaction(func(tx *gorm.DB) error {
		var known int64
		if err := tx.Model(&model.Node{}).Where("id IN ?", selected).Count(&known).Error; err != nil {
			return err
		}
		if int(known) != len(selected) {
			return errors.New("a selected node does not exist")
		}
		if err := saveSettingOn(tx, sharedRoutingSettingKey, string(rules)); err != nil {
			return err
		}
		nodes := tx.Model(&model.Node{}).Where("1 = 1")
		if len(selected) > 0 {
			if err := tx.Model(&model.Node{}).Where("id IN ?", selected).
				Updates(map[string]any{"shared_routing": true, "routing_error": ""}).Error; err != nil {
				return err
			}
			nodes = tx.Model(&model.Node{}).Where("id NOT IN ?", selected)
		}
		return nodes.Updates(map[string]any{"shared_routing": false, "routing_error": ""}).Error
	})
	// The write above ran in a transaction: drop whatever a reader cached meanwhile.
	InvalidateSettingKey(sharedRoutingSettingKey)
	if err != nil {
		return nil, err
	}
	return s.GetSharedRouting()
}

// DeliverSharedRouting makes one node hold rules (nil removes them) and records what
// the node answered. A transport failure is returned and leaves the record alone.
func (s *NodeService) DeliverSharedRouting(ctx context.Context, remote sharedRoutingRemote, node *model.Node, masterGuid string, rules []map[string]any) error {
	supported, err := remote.SupportsMasterRouting(ctx)
	if err != nil {
		return err
	}
	if !supported {
		if len(rules) == 0 {
			return s.recordNodeRouting(ctx, node, "", "")
		}
		return s.recordNodeRouting(ctx, node, node.RoutingHash, RoutingErrorUnsupported)
	}
	if node.RoutingHash == "" && len(rules) > 0 {
		if err := s.recordNodeRouting(ctx, node, routingHashUnconfirmed, node.RoutingError); err != nil {
			return err
		}
	}
	hash, err := remote.PushRoutingRules(ctx, masterGuid, rules)
	var refused *runtime.RoutingRefusedError
	switch {
	case errors.As(err, &refused) && refused.Forbidden:
		return s.recordNodeRouting(ctx, node, node.RoutingHash, RoutingErrorForbidden)
	case errors.As(err, &refused):
		return s.recordNodeRouting(ctx, node, node.RoutingHash, refused.Reason)
	case err != nil:
		return err
	}
	return s.recordNodeRouting(ctx, node, hash, "")
}

// recordNodeRouting writes only while the row is still the enrollment that was
// sampled, so an answer from a node that was re-pointed meanwhile is dropped.
func (s *NodeService) recordNodeRouting(ctx context.Context, sampled *model.Node, hash, reason string) error {
	db := database.GetDB().WithContext(ctx)
	var current model.Node
	if err := db.Take(&current, sampled.Id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	if current.RoutingHash == hash && current.RoutingError == reason {
		return nil
	}
	storedToken := current.ApiToken
	decryptToken(&current)
	if !runtime.SameNodeEnrollment(sampled, &current) {
		return nil
	}
	return nodeEnrollmentWhere(db, current, storedToken).
		Updates(map[string]any{"routing_hash": hash, "routing_error": reason}).Error
}

// sharedRoutingHolder returns the node when it may still hold this panel's rules. A
// disabled one counts: it is only left alone here, its own core keeps running them.
func (s *NodeService) sharedRoutingHolder(id int) *model.Node {
	node, err := s.GetById(id)
	if err != nil || node == nil || node.RoutingHash == "" {
		return nil
	}
	return node
}

// removeSharedRoutingFromDeleted asks a node that was just deleted here to drop this
// panel's rules. Best effort: an unreachable node keeps them until its own admin removes them.
func removeSharedRoutingFromDeleted(node *model.Node) {
	mgr := runtime.GetManager()
	if node == nil || mgr == nil {
		return
	}
	masterGuid, err := (&SettingService{}).GetPanelGuid()
	if err != nil || masterGuid == "" {
		return
	}
	remote, err := mgr.RemoteFor(node)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := remote.PushRoutingRules(ctx, masterGuid, nil); err != nil {
		logger.Warningf("node %s keeps this panel's routing rules, removing them failed: %v", node.Name, err)
	}
}
