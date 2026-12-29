package email

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/mail"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	goi18n "github.com/nicksnyder/go-i18n/v2/i18n"
	"golang.org/x/text/language"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func TestBuildMessageIsRFC5322(t *testing.T) {
	raw := buildMessage("panel@example.com", "3x-ui", []string{"a@example.com", "b@example.com"}, "Тест", "<b>hi</b>")

	msg, err := mail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("message does not parse as RFC 5322: %v", err)
	}

	from, err := mail.ParseAddress(msg.Header.Get("From"))
	if err != nil {
		t.Fatalf("From header does not parse: %v", err)
	}
	if from.Name != "3x-ui" || from.Address != "panel@example.com" {
		t.Errorf("From = %q <%q>, want name %q addr %q", from.Name, from.Address, "3x-ui", "panel@example.com")
	}

	if _, err := msg.Header.Date(); err != nil {
		t.Errorf("Date header missing or unparseable: %v", err)
	}

	id := msg.Header.Get("Message-ID")
	if !strings.HasPrefix(id, "<") || !strings.HasSuffix(id, "@example.com>") {
		t.Errorf("Message-ID = %q, want <token@example.com>", id)
	}

	subject, err := (&mime.WordDecoder{}).DecodeHeader(msg.Header.Get("Subject"))
	if err != nil {
		t.Fatalf("Subject does not decode: %v", err)
	}
	if subject != "Тест" {
		t.Errorf("Subject = %q, want %q", subject, "Тест")
	}

	body, _ := io.ReadAll(msg.Body)
	if string(body) != "<b>hi</b>" {
		t.Errorf("body = %q, want %q", body, "<b>hi</b>")
	}
}

func TestBuildMessageFromWithoutName(t *testing.T) {
	raw := buildMessage("panel@example.com", "", []string{"a@example.com"}, "s", "b")
	msg, err := mail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	from, err := mail.ParseAddress(msg.Header.Get("From"))
	if err != nil {
		t.Fatalf("From header does not parse: %v", err)
	}
	if from.Name != "" || from.Address != "panel@example.com" {
		t.Errorf("From = %q <%q>, want bare addr", from.Name, from.Address)
	}
}

func serveFakeSMTP(conn net.Conn, record func(string)) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	fmt.Fprint(conn, "220 fake ready\r\n")
	inData := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		record(line)
		if inData {
			if line == "." {
				inData = false
				fmt.Fprint(conn, "250 ok\r\n")
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "DATA"):
			inData = true
			fmt.Fprint(conn, "354 send\r\n")
		case strings.HasPrefix(line, "QUIT"):
			fmt.Fprint(conn, "221 bye\r\n")
			return
		default:
			fmt.Fprint(conn, "250 ok\r\n")
		}
	}
}

func startFakeSMTPServer(t *testing.T) (string, func() []string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var mu sync.Mutex
	var lines []string
	record := func(line string) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, line)
	}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			serveFakeSMTP(conn, record)
		}
	}()

	return ln.Addr().String(), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
}

func TestSendUsesBareAddressFromNameAddrSmtpFrom(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))

	addr, recordedLines := startFakeSMTPServer(t)
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}

	settingService := service.SettingService{}
	mustSet := func(name string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("set %s: %v", name, err)
		}
	}
	mustSet("host", settingService.SetSmtpHost(host))
	mustSet("port", settingService.SetSmtpPort(port))
	mustSet("from", settingService.SetSmtpFrom("3x-ui Panel <panel@example.com>"))
	mustSet("to", settingService.SetSmtpTo("admin@example.com"))
	mustSet("encryption", settingService.SetSmtpEncryptionType("none"))

	if err := NewEmailService(settingService).Send("subject", "<b>hi</b>"); err != nil {
		t.Fatalf("send: %v", err)
	}

	var mailFrom, fromHeader string
	for _, line := range recordedLines() {
		if strings.HasPrefix(line, "MAIL FROM:") {
			mailFrom = line
		}
		if strings.HasPrefix(line, "From: ") {
			fromHeader = line
		}
	}
	if want := "MAIL FROM:<panel@example.com>"; mailFrom != want {
		t.Errorf("envelope sender = %q, want %q", mailFrom, want)
	}
	if want := `From: "3x-ui Panel" <panel@example.com>`; fromHeader != want {
		t.Errorf("from header = %q, want %q", fromHeader, want)
	}
}

func TestConnectionReportsMissingFrom(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))

	settingService := service.SettingService{}
	mustSet := func(name string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("set %s: %v", name, err)
		}
	}
	mustSet("host", settingService.SetSmtpHost("127.0.0.1"))
	mustSet("port", settingService.SetSmtpPort(1))
	mustSet("to", settingService.SetSmtpTo("admin@example.com"))
	mustSet("encryption", settingService.SetSmtpEncryptionType("none"))

	got := NewEmailService(settingService).TestConnection()
	want := SMTPTestResult{Success: false, Stage: "send", Message: "smtpFromNotConfigured"}
	if got != want {
		t.Errorf("TestConnection() = %+v, want %+v", got, want)
	}
}

func TestBuildMessageStripsHeaderInjection(t *testing.T) {
	raw := buildMessage(
		"panel@example.com\r\nBcc: evil@example.com",
		"Name\r\nX-Evil: 1",
		[]string{"a@example.com"}, "s", "b",
	)
	msg, err := mail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := msg.Header.Get("Bcc"); got != "" {
		t.Errorf("injected Bcc header leaked: %q", got)
	}
	if got := msg.Header.Get("X-Evil"); got != "" {
		t.Errorf("injected X-Evil header leaked: %q", got)
	}
}

// Every Message this file emits is rendered by the frontend under a single
// "pages.settings." prefix, so a key that carries its own resolves to nothing
// and the alert shows the raw key instead of the classified reason.
func TestClassifySMTPErrorReturnsUnprefixedKeys(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"auth", errors.New("535 5.7.8 Authentication credentials invalid"), "smtpErrorAuth"},
		{"starttls", errors.New("534 must issue a STARTTLS command first"), "smtpErrorStarttls"},
		{"refused", errors.New("dial tcp 127.0.0.1:25: connection refused"), "smtpErrorRefused"},
		{"timeout", errors.New("i/o timeout"), "smtpErrorTimeout"},
		{"relay", errors.New("550 relay not permitted"), "smtpErrorRelay"},
		{"eof", errors.New("unexpected EOF"), "smtpErrorEof"},
		{"unknown", errors.New("something nobody classified"), "smtpErrorUnknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifySMTPError(tc.err)
			if got != tc.want {
				t.Fatalf("classifySMTPError = %q, want %q", got, tc.want)
			}
			if strings.HasPrefix(got, "pages.settings.") {
				t.Fatalf("key %q carries the prefix the frontend adds, so it resolves to nothing", got)
			}
		})
	}
}

// alertSubscriber mails the given events to the fake server, in the en-US text the panel ships.
func alertSubscriber(t *testing.T, events string) (*Subscriber, func() []string) {
	t.Helper()
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	bundle := goi18n.NewBundle(language.MustParse("en-US"))
	bundle.RegisterUnmarshalFunc("json", json.Unmarshal)
	if _, err := bundle.LoadMessageFile(filepath.Join("..", "..", "translation", "en-US.json")); err != nil {
		t.Fatal(err)
	}
	orig := locale.SwapBotLocalizer(goi18n.NewLocalizer(bundle, "en-US"))
	t.Cleanup(func() { locale.SwapBotLocalizer(orig) })

	addr, recordedLines := startFakeSMTPServer(t)
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	settingService := service.SettingService{}
	for name, err := range map[string]error{
		"enable":     settingService.SetSmtpEnable(true),
		"events":     settingService.SetSmtpEnabledEvents(events),
		"host":       settingService.SetSmtpHost(host),
		"port":       settingService.SetSmtpPort(port),
		"from":       settingService.SetSmtpFrom("panel@example.com"),
		"to":         settingService.SetSmtpTo("admin@example.com"),
		"encryption": settingService.SetSmtpEncryptionType("none"),
	} {
		if err != nil {
			t.Fatalf("set %s: %v", name, err)
		}
	}
	return NewSubscriber(settingService, NewEmailService(settingService)), recordedLines
}

// A client email is operator text inside an HTML body, so it must stay text.
// The mail is rendered with the en-US file the panel ships.
func TestSubscriberMailsTheHeavyClientsOfOneCheck(t *testing.T) {
	subscriber, recordedLines := alertSubscriber(t, "client.traffic.high")
	subscriber.HandleEvent(eventbus.Event{
		Type:   eventbus.EventClientTrafficHigh,
		Source: "a<b>",
		Data: &eventbus.ClientTrafficData{
			Clients: []eventbus.ClientTrafficUsage{{Email: "a<b>", Bytes: 7 << 30}, {Email: "bob", Bytes: 5<<30 + 512<<20}},
			More:    3, LimitMB: 5000, Minutes: 30,
		},
	})

	lines := recordedLines()
	var subject string
	for _, line := range lines {
		if rest, found := strings.CutPrefix(line, "Subject: "); found {
			decoded, err := new(mime.WordDecoder).DecodeHeader(rest)
			if err != nil {
				t.Fatal(err)
			}
			subject = decoded
		}
	}
	if want := " Client traffic over 5000 MB within 30 minutes"; !strings.HasSuffix(subject, want) {
		t.Errorf("subject = %q, want it to end with %q", subject, want)
	}
	const body = `<p><b>Status:</b> <span style="color:orange">HIGH</span></p>` +
		`<p><b>a&lt;b&gt;:</b> 7.00GB</p><p><b>bob:</b> 5.50GB</p><p>…and 3 more</p>`
	if !slices.Contains(lines, body) {
		t.Errorf("mail body has no line %q\ngot:\n%s", body, strings.Join(lines, "\n"))
	}
}

// A name or an error with < or & in it lost a part of itself in the mail, and took the text after it along.
func TestSubscriberMailsNamesAndErrorsAsText(t *testing.T) {
	const raw, shown = `edge<1> & "co"`, `edge&lt;1&gt; &amp; &#34;co&#34;`
	for _, tc := range []struct {
		kind  eventbus.EventType
		data  any
		lines []string
	}{
		{eventbus.EventNodeDown, &eventbus.NodeHealthData{ProbeError: raw}, []string{"Node " + shown + " is DOWN", "<b>Node:</b> " + shown, "<b>Error:</b> " + shown}},
		{eventbus.EventNodeUp, nil, []string{"Node " + shown + " is UP", "<b>Node:</b> " + shown}},
		{eventbus.EventOutboundDown, &eventbus.OutboundHealthData{Error: raw}, []string{"Outbound " + shown + " is DOWN", "<b>Outbound:</b> " + shown, "<b>Error:</b> " + shown}},
		{eventbus.EventOutboundUp, nil, []string{"Outbound " + shown + " is UP", "<b>Outbound:</b> " + shown}},
		{eventbus.EventXrayCrash, raw, []string{"<b>Error:</b> " + shown}},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			subscriber, recordedLines := alertSubscriber(t, string(tc.kind))
			subscriber.HandleEvent(eventbus.Event{Type: tc.kind, Source: raw, Data: tc.data})
			body := strings.Join(recordedLines(), "\n")
			for _, line := range tc.lines {
				if !strings.Contains(body, line) {
					t.Errorf("mail has no %q\ngot:\n%s", line, body)
				}
			}
			if !strings.Contains(body, `<span style="color:`) {
				t.Errorf("the state lost its colour:\n%s", body)
			}
		})
	}
}

// The bus paces these; dropped here as well, the outage that lasts would never be told.
func TestASecondOutageIsNotDroppedAsARepeat(t *testing.T) {
	subscriber, recordedLines := alertSubscriber(t, "node.down,node.up")
	for _, kind := range []eventbus.EventType{eventbus.EventNodeDown, eventbus.EventNodeUp, eventbus.EventNodeDown} {
		subscriber.HandleEvent(eventbus.Event{Type: kind, Source: "node-a"})
	}
	mails := 0
	for _, line := range recordedLines() {
		if strings.HasPrefix(line, "Subject: ") {
			mails++
		}
	}
	if mails != 3 {
		t.Fatalf("%d mails for down, up and down, want 3", mails)
	}
}
