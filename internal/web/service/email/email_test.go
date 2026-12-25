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
		conn, err := ln.Accept()
		if err != nil {
			return
		}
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

// A client email is operator text inside an HTML body, so it must stay text.
// The mail is rendered with the en-US file the panel ships.
func TestSubscriberMailsTheHeavyClientsOfOneCheck(t *testing.T) {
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
		"events":     settingService.SetSmtpEnabledEvents("client.traffic.high"),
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

	NewSubscriber(settingService, NewEmailService(settingService)).HandleEvent(eventbus.Event{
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
			if subject, err = new(mime.WordDecoder).DecodeHeader(rest); err != nil {
				t.Fatal(err)
			}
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

func TestTrafficNoticeEscapesSourceInHTMLAndKeepsSubjectOnOneLine(t *testing.T) {
	bundle := goi18n.NewBundle(language.MustParse("en-US"))
	bundle.RegisterUnmarshalFunc("json", json.Unmarshal)
	if _, err := bundle.LoadMessageFile(filepath.Join("..", "..", "translation", "en-US.json")); err != nil {
		t.Fatal(err)
	}
	orig := locale.SwapBotLocalizer(goi18n.NewLocalizer(bundle, "en-US"))
	t.Cleanup(func() { locale.SwapBotLocalizer(orig) })

	subject, body := (&Subscriber{}).formatMessage(eventbus.Event{
		Type: eventbus.EventNodeTrafficFailed, Source: "a<b>\r\nteam", Data: &eventbus.NodeTrafficData{Failures: 3, Tag: "v6<hr>", Reason: "partial"},
	})
	if !strings.HasSuffix(subject, "a<b> team → v6<hr> — The node panel is reachable, but the proxy transfer check failed (3 in a row). · Incomplete transfer") || !strings.Contains(body, "a&lt;b&gt; team → v6&lt;hr&gt;") {
		t.Errorf("subject = %q, body = %q", subject, body)
	}
	subject, body = (&Subscriber{}).formatMessage(eventbus.Event{
		Type: eventbus.EventOutboundTrafficFailed, Source: "v6<hr>\nteam", Data: &eventbus.NodeTrafficData{Failures: 3, Tag: "v6<hr>\nteam", Reason: "partial"},
	})
	if !strings.HasSuffix(subject, "v6<hr> team — The outbound transfer check failed (3 in a row). · Incomplete transfer") || !strings.Contains(body, "<b>Outbound:</b> v6&lt;hr&gt; team") || strings.Contains(body, "→") {
		t.Errorf("outbound subject = %q, body = %q", subject, body)
	}
}
