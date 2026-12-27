package controller

import (
	"errors"
	"fmt"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/virtualtunnel"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
	"github.com/mhsanaei/3x-ui/v3/internal/web/websocket"

	"github.com/gin-gonic/gin"
)

func virtualInboundTag(dbInbound *model.Inbound) string {
	tag := strings.TrimSpace(dbInbound.Tag)
	base := fmt.Sprintf("in-%d-%s", dbInbound.Port, dbInbound.Protocol)
	if tag == "" {
		tag = base
	}
	for suffix := 2; ; suffix++ {
		var count int64
		if err := database.GetDB().Model(&model.Inbound{}).Where("tag = ? AND id <> ?", tag, dbInbound.Id).Count(&count).Error; err == nil && count == 0 {
			return tag
		}
		tag = fmt.Sprintf("%s-%d", base, suffix)
	}
}

func virtualInboundReplyError(c *gin.Context, err error) {
	jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
}

func virtualInboundNodeError(protocol model.Protocol) error {
	return fmt.Errorf("%s inbounds cannot be assigned to a node", protocol)
}

func (a *InboundController) addVirtualInbound(c *gin.Context, inbound *model.Inbound, userID int) {
	if inbound.NodeID != nil {
		virtualInboundReplyError(c, virtualInboundNodeError(inbound.Protocol))
		return
	}
	inbound.Id = 0
	if err := virtualtunnel.ValidateInbound(inbound); err != nil {
		virtualInboundReplyError(c, err)
		return
	}
	if err := a.inboundService.CheckInboundPortConflict(inbound); err != nil {
		virtualInboundReplyError(c, err)
		return
	}
	inbound.UserId = userID
	inbound.NodeID = nil
	inbound.Tag = virtualInboundTag(inbound)
	if err := database.GetDB().Create(inbound).Error; err != nil {
		virtualInboundReplyError(c, err)
		return
	}
	if _, err := virtualtunnel.PrepareInbound(inbound); err != nil {
		_ = database.GetDB().Delete(&model.Inbound{}, inbound.Id).Error
		virtualtunnel.CleanupInbound(inbound.Id)
		virtualInboundReplyError(c, err)
		return
	}
	if inbound.Enable {
		if err := virtualtunnel.StartInbound(inbound); err != nil {
			_ = database.GetDB().Delete(&model.Inbound{}, inbound.Id).Error
			virtualtunnel.CleanupInbound(inbound.Id)
			virtualInboundReplyError(c, fmt.Errorf("failed to start tunnel: %w", err))
			return
		}
	}
	jsonObj(c, inbound, nil)
	a.broadcastInboundsUpdate(userID)
}

func (a *InboundController) updateVirtualInbound(c *gin.Context, id int, inbound *model.Inbound) {
	var stored model.Inbound
	if err := database.GetDB().First(&stored, id).Error; err != nil {
		virtualInboundReplyError(c, err)
		return
	}
	if !virtualtunnel.IsVirtualInboundProtocol(stored.Protocol) {
		virtualInboundReplyError(c, errors.New("inbound is not a virtual tunnel"))
		return
	}
	if !virtualtunnel.IsVirtualInboundProtocol(inbound.Protocol) {
		virtualInboundReplyError(c, errors.New("virtual tunnel protocol can not be changed here"))
		return
	}
	if stored.NodeID != nil || inbound.NodeID != nil {
		virtualInboundReplyError(c, virtualInboundNodeError(stored.Protocol))
		return
	}
	inbound.Id = id
	inbound.UserId = stored.UserId
	inbound.NodeID = nil
	if inbound.Tag == "" {
		inbound.Tag = stored.Tag
	}
	inbound.Tag = virtualInboundTag(inbound)
	if err := virtualtunnel.ValidateInbound(inbound); err != nil {
		virtualInboundReplyError(c, err)
		return
	}
	if err := a.inboundService.CheckInboundPortConflict(inbound); err != nil {
		virtualInboundReplyError(c, err)
		return
	}
	// A protocol switch must not keep the previous daemon's keys and configs.
	if stored.Protocol != inbound.Protocol {
		virtualtunnel.CleanupInbound(id)
	}
	_, prepErr := virtualtunnel.PrepareInbound(inbound)
	if prepErr != nil {
		virtualInboundReplyError(c, prepErr)
		return
	}
	updates := map[string]any{
		"remark": inbound.Remark, "port": inbound.Port, "listen": inbound.Listen, "protocol": inbound.Protocol,
		"settings": inbound.Settings, "stream_settings": inbound.StreamSettings, "sniffing": inbound.Sniffing,
		"enable": inbound.Enable, "tag": inbound.Tag, "expiry_time": inbound.ExpiryTime, "total": inbound.Total,
		"traffic_reset": inbound.TrafficReset, "traffic_reset_day": inbound.TrafficResetDay,
		"share_addr_strategy": inbound.ShareAddrStrategy, "share_addr": inbound.ShareAddr,
	}
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", id).Updates(updates).Error; err != nil {
		virtualInboundReplyError(c, err)
		return
	}
	if inbound.Enable {
		if err := virtualtunnel.RestartInbound(inbound); err != nil {
			virtualInboundReplyError(c, fmt.Errorf("updated but failed to start: %w", err))
			return
		}
	} else if err := virtualtunnel.StopInbound(id); err != nil {
		virtualInboundReplyError(c, err)
		return
	}
	jsonObj(c, inbound, nil)
	if user := sessionUserIDFromContext(c); user > 0 {
		a.broadcastInboundsUpdate(user)
	}
}

func (a *InboundController) setVirtualInboundEnabled(c *gin.Context, id int, enable bool) bool {
	var stored model.Inbound
	if err := database.GetDB().First(&stored, id).Error; err != nil {
		return false
	}
	if !virtualtunnel.IsVirtualInboundProtocol(stored.Protocol) {
		return false
	}
	if enable {
		if err := virtualtunnel.ValidateInbound(&stored); err != nil {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
			c.Abort()
			return true
		}
		if err := virtualtunnel.StartInbound(&stored); err != nil {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
			c.Abort()
			return true
		}
	} else if err := virtualtunnel.StopInbound(id); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		c.Abort()
		return true
	}
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", id).Update("enable", enable).Error; err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		c.Abort()
		return true
	}
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundUpdateSuccess"), nil)
	websocket.BroadcastInvalidate(websocket.MessageTypeInbounds)
	return true
}

func (a *InboundController) delVirtualInbound(c *gin.Context, id int) bool {
	var stored model.Inbound
	if err := database.GetDB().First(&stored, id).Error; err != nil {
		return false
	}
	if !virtualtunnel.IsVirtualInboundProtocol(stored.Protocol) {
		return false
	}
	virtualtunnel.CleanupInbound(id)
	if err := database.GetDB().Delete(&model.Inbound{}, id).Error; err != nil {
		virtualInboundReplyError(c, err)
		c.Abort()
		return true
	}
	_ = database.GetDB().Where("inbound_id = ?", id).Delete(&model.ClientInbound{}).Error
	jsonObj(c, id, nil)
	if user := sessionUserIDFromContext(c); user > 0 {
		a.broadcastInboundsUpdate(user)
	}
	return true
}

func sessionUserIDFromContext(c *gin.Context) int {
	if user := session.GetLoginUser(c); user != nil {
		return user.Id
	}
	return 0
}
