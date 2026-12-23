package email

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	goi18n "github.com/nicksnyder/go-i18n/v2/i18n"
	"golang.org/x/text/language"

	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
)

func TestFormatMessageSubLeakDetectedEscapesAndHidesSource(t *testing.T) {
	bundle := goi18n.NewBundle(language.MustParse("en-US"))
	bundle.RegisterUnmarshalFunc("json", json.Unmarshal)
	if _, err := bundle.LoadMessageFile(filepath.Join("..", "..", "translation", "en-US.json")); err != nil {
		t.Fatal(err)
	}
	orig := locale.SwapBotLocalizer(goi18n.NewLocalizer(bundle, "en-US"))
	t.Cleanup(func() { locale.SwapBotLocalizer(orig) })

	subject, body := (&Subscriber{}).formatMessage(eventbus.Event{
		Type:   eventbus.EventSubLeakDetected,
		Source: "raw-secret-subid-123",
		Data: &eventbus.SubLeakData{
			Fingerprint:           "0123456789abcdef",
			Emails:                []string{"alice<b>", "bob", strings.Repeat("y", 300)},
			MoreEmails:            2,
			MoreEmailsApprox:      true,
			DistinctIPs:           7,
			DistinctIPsLowerBound: true,
			LimitIPs:              5,
			WindowHours:           24,
			SampleIPs:             []string{"198.51.100.1"},
		},
	})
	if strings.Contains(subject+body, "raw-secret-subid-123") {
		t.Fatal("email disclosed raw event Source")
	}
	for _, want := range []string{
		"Suspected subscription sharing: 7+ distinct addresses (limit 5) within 24 hours",
		"<b>Fingerprint:</b> 0123456789abcdef",
		"alice&lt;b&gt;, bob, yyy",
		"(+2 approx)",
		"<b>IPs:</b> 198.51.100.1",
	} {
		if !strings.Contains(subject+body, want) {
			t.Errorf("email missing %q\nsubject: %s\nbody: %s", want, subject, body)
		}
	}
	if strings.Contains(subject+body, strings.Repeat("y", 129)) {
		t.Fatalf("email did not cap long label:\n%s", body)
	}
}
