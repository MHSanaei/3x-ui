package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	xraygeodata "github.com/xtls/xray-core/common/geodata"
	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Loyalsoldier and runetfreedom write "<hash>  geoip.dat"; FDeghy writes
// "<hash>  release/geoip.dat", the path from its own build.
func TestParseGeofileDigest(t *testing.T) {
	const digest = "0d5d2ba0c5a5c58027fd1347a6afd57c9470799b6bb3cbc274fd4657ed8de382"

	for _, tc := range []struct {
		name  string
		sums  string
		asset string
		want  string
	}{
		{"bare-name", digest + "  geoip.dat\n", "geoip.dat", digest},
		{"build-path", digest + "  release/geoip.dat\n", "geoip.dat", digest},
		{"binary-mode-marker", digest + "  *geoip.dat\n", "geoip.dat", digest},
		{"uppercase-digest", strings.ToUpper(digest) + "  geoip.dat\n", "geoip.dat", digest},
		{"picks-matching-line", "aaaa  geosite.dat\n" + digest + "  geoip.dat\n", "geoip.dat", digest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseGeofileDigest([]byte(tc.sums), tc.asset)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if got != tc.want {
				t.Fatalf("digest = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseGeofileDigest_Errors(t *testing.T) {
	const digest = "0d5d2ba0c5a5c58027fd1347a6afd57c9470799b6bb3cbc274fd4657ed8de382"

	for _, tc := range []struct {
		name    string
		sums    string
		asset   string
		wantErr string
	}{
		// Accepting this would verify geoip.dat against geosite.dat's digest.
		{"names-another-asset", digest + "  geosite.dat\n", "geoip.dat", "no SHA-256 entry for geoip.dat"},
		{"empty", "", "geoip.dat", "no SHA-256 entry for geoip.dat"},
		{"malformed-short", "deadbeef  geoip.dat\n", "geoip.dat", "malformed SHA-256 entry for geoip.dat"},
		{"not-hex", strings.Repeat("z", 64) + "  geoip.dat\n", "geoip.dat", "malformed SHA-256 entry for geoip.dat"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseGeofileDigest([]byte(tc.sums), tc.asset)
			if err == nil {
				t.Fatalf("%s: expected an error", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestGeofileTagFromLocation(t *testing.T) {
	got, err := geofileTagFromLocation("https://github.com/o/r/releases/download/202609022346/geoip.dat")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got != "202609022346" {
		t.Fatalf("tag = %q, want 202609022346", got)
	}
	for _, bad := range []string{
		"https://github.com/o/r/releases/latest/download/geoip.dat",
		"https://github.com/o/r/releases/download/202609022346",
		"",
	} {
		if _, err := geofileTagFromLocation(bad); err == nil {
			t.Fatalf("expected an error for %q", bad)
		}
	}
}

// fakeUpstream serves one repo's release: a `latest` download redirecting to a
// tagged asset, the asset itself, and its .sha256sum sidecar.
type fakeUpstream struct {
	repo    string
	assets  map[string]string
	corrupt map[string]bool
	// emptyRelease is a release published without its assets; branch is the upstream's
	// release branch, which keeps the files of the last release that did upload.
	emptyRelease bool
	branch       map[string]string
	// held keeps every download of this upstream waiting until release is called.
	held bool
}

// geofileServer mounts every upstream on one test server, mimicking GitHub's
// `releases/latest/download` -> `releases/download/<tag>` redirect.
func geofileServer(t *testing.T, ups []fakeUpstream) (*httptest.Server, *sync.Map) {
	srv, hits, _ := heldGeofileServer(t, ups)
	return srv, hits
}

// heldGeofileServer also returns the release of the upstreams marked held. Cleanup calls it
// too, so a test that fails while a download waits does not leave it waiting.
func heldGeofileServer(t *testing.T, ups []fakeUpstream) (srv *httptest.Server, hits *sync.Map, release func()) {
	t.Helper()

	hold := make(chan struct{})
	release = sync.OnceFunc(func() { close(hold) })
	t.Cleanup(release)
	hits = &sync.Map{}
	mux := http.NewServeMux()
	for _, up := range ups {
		for asset, body := range up.assets {
			tagged := "/" + up.repo + "/releases/download/v1/" + asset

			mux.HandleFunc("/"+up.repo+"/releases/latest/download/"+asset, func(w http.ResponseWriter, r *http.Request) {
				hits.Store("latest:"+up.repo, true)
				http.Redirect(w, r, tagged, http.StatusFound)
			})
			mux.HandleFunc(tagged, func(w http.ResponseWriter, r *http.Request) {
				if up.emptyRelease {
					http.NotFound(w, r)
					return
				}
				if up.held {
					<-hold
				}
				hits.Store("body:"+up.repo+"/"+asset, true)
				_, _ = w.Write([]byte(body))
			})

			payload := body
			if up.corrupt[asset] {
				payload = body + " tampered"
			}
			sum := sha256.Sum256([]byte(payload))
			line := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), asset)
			mux.HandleFunc(tagged+".sha256sum", func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(line))
			})
		}
		for asset, body := range up.branch {
			onBranch := "/" + up.repo + "/release/" + asset
			mux.HandleFunc(onBranch, func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(body))
			})
			sum := sha256.Sum256([]byte(body))
			line := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), asset)
			mux.HandleFunc(onBranch+".sha256sum", func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(line))
			})
		}
	}

	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, hits, release
}

// geofileTestEnv points the service at a temp asset folder and a throwaway DB.
func geofileTestEnv(t *testing.T, entries map[string]geofileEntry) string {
	t.Helper()

	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))

	binFolder := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", binFolder)

	originalAllowlist := geofileAllowlist
	geofileAllowlist = entries
	t.Cleanup(func() { geofileAllowlist = originalAllowlist })

	return binFolder
}

func restartStub(t *testing.T, called *bool) {
	t.Helper()
	original := restartXrayAfterGeofileUpdate
	restartXrayAfterGeofileUpdate = func(*ServerService) error {
		*called = true
		return nil
	}
	t.Cleanup(func() { restartXrayAfterGeofileUpdate = original })
}

func TestUpdateGeofileInstallsVerifiedFile(t *testing.T) {
	srv, _ := geofileServer(t, []fakeUpstream{{repo: "a", assets: map[string]string{"geoip.dat": "good geoip payload"}}})
	binFolder := geofileTestEnv(t, map[string]geofileEntry{
		"geoip.dat": {srv.URL + "/a", "geoip.dat", "geoip.dat"},
	})

	var restarted bool
	restartStub(t, &restarted)

	if err := (&ServerService{}).UpdateGeofile(""); err != nil {
		t.Fatalf("UpdateGeofile: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(binFolder, "geoip.dat"))
	if err != nil {
		t.Fatalf("read installed geofile: %v", err)
	}
	if string(got) != "good geoip payload" {
		t.Fatalf("installed content = %q, want %q", got, "good geoip payload")
	}
	if !restarted {
		t.Fatal("a file was installed, so xray should have been restarted")
	}
}

func TestUpdateGeofileRejectsDigestMismatch(t *testing.T) {
	srv, _ := geofileServer(t, []fakeUpstream{{
		repo:    "a",
		assets:  map[string]string{"geoip.dat": "good geoip payload"},
		corrupt: map[string]bool{"geoip.dat": true},
	}})
	binFolder := geofileTestEnv(t, map[string]geofileEntry{
		"geoip.dat": {srv.URL + "/a", "geoip.dat", "geoip.dat"},
	})

	var restarted bool
	restartStub(t, &restarted)

	err := (&ServerService{}).UpdateGeofile("")
	if err == nil {
		t.Fatal("expected an error when the download does not match its published digest")
	}
	if !strings.Contains(err.Error(), "does not match the published SHA-256 checksum") {
		t.Fatalf("error = %q, want it to name the checksum mismatch", err)
	}

	if _, statErr := os.Stat(filepath.Join(binFolder, "geoip.dat")); !os.IsNotExist(statErr) {
		t.Fatalf("a file failing verification must not be installed (stat: %v)", statErr)
	}
	if restarted {
		t.Fatal("nothing was installed, so xray must not be restarted")
	}
}

// Within one upstream the pair installs together. geoip sorts before geosite
// and is staged first, so a trivially-passing "abort before download" is ruled out.
func TestUpdateGeofileInstallsNeitherFileOfAFailedUpstream(t *testing.T) {
	srv, hits := geofileServer(t, []fakeUpstream{{
		repo:    "a",
		assets:  map[string]string{"geoip.dat": "good geoip", "geosite.dat": "good geosite"},
		corrupt: map[string]bool{"geosite.dat": true},
	}})
	binFolder := geofileTestEnv(t, map[string]geofileEntry{
		"geoip.dat":   {srv.URL + "/a", "geoip.dat", "geoip.dat"},
		"geosite.dat": {srv.URL + "/a", "geosite.dat", "geosite.dat"},
	})

	var restarted bool
	restartStub(t, &restarted)

	if err := (&ServerService{}).UpdateGeofile(""); err == nil {
		t.Fatal("expected an error when one of the databases fails verification")
	}

	if _, ok := hits.Load("body:a/geoip.dat"); !ok {
		t.Fatal("geoip.dat was never downloaded, so this run never exercised staging")
	}
	for _, name := range []string{"geoip.dat", "geosite.dat"} {
		if _, statErr := os.Stat(filepath.Join(binFolder, name)); !os.IsNotExist(statErr) {
			t.Fatalf("%s was installed even though its sibling failed verification", name)
		}
	}
	if restarted {
		t.Fatal("nothing was installed, so xray must not be restarted")
	}
}

// A broken upstream must not discard a healthy one's verified download.
func TestUpdateGeofileKeepsGoodUpstreamWhenAnotherFails(t *testing.T) {
	srv, _ := geofileServer(t, []fakeUpstream{
		{repo: "aaa", assets: map[string]string{"geoip.dat": "healthy payload"}},
		{
			repo:    "zzz",
			assets:  map[string]string{"geoip.dat": "broken payload"},
			corrupt: map[string]bool{"geoip.dat": true},
		},
	})
	binFolder := geofileTestEnv(t, map[string]geofileEntry{
		"geoip.dat":    {srv.URL + "/aaa", "geoip.dat", "geoip.dat"},
		"geoip_RU.dat": {srv.URL + "/zzz", "geoip.dat", "geoip_RU.dat"},
	})

	var restarted bool
	restartStub(t, &restarted)

	err := (&ServerService{}).UpdateGeofile("")
	if err == nil {
		t.Fatal("expected an error naming the failing upstream")
	}
	if !strings.Contains(err.Error(), "geoip_RU.dat") {
		t.Fatalf("error = %q, want it to name geoip_RU.dat", err)
	}

	got, readErr := os.ReadFile(filepath.Join(binFolder, "geoip.dat"))
	if readErr != nil {
		t.Fatalf("the healthy upstream's file must still be installed: %v", readErr)
	}
	if string(got) != "healthy payload" {
		t.Fatalf("installed content = %q, want %q", got, "healthy payload")
	}
	if _, statErr := os.Stat(filepath.Join(binFolder, "geoip_RU.dat")); !os.IsNotExist(statErr) {
		t.Fatal("the failing upstream's file must not be installed")
	}
	if !restarted {
		t.Fatal("a file was installed, so xray should have been restarted")
	}
}

// The upstreams publish several times a day. Once `latest` is resolved, the
// asset and its digest must both come from that release, not from a newer one.
func TestUpdateGeofileSurvivesReleaseRotation(t *testing.T) {
	const oldBody = "release one payload"
	oldSum := sha256.Sum256([]byte(oldBody))
	newSum := sha256.Sum256([]byte("release two payload"))

	mux := http.NewServeMux()
	mux.HandleFunc("/a/releases/latest/download/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/a/releases/download/v1/geoip.dat", http.StatusFound)
	})
	mux.HandleFunc("/a/releases/download/v1/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(oldBody))
	})
	mux.HandleFunc("/a/releases/download/v1/geoip.dat.sha256sum", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(fmt.Appendf(nil, "%s  geoip.dat\n", hex.EncodeToString(oldSum[:])))
	})
	// "latest" has already moved on to v2. Anything still resolving it gets a
	// digest for bytes we never downloaded.
	mux.HandleFunc("/a/releases/latest/download/geoip.dat.sha256sum", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(fmt.Appendf(nil, "%s  geoip.dat\n", hex.EncodeToString(newSum[:])))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	binFolder := geofileTestEnv(t, map[string]geofileEntry{
		"geoip.dat": {srv.URL + "/a", "geoip.dat", "geoip.dat"},
	})

	var restarted bool
	restartStub(t, &restarted)

	if err := (&ServerService{}).UpdateGeofile(""); err != nil {
		t.Fatalf("a release landing mid-batch must not look like tampering: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(binFolder, "geoip.dat")); err != nil || string(got) != oldBody {
		t.Fatalf("installed = %q (err %v), want the pinned release's bytes", got, err)
	}
}

func TestUpdateGeofileSkipsRestartWhenNotModified(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/a/releases/latest/download/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/a/releases/download/v1/geoip.dat", http.StatusFound)
	})
	mux.HandleFunc("/a/releases/download/v1/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-Modified-Since") == "" {
			t.Errorf("expected a conditional GET carrying If-Modified-Since")
		}
		w.WriteHeader(http.StatusNotModified)
	})
	mux.HandleFunc("/a/releases/download/v1/geoip.dat.sha256sum", func(w http.ResponseWriter, r *http.Request) {
		t.Error("the sidecar must not be fetched when the asset is unchanged")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	binFolder := geofileTestEnv(t, map[string]geofileEntry{
		"geoip.dat": {srv.URL + "/a", "geoip.dat", "geoip.dat"},
	})

	existing := filepath.Join(binFolder, "geoip.dat")
	if err := os.WriteFile(existing, []byte("already current"), 0o644); err != nil {
		t.Fatalf("seed existing geofile: %v", err)
	}

	var restarted bool
	restartStub(t, &restarted)

	if err := (&ServerService{}).UpdateGeofile(""); err != nil {
		t.Fatalf("UpdateGeofile: %v", err)
	}

	if restarted {
		t.Fatal("a 304 from every upstream must not restart xray and drop client connections")
	}
	got, err := os.ReadFile(existing)
	if err != nil {
		t.Fatalf("read existing geofile: %v", err)
	}
	if string(got) != "already current" {
		t.Fatalf("existing content = %q, want it left alone", got)
	}
}

// An upstream build that dies between creating its release and uploading to it leaves
// `latest` pointing at a release with no files, for hours (runetfreedom, 2026-12-18).
func TestUpdateGeofileFallsBackToTheReleaseBranch(t *testing.T) {
	srv, _ := geofileServer(t, []fakeUpstream{{
		repo:         "a",
		assets:       map[string]string{"geoip.dat": "never uploaded"},
		emptyRelease: true,
		branch:       map[string]string{"geoip.dat": "last uploaded geoip"},
	}})
	binFolder := geofileTestEnv(t, map[string]geofileEntry{
		"geoip.dat": {srv.URL + "/a", "geoip.dat", "geoip.dat"},
	})

	var restarted bool
	restartStub(t, &restarted)

	if err := (&ServerService{}).UpdateGeofile(""); err != nil {
		t.Fatalf("UpdateGeofile: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(binFolder, "geoip.dat"))
	if err != nil {
		t.Fatalf("read installed geofile: %v", err)
	}
	if string(got) != "last uploaded geoip" {
		t.Fatalf("installed content = %q, want the release branch copy %q", got, "last uploaded geoip")
	}
	if !restarted {
		t.Fatal("a file was installed, so xray should have been restarted")
	}
}

func TestUpdateGeofileNamesBothSourcesWhenTheBranchFailsToo(t *testing.T) {
	srv, _ := geofileServer(t, []fakeUpstream{{
		repo:         "a",
		assets:       map[string]string{"geoip.dat": "never uploaded"},
		emptyRelease: true,
	}})
	binFolder := geofileTestEnv(t, map[string]geofileEntry{
		"geoip.dat": {srv.URL + "/a", "geoip.dat", "geoip.dat"},
	})

	var restarted bool
	restartStub(t, &restarted)

	err := (&ServerService{}).UpdateGeofile("")
	if err == nil {
		t.Fatal("expected an error when neither the release nor the branch has the file")
	}
	for _, want := range []string{
		"/a/releases/download/v1/geoip.dat: received status code 404",
		"/a/release/geoip.dat: received status code 404",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to contain %q", err, want)
		}
	}
	if _, statErr := os.Stat(filepath.Join(binFolder, "geoip.dat")); !os.IsNotExist(statErr) {
		t.Fatalf("nothing could be downloaded, so nothing may be installed (stat: %v)", statErr)
	}
	if restarted {
		t.Fatal("nothing was installed, so xray must not be restarted")
	}
}

func TestUpdateGeofileRejectsNameOutsideAllowlist(t *testing.T) {
	geofileTestEnv(t, map[string]geofileEntry{
		"geoip.dat": {"https://example.invalid", "geoip.dat", "geoip.dat"},
	})

	err := (&ServerService{}).UpdateGeofile("../../etc/passwd")
	if err == nil {
		t.Fatal("expected an error for a name outside the allowlist")
	}
	if !strings.Contains(err.Error(), "not in allowlist") {
		t.Fatalf("error = %q, want it to name the allowlist", err)
	}
}

func TestStandardGeodataSources(t *testing.T) {
	want := []GeodataSource{
		{URL: "https://github.com/Loyalsoldier/v2ray-rules-dat/releases/latest/download/geoip.dat", File: "geoip.dat"},
		{URL: "https://github.com/FDeghy/Iran-v2ray-rules/releases/latest/download/geoip.dat", File: "geoip_IR.dat"},
		{URL: "https://github.com/runetfreedom/russia-v2ray-rules-dat/releases/latest/download/geoip.dat", File: "geoip_RU.dat"},
		{URL: "https://github.com/Loyalsoldier/v2ray-rules-dat/releases/latest/download/geosite.dat", File: "geosite.dat"},
		{URL: "https://github.com/FDeghy/Iran-v2ray-rules/releases/latest/download/geosite.dat", File: "geosite_IR.dat"},
		{URL: "https://github.com/runetfreedom/russia-v2ray-rules-dat/releases/latest/download/geosite.dat", File: "geosite_RU.dat"},
	}

	got := StandardGeodataSources()
	if len(got) != len(want) {
		t.Fatalf("sources = %d entries, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("source %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func configNamingGeofiles(t *testing.T, routingIP, sniffingExcluded string) *xray.Config {
	t.Helper()
	raw := fmt.Sprintf(`{"routing":{"rules":[{"type":"field","ip":[%q],"outboundTag":"direct"}]},`+
		`"inbounds":[{"tag":"in","port":1,"protocol":"vless","sniffing":{"enabled":true,"domainsExcluded":[%q]}}]}`,
		routingIP, sniffingExcluded)
	var cfg xray.Config
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("build config: %v", err)
	}
	return &cfg
}

// An earlier test's core leaves XRAY_LOCATION_ASSET pointing at its own asset folder.
func unsetXrayAssetLocation(t *testing.T) {
	t.Helper()
	for _, key := range []string{"XRAY_LOCATION_ASSET", "xray.location.asset"} {
		if value, set := os.LookupEnv(key); set {
			_ = os.Unsetenv(key)
			t.Cleanup(func() { _ = os.Setenv(key, value) })
		}
	}
}

func TestMissingGeofiles(t *testing.T) {
	for _, tc := range []struct {
		name       string
		routingIP  string
		sniffing   string
		dns        string
		geodata    string
		core       string
		onDisk     []string
		assetMoved bool
		want       []string
	}{
		{name: "a routing rule names a database nobody downloaded", routingIP: "ext:geoip_IR.dat:ir", sniffing: "example.com", want: []string{"geoip_IR.dat"}},
		{name: "a DNS host names it in its key", dns: `{"hosts":{"ext:geosite_IR.dat:ir":"127.0.0.1"}}`, want: []string{"geosite_IR.dat"}},
		{name: "the databases every build ships are not downloaded for a config", routingIP: "geoip:private", sniffing: "geosite:ads"},
		{name: "a negated rule names it just the same", routingIP: "!ext:geoip_RU.dat:ru", sniffing: "example.com", want: []string{"geoip_RU.dat"}},
		{name: "a sniffing exclusion names it", routingIP: "10.0.0.0/8", sniffing: "ext:geosite_IR.dat:ir", want: []string{"geosite_IR.dat"}},
		{name: "the geodata schedule updates databases no rule names", routingIP: "ext:geosite_RU.dat:ru", sniffing: "example.com", geodata: `{"cron":"0 4 * * *","assets":[{"url":"https://example.com/a.dat","file":"geoip_IR.dat"},{"url":"https://example.com/b.dat","file":"geoip_RU.dat"}]}`, want: []string{"geoip_IR.dat", "geoip_RU.dat", "geosite_RU.dat"}},
		{name: "a core from 26.10.31 on starts without assets that have no schedule", routingIP: "10.0.0.0/8", sniffing: "example.com", geodata: `{"assets":[{"url":"https://example.com/a.dat","file":"geoip_IR.dat"}]}`, core: "26.10.31"},
		{name: "a core before 26.10.31 stats assets that have no schedule", routingIP: "10.0.0.0/8", sniffing: "example.com", geodata: `{"assets":[{"url":"https://example.com/a.dat","file":"geoip_IR.dat"}]}`, core: "26.10.21", want: []string{"geoip_IR.dat"}},
		{name: "without a core to ask, assets that have no schedule are left alone", routingIP: "10.0.0.0/8", sniffing: "example.com", geodata: `{"assets":[{"url":"https://example.com/a.dat","file":"geoip_IR.dat"}]}`},
		{name: "scheduled and routed db is downloaded once", routingIP: "ext:geoip_IR.dat:ir", geodata: `{"cron":"0 4 * * *","assets":[{"file":"geoip_IR.dat"},{"file":"geoip_IR.dat"}]}`, want: []string{"geoip_IR.dat"}},
		{name: "scheduled databases on disk need no download", geodata: `{"cron":"0 4 * * *","assets":[{"file":"geoip_IR.dat"}]}`, onDisk: []string{"geoip_IR.dat"}},
		{name: "schedule cannot download custom or unsafe names", geodata: `{"cron":"0 4 * * *","assets":[{"file":"custom.dat"},{"file":"../geoip_IR.dat"},{"file":""}]}`},
		{name: "schedule does not manage the operator's asset directory", geodata: `{"cron":"0 4 * * *","assets":[{"file":"geoip_IR.dat"}]}`, assetMoved: true},
		{name: "an empty cron is refused by every core before it reads a file", geodata: `{"cron":"","assets":[{"file":"geoip_IR.dat"}]}`, core: "26.10.21"},
		{name: "malformed geodata does not hide routing dependencies", routingIP: "ext:geoip_IR.dat:ir", geodata: `{"cron":"0 4 * * *","assets":false}`, want: []string{"geoip_IR.dat"}},
		{name: "a database on disk is not missing", routingIP: "ext:geoip_IR.dat:ir", sniffing: "example.com", onDisk: []string{"geoip_IR.dat"}},
		{name: "a database the panel has no upstream for is the operator's", routingIP: "ext:custom.dat:corp", sniffing: "example.com"},
		{name: "an asset folder the operator moved is theirs to fill", routingIP: "ext:geoip_IR.dat:ir", sniffing: "example.com", assetMoved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binFolder := t.TempDir()
			t.Setenv("XUI_BIN_FOLDER", binFolder)
			unsetXrayAssetLocation(t)
			if tc.assetMoved {
				t.Setenv("XRAY_LOCATION_ASSET", t.TempDir())
			}
			for _, name := range tc.onDisk {
				if err := os.WriteFile(filepath.Join(binFolder, name), []byte("db"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.core != "" {
				if runtime.GOOS == "windows" {
					t.Skip("the fake core is a shell script")
				}
				if err := os.WriteFile(xray.GetBinaryPath(), []byte(testxray.CoreScript(tc.core, true)), 0o700); err != nil {
					t.Fatal(err)
				}
			}

			cfg := configNamingGeofiles(t, tc.routingIP, tc.sniffing)
			cfg.Geodata = []byte(tc.geodata)
			cfg.DNSConfig = []byte(tc.dns)
			got := missingGeofiles(cfg)
			if tc.core != "" {
				// Pure missingGeofiles never spawns a probe; legacy unscheduled assets are added only by admission classification.
				if len(got) != 0 {
					t.Fatalf("pure missingGeofiles unexpectedly included unscheduled assets: %q", got)
				}
				_, legacyDownloadable, snap, legacy := classifyCandidateUnscheduledGeofiles(context.Background(), cfg, xray.GetBinaryPath())
				if legacy && snap.MatchesCurrent() {
					got = mergeGeofileNames(got, legacyDownloadable)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("missingGeofiles = %q, want %q", got, tc.want)
			}
		})
	}
}

// The panel cannot fill an asset folder the operator moved, so the refusal says what is absent
// there. It never repeats a name it does not know.
func TestPreflightRefusalNamesMissingGeofiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	const rejected = "config refused: Xray rejected the candidate during its config test"
	const lacks = rejected + "; the asset folder lacks geo databases it uses: "
	for _, tc := range []struct {
		name      string
		routingIP string
		sniffing  string
		geodata   string
		legacy    []string
		core      string
		onDisk    []string
		want      string
	}{
		{name: "shipped and regional databases", routingIP: "!geoip:cn", sniffing: "geosite:ads", geodata: scheduledGeoipIR, core: "exit 23", want: lacks + "geoip.dat, geoip_IR.dat, geosite.dat"},
		{name: "a custom database named twice", routingIP: "ext:operator-text.dat:corp", sniffing: "ext:operator-text.dat:ads", core: "exit 23", want: lacks + "custom files (1)"},
		{name: "an asset an older core stats without a schedule", routingIP: "10.0.0.0/8", legacy: []string{"geoip_RU.dat"}, core: "exit 23", want: lacks + "geoip_RU.dat"},
		{name: "a name that leaves the asset folder is not looked up", routingIP: "ext:../outside.dat:corp", core: "exit 23", want: rejected},
		{name: "every database is there", routingIP: "geoip:private", core: "exit 23", onDisk: []string{"geoip.dat"}, want: rejected},
		{name: "the core never gave a verdict", routingIP: "geoip:private", core: "kill -9 $$", want: "config refused: Xray was killed during the config test, which can mean the server is out of memory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assets := t.TempDir()
			t.Setenv("XUI_BIN_FOLDER", t.TempDir())
			t.Setenv("XRAY_LOCATION_ASSET", assets)
			for _, name := range tc.onDisk {
				if err := os.WriteFile(filepath.Join(assets, name), []byte("db"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(xray.GetBinaryPath(), []byte("#!/bin/sh\n"+tc.core+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			cfg := configNamingGeofiles(t, tc.routingIP, tc.sniffing)
			cfg.Geodata = []byte(tc.geodata)
			if got := preflightRefusal(xray.PreflightConfig(cfg), cfg, tc.legacy); got != tc.want {
				t.Fatalf("refusal = %q, want %q", got, tc.want)
			}
		})
	}
}

const (
	scheduledGeoipIR   = `{"cron":"0 4 * * *","assets":[{"url":"https://example.com/configured.dat","file":"geoip_IR.dat"}]}`
	unscheduledGeoipIR = `{"assets":[{"url":"https://example.com/configured.dat","file":"geoip_IR.dat"}]}`
)

func TestCandidateDependenciesFollowScheduledGeodata(t *testing.T) {
	binFolder := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", binFolder)
	unsetXrayAssetLocation(t)
	cfg := &xray.Config{Geodata: []byte(scheduledGeoipIR)}
	path := filepath.Join(binFolder, "geoip_IR.dat")

	now := time.Unix(1000, 0)
	exhaustRetries := func() *xrayLifecycle {
		state := &xrayLifecycle{}
		for range xrayRestoredCandidateRetries + 1 {
			state.rejectCandidate(cfg, 5, true, true, now)
		}
		if !state.deferCandidate(cfg, 5, true, now.Add(time.Hour)) {
			t.Fatal("exhausted candidate is not deferred")
		}
		return state
	}
	replaceFile := func(path, payload string, seconds int64) {
		t.Helper()
		staged := path + ".tmp"
		if err := os.WriteFile(staged, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp := time.Unix(seconds, 0)
		if err := os.Chtimes(staged, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(staged, path); err != nil {
			t.Fatal(err)
		}
	}

	missing := xrayCandidateDependencies(cfg)
	awaitingFile := exhaustRetries()
	replaceFile(path, "first", 100)
	regular := xrayCandidateDependencies(cfg)
	if regular == missing || awaitingFile.deferCandidate(cfg, 5, true, now.Add(time.Hour)) {
		t.Fatal("arrival of a schedule dependency did not lift deferral")
	}

	exhausted := exhaustRetries()
	replaceFile(path, "new downloaded contents", 200)
	if xrayCandidateDependencies(cfg) != regular || !exhausted.deferCandidate(cfg, 5, true, now.Add(time.Hour)) {
		t.Fatal("routine refresh rearmed the recovered core's exhausted retry budget")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if xrayCandidateDependencies(cfg) != missing {
		t.Fatal("removing a schedule dependency did not restore the missing fingerprint")
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	directory := xrayCandidateDependencies(cfg)
	if directory == regular || directory == missing {
		t.Fatal("directory did not have a distinct fingerprint")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	replaceFile(path, "file replacing directory", 300)
	if xrayCandidateDependencies(cfg) != regular {
		t.Fatal("replacing a directory with a regular file did not restore the regular fingerprint")
	}

	cfg.RouterConfig = []byte(`{"rules":[{"ip":["ext:geoip_IR.dat:ir"]}]}`)
	dualUse := xrayCandidateDependencies(cfg)
	replaceFile(path, "dual use database refreshed", 400)
	if xrayCandidateDependencies(cfg) == dualUse {
		t.Fatal("normal routing dependency lost metadata sensitivity")
	}

	for _, name := range []string{"geoip.dat", "geosite.dat"} {
		path := filepath.Join(binFolder, name)
		replaceFile(path, "default database", 500)
		before := xrayCandidateDependencies(cfg)
		replaceFile(path, "default database refreshed", 600)
		if xrayCandidateDependencies(cfg) == before {
			t.Fatalf("%s lost metadata sensitivity", name)
		}
	}
}

func TestCandidateDependenciesFollowUnscheduledGeodataOnACoreThatStatsIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	binFolder := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", binFolder)
	unsetXrayAssetLocation(t)
	cfg := &xray.Config{Geodata: []byte(unscheduledGeoipIR)}
	asset := filepath.Join(binFolder, "geoip_IR.dat")
	installCore := func(version string) {
		t.Helper()
		if err := os.WriteFile(xray.GetBinaryPath(), []byte(testxray.CoreScript(version, true)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeAsset := func(payload string) {
		t.Helper()
		if err := os.WriteFile(asset, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	installCore("26.10.21")
	tracked, _, snap, legacy := classifyCandidateUnscheduledGeofiles(context.Background(), cfg, xray.GetBinaryPath())
	if !legacy || !snap.MatchesCurrent() || !slices.Equal(tracked, []string{"geoip_IR.dat"}) {
		t.Fatalf("legacy classification = (legacy=%v match=%v tracked=%v)", legacy, snap.MatchesCurrent(), tracked)
	}
	missing := xrayCandidateDependenciesWithUnscheduled(cfg, tracked)
	writeAsset("first")
	present := xrayCandidateDependenciesWithUnscheduled(cfg, tracked)
	if present == missing {
		t.Fatal("the arrival of an asset the core stats did not change its dependencies")
	}
	writeAsset("a longer refreshed database")
	if xrayCandidateDependenciesWithUnscheduled(cfg, tracked) != present {
		t.Fatal("a refresh of an asset the core only stats changed its dependencies")
	}

	installCore("26.10.31")
	if err := os.Remove(asset); err != nil {
		t.Fatal(err)
	}
	modernTracked, _, _, modernLegacy := classifyCandidateUnscheduledGeofiles(context.Background(), cfg, xray.GetBinaryPath())
	if modernLegacy || len(modernTracked) != 0 {
		t.Fatalf("modern core unexpectedly tracked unscheduled asset: legacy=%v tracked=%v", modernLegacy, modernTracked)
	}
	absent := xrayCandidateDependenciesWithUnscheduled(cfg, modernTracked)
	writeAsset("present")
	if xrayCandidateDependenciesWithUnscheduled(cfg, modernTracked) != absent {
		t.Fatal("an asset the core never opens changed its dependencies")
	}
}

// serveGeoipIR makes upstream the only source of geoip_IR.dat and returns its release.
func serveGeoipIR(t *testing.T, upstream fakeUpstream) (release func()) {
	t.Helper()
	upstream.repo = "ir"
	srv, _, release := heldGeofileServer(t, []fakeUpstream{upstream})
	original := geofileAllowlist
	geofileAllowlist = map[string]geofileEntry{"geoip_IR.dat": {srv.URL + "/ir", "geoip.dat", "geoip_IR.dat"}}
	t.Cleanup(func() { geofileAllowlist = original })
	return release
}

type geofileOnDemand struct {
	svc       *XrayService
	binFolder string
	launches  string
	// routeOnGeofile makes the config name geoip_IR.dat; release lets a held download finish.
	routeOnGeofile func()
	release        func()
}

// geofileOnDemandFixture is a panel without geoip_IR.dat on disk and a fake core that
// appends a line to launches on every start.
func geofileOnDemandFixture(t *testing.T, upstream fakeUpstream) geofileOnDemand {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in requires POSIX /bin/sh")
	}
	launches := filepath.Join(t.TempDir(), "launches")
	svc, _ := setupStageBReadinessFixture(t, testxray.CoreScriptWithPreStart("26.10.21", true, fmt.Sprintf("echo x >> %q", launches)))
	unsetXrayAssetLocation(t)
	// Another test's failed download would otherwise word this one's first refusal.
	clear(xrayGeofileFetches.failures)
	t.Cleanup(func() { clear(xrayGeofileFetches.failures) })

	release := serveGeoipIR(t, upstream)

	routeOnGeofile := func() {
		t.Helper()
		settings := SettingService{}
		template, err := settings.GetXrayConfigTemplate()
		if err != nil {
			t.Fatal(err)
		}
		routed := strings.Replace(template, `"rules":[`, `"rules":[{"type":"field","ip":["`+geofileRule+`"],"outboundTag":"direct"},`, 1)
		if routed == template {
			t.Fatal("the fixture template has no routing rules to extend")
		}
		if err := settings.saveSetting("xrayTemplateConfig", routed); err != nil {
			t.Fatal(err)
		}
	}
	// Registered last, so they run first: a download must not outlive the fixture it restarts.
	t.Cleanup(xrayGeofileFetches.running.Wait)
	t.Cleanup(release)
	return geofileOnDemand{svc: svc, binFolder: config.GetBinFolderPath(), launches: launches, routeOnGeofile: routeOnGeofile, release: release}
}

const (
	geofileRule    = "ext:geoip_IR.dat:ir"
	geofileWaiting = "config refused: downloading geo database geoip_IR.dat, which the config uses"
)

func coreLaunches(t *testing.T, launches string) int {
	t.Helper()
	raw, err := os.ReadFile(launches)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Count(string(raw), "x")
}

func scheduleGeoipIR(t *testing.T) {
	t.Helper()
	setTemplateGeodata(t, scheduledGeoipIR)
}

func setTemplateGeodata(t *testing.T, section string) {
	t.Helper()
	settings := SettingService{}
	template, err := settings.GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(template), &fields); err != nil {
		t.Fatal(err)
	}
	fields["geodata"] = json.RawMessage(section)
	config, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := settings.saveSetting("xrayTemplateConfig", string(config)); err != nil {
		t.Fatal(err)
	}
}

func TestRestartXrayDownloadsAGeofileItsConfigNamesBeforeStartingTheCore(t *testing.T) {
	testRestartXrayDownloadsGeofileBeforeStarting(t, "")
}

func TestRestartXrayDownloadsScheduledGeofileBeforeStartingTheCore(t *testing.T) {
	testRestartXrayDownloadsGeofileBeforeStarting(t, scheduledGeoipIR)
}

// The fixture's core reports 26.10.21, which refuses a config while a listed asset is missing.
func TestRestartXrayDownloadsUnscheduledGeofileForACoreThatStatsIt(t *testing.T) {
	testRestartXrayDownloadsGeofileBeforeStarting(t, unscheduledGeoipIR)
}

// testRestartXrayDownloadsGeofileBeforeStarting names geoip_IR.dat through the geodata
// section, or through a routing rule when geodata is empty.
func testRestartXrayDownloadsGeofileBeforeStarting(t *testing.T, geodata string) {
	t.Helper()
	f := geofileOnDemandFixture(t, fakeUpstream{assets: map[string]string{"geoip.dat": "iran ranges"}, held: true})
	svc, binFolder, launches := f.svc, f.binFolder, f.launches
	if geodata != "" {
		setTemplateGeodata(t, geodata)
	} else {
		f.routeOnGeofile()
	}

	err := svc.RestartXray(true)
	if err == nil || err.Error() != geofileWaiting || !errors.Is(err, ErrGeofileDownloading) {
		t.Fatalf("RestartXray = %v, want the download in progress: %q", err, geofileWaiting)
	}
	if reason := xrayState.mismatchReason(); reason != geofileWaiting {
		t.Fatalf("status reason = %q, want %q", reason, geofileWaiting)
	}
	if got := coreLaunches(t, launches); got != 0 {
		t.Fatalf("core launches = %d, want none before the database its config names is on disk", got)
	}

	f.release()
	xrayGeofileFetches.running.Wait()

	got, err := os.ReadFile(filepath.Join(binFolder, "geoip_IR.dat"))
	if err != nil || string(got) != "iran ranges" {
		t.Fatalf("installed geoip_IR.dat = %q, %v; want the upstream payload", got, err)
	}
	if !svc.IsXrayRunning() {
		t.Fatalf("the core is not running after its database arrived: %v", svc.GetXrayErr())
	}
	if got := coreLaunches(t, launches); got != 1 {
		t.Fatalf("core launches = %d, want exactly one", got)
	}
	if reason := xrayState.mismatchReason(); reason != "" {
		t.Fatalf("status reason = %q after the config was applied, want none", reason)
	}
}

// The clients of a running core must not pay for a database the new config waits on.
func TestRunningCoreKeepsItsConfigUntilTheGeofileOfTheNewOneArrives(t *testing.T) {
	testRunningCoreKeepsConfigUntilGeofileArrives(t, false)
}

func TestRunningCoreKeepsItsConfigUntilTheScheduledGeofileArrives(t *testing.T) {
	testRunningCoreKeepsConfigUntilGeofileArrives(t, true)
}

func testRunningCoreKeepsConfigUntilGeofileArrives(t *testing.T, scheduled bool) {
	t.Helper()
	f := geofileOnDemandFixture(t, fakeUpstream{assets: map[string]string{"geoip.dat": "iran ranges"}, held: true})
	svc, launches := f.svc, f.launches
	if err := svc.RestartXray(true); err != nil {
		t.Fatalf("start the core on the config without the database: %v", err)
	}
	serving := currentXrayProcess()
	if scheduled {
		scheduleGeoipIR(t)
	} else {
		f.routeOnGeofile()
	}

	if err := svc.RestartXray(false); err == nil || err.Error() != geofileWaiting {
		t.Fatalf("RestartXray = %v, want %q", err, geofileWaiting)
	}
	if currentXrayProcess() != serving || !svc.IsXrayRunning() || coreLaunches(t, launches) != 1 {
		t.Fatalf("the serving core was replaced or stopped while its new config waited (launches %d)", coreLaunches(t, launches))
	}
	if scheduled {
		if geodata := string(serving.GetConfig().Geodata); strings.Contains(geodata, "geoip_IR.dat") {
			t.Fatal("the core received the schedule before its database arrived")
		}
	} else if routing := string(serving.GetConfig().RouterConfig); strings.Contains(routing, geofileRule) {
		t.Fatalf("the core was given the rule before its database: %s", routing)
	}

	f.release()
	xrayGeofileFetches.running.Wait()

	applied := currentXrayProcess()
	if applied == nil || !svc.IsXrayRunning() {
		t.Fatalf("no core is running after the database arrived: %v", svc.GetXrayErr())
	}
	if scheduled {
		if geodata := string(applied.GetConfig().Geodata); !strings.Contains(geodata, "geoip_IR.dat") {
			t.Fatal("the running config still lacks the schedule after its database arrived")
		}
	} else if routing := string(applied.GetConfig().RouterConfig); !strings.Contains(routing, geofileRule) {
		t.Fatalf("the running config still lacks the rule after its database arrived: %s", routing)
	}
}

func TestRestartXrayReportsAGeofileItCouldNotDownload(t *testing.T) {
	testRestartXrayReportsGeofileDownloadFailure(t, false)
}

func TestRestartXrayReportsAScheduledGeofileItCouldNotDownload(t *testing.T) {
	testRestartXrayReportsGeofileDownloadFailure(t, true)
}

func testRestartXrayReportsGeofileDownloadFailure(t *testing.T, scheduled bool) {
	t.Helper()
	f := geofileOnDemandFixture(t, fakeUpstream{assets: map[string]string{"geoip.dat": "never uploaded"}, emptyRelease: true})
	svc, binFolder, launches := f.svc, f.binFolder, f.launches
	if scheduled {
		scheduleGeoipIR(t)
	} else {
		f.routeOnGeofile()
	}

	if err := svc.RestartXray(true); err == nil {
		t.Fatal("RestartXray succeeded although the database its config names is missing")
	}
	xrayGeofileFetches.running.Wait()
	if !isNeedXrayReconcile.Load() {
		t.Fatal("a failed download must leave a retry scheduled")
	}

	err := svc.RestartXray(true)
	if err == nil || errors.Is(err, ErrGeofileDownloading) {
		t.Fatalf("RestartXray = %v, want the failed download reported as a failure", err)
	}
	for _, want := range []string{
		"config refused: geo database geoip_IR.dat could not be downloaded, retrying: ",
		"/ir/releases/download/v1/geoip.dat: received status code 404",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("RestartXray = %q, want it to contain %q", err, want)
		}
	}
	if _, statErr := os.Stat(filepath.Join(binFolder, "geoip_IR.dat")); !os.IsNotExist(statErr) {
		t.Fatalf("nothing could be downloaded, so nothing may be installed (stat: %v)", statErr)
	}
	if got := coreLaunches(t, launches); got != 0 {
		t.Fatalf("core launches = %d, want none without the database its config names", got)
	}
}

// Only the real core parses a database, so only it shows that the file the panel downloaded
// is the one its rule is matched against.
func TestRealCoreRoutesOnAGeofileDownloadedForItsConfig(t *testing.T) {
	bin := os.Getenv("XRAY_E2E_BINARY")
	if bin == "" {
		t.Skip("set XRAY_E2E_BINARY to an xray built from go.mod's xray-core (go build github.com/xtls/xray-core/main)")
	}
	inIran := netip.MustParsePrefix("198.51.100.0/24")
	database, err := proto.Marshal(&xraygeodata.GeoIPList{Entry: []*xraygeodata.GeoIP{
		{Code: "IR", Cidr: []*xraygeodata.CIDR{{Ip: inIran.Addr().AsSlice(), Prefix: uint32(inIran.Bits())}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	f := geofileOnDemandFixture(t, fakeUpstream{assets: map[string]string{"geoip.dat": string(database)}, held: true})
	if err := os.Remove(xray.GetBinaryPath()); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bin, xray.GetBinaryPath()); err != nil {
		t.Fatal(err)
	}
	// On Linux a symlinked core looks for its assets beside the file the link points at;
	// an installed core is a real file in the asset folder.
	t.Setenv("XRAY_LOCATION_ASSET", f.binFolder)
	f.routeOnGeofile()

	if err := f.svc.RestartXray(true); !errors.Is(err, ErrGeofileDownloading) {
		t.Fatalf("RestartXray = %v, want the download in progress", err)
	}
	f.release()
	xrayGeofileFetches.running.Wait()
	if !f.svc.IsXrayRunning() {
		t.Fatalf("the core is not running after its database arrived: %v", f.svc.GetXrayErr())
	}

	for ip, want := range map[string]xray.RouteTestResult{
		"198.51.100.7": {Matched: true, OutboundTag: "direct"},
		"203.0.113.9":  {},
	} {
		got, err := f.svc.TestRoute(xray.RouteTestRequest{IP: ip, Port: 443})
		if err != nil || got.Matched != want.Matched || got.OutboundTag != want.OutboundTag {
			t.Errorf("route of %s = %+v, %v; want matched=%t outbound=%q", ip, got, err, want.Matched, want.OutboundTag)
		}
	}
}

const (
	nullCronGeoipIR        = `{"cron":null,"assets":[{"url":"https://example.com/configured.dat","file":"geoip_IR.dat"}]}`
	emptyCronGeoipIR       = `{"cron":"","assets":[{"url":"https://example.com/configured.dat","file":"geoip_IR.dat"}]}`
	customUnscheduledAsset = `{"assets":[{"url":"https://example.com/custom.dat","file":"custom.dat"}]}`
)

func withProbeXrayVersionStub(t *testing.T, fn func(context.Context, string) (string, xray.ExecutableSnapshot, error)) {
	t.Helper()
	original := probeXrayVersion
	probeXrayVersion = fn
	t.Cleanup(func() { probeXrayVersion = original })
}

func writeTemplateGeodata(t *testing.T, rawGeodata string) {
	t.Helper()
	settings := SettingService{}
	template, err := settings.GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(template), &fields); err != nil {
		t.Fatal(err)
	}
	if rawGeodata == "" {
		delete(fields, "geodata")
	} else {
		fields["geodata"] = json.RawMessage(rawGeodata)
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := settings.saveSetting("xrayTemplateConfig", string(encoded)); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyUnscheduledGeodataClassificationMatrix(t *testing.T) {
	for _, tc := range []struct {
		version string
		want    bool
	}{
		{"26.6.26", false},
		{"26.6.27", true},
		{"v26.6.27", true},
		{"26.10.21", true},
		{"v26.10.21", true},
		{"26.10.30", true},
		{"26.10.31", false},
		{"26.12.22", false},
		{"", false},
		{"Unknown", false},
		{"26.10.-1", false},
		{"custom", false},
	} {
		if got := xrayCoreRequiresUnscheduledGeodata(tc.version); got != tc.want {
			t.Errorf("xrayCoreRequiresUnscheduledGeodata(%q) = %v, want %v", tc.version, got, tc.want)
		}
	}

	for _, tc := range []struct {
		name             string
		geodata          string
		routingIP        string
		onDisk           []string
		dirOnDisk        []string
		assetMoved       bool
		probeVer         string
		probeErr         error
		mutateAfterProbe bool
		wantProbes       int
		wantLegacy       bool
		wantTracked      []string
		wantDownloadable []string
		wantMerged       []string
	}{
		{
			name:             "legacy omitted cron missing allowlisted asset",
			geodata:          unscheduledGeoipIR,
			probeVer:         "26.10.21",
			wantProbes:       1,
			wantLegacy:       true,
			wantTracked:      []string{"geoip_IR.dat"},
			wantDownloadable: []string{"geoip_IR.dat"},
			wantMerged:       []string{"geoip_IR.dat"},
		},
		{
			name:             "legacy null cron missing allowlisted asset",
			geodata:          nullCronGeoipIR,
			probeVer:         "26.6.27",
			wantProbes:       1,
			wantLegacy:       true,
			wantTracked:      []string{"geoip_IR.dat"},
			wantDownloadable: []string{"geoip_IR.dat"},
			wantMerged:       []string{"geoip_IR.dat"},
		},
		{
			name:       "explicit empty cron skips probe and fetch",
			geodata:    emptyCronGeoipIR,
			probeVer:   "26.10.21",
			wantProbes: 0,
		},
		{
			name:       "scheduled geodata skips legacy unscheduled probe",
			geodata:    scheduledGeoipIR,
			probeVer:   "26.10.21",
			wantProbes: 0,
			wantMerged: []string{"geoip_IR.dat"},
		},
		{
			name:       "malformed geodata skips probe",
			geodata:    `{"assets":false}`,
			probeVer:   "26.10.21",
			wantProbes: 0,
		},
		{
			name:       "present regular file skips probe",
			geodata:    unscheduledGeoipIR,
			onDisk:     []string{"geoip_IR.dat"},
			probeVer:   "26.10.21",
			wantProbes: 0,
		},
		{
			name:             "nonregular directory at asset path still probes once",
			geodata:          unscheduledGeoipIR,
			dirOnDisk:        []string{"geoip_IR.dat"},
			probeVer:         "26.10.21",
			wantProbes:       1,
			wantLegacy:       true,
			wantTracked:      []string{"geoip_IR.dat"},
			wantDownloadable: []string{"geoip_IR.dat"},
			wantMerged:       []string{"geoip_IR.dat"},
		},
		{
			name:        "custom asset tracked without auto-download",
			geodata:     customUnscheduledAsset,
			probeVer:    "26.10.21",
			wantProbes:  1,
			wantLegacy:  true,
			wantTracked: []string{"custom.dat"},
		},
		{
			name:        "moved asset folder tracked without auto-download",
			geodata:     unscheduledGeoipIR,
			assetMoved:  true,
			probeVer:    "26.10.21",
			wantProbes:  1,
			wantLegacy:  true,
			wantTracked: []string{"geoip_IR.dat"},
		},
		{
			name:       "unsafe asset names are ignored without probing",
			geodata:    `{"assets":[{"file":"../geoip_IR.dat"},{"file":"a:b.dat"},{"file":"."},{"file":"sub\\a.dat"}]}`,
			probeVer:   "26.10.21",
			wantProbes: 0,
		},
		{
			name:       "modern 26.10.31 requires no unscheduled downloads",
			geodata:    unscheduledGeoipIR,
			probeVer:   "26.10.31",
			wantProbes: 1,
		},
		{
			name:       "modern 26.12.22 requires no unscheduled downloads",
			geodata:    unscheduledGeoipIR,
			probeVer:   "26.12.22",
			wantProbes: 1,
		},
		{
			name:       "probe timeout adds no unscheduled downloads",
			geodata:    unscheduledGeoipIR,
			probeErr:   context.DeadlineExceeded,
			wantProbes: 1,
		},
		{
			name:       "probe changed error adds no unscheduled downloads",
			geodata:    unscheduledGeoipIR,
			probeErr:   xray.ErrExecutableChanged,
			wantProbes: 1,
		},
		{
			name:       "unrecognized version string adds no unscheduled downloads",
			geodata:    unscheduledGeoipIR,
			probeVer:   "Unknown",
			wantProbes: 1,
		},
		{
			name:             "binary replaced after probe discards legacy classification",
			geodata:          unscheduledGeoipIR,
			probeVer:         "26.10.21",
			mutateAfterProbe: true,
			wantProbes:       1,
		},
		{
			name:             "routing and unscheduled duplicates merge cleanly",
			geodata:          `{"assets":[{"file":"geoip_IR.dat"},{"file":"geoip_RU.dat"}]}`,
			routingIP:        "ext:geoip_IR.dat:ir",
			probeVer:         "26.10.21",
			wantProbes:       1,
			wantLegacy:       true,
			wantTracked:      []string{"geoip_IR.dat", "geoip_RU.dat"},
			wantDownloadable: []string{"geoip_IR.dat", "geoip_RU.dat"},
			wantMerged:       []string{"geoip_IR.dat", "geoip_RU.dat"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binFolder := t.TempDir()
			t.Setenv("XUI_BIN_FOLDER", binFolder)
			unsetXrayAssetLocation(t)
			if tc.assetMoved {
				t.Setenv("XRAY_LOCATION_ASSET", t.TempDir())
			}
			binaryPath := xray.GetBinaryPath()
			if err := os.WriteFile(binaryPath, []byte("candidate-v1"), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, name := range tc.onDisk {
				if err := os.WriteFile(filepath.Join(binFolder, name), []byte("db"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range tc.dirOnDisk {
				if err := os.Mkdir(filepath.Join(binFolder, name), 0o700); err != nil {
					t.Fatal(err)
				}
			}

			var probes atomic.Int32
			withProbeXrayVersionStub(t, func(_ context.Context, path string) (string, xray.ExecutableSnapshot, error) {
				probes.Add(1)
				if tc.probeErr != nil {
					return "", xray.ExecutableSnapshot{}, tc.probeErr
				}
				snap, err := xray.SnapshotExecutable(path)
				if err != nil {
					return "", xray.ExecutableSnapshot{}, err
				}
				if tc.mutateAfterProbe {
					if err := os.WriteFile(path, []byte("candidate-v2-mutated"), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				return tc.probeVer, snap, nil
			})

			cfg := configNamingGeofiles(t, tc.routingIP, "example.com")
			cfg.Geodata = []byte(tc.geodata)
			tracked, downloadable, _, legacy := classifyCandidateUnscheduledGeofiles(context.Background(), cfg, binaryPath)
			if got := int(probes.Load()); got != tc.wantProbes {
				t.Fatalf("probe count = %d, want %d", got, tc.wantProbes)
			}
			if legacy != tc.wantLegacy {
				t.Fatalf("legacy = %v, want %v", legacy, tc.wantLegacy)
			}
			if !slices.Equal(tracked, tc.wantTracked) {
				t.Fatalf("tracked = %q, want %q", tracked, tc.wantTracked)
			}
			if !slices.Equal(downloadable, tc.wantDownloadable) {
				t.Fatalf("downloadable = %q, want %q", downloadable, tc.wantDownloadable)
			}
			merged := mergeGeofileNames(missingGeofiles(cfg), downloadable)
			if !slices.Equal(merged, tc.wantMerged) {
				t.Fatalf("merged = %q, want %q", merged, tc.wantMerged)
			}
		})
	}

	t.Run("no cross-admission version cache", func(t *testing.T) {
		binFolder := t.TempDir()
		t.Setenv("XUI_BIN_FOLDER", binFolder)
		unsetXrayAssetLocation(t)
		binaryPath := xray.GetBinaryPath()
		if err := os.WriteFile(binaryPath, []byte("modern"), 0o700); err != nil {
			t.Fatal(err)
		}
		var probes atomic.Int32
		currentVer := "26.12.22"
		withProbeXrayVersionStub(t, func(_ context.Context, path string) (string, xray.ExecutableSnapshot, error) {
			probes.Add(1)
			snap, err := xray.SnapshotExecutable(path)
			return currentVer, snap, err
		})
		cfg := &xray.Config{Geodata: []byte(unscheduledGeoipIR)}
		_, _, _, legacy1 := classifyCandidateUnscheduledGeofiles(context.Background(), cfg, binaryPath)
		currentVer = "26.10.21"
		_, downloadable2, _, legacy2 := classifyCandidateUnscheduledGeofiles(context.Background(), cfg, binaryPath)
		if probes.Load() != 2 || legacy1 || !legacy2 || !slices.Equal(downloadable2, []string{"geoip_IR.dat"}) {
			t.Fatalf("probes=%d legacy1=%v legacy2=%v downloadable2=%q", probes.Load(), legacy1, legacy2, downloadable2)
		}
	})
}

func TestCandidateDependenciesFollowLegacyUnscheduledGeodata(t *testing.T) {
	binFolder := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", binFolder)
	unsetXrayAssetLocation(t)
	binaryPath := xray.GetBinaryPath()
	if err := os.WriteFile(binaryPath, []byte("legacy-v1"), 0o700); err != nil {
		t.Fatal(err)
	}

	var probes atomic.Int32
	withProbeXrayVersionStub(t, func(context.Context, string) (string, xray.ExecutableSnapshot, error) {
		probes.Add(1)
		return "26.10.21", xray.ExecutableSnapshot{}, nil
	})

	replaceFile := func(path, payload string, seconds int64) {
		t.Helper()
		staged := path + ".tmp"
		if err := os.WriteFile(staged, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp := time.Unix(seconds, 0)
		if err := os.Chtimes(staged, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(staged, path); err != nil {
			t.Fatal(err)
		}
	}

	cfg := &xray.Config{Geodata: []byte(unscheduledGeoipIR)}
	path := filepath.Join(binFolder, "geoip_IR.dat")
	tracked := []string{"geoip_IR.dat"}
	now := time.Unix(1000, 0)

	exhaustRetries := func(names []string) *xrayLifecycle {
		state := &xrayLifecycle{}
		for range xrayRestoredCandidateRetries + 1 {
			state.rejectCandidateWithUnscheduled(cfg, 5, true, true, names, now)
		}
		if !state.deferCandidate(cfg, 5, true, now.Add(time.Hour)) {
			t.Fatal("exhausted candidate is not deferred")
		}
		return state
	}

	// Mutating caller slice must not corrupt stored unscheduled names.
	callerSlice := []string{"geoip_IR.dat"}
	awaiting := exhaustRetries(callerSlice)
	callerSlice[0] = "tampered.dat"
	if !slices.Equal(awaiting.rejection.unscheduled, tracked) {
		t.Fatalf("stored unscheduled = %q, want %q", awaiting.rejection.unscheduled, tracked)
	}

	// Probe flip to empty unscheduled must not rearm exhausted retries and must preserve tracked names.
	awaiting.rejectCandidateWithUnscheduled(cfg, 5, true, true, nil, now)
	if !awaiting.deferCandidate(cfg, 5, true, now.Add(time.Hour)) {
		t.Fatal("probe flip rearmed exhausted retry budget")
	}
	if !slices.Equal(awaiting.rejection.unscheduled, tracked) {
		t.Fatalf("probe flip dropped tracked unscheduled = %q, want %q", awaiting.rejection.unscheduled, tracked)
	}

	// Missing -> regular lifts deferral; routine regular -> regular refresh keeps deferral.
	replaceFile(path, "first", 100)
	if awaiting.deferCandidate(cfg, 5, true, now.Add(time.Hour)) {
		t.Fatal("arrival of legacy unscheduled asset did not lift deferral")
	}
	exhausted := exhaustRetries(tracked)
	replaceFile(path, "refreshed contents", 200)
	if !exhausted.deferCandidate(cfg, 5, true, now.Add(time.Hour)) {
		t.Fatal("routine regular refresh rearmed exhausted retry budget")
	}

	// Nonregular directory -> regular file lifts deferral.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	dirBlocked := exhaustRetries(tracked)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	replaceFile(path, "replaced dir", 300)
	if dirBlocked.deferCandidate(cfg, 5, true, now.Add(time.Hour)) {
		t.Fatal("replacing directory with regular file did not lift deferral")
	}

	// Replacing installed binary lifts deferral.
	binaryBlocked := exhaustRetries(tracked)
	replaceFile(binaryPath, "upgraded-modern-binary", 400)
	if binaryBlocked.deferCandidate(cfg, 5, true, now.Add(time.Hour)) {
		t.Fatal("replacing installed binary did not lift deferral")
	}

	// Dual-use routing ext: keeps metadata sensitivity.
	dualCfg := &xray.Config{
		Geodata:      []byte(unscheduledGeoipIR),
		RouterConfig: []byte(`{"rules":[{"ip":["ext:geoip_IR.dat:ir"]}]}`),
	}
	beforeDual := xrayCandidateDependenciesWithUnscheduled(dualCfg, tracked)
	replaceFile(path, "dual use updated", 500)
	if xrayCandidateDependenciesWithUnscheduled(dualCfg, tracked) == beforeDual {
		t.Fatal("dual-use routing dependency lost metadata sensitivity")
	}

	// Custom asset in moved asset folder lifts deferral when manually placed.
	movedDir := t.TempDir()
	t.Setenv("XRAY_LOCATION_ASSET", movedDir)
	customCfg := &xray.Config{Geodata: []byte(customUnscheduledAsset)}
	customState := &xrayLifecycle{}
	for range xrayRestoredCandidateRetries + 1 {
		customState.rejectCandidateWithUnscheduled(customCfg, 7, true, true, []string{"custom.dat"}, now)
	}
	if !customState.deferCandidate(customCfg, 7, true, now.Add(time.Hour)) {
		t.Fatal("missing custom unscheduled asset was not deferred")
	}
	replaceFile(filepath.Join(movedDir, "custom.dat"), "operator custom db", 600)
	if customState.deferCandidate(customCfg, 7, true, now.Add(time.Hour)) {
		t.Fatal("manual placement of custom unscheduled asset did not lift deferral")
	}

	if probes.Load() != 0 {
		t.Fatalf("candidate deferral invoked %d version probes, want 0", probes.Load())
	}
}

func geofileOnDemandVersionFixture(t *testing.T, version string, upstream fakeUpstream) (geofileOnDemand, *atomic.Int32) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in requires POSIX /bin/sh")
	}
	launches := filepath.Join(t.TempDir(), "launches")
	svc, _ := setupStageBReadinessFixture(t, testxray.CoreScriptWithPreStart(version, true, fmt.Sprintf("echo x >> %q", launches)))
	unsetXrayAssetLocation(t)
	clear(xrayGeofileFetches.failures)
	t.Cleanup(func() { clear(xrayGeofileFetches.failures) })

	var probes atomic.Int32
	origProbe := probeXrayVersion
	withProbeXrayVersionStub(t, func(ctx context.Context, path string) (string, xray.ExecutableSnapshot, error) {
		probes.Add(1)
		return origProbe(ctx, path)
	})

	release := serveGeoipIR(t, upstream)
	t.Cleanup(xrayGeofileFetches.running.Wait)
	t.Cleanup(release)
	return geofileOnDemand{svc: svc, binFolder: config.GetBinFolderPath(), launches: launches, release: release}, &probes
}

func TestRestartXrayLegacyUnscheduledGeodata(t *testing.T) {
	t.Run("legacy omitted cron fetches once with zero premature launches and zero probes while deferred", func(t *testing.T) {
		f, probes := geofileOnDemandVersionFixture(t, "26.10.21", fakeUpstream{
			assets: map[string]string{"geoip.dat": "iran ranges"},
			held:   true,
		})
		writeTemplateGeodata(t, unscheduledGeoipIR)

		err := f.svc.RestartXray(true)
		if err == nil || err.Error() != geofileWaiting || !errors.Is(err, ErrGeofileDownloading) {
			t.Fatalf("RestartXray = %v, want %q", err, geofileWaiting)
		}
		if got := coreLaunches(t, f.launches); got != 0 {
			t.Fatalf("core launches = %d, want 0", got)
		}
		probesAfterFirst := probes.Load()
		if probesAfterFirst != 1 {
			t.Fatalf("probes after first refusal = %d, want 1", probesAfterFirst)
		}

		// A deferred retry while downloading must do zero probes and zero launches.
		if err := f.svc.RestartXray(false); !errors.Is(err, ErrXrayCandidateDeferred) {
			t.Fatalf("deferred RestartXray = %v, want ErrXrayCandidateDeferred", err)
		}
		if probes.Load() != probesAfterFirst || coreLaunches(t, f.launches) != 0 {
			t.Fatalf("deferred retry ran probes=%d launches=%d", probes.Load(), coreLaunches(t, f.launches))
		}

		f.release()
		xrayGeofileFetches.running.Wait()
		if !f.svc.IsXrayRunning() || coreLaunches(t, f.launches) != 1 {
			t.Fatalf("core running=%v launches=%d after download", f.svc.IsXrayRunning(), coreLaunches(t, f.launches))
		}
		if reason := xrayState.mismatchReason(); reason != "" {
			t.Fatalf("mismatch reason = %q, want empty", reason)
		}
	})

	t.Run("legacy null cron fetches once and starts", func(t *testing.T) {
		f, _ := geofileOnDemandVersionFixture(t, "26.6.27", fakeUpstream{
			assets: map[string]string{"geoip.dat": "iran ranges"},
			held:   true,
		})
		writeTemplateGeodata(t, nullCronGeoipIR)

		if err := f.svc.RestartXray(true); !errors.Is(err, ErrGeofileDownloading) {
			t.Fatalf("RestartXray = %v, want ErrGeofileDownloading", err)
		}
		f.release()
		xrayGeofileFetches.running.Wait()
		if !f.svc.IsXrayRunning() || coreLaunches(t, f.launches) != 1 {
			t.Fatalf("core running=%v launches=%d", f.svc.IsXrayRunning(), coreLaunches(t, f.launches))
		}
	})

	t.Run("legacy explicit empty cron does not probe or fetch", func(t *testing.T) {
		f, probes := geofileOnDemandVersionFixture(t, "26.10.21", fakeUpstream{
			assets:       map[string]string{"geoip.dat": "never"},
			emptyRelease: true,
		})
		writeTemplateGeodata(t, emptyCronGeoipIR)

		if err := f.svc.RestartXray(true); err != nil {
			t.Fatalf("fake core RestartXray = %v", err)
		}
		if probes.Load() != 0 {
			t.Fatalf("probes = %d, want 0 for explicit empty cron", probes.Load())
		}
		if _, err := os.Stat(filepath.Join(f.binFolder, "geoip_IR.dat")); !os.IsNotExist(err) {
			t.Fatalf("unexpected geoip_IR.dat created (stat: %v)", err)
		}
	})

	t.Run("modern core starts offline with zero HTTP requests", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("shell stand-in requires POSIX /bin/sh")
		}
		launches := filepath.Join(t.TempDir(), "launches")
		svc, _ := setupStageBReadinessFixture(t, testxray.CoreScriptWithPreStart("26.12.22", true, fmt.Sprintf("echo x >> %q", launches)))
		unsetXrayAssetLocation(t)

		var httpHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpHits.Add(1)
			http.Error(w, "unexpected download", http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)
		origAllowlist := geofileAllowlist
		geofileAllowlist = map[string]geofileEntry{"geoip_IR.dat": {srv.URL + "/ir", "geoip.dat", "geoip_IR.dat"}}
		t.Cleanup(func() { geofileAllowlist = origAllowlist })

		writeTemplateGeodata(t, unscheduledGeoipIR)
		if err := svc.RestartXray(true); err != nil {
			t.Fatalf("modern core RestartXray = %v", err)
		}
		if httpHits.Load() != 0 || !svc.IsXrayRunning() || coreLaunches(t, launches) != 1 {
			t.Fatalf("httpHits=%d running=%v launches=%d", httpHits.Load(), svc.IsXrayRunning(), coreLaunches(t, launches))
		}
	})

	t.Run("running legacy core stays up during download and failed download", func(t *testing.T) {
		f, _ := geofileOnDemandVersionFixture(t, "26.10.21", fakeUpstream{
			assets:       map[string]string{"geoip.dat": "never"},
			emptyRelease: true,
		})
		if err := f.svc.RestartXray(true); err != nil {
			t.Fatalf("initial start: %v", err)
		}
		serving := currentXrayProcess()
		writeTemplateGeodata(t, unscheduledGeoipIR)

		if err := f.svc.RestartXray(false); !errors.Is(err, ErrGeofileDownloading) {
			t.Fatalf("RestartXray = %v, want ErrGeofileDownloading", err)
		}
		xrayGeofileFetches.running.Wait()
		if currentXrayProcess() != serving || !serving.IsRunning() || coreLaunches(t, f.launches) != 1 {
			t.Fatal("running legacy core was interrupted by failed unscheduled download")
		}
	})

	t.Run("urgent session cutoff skips legacy version probe", func(t *testing.T) {
		f, probes := geofileOnDemandVersionFixture(t, "26.10.21", fakeUpstream{
			assets: map[string]string{"geoip.dat": "iran ranges"},
			held:   true,
		})
		if err := f.svc.RestartXray(true); err != nil {
			t.Fatalf("initial start: %v", err)
		}
		writeTemplateGeodata(t, unscheduledGeoipIR)
		markSessionDropPending()

		if err := f.svc.RestartXray(false); err != nil {
			t.Fatalf("urgent cutoff RestartXray: %v", err)
		}
		if probes.Load() != 0 {
			t.Fatalf("urgent cutoff ran %d version probes, want 0", probes.Load())
		}
	})

	t.Run("manual stop during held download keeps core stopped", func(t *testing.T) {
		f, _ := geofileOnDemandVersionFixture(t, "26.10.21", fakeUpstream{
			assets: map[string]string{"geoip.dat": "iran ranges"},
			held:   true,
		})
		writeTemplateGeodata(t, unscheduledGeoipIR)
		if err := f.svc.RestartXray(true); !errors.Is(err, ErrGeofileDownloading) {
			t.Fatalf("RestartXray = %v, want ErrGeofileDownloading", err)
		}
		if err := f.svc.StopXray(); !errors.Is(err, ErrXrayNotRunning) {
			t.Fatalf("StopXray = %v, want ErrXrayNotRunning", err)
		}
		if !isManuallyStopped.Load() {
			t.Fatal("StopXray did not record manual stop intent")
		}
		f.release()
		xrayGeofileFetches.running.Wait()
		if f.svc.IsXrayRunning() || coreLaunches(t, f.launches) != 0 {
			t.Fatalf("manually stopped core was started after download (running=%v launches=%d)", f.svc.IsXrayRunning(), coreLaunches(t, f.launches))
		}
	})

	t.Run("database restore on stopped legacy core starts download immediately", func(t *testing.T) {
		f, probes := geofileOnDemandVersionFixture(t, "26.10.21", fakeUpstream{
			assets: map[string]string{"geoip.dat": "iran ranges"},
			held:   true,
		})
		writeTemplateGeodata(t, unscheduledGeoipIR)

		err := f.svc.RestartXrayFrom(true, XrayOriginDatabaseRestore)
		if !errors.Is(err, ErrGeofileDownloading) {
			t.Fatalf("RestartXrayFrom(DatabaseRestore) = %v, want ErrGeofileDownloading", err)
		}
		if probes.Load() != 1 || coreLaunches(t, f.launches) != 0 {
			t.Fatalf("probes=%d launches=%d, want 1 and 0", probes.Load(), coreLaunches(t, f.launches))
		}

		f.release()
		xrayGeofileFetches.running.Wait()
		if !f.svc.IsXrayRunning() || coreLaunches(t, f.launches) != 1 {
			t.Fatalf("core running=%v launches=%d after restore download", f.svc.IsXrayRunning(), coreLaunches(t, f.launches))
		}
	})
}

func TestRealCoreStartsWithScheduledAndModernUnscheduledGeodata(t *testing.T) {
	bin := os.Getenv("XRAY_E2E_BINARY")
	if bin == "" {
		t.Skip("set XRAY_E2E_BINARY to an xray built from go.mod's xray-core (go build github.com/xtls/xray-core/main)")
	}
	rawBin, err := os.ReadFile(bin)
	if err != nil {
		t.Fatalf("read XRAY_E2E_BINARY: %v", err)
	}
	inIran := netip.MustParsePrefix("198.51.100.0/24")
	geoipProto, err := proto.Marshal(&xraygeodata.GeoIPList{Entry: []*xraygeodata.GeoIP{
		{Code: "IR", Cidr: []*xraygeodata.CIDR{{Ip: inIran.Addr().AsSlice(), Prefix: uint32(inIran.Bits())}}},
	}})
	if err != nil {
		t.Fatal(err)
	}

	installRealCore := func(t *testing.T) (*XrayService, string) {
		t.Helper()
		svc, _ := setupStageBReadinessFixture(t, "")
		unsetXrayAssetLocation(t)
		clear(xrayGeofileFetches.failures)
		t.Cleanup(func() { clear(xrayGeofileFetches.failures) })
		_ = os.Remove(xray.GetBinaryPath())
		target := xray.GetBinaryPath()
		if runtime.GOOS == "windows" {
			target += ".exe"
		}
		if err := os.WriteFile(target, rawBin, 0o700); err != nil {
			t.Fatal(err)
		}
		return svc, config.GetBinFolderPath()
	}

	t.Run("modern core starts offline with omitted and null cron", func(t *testing.T) {
		svc, binFolder := installRealCore(t)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.Error(w, "offline", http.StatusServiceUnavailable)
		}))
		t.Cleanup(srv.Close)
		origAllowlist := geofileAllowlist
		geofileAllowlist = map[string]geofileEntry{"geoip_IR.dat": {srv.URL + "/ir", "geoip.dat", "geoip_IR.dat"}}
		t.Cleanup(func() { geofileAllowlist = origAllowlist })

		for _, rawGeodata := range []string{unscheduledGeoipIR, nullCronGeoipIR} {
			writeTemplateGeodata(t, rawGeodata)
			if err := svc.RestartXray(true); err != nil {
				t.Fatalf("RestartXray(%s): %v", rawGeodata, err)
			}
			if !svc.IsXrayRunning() {
				t.Fatalf("real core not running for %s: %v", rawGeodata, svc.GetXrayErr())
			}
		}
		if hits.Load() != 0 {
			t.Fatalf("modern core made %d HTTP requests, want 0", hits.Load())
		}
		if _, err := os.Stat(filepath.Join(binFolder, "geoip_IR.dat")); !os.IsNotExist(err) {
			t.Fatalf("unexpected geoip_IR.dat on disk (stat: %v)", err)
		}
	})

	t.Run("scheduled geodata fetches valid protobuf and starts real core", func(t *testing.T) {
		svc, binFolder := installRealCore(t)
		release := serveGeoipIR(t, fakeUpstream{
			assets: map[string]string{"geoip.dat": string(geoipProto)},
			held:   true,
		})
		t.Cleanup(xrayGeofileFetches.running.Wait)
		t.Cleanup(release)

		writeTemplateGeodata(t, scheduledGeoipIR)
		if err := svc.RestartXray(true); !errors.Is(err, ErrGeofileDownloading) {
			t.Fatalf("RestartXray = %v, want ErrGeofileDownloading", err)
		}
		release()
		xrayGeofileFetches.running.Wait()
		if !svc.IsXrayRunning() {
			t.Fatalf("real core not running after scheduled geofile download: %v", svc.GetXrayErr())
		}
		if _, err := os.Stat(filepath.Join(binFolder, "geoip_IR.dat")); err != nil {
			t.Fatalf("scheduled geoip_IR.dat missing: %v", err)
		}
	})
}
