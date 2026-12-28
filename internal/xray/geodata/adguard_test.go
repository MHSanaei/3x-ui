package geodata

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"

	core "github.com/xtls/xray-core/common/geodata"
	"google.golang.org/protobuf/proto"
)

func TestAdGuardCompilesOnlyDomainFilters(t *testing.T) {
	input := "\ufeff[Adblock Plus 2.0]\r\n" + `
! updated today
# comment
||ADS.Example^
||ads.example^
exact.example
0.0.0.0 tracker.example # sinkhole
127.0.0.1 localhost
:: ipv6.example
||bad.example^$third-party
||*.glob.example^$third-party
example.org##banner
||example.org/path^
/foo(?=bar)/
127.0.0.1
||10.0.0.1^
bad..example
||-bad.example^
||test^
@@||except.example^
||sub.except.example^
||except.example^
||sibling.parent.example^
`
	data, _, err := CompileAdGuard(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	var list core.GeoSiteList
	if err := proto.Unmarshal(data, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Entry) != 1 || list.Entry[0].Code == "" {
		t.Fatalf("invalid category: %v", &list)
	}
	want := site(list.Entry[0].Code,
		domain(core.Domain_Domain, "ads.example"),
		domain(core.Domain_Full, "exact.example"),
		domain(core.Domain_Full, "ipv6.example"),
		domain(core.Domain_Domain, "sibling.parent.example"),
		domain(core.Domain_Full, "tracker.example"))
	if !proto.Equal(want, list.Entry[0]) {
		t.Fatalf("compiled %v, want %v", list.Entry[0], want)
	}
	again, _, err := CompileAdGuard(strings.NewReader("tracker.example\n||sibling.parent.example^\nipv6.example\nexact.example\n||ads.example^"))
	if err != nil || !bytes.Equal(again, data) {
		t.Fatalf("reordering or comments changed compiled database: %v", err)
	}
}

func TestAdGuardPublishesEmptyCategoryForWithdrawnRules(t *testing.T) {
	const emptyCode = "BLOCK-E3B0C44298FC1C149AFBF4C8"
	for _, tc := range []struct {
		name, input       string
		accepted, skipped int
	}{
		{"excepted", "||ads.example^\n@@||ads.example^", 2, 0},
		{"exception only", "@@||ads.example^", 1, 0},
		{"disabled", "||ads.example^$badfilter\n||ads.example^", 0, 2},
		{"disabled regex", `/^ads\.example$/$badfilter`, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, stats, err := CompileAdGuard(strings.NewReader(tc.input))
			if err != nil {
				t.Fatal(err)
			}
			want := AdGuardStats{Code: emptyCode, Accepted: tc.accepted, Skipped: tc.skipped, Active: 0}
			if stats != want {
				t.Fatalf("got %+v, want %+v", stats, want)
			}
			var list core.GeoSiteList
			if err := proto.Unmarshal(data, &list); err != nil {
				t.Fatal(err)
			}
			if len(list.Entry) != 1 || !proto.Equal(list.Entry[0], site(emptyCode)) {
				t.Fatalf("expected one empty category, got %v", &list)
			}
		})
	}
}

func TestAdGuardRejectsUnusableUpdates(t *testing.T) {
	const unsupported = "filter list has no supported rules"
	for _, tc := range []struct{ input, want string }{
		{"<html>not a list</html>", "expected a text filter list"},
		{"||ads.example^\n" + strings.Repeat("!", 65536), "read filter list:"},
		{"||ads.example^\n\x00", "expected a text filter list"},
		{"[Adblock Plus 2.0]\n! no rules", unsupported},
		{"service unavailable", unsupported},
		{"||ads.example^$third-party", unsupported},
		{"||bad..example^\n||bad..example^$badfilter", unsupported},
		{"||*.ads.example/path^$badfilter", unsupported},
		{"/(unclosed/$badfilter", unsupported},
		{"/^(x{100}){100}$/$badfilter", unsupported},
	} {
		data, _, err := CompileAdGuard(strings.NewReader(tc.input))
		if err == nil || !strings.HasPrefix(err.Error(), tc.want) || data != nil {
			t.Fatalf("update starting %.30q: got %x, %v; want no data and %q", tc.input, data, err, tc.want)
		}
	}
}

func TestAdGuardRefreshChangesXrayMatcher(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XRAY_LOCATION_ASSET", dir)
	before := buildAdGuardMatcher(t, dir, "||first.example^\nexact.example")
	after := buildAdGuardMatcher(t, dir, "||second.example^")
	if !before.MatchAny("sub.first.example") || !before.MatchAny("exact.example") || before.MatchAny("sub.exact.example") {
		t.Fatal("Xray did not distinguish suffix and exact matches")
	}
	if after.MatchAny("first.example") || !after.MatchAny("second.example") {
		t.Fatal("Xray reused the previous list after a refresh")
	}
}

func TestAdGuardDoesNotPublishTruncatedList(t *testing.T) {
	input := "||ads.example^\n" + strings.Repeat("!12345678901234\n", 1<<20)
	if _, _, err := CompileAdGuard(strings.NewReader(input)); err == nil || err.Error() != "filter list exceeds 16 MiB" {
		t.Fatalf("oversized list: %v", err)
	}
}

func TestAdGuardModifierPrecedence(t *testing.T) {
	lines := []string{
		"||ads.example^$important", "@@||ads.example^",
		"||tie.example^$important", "@@||tie.example^$important",
		"@@||safe.example^", "||track.safe.example^$important",
		"||disabled.example^$badfilter", "||disabled.example^",
		"@@||restored.example^", "||restored.example^", "@@||restored.example^$badfilter",
		"||a.example^$important", "||a.example^$badfilter,important",
		"||b.example^$important,badfilter", "||b.example^$important",
		"||unsupported.example^$important,client=abc",
		"0.0.0.0 host.example", "0.0.0.0 host.example$badfilter",
		"||keep.example^$important", "||keep.example^$badfilter",
	}
	for range 2 {
		data, _, err := CompileAdGuard(strings.NewReader(strings.Join(lines, "\n")))
		if err != nil {
			t.Fatal(err)
		}
		var list core.GeoSiteList
		if err := proto.Unmarshal(data, &list); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, d := range list.Entry[0].Domain {
			got = append(got, d.Value)
		}
		want := []string{"ads.example", "host.example", "keep.example", "restored.example", "track.safe.example"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
		slices.Reverse(lines)
	}
}

func checkAdGuardMatches(t *testing.T, input string, want map[string]bool) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XRAY_LOCATION_ASSET", dir)
	matcher := buildAdGuardMatcher(t, dir, input)
	for host, expected := range want {
		if got := matcher.MatchAny(host); got != expected {
			t.Errorf("match %q = %t, want %t", host, got, expected)
		}
	}
}

func TestAdGuardHostnameMasks(t *testing.T) {
	checkAdGuardMatches(t, `
base.example
||*.glob.example^
||ad*-server.test^|
|static*.assets.net|
||prefix.test
||foo*bar.test^$badfilter
||foo*bar.test^
||bad.*.test^$third-party
||*.path.test/foo^
*.widget.test
|exact.example^|
`, map[string]bool{
		"glob.example": false, "a.b.glob.example": true, "aglob.example": false,
		"ad-server.test": true, "x.ad12-server.test": true, "bad-server.test": false,
		"ad-server.test.bad": false, "static.assets.net": true, "static42.assets.net": true,
		"sub.static42.assets.net": false, "sub.prefix.testing": true, "notprefix.testing": false,
		"foo12bar.test": false, "bad.abc.test": false, "a.path.test": false,
		"a.widget.test": true, "exact.example": true, "sub.exact.example": false,
	})
}

func TestAdGuardRegularExpressions(t *testing.T) {
	checkAdGuardMatches(t, `
base.example
/^(?:cdn|ads)[0-9]+\.EXAMPLE$/
/^disabled\.example$/
/^disabled\.example$/$badfilter
/^keep\.example$/$important
@@/^keep\.example$/
/^unknown\.example$/$dnstype=A
/^(?=look)look\.example$/
/(unclosed/
/^cancel\.example$/
@@/^cancel\.example$/$important
/^huge(x{100}){100}\.example$/
/^broken.example$/not-a-modifier
`, map[string]bool{
		"ads42.example": true, "cdn8.example": true, "sub.cdn8.example": false, "ads1xexample": false,
		"keep.example": true, "disabled.example": false, "unknown.example": false, "look.example": false,
		"cancel.example": false, "broken.example": false,
	})
}

func TestAdGuardExceptionsPreserveSiblingAndManualRouting(t *testing.T) {
	checkAdGuardMatches(t, `
base.example
||parent.example^
@@||safe.parent.example^|
@@||x.api.parent.example^
@@|only.parent.example|
||*.wild.example^
@@||ok.wild.example^
||priority.example^$important
@@||ordinary.priority.example^
@@||high.priority.example^$important
@@|exact.example|
||exact.example^
||ads1.net^
ads2.net
@@||ads*.net^
||tracker3.net^
@@/^tracker[0-9]\.net$/
||tracker4.net^$important
@@/^tracker4\.net$/
`, map[string]bool{
		"parent.example": true, "other.parent.example": true, "notsafe.parent.example": true,
		"safe.parent.example": false, "sub.safe.parent.example": false,
		"api.parent.example": true, "x.api.parent.example": false, "z.x.api.parent.example": false,
		"y.api.parent.example": true, "ax.api.parent.example": true,
		"only.parent.example": false, "child.only.parent.example": true,
		"wild.example": false, "ok.wild.example": false, "also.wild.example": true,
		"ordinary.priority.example": true, "high.priority.example": false,
		"exact.example": false, "sub.exact.example": true, "ads1.net": false, "ads2.net": false,
		"tracker3.net": false, "tracker4.net": true,
	})
}

func TestAdGuardWildcardApexAndChildExceptions(t *testing.T) {
	checkAdGuardMatches(t, `
base.example
||*.also.example^
also.example
||*.both.example^
||both.example^
||apex.example^
@@||*.apex.example^
||parent.example^
@@||*.child.parent.example^
||*.cancel.example^
@@||*.cancel.example^
`, map[string]bool{
		"also.example": true, "www.also.example": true,
		"both.example": true, "www.both.example": true,
		"apex.example": true, "www.apex.example": false,
		"child.parent.example": true, "sub.child.parent.example": false, "other.parent.example": true,
		"www.cancel.example": false,
	})
}

func buildAdGuardMatcher(t *testing.T, dir, input string) core.DomainMatcher {
	t.Helper()
	data, _, err := CompileAdGuard(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "matcher.dat", data)
	page, err := NewStore(dir).Categories("matcher.dat", "", 0, 1)
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("geosite: %v %v", page, err)
	}
	rules, err := core.ParseDomainRules([]string{"ext:matcher.dat:" + page.Items[0].Code}, core.Domain_Substr)
	if err != nil {
		t.Fatal(err)
	}
	matcher, err := core.DomainReg.BuildDomainMatcher(rules)
	if err != nil {
		t.Fatal(err)
	}
	return matcher
}

func TestAdGuardBoundsGeneratedPatterns(t *testing.T) {
	var input strings.Builder
	for i := 0; i <= maxAdGuardPatterns; i++ {
		fmt.Fprintf(&input, "||*.d%d.example^\n", i)
	}
	if data, _, err := CompileAdGuard(strings.NewReader(input.String())); err == nil || data != nil || !strings.Contains(err.Error(), "2048") {
		t.Fatalf("generated regex limit: %v", err)
	}
}

func TestAdGuardImportCounts(t *testing.T) {
	_, stats, err := CompileAdGuard(strings.NewReader(`[Adblock Plus 2.0]
! version
# comment

||ads.example^
||ADS.example^
@@||safe.ads.example^
||old.example^
||old.example^$badfilter
example.com##banner
||bad.example^$third-party
/(?=invalid)/
||*.wild.example^
`))
	if err != nil || stats.Accepted != 3 || stats.Skipped != 6 || stats.Active != 2 {
		t.Fatalf("unexpected import counts %+v: %v", stats, err)
	}
}
