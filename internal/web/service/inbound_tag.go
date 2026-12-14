package service

import (
	"fmt"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
)

const (
	maxInboundTagLength = 128

	inboundTagReasonTooLong = "too-long"
	inboundTagReasonInUse   = "in-use"
)

// InboundTagChangeCheck reports whether an advisory tag preview is usable and
// how many template references a save would rewrite.
type InboundTagChangeCheck struct {
	Unchanged bool   `json:"unchanged" example:"false"`
	Valid     bool   `json:"valid" example:"true"`
	Reason    string `json:"reason"`
	// RoutingRefs counts rules on this panel that reference the current tag.
	RoutingRefs int `json:"routingRefs" example:"2"`
	// LoopbackRefs counts loopback outbounds whose inboundTag is the current tag.
	LoopbackRefs int `json:"loopbackRefs" example:"1"`
}

// CheckTagChange is a read-only advisory preview for the existing inbound
// editor. An empty target is valid because the save path generates one.
func (s *InboundService) CheckTagChange(userID, inboundID int, newTag string) (*InboundTagChangeCheck, error) {
	var meta struct {
		UserId int    `gorm:"column:user_id"`
		Tag    string `gorm:"column:tag"`
	}
	err := database.GetDB().Table("inbounds").
		Select("user_id", "tag").
		Where("id = ?", inboundID).
		First(&meta).Error
	if err != nil {
		return nil, err
	}
	if meta.UserId != userID {
		return nil, fmt.Errorf("inbound %d not found", inboundID)
	}

	check := &InboundTagChangeCheck{}
	template, err := (&SettingService{}).GetXrayConfigTemplate()
	if err != nil {
		return nil, err
	}
	check.RoutingRefs, check.LoopbackRefs, err = inboundTagRefCounts(template, meta.Tag)
	if err != nil {
		return nil, err
	}
	if newTag == "" {
		check.Valid = true
		return check, nil
	}
	if newTag == meta.Tag {
		check.Unchanged = true
		check.Valid = true
		return check, nil
	}
	if len(newTag) > maxInboundTagLength {
		check.Reason = inboundTagReasonTooLong
		return check, nil
	}
	taken, err := s.tagExists(newTag, inboundID)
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
