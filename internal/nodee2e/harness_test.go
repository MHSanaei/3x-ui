// Package nodee2e drives a real master panel and a real node panel, each its own
// process, through the node-sync paths. Gated by XUI_NODE_E2E_BINARY.
package nodee2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const settleTimeout = 30 * time.Second

func panelBinary(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("XUI_NODE_E2E_BINARY")
	if bin == "" {
		t.Skip("XUI_NODE_E2E_BINARY not set; run `make node-e2e`")
	}
	abs, err := filepath.Abs(bin)
	if err != nil {
		t.Fatalf("resolve %s: %v", bin, err)
	}
	return abs
}

type panel struct {
	t              *testing.T
	name           string
	bin            string
	dir            string
	port           int
	corePort       int
	token          string
	pgDSN          string
	runPrefix      []string
	requestTimeout time.Duration
	cmd            *exec.Cmd
	logOut         *os.File
}

// The fixture processes bind after their databases have been prepared. Keep
// each assignment unique for the run and below the default ephemeral range on
// CI, where outbound HTTP connections could otherwise take the same port.
var fixturePortOffset atomic.Uint32

func freePort(t *testing.T) int {
	t.Helper()
	var lastErr error
	for range 64 {
		port := 19999 + int(fixturePortOffset.Add(1))
		if port > 29999 {
			t.Fatal("exhausted node fixture ports")
		}
		listener, err := net.Listen("tcp", ":"+strconv.Itoa(port))
		if err != nil {
			lastErr = err
			continue
		}
		if err := listener.Close(); err != nil {
			t.Fatalf("release fixture port %d: %v", port, err)
		}
		return port
	}
	t.Fatalf("no available node fixture port: %v", lastErr)
	return 0
}

func (p *panel) env() []string {
	env := append(os.Environ(),
		"XUI_DB_FOLDER="+filepath.Join(p.dir, "db"),
		"XUI_LOG_FOLDER="+filepath.Join(p.dir, "log"),
		"XUI_BIN_FOLDER="+filepath.Join(p.dir, "bin"),
		"XUI_ENABLE_FAIL2BAN=false",
		"MSYS_NO_PATHCONV=1",
	)
	if p.pgDSN != "" {
		return append(env, "XUI_DB_TYPE=postgres", "XUI_DB_DSN="+p.pgDSN)
	}
	return append(env, "XUI_DB_TYPE=sqlite")
}

func (p *panel) cli(args ...string) string {
	p.t.Helper()
	cmd := exec.Command(p.bin, args...)
	cmd.Env = p.env()
	out, err := cmd.CombinedOutput()
	if err != nil {
		p.t.Fatalf("%s %v: %v\n%s", p.name, args, err, out)
	}
	return string(out)
}

var apiTokenLine = regexp.MustCompile(`(?m)^apiToken:\s*(\S+)`)

func (p *panel) mintToken(name, scope string) string {
	p.t.Helper()
	out := p.cli("setting", "-getApiToken", "-tokenName", name, "-tokenScope", scope)
	m := apiTokenLine.FindStringSubmatch(out)
	if m == nil {
		p.t.Fatalf("%s: no apiToken in output:\n%s", p.name, out)
	}
	return m[1]
}

// newPanel prepares a panel's database: credentials, a private port, its own
// sub-server port (two panels on one host would race for 2096) and an admin token.
func newPanel(t *testing.T, bin, name string) *panel {
	t.Helper()
	p := preparePanel(t, bin, name)
	p.token = p.mintToken("e2e-driver", "admin")
	return p
}

func preparePanel(t *testing.T, bin, name string) *panel {
	t.Helper()
	p := &panel{t: t, name: name, bin: bin, dir: t.TempDir(), port: freePort(t)}
	for _, d := range []string{"db", "log", "bin"} {
		if err := os.MkdirAll(filepath.Join(p.dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if dsn := os.Getenv("XUI_NODE_E2E_POSTGRES_DSN"); dsn != "" {
		p.pgDSN = newFixturePostgres(t, dsn)
	}
	p.cli("setting", "-username", "e2e", "-password", "e2e-pass", "-port", strconv.Itoa(p.port), "-webBasePath", "/")
	db, closeDB := p.openDB(false)
	defer closeDB()
	if core := fixtureCoreFor(t, bin); core != "" {
		installFixtureCore(t, p, core)
		p.corePort = freePort(t)
		if err := db.Create(&model.Setting{Key: "xrayTemplateConfig", Value: fixtureXrayTemplate(p.corePort, 0)}).Error; err != nil {
			t.Fatalf("%s: set Xray template: %v", name, err)
		}
	}
	db.Exec("DELETE FROM settings WHERE key = ?", "subPort")
	if err := db.Exec("INSERT INTO settings(key, value) VALUES (?, ?)", "subPort", strconv.Itoa(freePort(t))).Error; err != nil {
		t.Fatalf("%s: set subPort: %v", name, err)
	}
	t.Cleanup(p.stop)
	return p
}

// fixtureCoreFor returns the core a panel ships with. An older panel cannot hot-apply to a
// newer core that renamed a message, as 26.12.22 did with raw.Config (#7582).
func fixtureCoreFor(t *testing.T, bin string) string {
	t.Helper()
	current := os.Getenv("XUI_NODE_E2E_XRAY_BINARY")
	if current == "" {
		return ""
	}
	for _, older := range []struct{ panel, core string }{
		{"XUI_NODE_E2E_OLD_BINARY", "XUI_NODE_E2E_OLD_XRAY_BINARY"},
		{"XUI_NODE_E2E_PRE_UPGRADE_BINARY", "XUI_NODE_E2E_PRE_UPGRADE_XRAY_BINARY"},
	} {
		if bin != os.Getenv(older.panel) {
			continue
		}
		core := os.Getenv(older.core)
		if core == "" {
			t.Fatalf("set %s to the core pinned by the go.mod of %s", older.core, older.panel)
		}
		return core
	}
	return current
}

// upgrade replaces a stopped panel and its core together, as a release archive does.
func (p *panel) upgrade(bin string) {
	p.t.Helper()
	p.bin = bin
	core := fixtureCoreFor(p.t, bin)
	if core == "" {
		return
	}
	if err := os.Remove(filepath.Join(p.dir, "bin", xray.GetBinaryName())); err != nil {
		p.t.Fatalf("%s: remove the old core: %v", p.name, err)
	}
	installFixtureCore(p.t, p, core)
}

func installFixtureCore(t *testing.T, p *panel, source string) {
	t.Helper()
	target := filepath.Join(p.dir, "bin", xray.GetBinaryName())
	if err := os.Link(source, target); err == nil {
		return
	}
	data, err := os.ReadFile(source)
	if err == nil {
		err = os.WriteFile(target, data, 0o755)
	}
	if err != nil {
		t.Fatalf("install fixture Xray: %v", err)
	}
}

// fixtureXrayTemplate enables the local API without external geo assets or fixed ports.
func fixtureXrayTemplate(port, payloadPort int) string {
	directSettings := "{}"
	if payloadPort != 0 {
		// Only the disposable HTTP origin can receive the test's proxy traffic.
		directSettings = fmt.Sprintf(`{"finalRules":[{"action":"allow","network":"tcp","ip":["127.0.0.1/32"],"port":"%d"}]}`, payloadPort)
	}
	return fmt.Sprintf(`{
		"log":{"loglevel":"warning"},
		"api":{"tag":"api","services":["HandlerService","StatsService"]},
		"inbounds":[{"listen":"127.0.0.1","port":%d,"tag":"api","protocol":"dokodemo-door","settings":{"address":"127.0.0.1"}}],
		"outbounds":[{"protocol":"freedom","tag":"direct","settings":%s}],
		"routing":{"rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}]},
		"policy":{"levels":{"0":{"statsUserUplink":true,"statsUserDownlink":true,"statsUserOnline":true}}},
		"stats":{}
	}`, port, directSettings)
}

func (p *panel) allowFixturePayload(port int) {
	p.t.Helper()
	if p.cmd != nil || p.corePort == 0 {
		p.t.Fatal("payload configuration requires a stopped fixture with Xray")
	}
	db, closeDB := p.openDB(false)
	defer closeDB()
	if err := db.Model(&model.Setting{}).Where("key = ?", "xrayTemplateConfig").Update("value", fixtureXrayTemplate(p.corePort, port)).Error; err != nil {
		p.t.Fatalf("configure proxy payload fixture: %v", err)
	}
}

func (p *panel) start(readyPorts ...int) {
	p.t.Helper()
	logOut, err := os.OpenFile(filepath.Join(p.dir, "stdout.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		p.t.Fatal(err)
	}
	p.logOut = logOut
	if len(p.runPrefix) > 0 {
		args := append(slices.Clone(p.runPrefix[1:]), p.bin, "run")
		p.cmd = exec.Command(p.runPrefix[0], args...)
	} else {
		p.cmd = exec.Command(p.bin, "run")
	}
	p.cmd.Env = p.env()
	p.cmd.Stdout = logOut
	p.cmd.Stderr = logOut
	if err := p.cmd.Start(); err != nil {
		p.t.Fatalf("%s: start: %v", p.name, err)
	}
	eventually(p.t, settleTimeout, p.name+" is ready", func() (bool, string) {
		// The panel caches a status sample for 2 s: ask only once the core answers,
		// or a request landing mid-launch pins "stop" and slows every start.
		if p.corePort != 0 {
			if err := dialFixturePort(p.corePort); err != nil {
				return false, fmt.Sprintf("Xray API: %v", err)
			}
		}
		env, err := p.try(http.MethodGet, "/panel/api/server/status", nil)
		if err != nil {
			return false, err.Error()
		}
		if !env.Success {
			return false, env.Msg
		}
		// The panel serves HTTP before it publishes Xray; a change made in between
		// misses the live core and waits for the 30 s pending-restart tick.
		if p.corePort != 0 {
			var status struct {
				Xray struct {
					State string `json:"state"`
				} `json:"xray"`
			}
			if err := json.Unmarshal(env.Obj, &status); err != nil {
				return false, fmt.Sprintf("decode status: %v", err)
			}
			if status.Xray.State != "running" {
				return false, fmt.Sprintf("Xray state %q", status.Xray.State)
			}
		}
		// When the fixture needs live inbounds, check their listeners without sending counted traffic.
		for _, port := range readyPorts {
			if err := dialFixturePort(port); err != nil {
				return false, fmt.Sprintf("inbound %d: %v", port, err)
			}
		}
		return true, ""
	})
}

func dialFixturePort(port int) error {
	conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 150*time.Millisecond)
	if err != nil {
		return err
	}
	return conn.Close()
}

func (p *panel) stop() {
	if p.cmd == nil || p.cmd.Process == nil {
		return
	}
	// Let the panel stop its own Xray. A forced panel exit can leave the old
	// core sharing the restarted panel's listener through SO_REUSEPORT.
	cmd := p.cmd
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		_ = cmd.Process.Kill()
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
	p.cmd = nil
	if p.logOut != nil {
		_ = p.logOut.Close()
		p.logOut = nil
	}
	if p.t.Failed() {
		if b, err := os.ReadFile(filepath.Join(p.dir, "stdout.log")); err == nil {
			tail := string(b)
			if len(tail) > 6000 {
				tail = tail[len(tail)-6000:]
			}
			p.t.Logf("---- %s stdout tail ----\n%s", p.name, tail)
		}
	}
}

// deleteInboundRow simulates a node that lost an inbound (restore, reinstall)
// while stopped; it must not run against a live panel.
func (p *panel) deleteInboundRow(id int) {
	p.t.Helper()
	if p.cmd != nil {
		p.t.Fatalf("%s: deleteInboundRow on a running panel", p.name)
	}
	db, closeDB := p.openDB(false)
	defer closeDB()
	for _, q := range []string{"DELETE FROM client_inbounds WHERE inbound_id = ?", "DELETE FROM client_traffics WHERE inbound_id = ?", "DELETE FROM inbounds WHERE id = ?"} {
		if err := db.Exec(q, id).Error; err != nil {
			p.t.Fatalf("%s: %s: %v", p.name, q, err)
		}
	}
}

func (p *panel) setClientTrafficHome(email string, inboundID int) {
	p.t.Helper()
	if p.cmd != nil {
		p.t.Fatalf("%s: setClientTrafficHome on a running panel", p.name)
	}
	db, closeDB := p.openDB(false)
	defer closeDB()
	result := db.Table("client_traffics").Where("email = ?", email).Update("inbound_id", inboundID)
	if result.Error != nil || result.RowsAffected != 1 {
		p.t.Fatalf("%s: set traffic home: rows=%d error=%v", p.name, result.RowsAffected, result.Error)
	}
}

// switchClientOffUnmarked leaves a client off as a copy from an older state would: nothing says that anyone did it.
func (p *panel) switchClientOffUnmarked(email string, port int) {
	p.t.Helper()
	if p.cmd != nil {
		p.t.Fatalf("%s: switchClientOffUnmarked on a running panel", p.name)
	}
	db, closeDB := p.openDB(false)
	defer closeDB()
	var ib model.Inbound
	if err := db.Where("port = ?", port).First(&ib).Error; err != nil {
		p.t.Fatalf("%s: inbound on port %d: %v", p.name, port, err)
	}
	var settings map[string]any
	if err := json.Unmarshal([]byte(ib.Settings), &settings); err != nil {
		p.t.Fatalf("%s: decode inbound settings: %v", p.name, err)
	}
	for _, entry := range settings["clients"].([]any) {
		if client := entry.(map[string]any); client["email"] == email {
			client["enable"] = false
		}
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		p.t.Fatal(err)
	}
	if err := db.Model(&ib).Update("settings", string(raw)).Error; err != nil {
		p.t.Fatalf("%s: store inbound settings: %v", p.name, err)
	}
	for _, table := range []string{"clients", "client_traffics"} {
		if result := db.Table(table).Where("email = ?", email).Update("enable", false); result.Error != nil || result.RowsAffected != 1 {
			p.t.Fatalf("%s: switch %s off in %s: rows=%d error=%v", p.name, email, table, result.RowsAffected, result.Error)
		}
	}
}

func (p *panel) seedClientIpAttribution(email, ips string) string {
	p.t.Helper()
	if p.cmd != nil {
		p.t.Fatalf("%s: seedClientIpAttribution on a running panel", p.name)
	}
	db, closeDB := p.openDB(false)
	defer closeDB()
	var setting model.Setting
	if err := db.Where("key = ?", "panelGuid").First(&setting).Error; err != nil {
		p.t.Fatalf("%s: read panelGuid: %v", p.name, err)
	}
	if setting.Value == "" {
		p.t.Fatalf("%s: empty panelGuid", p.name)
	}
	row := model.NodeClientIp{NodeGuid: setting.Value, Email: email, Ips: ips}
	if err := db.Create(&row).Error; err != nil {
		p.t.Fatalf("%s: seed attribution: %v", p.name, err)
	}
	return setting.Value
}

func (p *panel) url() string { return "http://127.0.0.1:" + strconv.Itoa(p.port) }

type envelope struct {
	Success bool            `json:"success"`
	Msg     string          `json:"msg"`
	Obj     json.RawMessage `json:"obj"`
}

func (p *panel) try(method, path string, body any) (*envelope, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, p.url()+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	timeout := p.requestTimeout
	if timeout == 0 {
		timeout = 20 * time.Second
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, raw)
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("decode %s: %w (%s)", path, err, raw)
	}
	return &env, nil
}

// call fails the test on transport errors or success:false.
func (p *panel) call(method, path string, body any) json.RawMessage {
	p.t.Helper()
	env, err := p.try(method, path, body)
	if err != nil {
		p.t.Fatalf("%s %s %s: %v", p.name, method, path, err)
	}
	if !env.Success {
		p.t.Fatalf("%s %s %s: success=false msg=%q", p.name, method, path, env.Msg)
	}
	return env.Obj
}

func eventually(t *testing.T, timeout time.Duration, what string, check func() (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	last := ""
	for {
		ok, detail := check()
		if ok {
			return
		}
		last = detail
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s; last: %s", timeout, what, last)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// inboundView is the subset of an inbound row the scenarios assert on.
type inboundView struct {
	Id               int             `json:"id"`
	Remark           string          `json:"remark"`
	Enable           bool            `json:"enable"`
	Port             int             `json:"port"`
	Tag              string          `json:"tag"`
	NodeID           *int            `json:"nodeId"`
	Settings         json.RawMessage `json:"settings"`
	TrafficResetZone string          `json:"trafficResetZone"`
}

type clientEntry map[string]any

func (c clientEntry) email() string { s, _ := c["email"].(string); return s }

func (ib inboundView) clients() []clientEntry {
	raw := ib.Settings
	var asString string
	if json.Unmarshal(raw, &asString) == nil {
		raw = json.RawMessage(asString)
	}
	var s struct {
		Clients []clientEntry `json:"clients"`
	}
	_ = json.Unmarshal(raw, &s)
	return s.Clients
}

func (ib inboundView) emails() []string {
	out := []string{}
	for _, c := range ib.clients() {
		out = append(out, c.email())
	}
	return out
}

func (ib inboundView) client(email string) clientEntry {
	for _, c := range ib.clients() {
		if strings.EqualFold(c.email(), email) {
			return c
		}
	}
	return nil
}

func (p *panel) inbounds() []inboundView {
	p.t.Helper()
	var list []inboundView
	if err := json.Unmarshal(p.call(http.MethodGet, "/panel/api/inbounds/list", nil), &list); err != nil {
		p.t.Fatalf("%s: decode inbound list: %v", p.name, err)
	}
	return list
}

func (p *panel) inboundOnPort(port int) (inboundView, bool) {
	p.t.Helper()
	for _, ib := range p.inbounds() {
		if ib.Port == port {
			return ib, true
		}
	}
	return inboundView{}, false
}

const tcpStream = `{"network":"tcp","security":"none","tcpSettings":{"header":{"type":"none"}}}`

func vlessInbound(remark string, port int, nodeID *int, clients ...map[string]any) map[string]any {
	if clients == nil {
		clients = []map[string]any{}
	}
	settings, _ := json.Marshal(map[string]any{"clients": clients, "decryption": "none"})
	body := map[string]any{
		"remark": remark, "enable": true, "port": port, "protocol": "vless",
		"settings": string(settings), "streamSettings": tcpStream, "sniffing": `{}`,
	}
	if nodeID != nil {
		body["nodeId"] = *nodeID
	}
	return body
}

func vlessClient(email string) map[string]any {
	return map[string]any{"email": email, "enable": true, "id": newUUID(email)}
}

// newUUID derives a stable, valid UUID from a label so failures are reproducible.
func newUUID(label string) string {
	var b [16]byte
	copy(b[:], []byte(label+"________________"))
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
