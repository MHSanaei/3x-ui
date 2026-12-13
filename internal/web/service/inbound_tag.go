package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
)

const (
	maxInboundTagLength    = 128
	xrayTemplateSettingKey = "xrayTemplateConfig"

	inboundTagReasonBlank           = "blank"
	inboundTagReasonTooLong         = "too-long"
	inboundTagReasonInUse           = "in-use"
	inboundTagReasonNodeUnsupported = "node-unsupported"
	inboundTagReasonEnabled         = "enabled"
	inboundTagReasonSidecar         = "sidecar-unsupported"
)

var (
	ErrInboundTagNodeUnsupported     = errors.New("inbound tag rename is only available for inbounds hosted on this panel")
	ErrInboundTagStale               = errors.New("inbound tag changed since it was loaded")
	ErrInboundTagBlank               = errors.New("inbound tag cannot be blank")
	ErrInboundTagTooLong             = errors.New("inbound tag is too long")
	ErrInboundTagInUse               = errors.New("inbound tag is already in use")
	ErrInboundTagEnabled             = errors.New("disable the inbound before renaming it")
	ErrInboundTagProtocolUnsupported = errors.New("inbound tag rename is only available for Xray-served inbounds")
	ErrInboundTagRuntimeActive       = errors.New("inbound is still active in Xray")
	ErrInboundTagAccountingBusy      = errors.New("traffic accounting is not ready for a rename")
)

// InboundTagChangeCheck reports whether a tag change is usable and what the
// rename would touch, so the panel can show the impact before committing.
type InboundTagChangeCheck struct {
	Unchanged bool   `json:"unchanged" example:"false"`
	Valid     bool   `json:"valid" example:"true"`
	Reason    string `json:"reason"`
	// RoutingRefs counts rules on this panel that reference the current tag.
	// A rename rewrites every one of them.
	RoutingRefs int `json:"routingRefs" example:"2"`
	// LoopbackRefs counts loopback outbounds whose inboundTag is the current tag.
	LoopbackRefs int `json:"loopbackRefs" example:"1"`
}

type inboundTagMeta struct {
	Id       int            `gorm:"column:id"`
	UserId   int            `gorm:"column:user_id"`
	Tag      string         `gorm:"column:tag"`
	NodeID   *int           `gorm:"column:node_id"`
	Enable   bool           `gorm:"column:enable"`
	Protocol model.Protocol `gorm:"column:protocol"`
}

// CheckTagChange validates a prospective tag change without touching anything.
// The caller supplies the target exactly as the panel would store it.
func (s *InboundService) CheckTagChange(userID, inboundID int, newTag string) (*InboundTagChangeCheck, error) {
	meta, err := getInboundTagMeta(database.GetDB(), inboundID)
	if err != nil {
		return nil, err
	}
	if meta.UserId != userID {
		return nil, fmt.Errorf("inbound %d not found", inboundID)
	}
	if meta.NodeID != nil {
		return &InboundTagChangeCheck{Reason: inboundTagReasonNodeUnsupported}, nil
	}
	if meta.Enable {
		return &InboundTagChangeCheck{Reason: inboundTagReasonEnabled}, nil
	}
	if servedOutsideXray(meta.Protocol) {
		return &InboundTagChangeCheck{Reason: inboundTagReasonSidecar}, nil
	}
	newTag, reason := normalizeInboundTag(newTag)
	if reason != "" {
		return &InboundTagChangeCheck{Reason: reason}, nil
	}

	template, err := (&SettingService{}).GetXrayConfigTemplate()
	if err != nil {
		return nil, err
	}
	check := &InboundTagChangeCheck{}
	check.RoutingRefs, check.LoopbackRefs, err = inboundTagRefCounts(template, meta.Tag)
	if err != nil {
		return nil, err
	}
	if newTag == meta.Tag {
		check.Unchanged = true
		check.Valid = true
		return check, nil
	}
	taken, err := tagExistsOn(database.GetDB(), newTag, inboundID, template)
	if err != nil {
		return nil, err
	}
	if taken {
		check.Reason = inboundTagReasonInUse
		return check, nil
	}

	check.Valid = true
	return check, nil
}

var liveInboundTagsForRename = func(ctx context.Context) (map[string]struct{}, error) {
	return (&XrayService{}).LiveInboundTags(ctx)
}

// ChangeInboundTag renames one inactive local inbound and its template refs in
// a serialized transaction, touching only the tag column and template refs.
func (s *InboundService) ChangeInboundTag(userID, inboundID int, expectedOldTag, newTag string) (bool, error) {
	newTag, reason := normalizeInboundTag(newTag)
	meta, err := getInboundTagMeta(database.GetDB(), inboundID)
	if err != nil {
		return false, err
	}
	if meta.UserId != userID {
		return false, fmt.Errorf("inbound %d not found", inboundID)
	}
	if meta.NodeID != nil {
		return false, ErrInboundTagNodeUnsupported
	}
	if meta.Enable {
		return false, ErrInboundTagEnabled
	}
	if servedOutsideXray(meta.Protocol) {
		return false, ErrInboundTagProtocolUnsupported
	}
	if reason != "" {
		return false, inboundTagValidationError(reason)
	}

	resume, err := pauseTrafficAccounting()
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrInboundTagAccountingBusy, err)
	}
	if resume != nil {
		defer resume()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	liveTags, err := liveInboundTagsForRename(ctx)
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrInboundTagAccountingBusy, err)
	}
	if _, live := liveTags[meta.Tag]; live {
		return false, ErrInboundTagRuntimeActive
	}

	for range xrayTemplateCASAttempts {
		snapshot, err := currentXrayTemplateSnapshot()
		if err != nil {
			return false, err
		}
		prepared, err := (&XraySettingService{}).prepareXraySetting(snapshot)
		if err != nil {
			return false, err
		}
		if beforeXrayTemplateCAS != nil {
			beforeXrayTemplateCAS()
		}
		var (
			stored          inboundTagMeta
			attemptChanged  bool
			needRestart     bool
			templateChanged bool
		)
		err = runSerializedTx(func(tx *gorm.DB) error {
			if err := tx.Table("inbounds").Clauses(clause.Locking{Strength: "UPDATE"}).
				Select("id", "user_id", "tag", "node_id", "enable", "protocol").
				Where("id = ?", inboundID).First(&stored).Error; err != nil {
				return err
			}
			if stored.UserId != userID {
				return fmt.Errorf("inbound %d not found", inboundID)
			}
			if stored.NodeID != nil {
				return ErrInboundTagNodeUnsupported
			}
			if stored.Enable {
				return ErrInboundTagEnabled
			}
			if servedOutsideXray(stored.Protocol) {
				return ErrInboundTagProtocolUnsupported
			}
			if err := inboundmove.CheckInboundFence(tx.Statement.Context, tx, inboundID); err != nil {
				return err
			}
			if stored.Tag != expectedOldTag {
				return ErrInboundTagStale
			}
			if reason != "" {
				return inboundTagValidationError(reason)
			}
			if newTag == stored.Tag {
				return nil
			}

			current, settingRow, err := readXrayTemplateForUpdate(tx)
			if err != nil {
				return err
			}
			if current != snapshot {
				return errXrayTemplateSnapshotChanged
			}
			taken, err := tagExistsOn(tx, newTag, inboundID, current)
			if err != nil {
				return err
			}
			if taken {
				return ErrInboundTagInUse
			}
			updated, refsChanged, err := rewriteInboundTagRefs(prepared, stored.Tag, newTag)
			if err != nil {
				return err
			}
			result := tx.Model(&model.Inbound{}).
				Where("id = ? AND tag = ?", inboundID, expectedOldTag).
				UpdateColumn("tag", newTag)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return ErrInboundTagStale
			}
			if refsChanged {
				if err := writeXrayTemplateTx(tx, settingRow, updated); err != nil {
					return err
				}
				templateChanged = true
			}
			attemptChanged = true
			needRestart = refsChanged
			return nil
		})
		if errors.Is(err, errXrayTemplateSnapshotChanged) {
			continue
		}
		if err != nil {
			return false, err
		}
		if !attemptChanged {
			return false, nil
		}
		InvalidateInboundSettingsCache(inboundID)
		InvalidateSubData()
		if templateChanged {
			InvalidateSettingKey(xrayTemplateSettingKey)
		}
		if needRestart {
			xrayState.noteConfigChange()
		}
		return needRestart, nil
	}
	return false, ErrXrayTemplateConflict
}

func normalizeInboundTag(raw string) (string, string) {
	tag := strings.TrimSpace(raw)
	switch {
	case tag == "":
		return "", inboundTagReasonBlank
	case len(tag) > maxInboundTagLength:
		return "", inboundTagReasonTooLong
	default:
		return tag, ""
	}
}

func inboundTagValidationError(reason string) error {
	switch reason {
	case inboundTagReasonBlank:
		return ErrInboundTagBlank
	case inboundTagReasonTooLong:
		return ErrInboundTagTooLong
	case inboundTagReasonInUse:
		return ErrInboundTagInUse
	default:
		return common.NewErrorf("invalid inbound tag (%s)", reason)
	}
}

func getInboundTagMeta(db *gorm.DB, id int) (*inboundTagMeta, error) {
	meta := &inboundTagMeta{}
	err := db.Table("inbounds").
		Select("id", "user_id", "tag", "node_id", "enable", "protocol").
		Where("id = ?", id).
		First(meta).Error
	if err != nil {
		return nil, err
	}
	return meta, nil
}

// readXrayTemplateForUpdate locks the settings row so a concurrent template
// writer cannot slip between our read and the reference rewrite.
func readXrayTemplateForUpdate(tx *gorm.DB) (string, *model.Setting, error) {
	var setting model.Setting
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("key = ?", xrayTemplateSettingKey).
		First(&setting).Error
	if database.IsNotFound(err) {
		return defaultValueMap[xrayTemplateSettingKey], nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	return setting.Value, &setting, nil
}

func writeXrayTemplateTx(tx *gorm.DB, setting *model.Setting, value string) error {
	if setting == nil {
		return tx.Create(&model.Setting{Key: xrayTemplateSettingKey, Value: value}).Error
	}
	if setting.Value == value {
		return nil
	}
	return tx.Model(setting).Update("value", value).Error
}
