package tgbot

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
)

// noticeServer records sendMessage/sendDocument/editMessageText with the visible body, so a test can
// assert how many messages an event burst produced.
func noticeServer(t *testing.T) (*httptest.Server, func() []apiCall) {
	t.Helper()
	var mu sync.Mutex
	var calls []apiCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		sent := extractSentBody(t, r)
		mu.Lock()
		calls = append(calls, apiCall{Method: method, Payload: map[string]any{
			"text": sent.Text, "chat_id": float64(sent.ChatID),
		}})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch method {
		case "sendMessage", "sendDocument", "sendPhoto":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{
				"message_id": 77, "date": 0, "chat": map[string]any{"id": sent.ChatID, "type": "private"},
			}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{
				"message_id": 77, "date": 0, "chat": map[string]any{"id": sent.ChatID, "type": "private"},
			}})
		}
	}))
	return srv, func() []apiCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]apiCall(nil), calls...)
	}
}

// Regression test: the same event twice must edit its live card, not post a
// second message — a flapping outbound used to bury the chat.
func TestRepeatedEventEditsItsLiveCard(t *testing.T) {
	srv, calls := noticeServer(t)
	swapTestBot(t, srv.URL)
	defer srv.Close()
	setTestAdmins(t, 1)
	notices.reset()

	tb := initReportDB(t)
	event := eventbus.Event{Type: eventbus.EventOutboundDown, Source: "nl-node"}

	tb.liveNotice(1, "outbound_down:nl-node", "Outbound nl-node is DOWN")
	tb.liveNotice(1, "outbound_down:nl-node", "Outbound nl-node is DOWN")
	tb.liveNotice(1, "outbound_down:nl-node", "Outbound nl-node is DOWN")

	got := calls()
	if n := countMethod(got, "sendMessage"); n != 1 {
		t.Errorf("sendMessage = %d, want 1: repeats must edit, not post (calls: %v)", n, methods(got))
	}
	if n := countMethod(got, "editMessageText"); n != 2 {
		t.Errorf("editMessageText = %d, want 2: each repeat redraws the card", n)
	}
	_ = event
}

// A different kind of event gets its own card: they tell unrelated stories.
func TestDifferentEventKindsKeepSeparateCards(t *testing.T) {
	srv, calls := noticeServer(t)
	swapTestBot(t, srv.URL)
	defer srv.Close()
	setTestAdmins(t, 1)
	notices.reset()

	tb := initReportDB(t)
	tb.liveNotice(1, "outbound_down:a", "A is DOWN")
	tb.liveNotice(1, "xray_crash:x", "Xray crashed")

	if n := countMethod(calls(), "sendMessage"); n != 2 {
		t.Errorf("sendMessage = %d, want 2: unrelated events need their own cards", n)
	}
}

func TestNoticeStoreBoundsAndExpiresItsCards(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	store := &noticeStore{notices: map[noticeKey]noticeState{}, now: func() time.Time { return now }}
	for i := 0; i < noticeStoreMaxEntries+50; i++ {
		store.put(noticeKey{chatID: int64(i%7 + 1), kind: fmt.Sprintf("login.attempt:ip%04d", i)}, noticeState{
			msgID: i + 1, body: "login", count: 1, at: now.Add(time.Duration(i) * time.Millisecond),
		})
	}
	if got := len(store.notices); got != noticeStoreMaxEntries {
		t.Fatalf("notice store = %d entries, want the cap %d", got, noticeStoreMaxEntries)
	}
	if _, ok := store.notices[noticeKey{chatID: 1, kind: "login.attempt:ip0000"}]; ok {
		t.Fatal("the oldest card survived the cap")
	}
	now = now.Add(noticeStoreTTL + time.Minute)
	store.put(noticeKey{chatID: 1, kind: "node.down:fresh"}, noticeState{msgID: 50000, body: "down", count: 1, at: now})
	if got := len(store.notices); got != 1 {
		t.Fatalf("expired notices retained: %d entries", got)
	}
	if _, ok := store.get(noticeKey{chatID: 2, kind: "login.attempt:ip0057"}); ok {
		t.Fatal("expired notice still returned by get")
	}
}

// The backup must arrive as one message: the file carries the summary.
func TestBackupArrivesAsOneMessageWithACaption(t *testing.T) {
	srv, calls := noticeServer(t)
	swapTestBot(t, srv.URL)
	defer srv.Close()
	notices.reset()

	tb := initReportDB(t)
	tb.sendBackupFile(1, []byte("db-bytes"), "x-ui.db", "host\nbackup time")

	got := calls()
	sends := 0
	for _, c := range got {
		if c.Method == "sendMessage" || c.Method == "sendDocument" {
			sends++
		}
	}
	if sends != 1 {
		t.Fatalf("messages = %d, want 1 (calls: %v)", sends, methods(got))
	}
	if countMethod(got, "sendDocument") != 1 {
		t.Error("the backup did not travel as a document")
	}
}

// A caption longer than Telegram's limit is cut on a line break, never mid-line.
func TestTrimCaptionCutsOnALineBreak(t *testing.T) {
	body := strings.Repeat("line of a long report\n", 200)
	got := trimCaption(body, botCaptionLimit)
	if len([]rune(got)) > botCaptionLimit {
		t.Fatalf("caption is %d runes, want at most %d", len([]rune(got)), botCaptionLimit)
	}
	if strings.HasSuffix(got, "\n") || strings.HasSuffix(got, "\r") {
		t.Errorf("caption ends on a dangling line break: %q", got[max(0, len(got)-20):])
	}
}

// Hiding a notice forgets its card, so the next event does not edit a message
// the user just deleted.
func TestHiddenNoticeIsForgotten(t *testing.T) {
	srv, _ := noticeServer(t)
	swapTestBot(t, srv.URL)
	defer srv.Close()
	setTestAdmins(t, 1)
	notices.reset()

	tb := initReportDB(t)
	tb.liveNotice(1, "outbound_down:a", "A is DOWN")
	key := noticeKey{chatID: 1, kind: "outbound_down:a"}
	if _, ok := notices.get(key); !ok {
		t.Fatal("the live card was not remembered")
	}
	tb.dropNoticeFor(1, 77)
	if _, ok := notices.get(key); ok {
		t.Error("a hidden notice is still remembered; the next event would edit a deleted message")
	}
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

var _ = io.Discard

// An edit notifies nobody: a node that went down again after a return changed the card of its first outage,
// above the message that it was back.
func TestASecondOutagePostsItsOwnCard(t *testing.T) {
	srv, calls := noticeServer(t)
	swapTestBot(t, srv.URL)
	defer srv.Close()
	setTestAdmins(t, 1)
	tb := initReportDB(t)
	for _, tc := range []struct {
		events         string
		posted, edited int
	}{
		{"node.down,node.up", 3, 1},
		{"node.down", 2, 1},
	} {
		notices.reset()
		if err := tb.settingService.SetTgEnabledEvents(tc.events); err != nil {
			t.Fatal(err)
		}
		before := calls()
		for _, kind := range []eventbus.EventType{eventbus.EventNodeDown, eventbus.EventNodeUp, eventbus.EventNodeDown, eventbus.EventNodeDown} {
			tb.HandleEvent(eventbus.Event{Type: kind, Source: "nl"})
		}
		got := calls()[len(before):]
		if posted, edited := countMethod(got, "sendMessage"), countMethod(got, "editMessageText"); posted != tc.posted || edited != tc.edited {
			t.Errorf("%s: down, up, down and a repeat posted %d and edited %d, want %d and %d", tc.events, posted, edited, tc.posted, tc.edited)
		}
	}
}

// Nodes told of together return one by one: the next joint outage must not edit the card of the last one.
func TestASecondOutageOfManyNodesPostsItsOwnCard(t *testing.T) {
	srv, calls := noticeServer(t)
	swapTestBot(t, srv.URL)
	defer srv.Close()
	setTestAdmins(t, 1)
	tb := initReportDB(t)
	if err := tb.settingService.SetTgEnabledEvents("node.down,node.up"); err != nil {
		t.Fatal(err)
	}
	notices.reset()
	joint := eventbus.Event{Type: eventbus.EventNodeDown, Source: "n1, n2 (+4)", Sources: []string{"n1", "n2", "n3", "n4", "n5", "n6"}}
	one := func(kind eventbus.EventType, name string) eventbus.Event {
		return eventbus.Event{Type: kind, Source: name}
	}
	for i, step := range []struct {
		event  eventbus.Event
		method string
	}{
		{joint, "sendMessage"},
		{joint, "editMessageText"},
		{one(eventbus.EventNodeUp, "n6"), "sendMessage"},
		{joint, "sendMessage"},
		{one(eventbus.EventNodeUp, "elsewhere"), "sendMessage"},
		{joint, "editMessageText"},
	} {
		before := len(calls())
		tb.HandleEvent(step.event)
		if got := calls()[before:]; countMethod(got, step.method) != 1 {
			t.Errorf("step %d, %s %s: calls %v, want one %s", i, step.event.Type, step.event.Source, got, step.method)
		}
	}
}
