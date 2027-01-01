package tgbot

import (
	"encoding/json"
	"html"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"

	"github.com/mymmrac/telego"
	"github.com/nicksnyder/go-i18n/v2/i18n"
	"golang.org/x/text/language"
)

// clientDraftTestChatID is a chat id no other test drives, so the draft this
// test fills cannot leak into them.
const clientDraftTestChatID = -9001

// Regression test: the draft is sent with ParseMode HTML, so Markdown markers
// were rendered literally and an unescaped value could break the whole message.
func TestClientDraftMessageRendersHTML(t *testing.T) {
	draftLocalizer(t, &i18n.Message{ID: "tgbot.screens.wizard", Other: "New client"})
	draft := addClientDrafts.forActor(chatUser{chatID: clientDraftTestChatID, userID: 1})
	t.Cleanup(func() { addClientDrafts.reset(chatUser{chatID: clientDraftTestChatID, userID: 1}) })

	draft.email = "a@b.c"
	draft.comment = "<b>promo</b> & <10 GB>"
	draft.tgID = "42"
	draft.totalGB, draft.limitIP, draft.expiryTime = 0, 0, 0
	draft.receiverInboundIDs = nil

	tb := &Tgbot{}
	out := tb.buildClientDraftMessage(draft, tb.resolveDraftFlow(draft.receiverInboundIDs))

	if !strings.Contains(out, "<b>New client</b>") {
		t.Errorf("draft title is not HTML markup: %q", out)
	}
	if strings.Contains(out, "*New client*") || strings.Contains(out, "`") {
		t.Errorf("draft still carries Markdown markers: %q", out)
	}
	if strings.Contains(out, "<b>promo</b>") {
		t.Errorf("raw comment markup reached the message: %q", out)
	}
	if !strings.Contains(out, html.EscapeString(draft.comment)) {
		t.Errorf("comment is not HTML-escaped: %q", out)
	}
}

// draftLocalizer registers only the messages a wizard test drives, with the
// templates the translation files carry; without it I18n returns the bare key.
func draftLocalizer(t *testing.T, msgs ...*i18n.Message) {
	t.Helper()
	bundle := i18n.NewBundle(language.MustParse("en-US"))
	bundle.RegisterUnmarshalFunc("json", json.Unmarshal)
	_ = bundle.AddMessages(language.MustParse("en-US"), msgs...)
	orig := locale.SwapBotLocalizer(i18n.NewLocalizer(bundle, "en-US"))
	t.Cleanup(func() { locale.SwapBotLocalizer(orig) })
}

// Regression test: the wizard's own prompts are HTML-parsed as well, so the
// draft value they echo has to be escaped exactly like the draft card.
func TestAddClientPromptsEscapeDraftValues(t *testing.T) {
	draftLocalizer(t,
		&i18n.Message{ID: "tgbot.messages.email_prompt", Other: "📧 Default Email: {{ .ClientEmail }}\n\nEnter your email."},
		&i18n.Message{ID: "tgbot.messages.comment_prompt", Other: "💬 Default Comment: {{ .ClientComment }}\n\nEnter your comment."},
	)
	url, texts := draftTexts(t)
	swapTestBot(t, url)

	draft := addClientDrafts.forActor(chatUser{chatID: 1, userID: 1})
	origRunning := isRunning
	t.Cleanup(func() {
		addClientDrafts.reset(chatUser{chatID: 1, userID: 1})
		isRunning = origRunning
	})
	isRunning = true

	cases := []struct {
		name  string
		data  string
		value string
	}{
		{"email prompt", "add_client_ch_default_email", "long<name>@example.com"},
		{"comment prompt", "add_client_ch_default_comment", "promo <b>tag</b>"},
	}
	tb := &Tgbot{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			draft.email, draft.comment = tc.value, tc.value

			tb.answerCallback(&telego.CallbackQuery{
				ID:      "q1",
				From:    telego.User{ID: 1},
				Data:    tc.data,
				Message: &telego.Message{Chat: telego.Chat{ID: 1}},
			}, true) // admin

			sent := texts(1)
			if len(sent) == 0 {
				t.Fatalf("no prompt was sent for %s", tc.data)
			}
			got := sent[len(sent)-1]
			if strings.Contains(got, tc.value) {
				t.Errorf("prompt = %q, want the draft value escaped", got)
			}
			if !strings.Contains(got, html.EscapeString(tc.value)) {
				t.Errorf("prompt = %q, want it to contain %q", got, html.EscapeString(tc.value))
			}
		})
	}
}

// Regression test: the server report printed the raw Xray state and version
// placeholder, so they stayed English whatever the bot language was.
func TestXrayLabelsAreLocalized(t *testing.T) {
	draftLocalizer(t,
		&i18n.Message{ID: "pages.index.xrayStatusError", Other: "Hata"},
		&i18n.Message{ID: "tgbot.unknown", Other: "Bilinmiyor"},
	)
	tb := &Tgbot{}
	if got := tb.xrayStateLabel(service.Error); got != "Hata" {
		t.Errorf("state label = %q, want the translation", got)
	}
	if got := tb.xrayVersionLabel("Unknown"); got != "Bilinmiyor" {
		t.Errorf("unknown version = %q, want the translation", got)
	}
	if got := tb.xrayVersionLabel("26.10.21"); got != "26.10.21" {
		t.Errorf("real version changed to %q", got)
	}
}

// Regression test: saving a draft with no inbound picked answered that the
// inbounds could not be fetched, which reads like a server fault.
func TestDraftWithoutInboundAsksForOne(t *testing.T) {
	draftLocalizer(t, &i18n.Message{ID: "tgbot.answers.chooseInbound", Other: "Choose an Inbound"})
	err := (&Tgbot{}).validateDraftInboundIDs(nil, draftFlowSnapshot{})
	if err == nil || err.Error() != "Choose an Inbound" {
		t.Errorf("error = %v, want the prompt to choose an inbound", err)
	}
}
