package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawgnet"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// configFromInbounds builds the config the way the panel does, from raw JSON:
// the probe is only worth anything if it parses what is really written.
func configFromInbounds(t *testing.T, inbounds string) *xray.Config {
	t.Helper()
	var cfg xray.Config
	if err := json.Unmarshal([]byte(`{"inbounds":[`+inbounds+`]}`), &cfg); err != nil {
		t.Fatalf("build config: %v", err)
	}
	return &cfg
}

func TestBindConflicts(t *testing.T) {
	const (
		relay = `{"listen":"127.0.0.1","port":65101,"protocol":"socks","tag":"relay","settings":{"auth":"password","udp":true,"accounts":[]}}`
		user  = `{"listen":"0.0.0.0","port":65101,"protocol":"vless","tag":"user","streamSettings":{"network":"tcp"}}`
	)

	cases := []struct {
		name     string
		inbounds string
		running  string
		want     int
	}{
		{
			"same listen, port and tcp",
			`{"listen":"0.0.0.0","port":443,"protocol":"vless","tag":"a"},
			 {"listen":"0.0.0.0","port":443,"protocol":"vmess","tag":"b"}`,
			``, 1,
		},
		{
			"tcp and udp on one port are legal",
			`{"listen":"0.0.0.0","port":443,"protocol":"vless","tag":"a"},
			 {"listen":"0.0.0.0","port":443,"protocol":"hysteria","tag":"b"}`,
			``, 0,
		},
		{
			"kcp moves vless to udp and frees the port",
			`{"listen":"0.0.0.0","port":443,"protocol":"vless","tag":"a","streamSettings":{"network":"kcp"}},
			 {"listen":"0.0.0.0","port":443,"protocol":"vless","tag":"b","streamSettings":{"network":"tcp"}}`,
			``, 0,
		},
		{
			"ipv4 and ipv6 wildcards bind one dual-stack socket",
			`{"listen":"::","port":443,"protocol":"vless","tag":"ipv6"},
			 {"listen":"0.0.0.0","port":443,"protocol":"vless","tag":"ipv4"}`,
			``, 1,
		},
		{
			"dual-stack ipv6 wildcard takes an ipv4 address",
			`{"listen":"::","port":443,"protocol":"vless","tag":"ipv6"},
			 {"listen":"10.5.0.200","port":443,"protocol":"vless","tag":"ipv4"}`,
			``, 1,
		},
		{
			"v6only ipv6 wildcard leaves an ipv4 address free",
			`{"listen":"::","port":443,"protocol":"vless","tag":"ipv6","streamSettings":{"network":"tcp","sockopt":{"v6only":true}}},
			 {"listen":"10.5.0.200","port":443,"protocol":"vless","tag":"ipv4"}`,
			``, 0,
		},
		{
			"v6only ipv6 wildcard still collides with the dual-stack 0.0.0.0",
			`{"listen":"::","port":443,"protocol":"vless","tag":"ipv6","streamSettings":{"network":"tcp","sockopt":{"v6only":true}}},
			 {"listen":"0.0.0.0","port":443,"protocol":"vless","tag":"ipv4"}`,
			``, 1,
		},
		{
			"wildcard listen overlaps a loopback one",
			`{"listen":"0.0.0.0","port":8443,"protocol":"vless","tag":"a"},
			 {"listen":"127.0.0.1","port":8443,"protocol":"trojan","tag":"b"}`,
			``, 1,
		},
		{
			"absent listen means wildcard",
			`{"port":8443,"protocol":"vless","tag":"a"},
			 {"listen":"127.0.0.1","port":8443,"protocol":"trojan","tag":"b"}`,
			``, 1,
		},
		{
			"distinct loopback addresses do not overlap",
			`{"listen":"127.0.0.1","port":8443,"protocol":"vless","tag":"a"},
			 {"listen":"127.0.0.2","port":8443,"protocol":"vless","tag":"b"}`,
			``, 0,
		},
		{
			"port zero is not a bind",
			`{"listen":"0.0.0.0","port":0,"protocol":"tunnel","tag":"a"},
			 {"listen":"0.0.0.0","port":0,"protocol":"vless","tag":"b"}`,
			``, 0,
		},
		{
			"xdrive does not bind a local port",
			`{"listen":"127.0.0.1","port":23889,"protocol":"vless","tag":"a","streamSettings":{"network":"xdrive"}},
			 {"listen":"127.0.0.1","port":23889,"protocol":"vless","tag":"b","streamSettings":{"network":"tcp"}}`,
			``, 0,
		},
		{
			"xdrive via method alias does not bind a local port",
			`{"listen":"127.0.0.1","port":23889,"protocol":"vless","tag":"a","streamSettings":{"method":"xdrive"}},
			 {"listen":"127.0.0.1","port":23889,"protocol":"vless","tag":"b","streamSettings":{"network":"tcp"}}`,
			``, 0,
		},
		{
			"clean config",
			`{"listen":"0.0.0.0","port":443,"protocol":"vless","tag":"a"},
			 {"listen":"127.0.0.1","port":62789,"protocol":"tunnel","tag":"api"},
			 ` + relay,
			``, 0,
		},
		{
			// The relay the AmneziaWG family lives on: loopback tcp+udp, on the
			// same port as a user inbound's tcp.
			"amneziawg relay against a tcp inbound",
			relay + "," + user, ``, 1,
		},
		{
			"amneziawg relay against a udp inbound",
			relay + `,{"listen":"0.0.0.0","port":65101,"protocol":"hysteria","tag":"user"}`,
			``, 1,
		},
		{
			// Proves the relay's transports come from settings.udp and not from a
			// blanket "loopback owns everything" rule.
			"socks bridge without udp coexists with a udp inbound",
			`{"listen":"127.0.0.1","port":65101,"protocol":"socks","tag":"bridge","settings":{"auth":"noauth"}},
			 {"listen":"0.0.0.0","port":65101,"protocol":"hysteria","tag":"user"}`,
			``, 0,
		},
		{
			"reserved api inbound against a user inbound",
			`{"listen":"127.0.0.1","port":62789,"protocol":"tunnel","tag":"api","settings":{"rewriteAddress":"127.0.0.1"}},
			 {"listen":"0.0.0.0","port":62789,"protocol":"vless","tag":"user"}`,
			``, 1,
		},
		{
			// The core is running this pair right now, so whatever a static read
			// says about it, it binds: an established setup is never refused.
			"collision the running config already serves",
			relay + "," + user, relay + "," + user, 0,
		},
		{
			"collision the running config does not have",
			relay + "," + user, user, 1,
		},
		{
			// `::` and `0.0.0.0` on one port is what bindv6only=1 makes legal, so the
			// running config excuses it -- but moving one onto the other is not it.
			"excused pair whose listen changed into a real collision",
			`{"listen":"0.0.0.0","port":443,"protocol":"vless","tag":"a"},
			 {"listen":"0.0.0.0","port":443,"protocol":"vless","tag":"b"}`,
			`{"listen":"::","port":443,"protocol":"vless","tag":"a"},
			 {"listen":"0.0.0.0","port":443,"protocol":"vless","tag":"b"}`,
			1,
		},
		{
			// The same pair of sockets is the same evidence, whichever order the
			// generator happened to emit them in.
			"excused pair with its listens swapped stays excused",
			`{"listen":"0.0.0.0","port":443,"protocol":"vless","tag":"a"},
			 {"listen":"::","port":443,"protocol":"vless","tag":"b"}`,
			`{"listen":"::","port":443,"protocol":"vless","tag":"a"},
			 {"listen":"0.0.0.0","port":443,"protocol":"vless","tag":"b"}`,
			0,
		},
		{
			"same pair on another port is still new",
			`{"listen":"127.0.0.1","port":65102,"protocol":"socks","tag":"relay","settings":{"auth":"password","udp":true,"accounts":[]}},
			 {"listen":"0.0.0.0","port":65102,"protocol":"vless","tag":"user","streamSettings":{"network":"tcp"}}`,
			relay + "," + user, 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var running *xray.Config
			if tc.running != "" {
				running = configFromInbounds(t, tc.running)
			}
			got := bindConflicts(configFromInbounds(t, tc.inbounds), running)
			if len(got) != tc.want {
				t.Fatalf("bindConflicts = %v, want %d conflict(s)", got, tc.want)
			}
			for _, c := range got {
				if c.tagA == "" || c.tagB == "" || c.tagA == c.tagB {
					t.Fatalf("a conflict must name both tags, got %+v", c)
				}
			}
		})
	}
}

func TestBindConflicts_MessageNamesBothSides(t *testing.T) {
	conflicts := bindConflicts(configFromInbounds(t, `
		{"listen":"127.0.0.1","port":65101,"protocol":"socks","tag":"relay","settings":{"auth":"password","udp":true,"accounts":[]}},
		{"listen":"0.0.0.0","port":65101,"protocol":"vless","tag":"user","streamSettings":{"network":"tcp"}}`), nil)
	if len(conflicts) != 1 {
		t.Fatalf("want exactly one conflict, got %v", conflicts)
	}
	msg := conflicts[0].String()
	for _, want := range []string{`"relay"`, `"user"`, "127.0.0.1", "65101"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("conflict message %q must contain %q", msg, want)
		}
	}
}

// The probe must read what the panel really emits: the AmneziaWG relay is a
// loopback "socks" inbound whose udp flag lives in settings, not streamSettings.
func TestBindConflicts_GeneratedConfig(t *testing.T) {
	cases := []struct {
		name    string
		portOff int
		running bool
		want    int
	}{
		{"user inbound on the relay port", 0, false, 1},
		{"already running config", 0, true, 0},
		{"user inbound on a free port", 1, false, 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupSettingTestDB(t)
			seedInboundConflict(t, "awg-1", "0.0.0.0", 51820, model.AmneziaWG, ``, amneziawgRoutedSettings)

			var awg model.Inbound
			if err := database.GetDB().Where("tag = ?", "awg-1").First(&awg).Error; err != nil {
				t.Fatalf("read seeded row: %v", err)
			}
			relayPort := amneziawgnet.SOCKSPortForInbound(awg.Id)
			seedInboundConflict(t, "user", "0.0.0.0", relayPort+tc.portOff, model.VLESS, `{"network":"tcp"}`, `{}`)

			svc := &XrayService{}
			cfg, err := svc.GetXrayConfig()
			if err != nil {
				t.Fatalf("GetXrayConfig: %v", err)
			}
			running := (*xray.Config)(nil)
			if tc.running {
				if running, err = svc.GetXrayConfig(); err != nil {
					t.Fatalf("second GetXrayConfig: %v", err)
				}
			}

			got := bindConflicts(cfg, running)
			if len(got) != tc.want {
				t.Fatalf("bindConflicts = %v, want %d", got, tc.want)
			}
			if tc.want == 0 {
				return
			}
			msg := got[0].String()
			for _, want := range []string{`"awg-1"`, `"user"`, strconv.Itoa(relayPort)} {
				if !strings.Contains(msg, want) {
					t.Fatalf("conflict message %q must contain %q", msg, want)
				}
			}
		})
	}
}

// A port another process holds makes the new core exit at start, and the watchdog then
// restarts it every two seconds with every inbound down: the working core must stay.
func TestRestartKeepsTheCoreWhenAnotherProcessHoldsANewInboundsPort(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	before, held, port := startBindConflictFixture(t)

	svc := new(XrayService)
	err := svc.RestartXray(false)
	if err == nil || !strings.Contains(err.Error(), "config refused") || !strings.Contains(err.Error(), strconv.Itoa(port)) {
		t.Fatalf("restart error = %v, want a refusal naming port %d", err, port)
	}
	if XrayProcess() != before || !before.IsRunning() {
		t.Fatal("the working core was replaced by a config it cannot bind")
	}

	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartXray(false); err != nil {
		t.Fatalf("restart with the port free: %v", err)
	}
	if after := XrayProcess(); after == before || after == nil || !after.IsRunning() {
		t.Fatal("the core did not take the inbound once its port was free")
	}
}

// A cutoff the running core asked for must not report success behind a refused
// config: the old process stops, and the next start still covers the request.
func TestRestartStopsTheCoreForAGenuineCutoffWhenTheCandidateCannotBind(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	before, held, port := startBindConflictFixture(t)
	gen := markSessionDropPending()

	svc := new(XrayService)
	err := svc.RestartXray(false)
	if err == nil || !strings.Contains(err.Error(), "config refused") || !strings.Contains(err.Error(), strconv.Itoa(port)) {
		t.Fatalf("restart error = %v, want a refusal naming port %d", err, port)
	}
	if before.IsRunning() || svc.IsXrayRunning() {
		t.Fatal("a requested cutoff kept the refused core serving")
	}
	if !pendingXraySessionDrop.Load() || !sessionDropStillUncovered(gen) {
		t.Fatal("a refused cutoff was reported as covered")
	}

	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartXray(false); err != nil {
		t.Fatalf("restart with the port free: %v", err)
	}
	if !svc.IsXrayRunning() || sessionDropStillUncovered(gen) {
		t.Fatal("the restarted core did not cover the pending cutoff")
	}
}

// A hot apply that may already have changed live handlers cannot be kept: the
// refusal stops it and restores the still-authorized previous listeners.
func TestRestartStopsAnUnconfirmedCoreWhenTheCandidateCannotBind(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	before, _, port := startBindConflictFixture(t)
	xrayState.markHotStateUnconfirmed()

	svc := new(XrayService)
	err := svc.RestartXray(false)
	if err == nil || !strings.Contains(err.Error(), "config refused") || !strings.Contains(err.Error(), strconv.Itoa(port)) {
		t.Fatalf("restart error = %v, want a refusal naming port %d", err, port)
	}
	if before.IsRunning() {
		t.Fatal("an unconfirmed runtime was kept after its candidate was refused")
	}
	requireXrayRecovered(t, before)
	if xrayState.hotStateUnconfirmed() {
		t.Fatal("recovery did not clear the unconfirmed state")
	}
}

// A committed disable asks for the credential's sessions to end; a refused
// unrelated additive change must not leave the revoked client served.
func TestRestartStopsTheCoreForARevokedClientWhenTheCandidateCannotBind(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	inbound, before := setupDepletionCoreFixture(t, "bind-revoked@fixture")
	setRestartOnClientDisable(t, true)
	held, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	port := held.Addr().(*net.TCPAddr).Port
	seedInboundConflict(t, "busy", "0.0.0.0", port, model.VLESS, `{"network":"tcp"}`,
		`{"clients":[{"email":"busy@example.com","id":"5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a666","enable":true}],"decryption":"none"}`)
	disableClientInInbound(t, inbound, "bind-revoked@fixture")

	svc := new(XrayService)
	err = svc.RestartXray(false)
	if err == nil || !strings.Contains(err.Error(), "config refused") || !strings.Contains(err.Error(), strconv.Itoa(port)) {
		t.Fatalf("restart error = %v, want a refusal naming port %d", err, port)
	}
	if before.IsRunning() || svc.IsXrayRunning() {
		t.Fatal("a revoked client was kept served behind the refused config")
	}
}

// A cutoff requested for a core that has since been replaced is stale: the
// sessions it named are gone, so it must not stop the replacement.
func TestRestartIgnoresACutoffRequestedForAReplacedCore(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	_, heldFirst, _ := startBindConflictFixture(t)
	gen := markSessionDropPending()
	_ = heldFirst.Close()
	restarted := startFakeCore(t)
	held, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	port := held.Addr().(*net.TCPAddr).Port
	seedInboundConflict(t, "busy-after-restart", "0.0.0.0", port, model.VLESS, `{"network":"tcp"}`,
		`{"clients":[{"email":"busy@example.com","id":"5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a666","enable":true}],"decryption":"none"}`)

	err = new(XrayService).RestartXray(false)
	if err == nil || !strings.Contains(err.Error(), "config refused") || !strings.Contains(err.Error(), strconv.Itoa(port)) {
		t.Fatalf("restart error = %v, want a refusal naming port %d", err, port)
	}
	if XrayProcess() != restarted || !restarted.IsRunning() {
		t.Fatal("a cutoff for a replaced core stopped the healthy replacement")
	}
	if !sessionDropStillUncovered(gen) {
		t.Fatal("an ignored stale cutoff was reported as covered")
	}
}

// A required revocation must be enforced even when an unrelated change has no
// hot-apply path and the cold candidate itself is refused.
func TestRestartStopsARevokedClientBehindAnUnapplicableChange(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	const email = "unapplicable-revoke@fixture"
	absent := t.TempDir()
	for _, tc := range []struct {
		name   string
		mutate func(*xray.Config)
		binary bool
		want   string
	}{
		{name: "static dns change", mutate: func(cfg *xray.Config) {
			cfg.DNSConfig = []byte(`{"servers":["192.0.2.53"]}`)
		}, want: "config refused"},
		{name: "restart-only routing change", mutate: func(cfg *xray.Config) {
			cfg.RouterConfig = []byte(`{"domainStrategy":"IPOnDemand","rules":[]}`)
		}, want: "config refused"},
		{name: "invalid tls certificate", mutate: func(cfg *xray.Config) {
			for i := range cfg.InboundConfigs {
				if cfg.InboundConfigs[i].Tag == "coalesce-vless" {
					cfg.InboundConfigs[i].StreamSettings = fmt.Appendf(nil,
						`{"security":"tls","tlsSettings":{"certificates":[{"certificateFile":%q,"keyFile":%q}]}}`,
						filepath.Join(absent, "absent.pem"), filepath.Join(absent, "absent.key"))
				}
			}
		}, want: "inbound on port"},
		{name: "rejected config test", binary: true, want: "config test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inbound, before := setupDepletionCoreFixture(t, email)
			setRestartOnClientDisable(t, true)
			if tc.binary {
				replaceFixtureXray(t, fakeXrayCore("26.10.21", false))
			} else {
				held, err := net.Listen("tcp", "0.0.0.0:0")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = held.Close() })
				seedInboundConflict(t, "busy", "0.0.0.0", held.Addr().(*net.TCPAddr).Port, model.VLESS,
					`{"network":"tcp"}`, `{"clients":[],"decryption":"none"}`)
			}
			disableClientInInbound(t, inbound, email)
			desired, err := (&XrayService{}).GetXrayConfig()
			if err != nil {
				t.Fatal(err)
			}
			if tc.mutate != nil {
				tc.mutate(desired)
			}
			svc := new(XrayService)
			lock.Lock()
			err = svc.restartXrayFromLocked(false, XrayOriginConfigChange, "", false, 0, desired)
			lock.Unlock()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("restart error = %v, want %q", err, tc.want)
			}
			if before.IsRunning() || svc.IsXrayRunning() {
				t.Fatal("a revoked client stayed served behind the refused config")
			}
		})
	}
}

// A live cutoff must not wait behind a rejected candidate's cooldown, even when
// an earlier request was already consumed and a newer one arrived.
func TestLiveCutoffIsAdmittedDuringRejectionCooldown(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	before, _, port := startBindConflictFixture(t)
	desired, err := (&XrayService{}).GetXrayConfig()
	if err != nil {
		t.Fatal(err)
	}
	xrayState.rejectCandidate(desired, database.ConnectionGeneration(), false, false, time.Now())
	xrayState.mu.Lock()
	xrayState.rejection.retryAt = time.Now().Add(time.Hour)
	xrayState.mu.Unlock()

	first := markSessionDropPending()
	if ok, gen := consumePendingSessionDrop(); !ok || gen != first {
		t.Fatalf("consume = %t, %d; want the first request %d", ok, gen, first)
	}
	gen := markSessionDropPending()

	err = new(XrayService).RestartXray(false)
	if err == nil || !strings.Contains(err.Error(), "config refused") || !strings.Contains(err.Error(), strconv.Itoa(port)) {
		t.Fatalf("restart error = %v, want a refusal naming port %d", err, port)
	}
	if before.IsRunning() {
		t.Fatal("a live cutoff was deferred behind a rejection cooldown")
	}
	if !pendingXraySessionDrop.Load() || !sessionDropStillUncovered(gen) {
		t.Fatal("the refused cutoff was reported as covered")
	}
}

// A persistent start failure may interrupt a recovered core only for its small
// retry budget; after that the recovered core keeps serving until remediation.
func TestPersistentStartFailureKeepsTheRestoredCore(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	_, first := setupDepletionCoreFixture(t, "env-persistent@fixture")
	core := testxray.CoreScriptWithPreStart("26.10.21", true,
		`if grep -q 'env-persistent-added' "$2"; then exit 23; fi`)
	replaceFixtureXray(t, core)
	seedInboundConflict(t, "env-persistent-added", "127.0.0.1", freeLoopbackPort(t), model.VLESS,
		`{"network":"tcp"}`, `{"clients":[],"decryption":"none"}`)
	svc := &XrayService{}
	if err := svc.RestartXrayFrom(true, XrayOriginManual); err == nil || !strings.Contains(err.Error(), "exited during startup") {
		t.Fatalf("the candidate did not fail at startup: %v", err)
	}
	requireXrayRecovered(t, first)

	for attempt := 1; attempt <= xrayRestoredCandidateRetries; attempt++ {
		recovered := currentXrayProcess()
		expireCandidateRejection(t)
		if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); err == nil || !strings.Contains(err.Error(), "exited during startup") {
			t.Fatalf("retry %d did not exercise the startup failure: %v", attempt, err)
		}
		if currentXrayProcess() == recovered {
			t.Fatalf("retry %d did not attempt the candidate", attempt)
		}
		requireXrayRecovered(t, first)
	}
	stable := currentXrayProcess()
	for range 3 {
		expireCandidateRejection(t)
		if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); !errors.Is(err, errXrayCandidateDeferred) {
			t.Fatalf("a spent retry budget admitted the candidate again: %v", err)
		}
		if currentXrayProcess() != stable || !stable.IsRunning() {
			t.Fatal("a persistent start failure kept disconnecting the restored core")
		}
	}
	if err := database.GetDB().Where("tag = ?", "env-persistent-added").Delete(&model.Inbound{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartXrayFrom(false, XrayOriginWatchdog); err != nil || currentXrayProcess() != stable {
		t.Fatalf("a corrected config did not settle on the running core: %v", err)
	}
}

func expireCandidateRejection(t *testing.T) {
	t.Helper()
	xrayState.mu.Lock()
	defer xrayState.mu.Unlock()
	if xrayState.rejection != nil {
		xrayState.rejection.retryAt = time.Now().Add(-time.Second)
	}
}

// A newer cutoff that arrives after one was consumed still stops the core, even
// while a restart waits for the lock behind an active rejection cooldown.
func TestNewerCutoffWhileRestartWaitsForLockIsLive(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	before, _, port := startBindConflictFixture(t)
	desired, err := (&XrayService{}).GetXrayConfig()
	if err != nil {
		t.Fatal(err)
	}
	xrayState.rejectCandidate(desired, database.ConnectionGeneration(), false, false, time.Now())
	xrayState.mu.Lock()
	xrayState.rejection.retryAt = time.Now().Add(time.Hour)
	xrayState.mu.Unlock()
	first := markSessionDropPending()

	atLock := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	hook := func() {
		once.Do(func() {
			close(atLock)
			<-release
		})
	}
	beforeRestartLockAcquire.Store(&hook)
	t.Cleanup(func() {
		beforeRestartLockAcquire.Store(nil)
		select {
		case <-release:
		default:
			close(release)
		}
	})

	done := make(chan error, 1)
	go func() { done <- new(XrayService).RestartXray(false) }()
	select {
	case <-atLock:
	case <-time.After(3 * time.Second):
		t.Fatal("restart did not reach the pre-lock wait")
	}
	// Another worker consumes the in-flight request; a newer one arrives meanwhile.
	if ok, gen := consumePendingSessionDrop(); !ok || gen != first {
		t.Fatalf("consume = %t, %d; want the in-flight request %d", ok, gen, first)
	}
	newGen := markSessionDropPending()
	close(release)
	if err := <-done; err == nil || !strings.Contains(err.Error(), "config refused") || !strings.Contains(err.Error(), strconv.Itoa(port)) {
		t.Fatalf("restart error = %v, want a refusal naming port %d", err, port)
	}
	if before.IsRunning() {
		t.Fatal("a newer live cutoff was deferred behind the cooldown")
	}
	if !pendingXraySessionDrop.Load() || !sessionDropStillUncovered(newGen) {
		t.Fatal("the newer cutoff was reported as covered")
	}
}

// A shared client still served by another inbound does not hide a removed handler.
func TestRestartStopsARemovedSharedHandlerWhenTheCandidateCannotBind(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	setupConflictDB(t)
	stopped := isManuallyStopped.Swap(false)
	pending := pendingXraySessionDrop.Swap(false)
	requested := sessionDropRequestedGen.Load()
	covered := sessionDropCoveredGen.Load()
	sessionDropCoveredGen.Store(requested)
	ordinaryPending := pendingXrayRestart.Swap(nil)
	t.Cleanup(func() {
		isManuallyStopped.Store(stopped)
		pendingXraySessionDrop.Store(pending)
		sessionDropRequestedGen.Store(requested)
		sessionDropCoveredGen.Store(covered)
		pendingXrayRestart.Store(ordinaryPending)
	})
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(fakeXrayCore("26.10.21", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	useFreeXrayAPIPort(t)
	const email = "shared-handler@fixture"
	client := model.Client{Email: email, Enable: true, ID: "00000000-0000-4000-8000-000000000031"}
	makeInbound := func(tag string) *model.Inbound {
		return &model.Inbound{
			UserId: 1, Tag: tag, Port: freeLoopbackPort(t), Enable: true, Protocol: model.VLESS,
			Settings: clientsSettings(t, []model.Client{client}), StreamSettings: `{"network":"tcp"}`,
		}
	}
	sharedA, sharedB := makeInbound("shared-a"), makeInbound("shared-b")
	db := database.GetDB()
	for _, inbound := range []*model.Inbound{sharedA, sharedB} {
		if err := db.Create(inbound).Error; err != nil {
			t.Fatal(err)
		}
		if err := (&ClientService{}).SyncInbound(nil, inbound.Id, []model.Client{client}); err != nil {
			t.Fatal(err)
		}
	}
	before := startFakeCore(t)
	held, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	port := held.Addr().(*net.TCPAddr).Port
	seedInboundConflict(t, "busy", "0.0.0.0", port, model.VLESS, `{"network":"tcp"}`,
		`{"clients":[],"decryption":"none"}`)

	// Removing one handler leaves the shared email authorized on the other.
	if err := db.Model(&model.Inbound{}).Where("id = ?", sharedA.Id).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	svc := new(XrayService)
	err = svc.RestartXray(false)
	if err == nil || !strings.Contains(err.Error(), "config refused") || !strings.Contains(err.Error(), strconv.Itoa(port)) {
		t.Fatalf("restart error = %v, want a refusal naming port %d", err, port)
	}
	if before.IsRunning() || svc.IsXrayRunning() {
		t.Fatal("the removed handler stayed served because another inbound kept the email")
	}

	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartXray(false); err != nil {
		t.Fatalf("restart with the port free: %v", err)
	}
	if !svc.IsXrayRunning() {
		t.Fatal("the replacement core did not start")
	}
	tags := make(map[string]bool)
	for _, inbound := range currentXrayProcess().GetConfig().InboundConfigs {
		tags[inbound.Tag] = true
	}
	if tags["shared-a"] || !tags["shared-b"] {
		t.Fatalf("restarted handlers = %v", tags)
	}
}

// startBindConflictFixture runs a healthy fake core and holds a port a new inbound wants.
func startBindConflictFixture(t *testing.T) (*xray.Process, net.Listener, int) {
	t.Helper()
	setupConflictDB(t)
	stopped := isManuallyStopped.Swap(false)
	pending := pendingXraySessionDrop.Swap(false)
	requested := sessionDropRequestedGen.Load()
	covered := sessionDropCoveredGen.Load()
	sessionDropCoveredGen.Store(requested)
	ordinaryPending := pendingXrayRestart.Swap(nil)
	t.Cleanup(func() {
		isManuallyStopped.Store(stopped)
		pendingXraySessionDrop.Store(pending)
		sessionDropRequestedGen.Store(requested)
		sessionDropCoveredGen.Store(covered)
		pendingXrayRestart.Store(ordinaryPending)
	})
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(fakeXrayCore("26.10.21", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	useFreeXrayAPIPort(t)
	before := startFakeCore(t)
	// Held the way the core listens on an empty or 0.0.0.0 listen, so every OS refuses a second bind.
	held, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	port := held.Addr().(*net.TCPAddr).Port
	seedInboundConflict(t, "busy", "0.0.0.0", port, model.VLESS, `{"network":"tcp"}`,
		`{"clients":[{"email":"busy@example.com","id":"5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a666","enable":true}],"decryption":"none"}`)
	return before, held, port
}

// openSocket binds network on address and returns its port with the call that releases it.
func openSocket(t *testing.T, cfg net.ListenConfig, network, address string) (func(), int, error) {
	t.Helper()
	if strings.HasPrefix(network, "udp") {
		conn, err := cfg.ListenPacket(t.Context(), network, address)
		if err != nil {
			return nil, 0, err
		}
		return func() { _ = conn.Close() }, conn.LocalAddr().(*net.UDPAddr).Port, nil
	}
	listener, err := cfg.Listen(t.Context(), network, address)
	if err != nil {
		return nil, 0, err
	}
	return func() { _ = listener.Close() }, listener.Addr().(*net.TCPAddr).Port, nil
}

// heldBeside holds heldNetwork on a kernel-chosen port and owns sharedNetwork on that number too,
// bound the way the core binds: each space is numbered apart, so another process may sit there.
func heldBeside(t *testing.T, heldNetwork, sharedNetwork, sharedHost string) int {
	t.Helper()
	for range 100 {
		releaseHeld, port, err := openSocket(t, net.ListenConfig{}, heldNetwork, "0.0.0.0:0")
		if err != nil {
			t.Fatal(err)
		}
		releaseShared, _, err := openSocket(t, net.ListenConfig{Control: coreListenControl}, sharedNetwork,
			net.JoinHostPort(sharedHost, strconv.Itoa(port)))
		if errors.Is(err, syscall.EADDRINUSE) {
			releaseHeld()
			continue
		}
		t.Cleanup(releaseHeld)
		if err != nil {
			return port
		}
		// Windows has no SO_REUSEPORT: a holder left there would refuse the probe as well.
		if goruntime.GOOS == "windows" {
			releaseShared()
		} else {
			t.Cleanup(releaseShared)
		}
		return port
	}
	t.Fatalf("no %s port whose %s side is free", heldNetwork, sharedNetwork)
	return 0
}

func TestUnbindableSockets(t *testing.T) {
	// Held the way the core listens on a 0.0.0.0 listen, so every OS refuses a second bind.
	tcp, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tcp.Close() })
	// Held on the address itself: a BSD kernel binds a concrete address beside another socket's wildcard.
	loopback, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = loopback.Close() })
	loopbackPort := loopback.Addr().(*net.TCPAddr).Port
	udpPort := heldBeside(t, "udp", "tcp", "0.0.0.0")
	tcp4Port := heldBeside(t, "tcp4", "tcp6", "::")
	udp4Holder, err := net.ListenPacket("udp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = udp4Holder.Close() })
	udp4Port := udp4Holder.LocalAddr().(*net.UDPAddr).Port
	var tcp6Port, udp6Port int
	if release, port, err := openSocket(t, net.ListenConfig{}, "tcp6", "[::]:0"); err == nil {
		t.Cleanup(release)
		tcp6Port = port
	} else if !ipv6FamilyUnavailable(err) {
		t.Fatal(err)
	}
	if release, port, err := openSocket(t, net.ListenConfig{}, "udp6", "[::]:0"); err == nil {
		t.Cleanup(release)
		udp6Port = port
	} else if !ipv6FamilyUnavailable(err) {
		t.Fatal(err)
	}
	// A holder that sets what the core sets shares its port with the core, as the kernel allows.
	shared, err := (&net.ListenConfig{Control: coreListenControl}).Listen(t.Context(), "tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = shared.Close() })
	tcpPort, sharedPort := tcp.Addr().(*net.TCPAddr).Port, shared.Addr().(*net.TCPAddr).Port

	inbound := func(tag, listen string, port int, protocol, stream string) string {
		return `{"tag":"` + tag + `","listen":"` + listen + `","port":` + strconv.Itoa(port) + `,"protocol":"` + protocol +
			`","settings":{"clients":[]},"streamSettings":` + stream + `}`
	}
	vlessOnTCP := inbound("held-tcp", "0.0.0.0", tcpPort, "vless", `{"network":"tcp"}`)

	type unbindableCase struct {
		name            string
		running, wanted string
		want            string
		unixOnly        bool
		needsIPv6       transportBits
	}
	rows := []unbindableCase{
		{
			name: "a new tcp inbound on a tcp port another process holds", wanted: vlessOnTCP,
			want: `inbound "held-tcp" cannot bind *:` + strconv.Itoa(tcpPort) + ` (tcp): another process holds it`,
		},
		{name: "the same socket when the running core already serves it", running: vlessOnTCP, wanted: vlessOnTCP},
		{name: "a tcp inbound on a port held only for udp", wanted: inbound("tcp-beside-udp", "0.0.0.0", udpPort, "vless", `{"network":"tcp"}`)},
		{
			name: "a udp inbound on a udp port another process holds", wanted: inbound("held-udp", "0.0.0.0", udpPort, "wireguard", `{}`),
			want: `inbound "held-udp" cannot bind *:` + strconv.Itoa(udpPort) + ` (udp): another process holds it`,
		},
		{name: "an IPv6-only inbound beside an IPv4 holder", wanted: inbound("v6-only", "::", tcp4Port, "vless", `{"network":"tcp","sockopt":{"v6only":true}}`), needsIPv6: transportTCP},
		{name: "an IPv6-only inbound from the form beside an IPv4 holder", wanted: inbound("v6-form", "0.0.0.0", tcp4Port, "vless", `{"network":"tcp","sockopt":{"V6Only":true}}`), needsIPv6: transportTCP},
		{name: "an IPv6-only udp inbound beside an IPv4 holder", wanted: inbound("v6-udp", "::", udp4Port, "vless", `{"network":"kcp","sockopt":{"v6only":true}}`), needsIPv6: transportUDP},
		{name: "an IPv6-only udp inbound from the form beside an IPv4 holder", wanted: inbound("v6-udp-form", "0.0.0.0", udp4Port, "vless", `{"network":"kcp","sockopt":{"V6Only":true}}`), needsIPv6: transportUDP},
		{
			name: "an IPv6-only 0.0.0.0 inbound on a dual-stack holder's port", wanted: inbound("v6-held", "0.0.0.0", tcpPort, "vless", `{"network":"tcp","sockopt":{"v6only":true}}`),
			want: `inbound "v6-held" cannot bind *:` + strconv.Itoa(tcpPort) + ` (tcp): another process holds it`,
		},
		{
			name: "v6only on an IPv4 address another process holds", wanted: inbound("v4-held", "127.0.0.1", loopbackPort, "vless", `{"network":"tcp","sockopt":{"v6only":true}}`),
			want: `inbound "v4-held" cannot bind 127.0.0.1:` + strconv.Itoa(loopbackPort) + ` (tcp): another process holds it`, unixOnly: true,
		},
		{name: "a port its holder shares through SO_REUSEPORT", wanted: inbound("shared", "0.0.0.0", sharedPort, "vless", `{"network":"tcp"}`), unixOnly: true},
		{
			name: "a listen address this host does not have", wanted: inbound("elsewhere", "192.0.2.1", tcpPort, "vless", `{"network":"tcp"}`),
			want: `inbound "elsewhere" cannot bind 192.0.2.1:` + strconv.Itoa(tcpPort) + ` (tcp): this host has no such address`, unixOnly: true,
		},
		// IP_TRANSPARENT lets the core bind an address the host does not hold; the probe cannot.
		{name: "the same address behind a transparent proxy", wanted: inbound("transparent", "192.0.2.1", tcpPort, "dokodemo-door", `{"network":"tcp","sockopt":{"tproxy":"tproxy"}}`)},
		{name: "an xdrive inbound on a port another process holds", wanted: inbound("xdrive-held", "0.0.0.0", tcpPort, "vless", `{"network":"xdrive"}`)},
		{name: "an xdrive inbound via method alias on a port another process holds", wanted: inbound("xdrive-method-held", "0.0.0.0", tcpPort, "vless", `{"method":"xdrive"}`)},
	}
	if tcp6Port > 0 {
		rows = append(rows, unbindableCase{
			name:   "an IPv6-only inbound on an IPv6 holder's port",
			wanted: inbound("v6-tcp-held", "0.0.0.0", tcp6Port, "vless", `{"network":"tcp","sockopt":{"V6Only":true}}`),
			want:   `inbound "v6-tcp-held" cannot bind *:` + strconv.Itoa(tcp6Port) + ` (tcp): another process holds it`,
		})
	}
	if udp6Port > 0 {
		rows = append(rows, unbindableCase{
			name:   "an IPv6-only udp inbound on an IPv6 holder's port",
			wanted: inbound("v6-udp-held", "::", udp6Port, "vless", `{"network":"kcp","sockopt":{"v6only":true}}`),
			want:   `inbound "v6-udp-held" cannot bind *:` + strconv.Itoa(udp6Port) + ` (udp): another process holds it`,
		})
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			if tc.unixOnly && goruntime.GOOS == "windows" {
				t.Skip("Windows has no SO_REUSEPORT; the core sets nothing there either")
			}
			if tc.needsIPv6 != 0 {
				requireCoreV6OnlySupport(t, tc.needsIPv6)
			}
			var running *xray.Config
			if tc.running != "" {
				running = configFromInbounds(t, tc.running)
			}
			got := ""
			for _, conflict := range unbindableSockets(configFromInbounds(t, tc.wanted), running) {
				got += conflict.String()
			}
			if got != tc.want {
				t.Fatalf("conflicts = %q, want %q", got, tc.want)
			}
		})
	}
}

// Only a host that denies the test a privileged port can show this: root, macOS and a
// container with ip_unprivileged_port_start=0 all let the bind through.
func TestUnbindableSocketsRefusesAPortThePanelMayNotBind(t *testing.T) {
	const privilegedPort = 81
	listener, err := net.Listen("tcp", "0.0.0.0:"+strconv.Itoa(privilegedPort))
	if err == nil {
		_ = listener.Close()
	}
	if !errors.Is(err, syscall.EACCES) {
		t.Skipf("this host does not deny port %d to the test process: %v", privilegedPort, err)
	}
	cfg := configFromInbounds(t, `{"tag":"low","listen":"0.0.0.0","port":81,"protocol":"vless","settings":{"clients":[]},"streamSettings":{"network":"tcp"}}`)
	got := ""
	for _, conflict := range unbindableSockets(cfg, nil) {
		got += conflict.String()
	}
	if want := `inbound "low" cannot bind *:81 (tcp): the panel may not bind it`; got != want {
		t.Fatalf("conflicts = %q, want %q", got, want)
	}
}
