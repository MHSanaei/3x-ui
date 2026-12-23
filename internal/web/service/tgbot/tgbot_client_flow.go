package tgbot

import (
	"errors"
	"fmt"
	"slices"

	"github.com/mhsanaei/3x-ui/v3/internal/web/service"

	"github.com/mymmrac/telego"
	tu "github.com/mymmrac/telego/telegoutil"
	"gorm.io/gorm"
)

const (
	cbAddClientFlow             = "add_client_ch_default_flow"
	cbAddClientFlowNone         = "add_client_flow_none"
	cbAddClientFlowVision       = "add_client_flow_vision"
	cbAddClientFlowVisionUDP443 = "add_client_flow_vision_udp443"

	draftFlowNone         = ""
	draftFlowVision       = "xtls-rprx-vision"
	draftFlowVisionUDP443 = "xtls-rprx-vision-udp443"
)

type draftFlowSnapshot struct {
	ids     []int
	targets map[int]service.InboundFlowTarget
	errs    map[int]error
}

func (t *Tgbot) resolveDraftFlow(ids []int) draftFlowSnapshot {
	ids = slices.Clone(ids)
	targets, errs := t.inboundService.GetInboundFlowTargets(ids)
	return draftFlowSnapshot{ids: ids, targets: targets, errs: errs}
}

func (s draftFlowSnapshot) target(id int) (service.InboundFlowTarget, error) {
	if err, ok := s.errs[id]; ok && err != nil {
		return service.InboundFlowTarget{}, err
	}
	target, ok := s.targets[id]
	if !ok {
		return service.InboundFlowTarget{}, fmt.Errorf("%w: inbound %d", gorm.ErrRecordNotFound, id)
	}
	return target, nil
}

func (s draftFlowSnapshot) hasErrors() bool {
	for _, id := range s.ids {
		if _, err := s.target(id); err != nil {
			return true
		}
	}
	return false
}

func (s draftFlowSnapshot) hasCapable() bool {
	for _, id := range s.ids {
		if target, err := s.target(id); err == nil && target.FlowCapable {
			return true
		}
	}
	return false
}

func validDraftFlow(flow string) bool {
	switch flow {
	case draftFlowNone, draftFlowVision, draftFlowVisionUDP443:
		return true
	}
	return false
}

func (t *Tgbot) validateDraftInbounds(draft *clientDraft, snap draftFlowSnapshot) error {
	return t.validateDraftInboundIDs(draft.receiverInboundIDs, snap)
}

func (t *Tgbot) validateDraftInboundIDs(ids []int, snap draftFlowSnapshot) error {
	if len(ids) == 0 {
		return errors.New(t.I18nBot("tgbot.answers.getInboundsFailed"))
	}
	var errs []error
	for _, id := range ids {
		target, err := snap.target(id)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				errs = append(errs, fmt.Errorf("%s (#%d): %w", t.I18nBot("tgbot.answers.inboundUnavailable"), id, err))
			} else {
				errs = append(errs, fmt.Errorf("%s (#%d): %w", t.I18nBot("tgbot.answers.getInboundsFailed"), id, err))
			}
			continue
		}
		if addClientExcludedProtocols[target.Protocol] {
			errs = append(errs, fmt.Errorf("%s (#%d)", t.I18nBot("tgbot.answers.inboundCannotHostClients"), id))
		}
	}
	return errors.Join(errs...)
}

func (t *Tgbot) reconcileDraftFlow(draft *clientDraft, snap draftFlowSnapshot) bool {
	if draft.flow == draftFlowNone || snap.hasErrors() {
		return false
	}
	if !validDraftFlow(draft.flow) || !snap.hasCapable() {
		draft.flow = draftFlowNone
		return true
	}
	return false
}

func (t *Tgbot) draftFlowLabel(flow string) string {
	if flow == draftFlowNone {
		return t.I18nBot("tgbot.messages.flow_none")
	}
	return flow
}

func (t *Tgbot) flowPickerKeyboard(draft *clientDraft) *telego.InlineKeyboardMarkup {
	option := func(flow, data string) telego.InlineKeyboardButton {
		mark := "☐"
		if draft.flow == flow {
			mark = "✅"
		}
		return tu.InlineKeyboardButton(mark + " " + t.draftFlowLabel(flow)).WithCallbackData(t.encodeQuery(data))
	}
	return tu.InlineKeyboard(
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.cancel")).WithCallbackData("add_client_default_info"),
		),
		tu.InlineKeyboardRow(option(draftFlowNone, cbAddClientFlowNone)),
		tu.InlineKeyboardRow(option(draftFlowVision, cbAddClientFlowVision)),
		tu.InlineKeyboardRow(option(draftFlowVisionUDP443, cbAddClientFlowVisionUDP443)),
	)
}

func (t *Tgbot) openDraftFlowPicker(q *telego.CallbackQuery, draft *clientDraft, chatID int64) {
	snap := t.resolveDraftFlow(draft.receiverInboundIDs)
	if err := t.validateDraftInbounds(draft, snap); err != nil {
		t.sendCallbackAnswerTgBot(q.ID, err.Error())
		t.addClientWithSnapshot(chatID, draft, "", snap, q.Message.GetMessageID())
		return
	}
	if t.reconcileDraftFlow(draft, snap) {
		t.sendCallbackAnswerTgBot(q.ID, t.I18nBot("tgbot.messages.flow_cleared"))
		t.addClientWithSnapshot(chatID, draft, "", snap, q.Message.GetMessageID())
		return
	}
	if !snap.hasCapable() {
		t.sendCallbackAnswerTgBot(q.ID, t.I18nBot("tgbot.messages.flow_not_applicable"))
		t.addClientWithSnapshot(chatID, draft, "", snap, q.Message.GetMessageID())
		return
	}
	t.answerSilent(q.ID)
	t.renderDraftPickerWithSnapshot(chatID, draft, t.flowPickerKeyboard(draft).InlineKeyboard, snap)
}

func (t *Tgbot) chooseDraftFlow(q *telego.CallbackQuery, draft *clientDraft, chatID int64, flow string) {
	snap := t.resolveDraftFlow(draft.receiverInboundIDs)
	if err := t.validateDraftInbounds(draft, snap); err != nil {
		t.sendCallbackAnswerTgBot(q.ID, err.Error())
		t.addClientWithSnapshot(chatID, draft, "", snap, q.Message.GetMessageID())
		return
	}
	if !snap.hasCapable() {
		switch {
		case t.reconcileDraftFlow(draft, snap):
			t.sendCallbackAnswerTgBot(q.ID, t.I18nBot("tgbot.messages.flow_cleared"))
		case flow == draftFlowNone:
			t.sendCallbackAnswerTgBot(q.ID, t.I18nBot("tgbot.messages.flow_not_applicable"))
		default:
			t.sendCallbackAnswerTgBot(q.ID, t.I18nBot("tgbot.messages.flow_not_supported"))
		}
		t.addClientWithSnapshot(chatID, draft, "", snap, q.Message.GetMessageID())
		return
	}
	if !validDraftFlow(flow) {
		t.sendCallbackAnswerTgBot(q.ID, t.I18nBot("tgbot.answers.errorOperation"))
		return
	}
	draft.flow = flow
	t.addClientWithSnapshot(chatID, draft, "", snap, q.Message.GetMessageID())
	t.sendCallbackAnswerTgBot(q.ID, t.I18nBot("tgbot.answers.successfulOperation"))
}

func (t *Tgbot) toggleDraftAttach(q *telego.CallbackQuery, draft *clientDraft, chatID int64, inboundID int) {
	idx := slices.Index(draft.receiverInboundIDs, inboundID)
	removing := idx >= 0
	previous := slices.Clone(draft.receiverInboundIDs)
	if removing {
		draft.receiverInboundIDs = slices.Delete(draft.receiverInboundIDs, idx, idx+1)
	} else {
		draft.receiverInboundIDs = append(draft.receiverInboundIDs, inboundID)
	}
	snap := t.resolveDraftFlow(draft.receiverInboundIDs)
	if !removing {
		if err := t.validateDraftInboundIDs([]int{inboundID}, snap); err != nil {
			draft.receiverInboundIDs = previous
			t.sendCallbackAnswerTgBot(q.ID, err.Error())
			return
		}
	}
	cleared := t.reconcileDraftFlow(draft, snap)
	picker, err := t.getInboundsAttachPickerWithSnapshot(draft, snap)
	if err != nil {
		t.addClientWithSnapshot(chatID, draft, "", snap)
		t.sendCallbackAnswerTgBot(q.ID, err.Error())
		return
	}
	t.renderDraftPickerWithSnapshot(chatID, draft, picker.InlineKeyboard, snap)
	if cleared {
		t.sendCallbackAnswerTgBot(q.ID, t.I18nBot("tgbot.messages.flow_cleared"))
	} else {
		t.answerSilent(q.ID)
	}
}

func (t *Tgbot) finishDraftAttach(q *telego.CallbackQuery, draft *clientDraft, chatID int64) {
	if len(draft.receiverInboundIDs) == 0 {
		t.sendCallbackAnswerTgBot(q.ID, t.I18nBot("tgbot.answers.getInboundsFailed"))
		return
	}
	snap := t.resolveDraftFlow(draft.receiverInboundIDs)
	if err := t.validateDraftInbounds(draft, snap); err != nil {
		t.sendCallbackAnswerTgBot(q.ID, err.Error())
		picker, pickErr := t.getInboundsAttachPickerWithSnapshot(draft, snap)
		if pickErr == nil {
			t.renderDraftPickerWithSnapshot(chatID, draft, picker.InlineKeyboard, snap)
		} else {
			t.addClientWithSnapshot(chatID, draft, "", snap, q.Message.GetMessageID())
		}
		return
	}
	cleared := t.reconcileDraftFlow(draft, snap)
	t.addClientWithSnapshot(chatID, draft, "", snap, q.Message.GetMessageID())
	if cleared {
		t.sendCallbackAnswerTgBot(q.ID, t.I18nBot("tgbot.messages.flow_cleared"))
	} else {
		t.answerSilent(q.ID)
	}
}
