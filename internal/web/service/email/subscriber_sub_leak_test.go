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

func TestFormatMessageListsEverySubscriptionOfASharingAlert(t *testing.T) {
	bundle := goi18n.NewBundle(language.MustParse("en-US"))
	bundle.RegisterUnmarshalFunc("json", json.Unmarshal)
	if _, err := bundle.LoadMessageFile(filepath.Join("..", "..", "translation", "en-US.json")); err != nil {
		t.Fatal(err)
	}
	orig := locale.SwapBotLocalizer(goi18n.NewLocalizer(bundle, "en-US"))
	t.Cleanup(func() { locale.SwapBotLocalizer(orig) })

	subject, body := (&Subscriber{}).formatMessage(eventbus.Event{
		Type: eventbus.EventSubLeakDetected,
		Data: &eventbus.SubLeakData{
			LimitIPs:    5,
			WindowHours: 24,
			More:        3,
			Subscriptions: []eventbus.SubLeak{
				{
					Label:                 "0123456789abcdef",
					Emails:                []string{"alice<b>", "bob", strings.Repeat("y", 300)},
					MoreEmails:            2,
					MoreEmailsApprox:      true,
					DistinctIPs:           7,
					DistinctIPsLowerBound: true,
					SampleIPs:             []string{"198.51.100.1"},
				},
				{Label: "fedcba9876543210", Emails: []string{"carol"}, DistinctIPs: 6, SampleIPs: []string{"203.0.113.9"}},
			},
		},
	})
	if !strings.HasSuffix(subject, " Suspected subscription sharing") {
		t.Errorf("subject = %q", subject)
	}
	for _, want := range []string{
		"Suspected subscription sharing: 7+ distinct addresses (limit 5) within 24 hours",
		"Suspected subscription sharing: 6 distinct addresses (limit 5) within 24 hours",
		"0123456789abcdef",
		"fedcba9876543210",
		"alice&lt;b&gt;, bob, yyy",
		"(+2 approx)",
		"198.51.100.1",
		"carol",
		"…and 3 more",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("email missing %q\nbody: %s", want, body)
		}
	}
	if strings.Contains(body, strings.Repeat("y", 129)) {
		t.Fatalf("email did not cap long label:\n%s", body)
	}
}
