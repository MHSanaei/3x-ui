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

// InboundTagChangeCheck reports advisory availability for a proposed tag and
// counts of local template references to the inbound's current tag (not a guaranteed rewrite).
type InboundTagChangeCheck struct {
	Unchanged bool   `json:"unchanged" example:"false"`
	Valid     bool   `json:"valid" example:"true"`
	Reason    string `json:"reason"`
	// RoutingRefs counts local routing rules currently referencing the inbound's current tag.
	RoutingRefs int `json:"routingRefs" example:"2"`
	// LoopbackRefs counts local loopback outbounds currently referencing the inbound's current tag.
	LoopbackRefs int `json:"loopbackRefs" example:"1"`
}

// CheckTagChange is a read-only advisory preview for the existing inbound editor;
// newTag length is checked in UTF-8 bytes and empty targets stay valid for auto-generation.
func (s *InboundService) CheckTagChange(userID, inboundID int, newTag string) (*InboundTagChangeCheck, error) {
	var meta struct {
		UserId int    `gorm:"column:user_id"`
		Tag    string `gorm:"column:tag"`
		NodeID *int   `gorm:"column:node_id"`
	}
	err := database.GetDB().Table("inbounds").
		Select("user_id", "tag", "node_id").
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
	taken, err := s.tagExists(newTag, meta.NodeID, inboundID)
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
