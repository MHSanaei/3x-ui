package service

import (
	"archive/zip"
	"bytes"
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
	"os/exec"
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
		geodata    string
		onDisk     []string
		assetMoved bool
		want       []string
	}{
		{name: "a routing rule names a database nobody downloaded", routingIP: "ext:geoip_IR.dat:ir", sniffing: "example.com", want: []string{"geoip_IR.dat"}},
		{name: "a negated rule names it just the same", routingIP: "!ext:geoip_RU.dat:ru", sniffing: "example.com", want: []string{"geoip_RU.dat"}},
		{name: "a sniffing exclusion names it", routingIP: "10.0.0.0/8", sniffing: "ext:geosite_IR.dat:ir", want: []string{"geosite_IR.dat"}},
		{name: "the geodata schedule updates databases no rule names", routingIP: "ext:geosite_RU.dat:ru", sniffing: "example.com", geodata: `{"cron":"0 4 * * *","assets":[{"url":"https://example.com/a.dat","file":"geoip_IR.dat"},{"url":"https://example.com/b.dat","file":"geoip_RU.dat"}]}`, want: []string{"geoip_IR.dat", "geoip_RU.dat", "geosite_RU.dat"}},
		{name: "modern cores ignore unused geodata assets without a schedule", routingIP: "10.0.0.0/8", sniffing: "example.com", geodata: `{"assets":[{"url":"https://example.com/a.dat","file":"geoip_IR.dat"}]}`},
		{name: "scheduled and routed db is downloaded once", routingIP: "ext:geoip_IR.dat:ir", geodata: `{"cron":"0 4 * * *","assets":[{"file":"geoip_IR.dat"},{"file":"geoip_IR.dat"}]}`, want: []string{"geoip_IR.dat"}},
		{name: "scheduled databases on disk need no download", geodata: `{"cron":"0 4 * * *","assets":[{"file":"geoip_IR.dat"}]}`, onDisk: []string{"geoip_IR.dat"}},
		{name: "schedule cannot download custom or unsafe names", geodata: `{"cron":"0 4 * * *","assets":[{"file":"custom.dat"},{"file":"../geoip_IR.dat"},{"file":""}]}`},
		{name: "schedule does not manage the operator's asset directory", geodata: `{"cron":"0 4 * * *","assets":[{"file":"geoip_IR.dat"}]}`, assetMoved: true},
		{name: "empty schedule is ignored", geodata: `{"cron":"","assets":[{"file":"geoip_IR.dat"}]}`},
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

			cfg := configNamingGeofiles(t, tc.routingIP, tc.sniffing)
			cfg.Geodata = []byte(tc.geodata)
			got := missingGeofiles(cfg)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("missingGeofiles = %q, want %q", got, tc.want)
			}
		})
	}
}

const scheduledGeoipIR = `{"cron":"0 4 * * *","assets":[{"url":"https://example.com/configured.dat","file":"geoip_IR.dat"}]}`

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
	settings := SettingService{}
	template, err := settings.GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(template), &fields); err != nil {
		t.Fatal(err)
	}
	fields["geodata"] = json.RawMessage(scheduledGeoipIR)
	config, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := settings.saveSetting("xrayTemplateConfig", string(config)); err != nil {
		t.Fatal(err)
	}
}

func TestRestartXrayDownloadsAGeofileItsConfigNamesBeforeStartingTheCore(t *testing.T) {
	testRestartXrayDownloadsGeofileBeforeStarting(t, false)
}

func TestRestartXrayDownloadsScheduledGeofileBeforeStartingTheCore(t *testing.T) {
	testRestartXrayDownloadsGeofileBeforeStarting(t, true)
}

func testRestartXrayDownloadsGeofileBeforeStarting(t *testing.T, scheduled bool) {
	t.Helper()
	f := geofileOnDemandFixture(t, fakeUpstream{assets: map[string]string{"geoip.dat": "iran ranges"}, held: true})
	svc, binFolder, launches := f.svc, f.binFolder, f.launches
	if scheduled {
		scheduleGeoipIR(t)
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

type testVersionCoreSpec struct {
	version      string
	statUnsched  bool
	rejectConfig bool
	failVersion  bool
	nonNumeric   bool
	withAPI      bool
}

var (
	compiledVersionCoresMu sync.Mutex
	compiledVersionCores   = map[testVersionCoreSpec][]byte{}
)

// buildTestVersionCore compiles a native test core supporting -version, run -test, and optionally -c.
func buildTestVersionCore(t *testing.T, spec testVersionCoreSpec) []byte {
	t.Helper()
	compiledVersionCoresMu.Lock()
	if data, ok := compiledVersionCores[spec]; ok {
		compiledVersionCoresMu.Unlock()
		return data
	}
	compiledVersionCoresMu.Unlock()

	srcDir := t.TempDir()
	var src string
	if !spec.withAPI {
		src = `package main

import (
	"fmt"
	"os"
)

var (
	coreVersion  = "26.12.22"
	failVersion  = "false"
	nonNumeric   = "false"
	rejectConfig = "false"
)

func main() {
	args := os.Args[1:]
	if len(args) == 1 && args[0] == "-version" {
		if logPath := os.Getenv("TEST_XRAY_PROBE_LOG"); logPath != "" {
			if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
				_, _ = f.WriteString("p\n")
				_ = f.Close()
			}
		}
		if failVersion == "true" {
			fmt.Fprintln(os.Stderr, "probe failed")
			os.Exit(1)
		}
		if nonNumeric == "true" {
			fmt.Println("Xray custom-dev (test)")
			return
		}
		fmt.Printf("Xray %s (test)\n", coreVersion)
		return
	}
	if len(args) == 4 && args[0] == "run" && args[1] == "-test" && args[2] == "-c" {
		if rejectConfig == "true" {
			fmt.Fprintln(os.Stderr, "fake core refuses this config")
			os.Exit(23)
		}
		fmt.Println("Configuration OK.")
		return
	}
	os.Exit(99)
}
`
	} else {
		src = `package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	statsService "github.com/xtls/xray-core/app/stats/command"
	"google.golang.org/grpc"
)

var (
	coreVersion  = "26.12.22"
	statUnsched  = "false"
	rejectConfig = "false"
	failVersion  = "false"
	nonNumeric   = "false"
)

type statsServer struct {
	statsService.UnimplementedStatsServiceServer
	started time.Time
}

func (s *statsServer) GetSysStats(context.Context, *statsService.SysStatsRequest) (*statsService.SysStatsResponse, error) {
	return &statsService.SysStatsResponse{Uptime: uint32(time.Since(s.started).Seconds())}, nil
}

func (s *statsServer) QueryStats(context.Context, *statsService.QueryStatsRequest) (*statsService.QueryStatsResponse, error) {
	return &statsService.QueryStatsResponse{}, nil
}

type cfgDoc struct {
	Geodata *struct {
		Cron   *string ` + "`json:\"cron\"`" + `
		Assets []struct {
			File string ` + "`json:\"file\"`" + `
		} ` + "`json:\"assets\"`" + `
	} ` + "`json:\"geodata\"`" + `
	Inbounds []struct {
		Tag    string ` + "`json:\"tag\"`" + `
		Listen string ` + "`json:\"listen\"`" + `
		Port   int    ` + "`json:\"port\"`" + `
	} ` + "`json:\"inbounds\"`" + `
}

func checkGeodata(cfg cfgDoc) error {
	if rejectConfig == "true" {
		return fmt.Errorf("fake core refuses this config")
	}
	if cfg.Geodata == nil {
		return nil
	}
	if cfg.Geodata.Cron != nil && *cfg.Geodata.Cron == "" {
		return fmt.Errorf("invalid geodata cron: empty spec string")
	}
	needAssets := (cfg.Geodata.Cron != nil && *cfg.Geodata.Cron != "") || (cfg.Geodata.Cron == nil && statUnsched == "true")
	if !needAssets {
		return nil
	}
	assetDir := os.Getenv("XRAY_LOCATION_ASSET")
	if assetDir == "" {
		exe, _ := os.Executable()
		assetDir = filepath.Dir(exe)
	}
	for _, a := range cfg.Geodata.Assets {
		info, err := os.Stat(filepath.Join(assetDir, a.File))
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("invalid geodata asset file: %s", a.File)
		}
	}
	return nil
}

func loadConfig(path string) (cfgDoc, error) {
	var raw []byte
	var err error
	if path == "stdin:" {
		raw, err = io.ReadAll(os.Stdin)
	} else {
		raw, err = os.ReadFile(path)
	}
	if err != nil {
		return cfgDoc{}, err
	}
	var cfg cfgDoc
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfgDoc{}, err
	}
	return cfg, nil
}

func main() {
	args := os.Args[1:]
	if len(args) == 1 && args[0] == "-version" {
		if logPath := os.Getenv("TEST_XRAY_PROBE_LOG"); logPath != "" {
			if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
				_, _ = f.WriteString("p\n")
				_ = f.Close()
			}
		}
		if failVersion == "true" {
			fmt.Fprintln(os.Stderr, "probe failed")
			os.Exit(1)
		}
		if nonNumeric == "true" {
			fmt.Println("Xray custom-dev (test)")
			return
		}
		fmt.Printf("Xray %s (test)\n", coreVersion)
		return
	}
	if len(args) == 4 && args[0] == "run" && args[1] == "-test" && args[2] == "-c" {
		cfg, err := loadConfig(args[3])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(23)
		}
		if err := checkGeodata(cfg); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(23)
		}
		fmt.Println("Configuration OK.")
		return
	}
	if len(args) == 2 && args[0] == "-c" {
		if logPath := os.Getenv("TEST_XRAY_LAUNCH_LOG"); logPath != "" {
			if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
				_, _ = f.WriteString("x\n")
				_ = f.Close()
			}
		}
		cfg, err := loadConfig(args[1])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(23)
		}
		if err := checkGeodata(cfg); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(23)
		}
		for _, ib := range cfg.Inbounds {
			if ib.Tag == "api" && ib.Port > 0 {
				host := ib.Listen
				if host == "" {
					host = "127.0.0.1"
				}
				ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(ib.Port)))
				if err != nil {
					fmt.Fprintln(os.Stderr, err)
					os.Exit(23)
				}
				srv := grpc.NewServer()
				statsService.RegisterStatsServiceServer(srv, &statsServer{started: time.Now()})
				go func() { _ = srv.Serve(ln) }()
			}
		}
		for {
			time.Sleep(time.Hour)
		}
	}
	os.Exit(99)
}
`
	}
	srcFile := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(srcFile, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(srcDir, "core")
	if runtime.GOOS == "windows" {
		outFile += ".exe"
	}
	ldflags := fmt.Sprintf("-X main.coreVersion=%s -X main.failVersion=%t -X main.nonNumeric=%t -X main.rejectConfig=%t",
		spec.version, spec.failVersion, spec.nonNumeric, spec.rejectConfig)
	if spec.withAPI {
		ldflags += fmt.Sprintf(" -X main.statUnsched=%t", spec.statUnsched)
	}
	cmd := exec.Command("go", "build", "-ldflags", ldflags, "-o", outFile, srcFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build test core %+v: %v: %s", spec, err, out)
	}
	data, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	compiledVersionCoresMu.Lock()
	compiledVersionCores[spec] = data
	compiledVersionCoresMu.Unlock()
	return data
}

func installTestVersionCore(t *testing.T, binFolder string, spec testVersionCoreSpec) string {
	t.Helper()
	name := xray.GetBinaryName()
	if runtime.GOOS == "windows" && filepath.Ext(name) == "" {
		name += ".exe"
	}
	dst := filepath.Join(binFolder, name)
	if err := os.WriteFile(dst, buildTestVersionCore(t, spec), 0o755); err != nil {
		t.Fatal(err)
	}
	return dst
}

func platformReleaseZip(t *testing.T, binary []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entry := "xray"
	if runtime.GOOS == "windows" {
		entry = "xray.exe"
	}
	w, err := zw.Create(entry)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(binary); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func setTemplateGeodata(t *testing.T, rawGeodata string) {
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
	fields["geodata"] = json.RawMessage(rawGeodata)
	cfgBytes, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := settings.saveSetting("xrayTemplateConfig", string(cfgBytes)); err != nil {
		t.Fatal(err)
	}
}

func setupNativeGeofileFixture(t *testing.T, spec testVersionCoreSpec, upstream fakeUpstream) (svc *XrayService, binFolder, launches string, release func()) {
	t.Helper()
	setupConflictDB(t)
	resetXrayAdmissionGlobals(t)
	binFolder = t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", binFolder)
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	unsetXrayAssetLocation(t)
	clear(xrayGeofileFetches.failures)
	t.Cleanup(func() { clear(xrayGeofileFetches.failures) })

	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", minimalValidXrayTemplate); err != nil {
		t.Fatal(err)
	}
	useFreeXrayAPIPort(t)
	installTestVersionCore(t, binFolder, spec)

	launches = filepath.Join(t.TempDir(), "launches")
	t.Setenv("TEST_XRAY_LAUNCH_LOG", launches)
	release = serveGeoipIR(t, upstream)

	restore := SetXrayProcessForTest(nil)
	t.Cleanup(func() {
		if current := XrayProcess(); current != nil {
			_ = current.Stop()
		}
		restore()
		xrayState.setMismatchCause("")
	})
	t.Cleanup(xrayGeofileFetches.running.Wait)
	t.Cleanup(release)
	return &XrayService{}, binFolder, launches, release
}

func TestMissingGeofilesLegacyUnscheduledVersionMatrix(t *testing.T) {
	const (
		omittedCron = `{"assets":[{"url":"https://example.com/a.dat","file":"geoip_IR.dat"}]}`
		nullCron    = `{"cron":null,"assets":[{"url":"https://example.com/a.dat","file":"geoip_IR.dat"}]}`
		emptyCron   = `{"cron":"","assets":[{"url":"https://example.com/a.dat","file":"geoip_IR.dat"}]}`
	)
	for _, tc := range []struct {
		name       string
		spec       testVersionCoreSpec
		routingIP  string
		geodata    string
		onDisk     []string
		assetMoved bool
		want       []string
	}{
		{
			name:    "legacy 26.6.27 omitted cron requires missing allowlisted asset",
			spec:    testVersionCoreSpec{version: "26.6.27"},
			geodata: omittedCron,
			want:    []string{"geoip_IR.dat"},
		},
		{
			name:    "legacy 26.10.21 null cron requires missing allowlisted asset",
			spec:    testVersionCoreSpec{version: "26.10.21"},
			geodata: nullCron,
			want:    []string{"geoip_IR.dat"},
		},
		{
			name:    "legacy 26.10.21 explicit empty cron stays unparsed and downloads nothing",
			spec:    testVersionCoreSpec{version: "26.10.21"},
			geodata: emptyCron,
		},
		{
			name:    "modern 26.10.31 omitted cron skips unscheduled assets",
			spec:    testVersionCoreSpec{version: "26.10.31"},
			geodata: omittedCron,
		},
		{
			name:    "modern 26.12.22 null cron skips unscheduled assets",
			spec:    testVersionCoreSpec{version: "26.12.22"},
			geodata: nullCron,
		},
		{
			name:    "unknown probe failure preserves modern no-extra-download behavior",
			spec:    testVersionCoreSpec{failVersion: true},
			geodata: omittedCron,
		},
		{
			name:    "unrecognized version token preserves modern no-extra-download behavior",
			spec:    testVersionCoreSpec{nonNumeric: true},
			geodata: omittedCron,
		},
		{
			name:    "legacy skips present custom unsafe and moved assets",
			spec:    testVersionCoreSpec{version: "26.10.21"},
			geodata: `{"assets":[{"file":"geoip_IR.dat"},{"file":"custom.dat"},{"file":"../geoip_RU.dat"},{"file":""}]}`,
			onDisk:  []string{"geoip_IR.dat"},
		},
		{
			name:       "legacy respects moved XRAY_LOCATION_ASSET",
			spec:       testVersionCoreSpec{version: "26.10.21"},
			geodata:    omittedCron,
			assetMoved: true,
		},
		{
			name:      "legacy deduplicates routing and unscheduled asset references",
			spec:      testVersionCoreSpec{version: "26.10.21"},
			routingIP: "ext:geoip_IR.dat:ir",
			geodata:   `{"assets":[{"file":"geoip_IR.dat"},{"file":"geoip_RU.dat"},{"file":"geoip_RU.dat"}]}`,
			want:      []string{"geoip_IR.dat", "geoip_RU.dat"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binFolder := t.TempDir()
			t.Setenv("XUI_BIN_FOLDER", binFolder)
			unsetXrayAssetLocation(t)
			if tc.assetMoved {
				t.Setenv("XRAY_LOCATION_ASSET", t.TempDir())
			}
			installTestVersionCore(t, binFolder, tc.spec)
			for _, name := range tc.onDisk {
				if err := os.WriteFile(filepath.Join(binFolder, name), []byte("db"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			cfg := configNamingGeofiles(t, tc.routingIP, "")
			cfg.Geodata = []byte(tc.geodata)
			got := missingGeofiles(cfg)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("missingGeofiles = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestXrayBinaryVersionProbeCacheAndReplacementInvalidation(t *testing.T) {
	binFolder := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", binFolder)
	unsetXrayAssetLocation(t)
	probeLog := filepath.Join(t.TempDir(), "probes")
	t.Setenv("TEST_XRAY_PROBE_LOG", probeLog)

	xrayCandidateVersions.mu.Lock()
	clear(xrayCandidateVersions.entries)
	xrayCandidateVersions.mu.Unlock()

	probeCount := func() int {
		raw, err := os.ReadFile(probeLog)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Count(string(raw), "p")
	}

	// No probe when the config has no missing unscheduled allowlisted asset.
	binPath := installTestVersionCore(t, binFolder, testVersionCoreSpec{version: "26.10.21"})
	normalCfg := configNamingGeofiles(t, "10.0.0.0/8", "")
	if got := missingGeofiles(normalCfg); len(got) != 0 {
		t.Fatalf("missingGeofiles(normal) = %v, want empty", got)
	}
	if probeCount() != 0 {
		t.Fatalf("probes for config without unscheduled geodata = %d, want 0", probeCount())
	}

	unschedCfg := &xray.Config{Geodata: []byte(`{"assets":[{"url":"https://example.com/a.dat","file":"geoip_IR.dat"}]}`)}
	for range 3 {
		if got := missingGeofiles(unschedCfg); !slices.Equal(got, []string{"geoip_IR.dat"}) {
			t.Fatalf("legacy missingGeofiles = %v, want [geoip_IR.dat]", got)
		}
	}
	if probeCount() != 1 {
		t.Fatalf("cached legacy probes = %d, want 1", probeCount())
	}

	// Replace the binary at the same path while preserving mtime: SHA-256 identity must still invalidate.
	stamp := time.Unix(1700000000, 0)
	_ = os.Chtimes(binPath, stamp, stamp)
	installTestVersionCore(t, binFolder, testVersionCoreSpec{version: "26.10.31"})
	_ = os.Chtimes(binPath, stamp, stamp)

	if got := missingGeofiles(unschedCfg); len(got) != 0 {
		t.Fatalf("modern replacement missingGeofiles = %v, want empty", got)
	}
	if probeCount() != 2 {
		t.Fatalf("probes after binary replacement = %d, want 2", probeCount())
	}

	// A binary swapped during probing must not cache or authorize the replacement.
	origID := xrayBinaryIdentity
	origProbe := probeXrayBinaryVersion
	t.Cleanup(func() {
		xrayBinaryIdentity = origID
		probeXrayBinaryVersion = origProbe
	})
	var idCalls atomic.Int32
	xrayBinaryIdentity = func(string) (string, error) {
		if idCalls.Add(1) == 1 {
			return "sha256:before-swap", nil
		}
		return "sha256:after-swap", nil
	}
	probeXrayBinaryVersion = func(context.Context, string) (string, error) {
		return "26.10.21", nil
	}
	if legacy, err := xrayBinaryRequiresUnscheduledGeodata(context.Background(), binPath); err == nil || legacy {
		t.Fatalf("swapped binary probe = (%v, %v), want (false, error)", legacy, err)
	}
	if _, cached := xrayCandidateVersions.get("sha256:before-swap"); cached {
		t.Fatal("stale digest was cached after mid-probe binary replacement")
	}
}

func TestCandidateDependenciesFollowLegacyUnscheduledGeodata(t *testing.T) {
	const unscheduledGeoipIR = `{"assets":[{"url":"https://example.com/configured.dat","file":"geoip_IR.dat"}]}`

	binFolder := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", binFolder)
	unsetXrayAssetLocation(t)
	installTestVersionCore(t, binFolder, testVersionCoreSpec{version: "26.10.21"})

	cfg := &xray.Config{Geodata: []byte(unscheduledGeoipIR)}
	path := filepath.Join(binFolder, "geoip_IR.dat")
	baseBefore := xrayBaseDependencies()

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
	replaceFile := func(target, payload string, seconds int64) {
		t.Helper()
		staged := target + ".tmp"
		if err := os.WriteFile(staged, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp := time.Unix(seconds, 0)
		if err := os.Chtimes(staged, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(staged, target); err != nil {
			t.Fatal(err)
		}
	}

	missing := xrayCandidateDependencies(cfg)
	awaitingFile := exhaustRetries()
	replaceFile(path, "first", 100)
	regular := xrayCandidateDependencies(cfg)
	if regular == missing || awaitingFile.deferCandidate(cfg, 5, true, now.Add(time.Hour)) {
		t.Fatal("arrival of a legacy unscheduled dependency did not lift deferral")
	}
	if xrayBaseDependencies() != baseBefore {
		t.Fatal("xrayBaseDependencies changed on unscheduled geodata arrival")
	}

	exhausted := exhaustRetries()
	replaceFile(path, "refreshed contents", 200)
	if xrayCandidateDependencies(cfg) != regular || !exhausted.deferCandidate(cfg, 5, true, now.Add(time.Hour)) {
		t.Fatal("routine refresh of a legacy unscheduled regular file reset exhausted retries")
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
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
	replaceFile(path, "regular again", 300)
	if xrayCandidateDependencies(cfg) != regular {
		t.Fatal("nonregular-to-regular did not restore the regular fingerprint")
	}

	// Ordinary routing and default assets stay metadata-sensitive.
	cfg.RouterConfig = []byte(`{"rules":[{"ip":["ext:geoip_IR.dat:ir"]}]}`)
	dualUse := xrayCandidateDependencies(cfg)
	replaceFile(path, "dual use updated", 400)
	if xrayCandidateDependencies(cfg) == dualUse {
		t.Fatal("ordinary routing dependency lost metadata sensitivity")
	}

	// Modern core ignores unscheduled assets in candidate dependencies.
	installTestVersionCore(t, binFolder, testVersionCoreSpec{version: "26.10.31"})
	modernCfg := &xray.Config{Geodata: []byte(unscheduledGeoipIR)}
	modernWithFile := xrayCandidateDependencies(modernCfg)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if xrayCandidateDependencies(modernCfg) != modernWithFile {
		t.Fatal("modern core fingerprint depended on an unused unscheduled geodata asset")
	}
}

func TestRestartXrayLegacyAndModernUnscheduledGeodata(t *testing.T) {
	t.Run("legacy omitted cron fetches once without premature launch and starts", func(t *testing.T) {
		svc, binFolder, launches, release := setupNativeGeofileFixture(t,
			testVersionCoreSpec{version: "26.10.21", statUnsched: true, withAPI: true},
			fakeUpstream{assets: map[string]string{"geoip.dat": "iran ranges"}, held: true},
		)
		setTemplateGeodata(t, `{"assets":[{"url":"https://example.com/a.dat","file":"geoip_IR.dat"}]}`)

		err := svc.RestartXray(true)
		if err == nil || !errors.Is(err, ErrGeofileDownloading) {
			t.Fatalf("RestartXray = %v, want ErrGeofileDownloading", err)
		}
		if got := coreLaunches(t, launches); got != 0 {
			t.Fatalf("premature core launches = %d, want 0", got)
		}

		release()
		xrayGeofileFetches.running.Wait()
		if got, err := os.ReadFile(filepath.Join(binFolder, "geoip_IR.dat")); err != nil || string(got) != "iran ranges" {
			t.Fatalf("installed geoip_IR.dat = %q, %v; want upstream payload", got, err)
		}
		if !svc.IsXrayRunning() || coreLaunches(t, launches) != 1 {
			t.Fatalf("running=%t launches=%d err=%v; want running with 1 launch", svc.IsXrayRunning(), coreLaunches(t, launches), svc.GetXrayErr())
		}
	})

	t.Run("legacy explicit empty cron does not download or turn invalid config valid", func(t *testing.T) {
		svc, binFolder, launches, _ := setupNativeGeofileFixture(t,
			testVersionCoreSpec{version: "26.10.21", statUnsched: true, withAPI: true},
			fakeUpstream{assets: map[string]string{"geoip.dat": "iran ranges"}},
		)
		setTemplateGeodata(t, `{"cron":"","assets":[{"url":"https://example.com/a.dat","file":"geoip_IR.dat"}]}`)

		err := svc.RestartXray(true)
		if err == nil || errors.Is(err, ErrGeofileDownloading) {
			t.Fatalf("RestartXray(empty cron) = %v, want core rejection without download", err)
		}
		if _, statErr := os.Stat(filepath.Join(binFolder, "geoip_IR.dat")); !os.IsNotExist(statErr) {
			t.Fatalf("explicit empty cron downloaded geoip_IR.dat (stat: %v)", statErr)
		}
		if svc.IsXrayRunning() || coreLaunches(t, launches) != 0 {
			t.Fatalf("invalid empty cron started core (running=%t launches=%d)", svc.IsXrayRunning(), coreLaunches(t, launches))
		}
	})

	t.Run("modern omitted cron starts with zero download when upstream is unavailable", func(t *testing.T) {
		svc, binFolder, launches, _ := setupNativeGeofileFixture(t,
			testVersionCoreSpec{version: "26.12.22", statUnsched: false, withAPI: true},
			fakeUpstream{assets: map[string]string{"geoip.dat": "unavailable"}, emptyRelease: true},
		)
		setTemplateGeodata(t, `{"assets":[{"url":"https://example.com/a.dat","file":"geoip_IR.dat"}]}`)

		if err := svc.RestartXray(true); err != nil {
			t.Fatalf("RestartXray(modern omitted cron) = %v, want nil", err)
		}
		if _, statErr := os.Stat(filepath.Join(binFolder, "geoip_IR.dat")); !os.IsNotExist(statErr) {
			t.Fatalf("modern core downloaded unused asset (stat: %v)", statErr)
		}
		if !svc.IsXrayRunning() || coreLaunches(t, launches) != 1 {
			t.Fatalf("running=%t launches=%d; want running with 1 launch", svc.IsXrayRunning(), coreLaunches(t, launches))
		}
	})
}

func TestUpdateXrayStagedSwitchWithUnscheduledGeodata(t *testing.T) {
	const omittedCron = `{"assets":[{"url":"https://example.com/a.dat","file":"geoip_IR.dat"}]}`

	modernSpec := testVersionCoreSpec{version: "26.12.22", statUnsched: false, withAPI: true}
	legacySpec := testVersionCoreSpec{version: "26.10.21", statUnsched: true, withAPI: true}
	brokenProbeSpec := testVersionCoreSpec{version: "26.10.21", failVersion: true, rejectConfig: true}
	rejectedLegacySpec := testVersionCoreSpec{version: "26.10.21", rejectConfig: true}

	t.Run("modern to legacy downloads required unscheduled asset before CheckConfig", func(t *testing.T) {
		svc, binFolder, _, _ := setupNativeGeofileFixture(t, modernSpec, fakeUpstream{assets: map[string]string{"geoip.dat": "iran ranges"}})
		setTemplateGeodata(t, omittedCron)
		if err := svc.RestartXray(true); err != nil {
			t.Fatalf("start modern core: %v", err)
		}
		if got := XrayProcess().GetXrayVersion(); got != "26.12.22" {
			t.Fatalf("initial version = %q, want 26.12.22", got)
		}

		xrayReleaseServer(t, "v26.10.21", platformReleaseZip(t, buildTestVersionCore(t, legacySpec)))
		if err := (&ServerService{}).UpdateXray("v26.10.21"); err != nil {
			t.Fatalf("UpdateXray(modern -> legacy): %v", err)
		}
		if got := XrayProcess().GetXrayVersion(); got != "26.10.21" {
			t.Fatalf("switched version = %q, want 26.10.21", got)
		}
		if got, err := os.ReadFile(filepath.Join(binFolder, "geoip_IR.dat")); err != nil || string(got) != "iran ranges" {
			t.Fatalf("installed geoip_IR.dat = %q, %v; want upstream payload", got, err)
		}
	})

	t.Run("legacy to modern downloads nothing when upstream is unavailable", func(t *testing.T) {
		svc, binFolder, _, _ := setupNativeGeofileFixture(t, legacySpec, fakeUpstream{assets: map[string]string{"geoip.dat": "unavailable"}, emptyRelease: true})
		if err := svc.RestartXray(true); err != nil {
			t.Fatalf("start legacy core without geodata: %v", err)
		}
		setTemplateGeodata(t, omittedCron)

		xrayReleaseServer(t, "v26.12.22", platformReleaseZip(t, buildTestVersionCore(t, modernSpec)))
		if err := (&ServerService{}).UpdateXray("v26.12.22"); err != nil {
			t.Fatalf("UpdateXray(legacy -> modern): %v", err)
		}
		if got := XrayProcess().GetXrayVersion(); got != "26.12.22" {
			t.Fatalf("switched version = %q, want 26.12.22", got)
		}
		if _, statErr := os.Stat(filepath.Join(binFolder, "geoip_IR.dat")); !os.IsNotExist(statErr) {
			t.Fatalf("legacy -> modern switch downloaded unused asset (stat: %v)", statErr)
		}
	})

	for _, tc := range []struct {
		name      string
		candidate testVersionCoreSpec
		upstream  fakeUpstream
		wantErr   string
	}{
		{
			name:      "failed download preserves healthy running core",
			candidate: legacySpec,
			upstream:  fakeUpstream{assets: map[string]string{"geoip.dat": "missing"}, emptyRelease: true},
			wantErr:   "failed to download required geo databases and was not installed",
		},
		{
			name:      "failed version probe preserves healthy running core",
			candidate: brokenProbeSpec,
			upstream:  fakeUpstream{assets: map[string]string{"geoip.dat": "iran ranges"}},
			wantErr:   "failed the config check and was not installed",
		},
		{
			name:      "rejected staged legacy binary preserves healthy running core",
			candidate: rejectedLegacySpec,
			upstream:  fakeUpstream{assets: map[string]string{"geoip.dat": "iran ranges"}},
			wantErr:   "failed the config check and was not installed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, _, _ := setupNativeGeofileFixture(t, modernSpec, tc.upstream)
			setTemplateGeodata(t, omittedCron)
			if err := svc.RestartXray(true); err != nil {
				t.Fatalf("start modern core: %v", err)
			}
			serving := currentXrayProcess()

			xrayReleaseServer(t, "v26.10.21", platformReleaseZip(t, buildTestVersionCore(t, tc.candidate)))
			err := (&ServerService{}).UpdateXray("v26.10.21")
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("UpdateXray = %v, want error containing %q", err, tc.wantErr)
			}
			if currentXrayProcess() != serving || !serving.IsRunning() || serving.GetXrayVersion() != "26.12.22" {
				t.Fatal("failed staged switch stopped or replaced the healthy running core")
			}
		})
	}
}

func TestRealCoreStartsWithScheduledAndModernUnscheduledGeodata(t *testing.T) {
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
	rawBin, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	installRealCore := func(t *testing.T, binFolder string) {
		t.Helper()
		name := xray.GetBinaryName()
		if runtime.GOOS == "windows" && filepath.Ext(name) == "" {
			name += ".exe"
		}
		if err := os.WriteFile(filepath.Join(binFolder, name), rawBin, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("schedule-only downloads missing geofile then starts real core", func(t *testing.T) {
		setupConflictDB(t)
		resetXrayAdmissionGlobals(t)
		binFolder := t.TempDir()
		t.Setenv("XUI_BIN_FOLDER", binFolder)
		t.Setenv("XUI_LOG_FOLDER", t.TempDir())
		unsetXrayAssetLocation(t)
		clear(xrayGeofileFetches.failures)
		t.Cleanup(func() { clear(xrayGeofileFetches.failures) })
		if err := (&SettingService{}).saveSetting("xrayTemplateConfig", minimalValidXrayTemplate); err != nil {
			t.Fatal(err)
		}
		useFreeXrayAPIPort(t)
		installRealCore(t, binFolder)
		release := serveGeoipIR(t, fakeUpstream{assets: map[string]string{"geoip.dat": string(database)}, held: true})
		restore := SetXrayProcessForTest(nil)
		t.Cleanup(func() {
			if current := XrayProcess(); current != nil {
				_ = current.Stop()
			}
			restore()
			xrayState.setMismatchCause("")
		})
		t.Cleanup(xrayGeofileFetches.running.Wait)
		t.Cleanup(release)

		setTemplateGeodata(t, scheduledGeoipIR)
		svc := &XrayService{}
		if err := svc.RestartXray(true); !errors.Is(err, ErrGeofileDownloading) {
			t.Fatalf("RestartXray(schedule-only) = %v, want ErrGeofileDownloading", err)
		}
		release()
		xrayGeofileFetches.running.Wait()
		if !svc.IsXrayRunning() {
			t.Fatalf("real core failed to start after scheduled geofile arrived: %v", svc.GetXrayErr())
		}
	})

	t.Run("modern unscheduled starts without downloading unavailable asset", func(t *testing.T) {
		setupConflictDB(t)
		resetXrayAdmissionGlobals(t)
		binFolder := t.TempDir()
		t.Setenv("XUI_BIN_FOLDER", binFolder)
		t.Setenv("XUI_LOG_FOLDER", t.TempDir())
		unsetXrayAssetLocation(t)
		clear(xrayGeofileFetches.failures)
		t.Cleanup(func() { clear(xrayGeofileFetches.failures) })
		if err := (&SettingService{}).saveSetting("xrayTemplateConfig", minimalValidXrayTemplate); err != nil {
			t.Fatal(err)
		}
		useFreeXrayAPIPort(t)
		installRealCore(t, binFolder)
		serveGeoipIR(t, fakeUpstream{assets: map[string]string{"geoip.dat": "unavailable"}, emptyRelease: true})
		restore := SetXrayProcessForTest(nil)
		t.Cleanup(func() {
			if current := XrayProcess(); current != nil {
				_ = current.Stop()
			}
			restore()
			xrayState.setMismatchCause("")
		})
		t.Cleanup(xrayGeofileFetches.running.Wait)

		setTemplateGeodata(t, `{"assets":[{"url":"https://example.com/a.dat","file":"geoip_IR.dat"}]}`)
		svc := &XrayService{}
		if err := svc.RestartXray(true); err != nil {
			t.Fatalf("RestartXray(modern unscheduled) = %v, want nil", err)
		}
		if _, statErr := os.Stat(filepath.Join(binFolder, "geoip_IR.dat")); !os.IsNotExist(statErr) {
			t.Fatalf("modern real core downloaded unused asset (stat: %v)", statErr)
		}
		if !svc.IsXrayRunning() {
			t.Fatalf("modern real core is not running: %v", svc.GetXrayErr())
		}
	})
}
