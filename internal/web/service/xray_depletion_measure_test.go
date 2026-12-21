//go:build linux

package service

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	panelruntime "github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type depletionMeasureReport struct {
	Label                 string    `json:"label"`
	Memberships           int       `json:"memberships"`
	Clients               int       `json:"clients"`
	Inbounds              int       `json:"inbounds"`
	Rounds                int       `json:"rounds"`
	Replacements          int       `json:"replacements"`
	InitialStartMs        float64   `json:"initial_start_ms"`
	ConfigBuildMs         float64   `json:"config_build_ms"`
	PreflightMs           float64   `json:"preflight_ms"`
	AddTrafficMs          []float64 `json:"add_traffic_ms"`
	ApplyPendingMs        []float64 `json:"apply_pending_ms"`
	LifecycleMs           []float64 `json:"lifecycle_ms"`
	StopMs                []float64 `json:"stop_ms"`
	EstimatedStartReadyMs []float64 `json:"estimated_start_readiness_ms"`
	CutoffFromEligibleMs  []float64 `json:"last_observed_success_from_eligible_ms"`
	CutoffFromDisableMs   []float64 `json:"last_observed_success_from_disable_update_ms"`
	P50FromEligibleMs     float64   `json:"p50_last_observed_from_eligible_ms"`
	P95FromEligibleMs     float64   `json:"p95_last_observed_from_eligible_ms"`
	P99FromEligibleMs     float64   `json:"p99_last_observed_from_eligible_ms"`
	MaxFromEligibleMs     float64   `json:"max_last_observed_from_eligible_ms"`
	P50FromDisableMs      float64   `json:"p50_last_observed_from_disable_update_ms"`
	P95FromDisableMs      float64   `json:"p95_last_observed_from_disable_update_ms"`
	P99FromDisableMs      float64   `json:"p99_last_observed_from_disable_update_ms"`
	MaxFromDisableMs      float64   `json:"max_last_observed_from_disable_update_ms"`
	ExtraTargetBytes      []int64   `json:"extra_target_bytes"`
	ControlInterruptions  int       `json:"control_interruptions"`
	PanelCPUms            float64   `json:"panel_cpu_ms"`
	CoreCPUms             float64   `json:"core_cpu_ms"`
	CorePeakRSSKB         int64     `json:"core_peak_rss_kb"`
	AvgAddTrafficMs       float64   `json:"avg_add_traffic_ms"`
	AvgApplyPendingMs     float64   `json:"avg_apply_pending_ms"`
	AvgStopMs             float64   `json:"avg_stop_ms"`
	AvgStartReadyMs       float64   `json:"avg_estimated_start_readiness_ms"`
	CPUProfileWritten     string    `json:"cpu_profile,omitempty"`
}

type measureSuccess struct {
	at    time.Time
	bytes int64
}

type measureLoop struct {
	conn      net.Conn
	payload   []byte
	stop      chan struct{}
	done      chan struct{}
	successes atomic.Int64
	failedAt  atomic.Int64
	mu        sync.Mutex
	events    []measureSuccess
}

func newMeasureLoop(t *testing.T, conn net.Conn, payload []byte) *measureLoop {
	t.Helper()
	loop := &measureLoop{conn: conn, payload: payload, stop: make(chan struct{}), done: make(chan struct{})}
	go loop.run()
	t.Cleanup(loop.close)
	return loop
}

func (l *measureLoop) run() {
	defer close(l.done)
	reply := make([]byte, len(l.payload))
	for {
		select {
		case <-l.stop:
			return
		default:
		}
		_ = l.conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
		if _, err := l.conn.Write(l.payload); err != nil {
			l.failedAt.CompareAndSwap(0, time.Now().UnixNano())
			return
		}
		if _, err := io.ReadFull(l.conn, reply); err != nil {
			l.failedAt.CompareAndSwap(0, time.Now().UnixNano())
			return
		}
		now := time.Now()
		l.successes.Add(1)
		l.mu.Lock()
		l.events = append(l.events, measureSuccess{at: now, bytes: int64(2 * len(l.payload))})
		l.mu.Unlock()
		select {
		case <-l.stop:
			return
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (l *measureLoop) close() {
	select {
	case <-l.stop:
	default:
		close(l.stop)
	}
	_ = l.conn.Close()
	select {
	case <-l.done:
	case <-time.After(time.Second):
	}
}

func (l *measureLoop) bytesAfter(at time.Time) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	var total int64
	for _, event := range l.events {
		if event.at.After(at) {
			total += event.bytes
		}
	}
	return total
}

func (l *measureLoop) lastSuccessAt() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.events) == 0 {
		return time.Time{}
	}
	return l.events[len(l.events)-1].at
}

func (l *measureLoop) successesAfter(at time.Time) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	var total int64
	for _, event := range l.events {
		if event.at.After(at) {
			total++
		}
	}
	return total
}

func measureDialSOCKS(t *testing.T, socksPort, targetPort int) (net.Conn, error) {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(socksPort)), 2*time.Second)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		_ = conn.Close()
		return nil, err
	}
	var greeting [2]byte
	if _, err := io.ReadFull(conn, greeting[:]); err != nil || greeting != [2]byte{5, 0} {
		_ = conn.Close()
		if err == nil {
			err = fmt.Errorf("unexpected socks greeting %v", greeting)
		}
		return nil, err
	}
	request := []byte{5, 1, 0, 1, 127, 0, 0, 1}
	request = binary.BigEndian.AppendUint16(request, uint16(targetPort))
	if _, err := conn.Write(request); err != nil {
		_ = conn.Close()
		return nil, err
	}
	var head [4]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil || head[0] != 5 || head[1] != 0 {
		_ = conn.Close()
		if err == nil {
			err = fmt.Errorf("socks connect rejected: %v", head)
		}
		return nil, err
	}
	var rest int
	switch head[3] {
	case 1:
		rest = 6
	case 4:
		rest = 18
	case 3:
		var n [1]byte
		if _, err := io.ReadFull(conn, n[:]); err != nil {
			_ = conn.Close()
			return nil, err
		}
		rest = int(n[0]) + 2
	default:
		_ = conn.Close()
		return nil, fmt.Errorf("socks reply atyp %d", head[3])
	}
	if _, err := io.ReadFull(conn, make([]byte, rest)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

type measureSocksClient struct {
	cmd       *exec.Cmd
	socksPort int
	closeOnce sync.Once
}

func (c *measureSocksClient) Close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		if c.cmd != nil && c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
			_, _ = c.cmd.Process.Wait()
		}
	})
}

func startMeasureSocksClient(t *testing.T, bin string, ssPort int, password string) *measureSocksClient {
	t.Helper()
	socksPort := freeLoopbackPort(t)
	outboundSettings := []func() map[string]any{
		func() map[string]any {
			return map[string]any{
				"address": "127.0.0.1", "port": ssPort, "method": "aes-256-gcm", "password": password,
			}
		},
		func() map[string]any {
			return map[string]any{"servers": []any{map[string]any{
				"address": "127.0.0.1", "port": ssPort, "method": "aes-256-gcm", "password": password,
			}}}
		},
	}
	var lastLogs string
	for format, buildSettings := range outboundSettings {
		cfg := map[string]any{
			"log": map[string]any{"loglevel": "warning"},
			"inbounds": []any{map[string]any{
				"listen": "127.0.0.1", "port": socksPort, "protocol": "socks",
				"settings": map[string]any{"auth": "noauth", "udp": false},
			}},
			"outbounds": []any{map[string]any{
				"protocol": "shadowsocks", "tag": "ss", "settings": buildSettings(),
			}},
		}
		raw, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), fmt.Sprintf("client-%d.json", format))
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		var logs bytes.Buffer
		cmd := exec.Command(bin, "-c", path)
		cmd.Stdout = &logs
		cmd.Stderr = &logs
		if err := cmd.Start(); err != nil {
			t.Fatalf("start client core: %v", err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(socksPort)), 100*time.Millisecond)
			if err == nil {
				_ = conn.Close()
				client := &measureSocksClient{cmd: cmd, socksPort: socksPort}
				t.Cleanup(func() { client.Close() })
				return client
			}
			time.Sleep(10 * time.Millisecond)
		}
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		lastLogs = logs.String()
	}
	t.Fatalf("client core did not open socks port %d:\n%s", socksPort, lastLogs)
	return nil
}

func startMeasureEcho(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func seedCutoffMeasureDataset(t *testing.T) (inbounds []*model.Inbound, targetEmails, targetPasswords []string, controlEmail, controlPassword string) {
	t.Helper()
	db := database.GetDB()
	const (
		clientCount  = 7400
		inboundCount = 10
		perInbound   = 7300
	)
	inbounds = make([]*model.Inbound, inboundCount)
	ports := make([]int, inboundCount)
	for i := range inboundCount {
		ports[i] = freeLoopbackPort(t)
	}
	emails := make([]string, clientCount)
	passwords := make([]string, clientCount)
	for i := range clientCount {
		emails[i] = fmt.Sprintf("measure-%05d@bench.local", i)
		passwords[i] = fmt.Sprintf("pw-%05d", i)
	}
	expiry := time.Now().AddDate(1, 0, 0).UnixMilli()
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	committed := false
	defer func() {
		if !committed {
			tx.Rollback()
		}
	}()
	clientRecords := make([]model.ClientRecord, clientCount)
	for i := range clientCount {
		client := model.Client{
			ID: fmt.Sprintf("20000000-0000-4000-8000-%012d", i+1), Email: emails[i],
			Password: passwords[i], Enable: true, ExpiryTime: expiry, TotalGB: 1 << 50,
		}
		record := client.ToRecord()
		clientRecords[i] = *record
	}
	if err := tx.CreateInBatches(clientRecords, 500).Error; err != nil {
		t.Fatalf("create clients: %v", err)
	}
	emailToClientID := make(map[string]int, clientCount)
	for i := range clientRecords {
		emailToClientID[clientRecords[i].Email] = clientRecords[i].Id
	}
	links := make([]model.ClientInbound, 0, inboundCount*perInbound)
	for i := range inboundCount {
		clients := make([]map[string]any, 0, perInbound)
		for j := range perInbound {
			idx := (j + i*740) % clientCount
			clients = append(clients, map[string]any{
				"method": "aes-256-gcm", "password": passwords[idx],
				"email": emails[idx], "enable": true,
			})
		}
		settingsRaw, err := json.Marshal(map[string]any{
			"method": "aes-256-gcm", "network": "tcp,udp", "clients": clients,
		})
		if err != nil {
			t.Fatal(err)
		}
		inbound := &model.Inbound{
			UserId: 1, Tag: fmt.Sprintf("measure-ss-%02d", i), Enable: true, Port: ports[i],
			Protocol: model.Shadowsocks, Settings: string(settingsRaw),
			StreamSettings: `{"network":"tcp","security":"none","tcpSettings":{"acceptProxyProtocol":false,"header":{"type":"none"}}}`,
		}
		if err := tx.Create(inbound).Error; err != nil {
			t.Fatalf("create inbound %d: %v", i, err)
		}
		inbounds[i] = inbound
		for j := range perInbound {
			idx := (j + i*740) % clientCount
			links = append(links, model.ClientInbound{ClientId: emailToClientID[emails[idx]], InboundId: inbound.Id})
		}
	}
	if err := tx.CreateInBatches(links, 1000).Error; err != nil {
		t.Fatalf("create links: %v", err)
	}
	traffics := make([]xray.ClientTraffic, clientCount)
	for i := range clientCount {
		traffics[i] = xray.ClientTraffic{
			InboundId: inbounds[0].Id, Email: emails[i], Enable: true,
			Total: 1 << 50, ExpiryTime: expiry,
		}
	}
	if err := tx.CreateInBatches(traffics, 500).Error; err != nil {
		t.Fatalf("create client traffics: %v", err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	committed = true
	if got := len(links); got != 73000 {
		t.Fatalf("memberships = %d, want 73000", got)
	}
	return inbounds, emails, passwords, emails[5000], passwords[5000]
}

func measurePercentile(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	idx := int(float64(len(sorted))*p + 0.999999999)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func measureMean(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	var total float64
	for _, value := range values {
		total += value
	}
	return total / float64(len(values))
}

func processUsage(pid int) (cpuTicks int64, rssKB int64, ok bool) {
	if pid <= 0 {
		return 0, 0, false
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, 0, false
	}
	end := strings.LastIndexByte(string(stat), ')')
	if end < 0 || end+2 >= len(stat) {
		return 0, 0, false
	}
	fields := strings.Fields(string(stat[end+2:]))
	if len(fields) < 13 {
		return 0, 0, false
	}
	utime, _ := strconv.ParseInt(fields[11], 10, 64)
	stime, _ := strconv.ParseInt(fields[12], 10, 64)
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err == nil {
		for _, line := range strings.Split(string(status), "\n") {
			if strings.HasPrefix(line, "VmRSS:") {
				parts := strings.Fields(line)
				if len(parts) >= 2 {
					rssKB, _ = strconv.ParseInt(parts[1], 10, 64)
				}
				break
			}
		}
	}
	return utime + stime, rssKB, true
}

func getrusageCPUms() float64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return float64(ru.Utime.Sec+ru.Stime.Sec)*1000 + float64(ru.Utime.Usec+ru.Stime.Usec)/1000
}

// TestDepletionCutoffMeasurement is the opt-in Stage 3 paired workload. It
// requires Linux, XUI_DEPLETION_MEASURE=1, and XUI_DEPLETION_XRAY_BINARY.
func TestDepletionCutoffMeasurement(t *testing.T) {
	if runtime.GOOS != "linux" || os.Getenv("XUI_DEPLETION_MEASURE") != "1" {
		t.Skip("set XUI_DEPLETION_MEASURE=1 on Linux with XUI_DEPLETION_XRAY_BINARY")
	}
	bin := os.Getenv("XUI_DEPLETION_XRAY_BINARY")
	if bin == "" {
		t.Skip("set XUI_DEPLETION_XRAY_BINARY")
	}
	absBin, err := filepath.Abs(bin)
	if err != nil {
		t.Fatal(err)
	}
	label := os.Getenv("XUI_DEPLETION_LABEL")
	if label == "" {
		label = filepath.Base(absBin)
	}
	rounds := 5
	if raw := os.Getenv("XUI_DEPLETION_MEASURE_ROUNDS"); raw != "" {
		rounds, err = strconv.Atoi(raw)
		if err != nil || rounds <= 0 {
			t.Fatalf("invalid XUI_DEPLETION_MEASURE_ROUNDS=%q", raw)
		}
	}
	memberships, clients, inboundsN := 73000, 7400, 10

	cleanupPG, err := testpg.IsolatePackage("targeted_cutoff_measure")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanupPG)
	setupConflictDB(t)
	resetXrayAdmissionGlobals(t)
	restoreProcess := SetXrayProcessForTest(nil)
	t.Cleanup(func() {
		if current := currentXrayProcess(); current != nil {
			_ = current.Stop()
		}
		restoreProcess()
	})
	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	t.Setenv("XUI_LOG_FOLDER", dir)
	if err := os.Symlink(absBin, xray.GetBinaryPath()); err != nil {
		t.Fatal(err)
	}
	setRestartOnClientDisable(t, false)
	if err := (&SettingService{}).saveSetting(restartOnDepletedKey, "true"); err != nil {
		t.Fatal(err)
	}
	useFreeXrayAPIPort(t)
	settingsSvc := &SettingService{}
	template, err := settingsSvc.GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	var templateCfg xray.Config
	if err := json.Unmarshal([]byte(template), &templateCfg); err != nil {
		t.Fatal(err)
	}
	templateCfg.OutboundConfigs = []byte(`[{"protocol":"freedom","tag":"direct","settings":{"finalRules":[{"action":"allow","ip":["127.0.0.1/32"]}]}}]`)
	templateCfg.RouterConfig = []byte(`{"domainStrategy":"AsIs","rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}]}`)
	if err := settingsSvc.saveSetting("xrayTemplateConfig", string(mustJSON(t, &templateCfg))); err != nil {
		t.Fatal(err)
	}
	resetTrafficWriterForTest(t)
	StartTrafficWriter()
	oldMgr := panelruntime.GetManager()
	panelruntime.SetManager(panelruntime.NewManager((&XrayService{}).LocalRuntimeDeps()))
	t.Cleanup(func() { panelruntime.SetManager(oldMgr) })

	inbounds, targetEmails, targetPasswords, _, controlPassword := seedCutoffMeasureDataset(t)
	if len(inbounds) != inboundsN || len(targetEmails) != clients {
		t.Fatalf("unexpected fixture shape")
	}
	inbound := inbounds[0]
	echoPort := startMeasureEcho(t)
	xSvc := &XrayService{}
	var stopMu sync.Mutex
	var stopDurations []time.Duration
	xSvc.stopCore = func(process *xray.Process) error {
		start := time.Now()
		err := process.Stop()
		stopMu.Lock()
		stopDurations = append(stopDurations, time.Since(start))
		stopMu.Unlock()
		return err
	}
	xraySvc := xSvc
	xrayState.clearRevocationUpTo(xrayState.currentRevocationGen())
	configBuildStart := time.Now()
	cfg, err := xraySvc.GetXrayConfig()
	if err != nil {
		t.Fatal(err)
	}
	configBuild := time.Since(configBuildStart)
	preflightStart := time.Now()
	if err := xray.PreflightConfig(cfg); err != nil {
		t.Fatalf("preflight: %v", err)
	}
	preflight := time.Since(preflightStart)
	startStart := time.Now()
	if err := xraySvc.RestartXray(true); err != nil {
		t.Fatalf("initial RestartXray: %v", err)
	}
	initialStart := time.Since(startStart)
	if currentXrayProcess() == nil || !currentXrayProcess().IsRunning() {
		t.Fatal("initial core is not running")
	}
	if os.Getenv("XUI_DEPLETION_FORCE_FALLBACK") == "1" {
		prev := processExecutableIdentity
		processExecutableIdentity = func(*xray.Process) string { return "" }
		t.Cleanup(func() { processExecutableIdentity = prev })
	} else if os.Getenv("XUI_DEPLETION_ALLOW_CANDIDATE") == "1" {
		digest := currentXrayProcess().ExecutableIdentity()
		if digest == "" {
			t.Fatal("could not read candidate executable identity")
		}
		_, existed := verifiedTargetedCutoffDigests[digest]
		verifiedTargetedCutoffDigests[digest] = struct{}{}
		t.Cleanup(func() {
			if !existed {
				delete(verifiedTargetedCutoffDigests, digest)
			}
		})
	}

	var profileFile *os.File
	profilePath := ""
	if profileDir := os.Getenv("XUI_DEPLETION_PPROF_DIR"); profileDir != "" {
		if err := os.MkdirAll(profileDir, 0o755); err != nil {
			t.Fatal(err)
		}
		profilePath = filepath.Join(profileDir, label+"-cpu.pprof")
		profileFile, err = os.Create(profilePath)
		if err != nil {
			t.Fatal(err)
		}
		if err := pprof.StartCPUProfile(profileFile); err != nil {
			t.Fatal(err)
		}
		defer func() {
			pprof.StopCPUProfile()
			_ = profileFile.Close()
		}()
	}

	var sampleMu sync.Mutex
	var coreCPUms float64
	var corePeakRSS int64
	usageByPID := map[int]int64{}
	samplerStop := make(chan struct{})
	samplerDone := make(chan struct{})
	go func() {
		defer close(samplerDone)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-samplerStop:
				return
			case <-ticker.C:
			}
			process := currentXrayProcess()
			if process == nil || !process.IsRunning() {
				continue
			}
			pid := process.PID()
			ticks, rss, ok := processUsage(pid)
			if !ok {
				continue
			}
			sampleMu.Lock()
			prev := usageByPID[pid]
			if ticks >= prev {
				coreCPUms += float64(ticks-prev) * 10 // Linux CLK_TCK is 100Hz here.
				usageByPID[pid] = ticks
			}
			if rss > corePeakRSS {
				corePeakRSS = rss
			}
			sampleMu.Unlock()
		}
	}()
	defer func() {
		close(samplerStop)
		<-samplerDone
	}()
	panelCPUStart := getrusageCPUms()

	report := depletionMeasureReport{
		Label: label, Memberships: memberships, Clients: clients, Inbounds: inboundsN, Rounds: rounds,
		InitialStartMs:    float64(initialStart.Microseconds()) / 1000,
		ConfigBuildMs:     float64(configBuild.Microseconds()) / 1000,
		PreflightMs:       float64(preflight.Microseconds()) / 1000,
		CPUProfileWritten: profilePath,
	}
	controlClient := startMeasureSocksClient(t, absBin, inbound.Port, controlPassword)
	for round := range rounds {
		targetEmail, targetPassword := targetEmails[round], targetPasswords[round]
		targetClient := startMeasureSocksClient(t, absBin, inbound.Port, targetPassword)
		targetConn, err := measureDialSOCKS(t, targetClient.socksPort, echoPort)
		if err != nil {
			t.Fatalf("round %d target connect: %v", round, err)
		}
		controlConn, err := measureDialSOCKS(t, controlClient.socksPort, echoPort)
		if err != nil {
			t.Fatalf("round %d control connect: %v", round, err)
		}
		targetLoop := newMeasureLoop(t, targetConn, []byte("target-payload!"))
		controlLoop := newMeasureLoop(t, controlConn, []byte("control-payload"))
		deadline := time.Now().Add(5 * time.Second)
		for (targetLoop.successes.Load() < 2 || controlLoop.successes.Load() < 2) && time.Now().Before(deadline) {
			time.Sleep(2 * time.Millisecond)
		}
		if targetLoop.successes.Load() < 2 || controlLoop.successes.Load() < 2 {
			t.Fatalf("round %d sessions did not start: target=%d control=%d", round, targetLoop.successes.Load(), controlLoop.successes.Load())
		}

		var disableUpdateAt atomic.Int64
		hookName := fmt.Sprintf("measure:disable_update_%d", round)
		if err := database.GetDB().Callback().Update().After("gorm:update").Register(hookName, func(tx *gorm.DB) {
			if tx.Statement == nil || tx.Statement.Table != "client_traffics" {
				return
			}
			sql := strings.ToLower(tx.Statement.SQL.String())
			if strings.Contains(sql, "enable") {
				disableUpdateAt.CompareAndSwap(0, time.Now().UnixNano())
			}
		}); err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Model(&xray.ClientTraffic{}).Where("email = ?", targetEmail).
			Updates(map[string]any{"up": gorm.Expr("total"), "down": 0}).Error; err != nil {
			t.Fatal(err)
		}
		eligibleAt := time.Now()
		lifecycleBefore, _ := clientDepletionLifecycleInfo()
		processBefore := currentXrayProcess()
		addStart := time.Now()
		needRestart, disabled, err := (&InboundService{}).AddTraffic(nil, nil)
		addDuration := time.Since(addStart)
		if err != nil {
			t.Fatalf("round %d AddTraffic: %v", round, err)
		}
		if !disabled {
			t.Fatalf("round %d did not disable the depleted client (needRestart=%v)", round, needRestart)
		}
		applyDuration := time.Duration(0)
		applyStart := time.Now()
		xraySvc.ApplyPendingDepletionRestart()
		applyDuration = time.Since(applyStart)
		processAfter := currentXrayProcess()
		if processAfter != processBefore {
			report.Replacements++
		}
		failureDeadline := time.Now().Add(60 * time.Second)
		for targetLoop.failedAt.Load() == 0 {
			if time.Now().After(failureDeadline) {
				t.Fatalf("round %d target session stayed alive after cutoff", round)
			}
			time.Sleep(2 * time.Millisecond)
		}
		cutoffAt := targetLoop.lastSuccessAt()
		if cutoffAt.IsZero() {
			t.Fatalf("round %d target session recorded no successful exchange", round)
		}
		disableAt := time.Unix(0, disableUpdateAt.Load())
		if disableUpdateAt.Load() == 0 {
			disableAt = eligibleAt
		}
		time.Sleep(60 * time.Millisecond)
		controlInterrupted := controlLoop.failedAt.Load() != 0 || controlLoop.successesAfter(cutoffAt) == 0
		if controlInterrupted {
			report.ControlInterruptions++
		}
		report.AddTrafficMs = append(report.AddTrafficMs, float64(addDuration.Microseconds())/1000)
		report.ApplyPendingMs = append(report.ApplyPendingMs, float64(applyDuration.Microseconds())/1000)
		report.CutoffFromEligibleMs = append(report.CutoffFromEligibleMs, float64(cutoffAt.Sub(eligibleAt).Microseconds())/1000)
		report.CutoffFromDisableMs = append(report.CutoffFromDisableMs, float64(cutoffAt.Sub(disableAt).Microseconds())/1000)
		report.ExtraTargetBytes = append(report.ExtraTargetBytes, targetLoop.bytesAfter(disableAt))
		stopMu.Lock()
		if len(stopDurations) > 0 {
			for _, d := range stopDurations {
				report.StopMs = append(report.StopMs, float64(d.Microseconds())/1000)
			}
			stopDurations = nil
		}
		stopMu.Unlock()
		if lifecycleCount, lifecycleMs := clientDepletionLifecycleInfo(); lifecycleCount > lifecycleBefore {
			report.LifecycleMs = append(report.LifecycleMs, lifecycleMs)
		}
		_ = database.GetDB().Callback().Update().Remove(hookName)
		targetLoop.close()
		controlLoop.close()
		targetClient.Close()
	}
	report.PanelCPUms = getrusageCPUms() - panelCPUStart
	sampleMu.Lock()
	report.CoreCPUms = coreCPUms
	report.CorePeakRSSKB = corePeakRSS
	sampleMu.Unlock()
	for i, lifecycleMs := range report.LifecycleMs {
		var stopMs float64
		if i < len(report.StopMs) {
			stopMs = report.StopMs[i]
		}
		estimated := lifecycleMs - report.ConfigBuildMs - report.PreflightMs - stopMs
		if estimated < 0 {
			estimated = 0
		}
		report.EstimatedStartReadyMs = append(report.EstimatedStartReadyMs, estimated)
	}
	report.AvgAddTrafficMs = measureMean(report.AddTrafficMs)
	report.AvgApplyPendingMs = measureMean(report.ApplyPendingMs)
	report.AvgStopMs = measureMean(report.StopMs)
	report.AvgStartReadyMs = measureMean(report.EstimatedStartReadyMs)
	report.P50FromEligibleMs = measurePercentile(report.CutoffFromEligibleMs, 0.50)
	report.P95FromEligibleMs = measurePercentile(report.CutoffFromEligibleMs, 0.95)
	report.P99FromEligibleMs = measurePercentile(report.CutoffFromEligibleMs, 0.99)
	report.MaxFromEligibleMs = measurePercentile(report.CutoffFromEligibleMs, 1)
	report.P50FromDisableMs = measurePercentile(report.CutoffFromDisableMs, 0.50)
	report.P95FromDisableMs = measurePercentile(report.CutoffFromDisableMs, 0.95)
	report.P99FromDisableMs = measurePercentile(report.CutoffFromDisableMs, 0.99)
	report.MaxFromDisableMs = measurePercentile(report.CutoffFromDisableMs, 1)
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("DEPLETION_MEASURE_JSON: %s", raw)
	if os.Getenv("XUI_DEPLETION_EXPECT_SKIP") == "1" {
		if report.Replacements != 0 {
			t.Fatalf("replacements = %d, want 0 on verified targeted cutoff path", report.Replacements)
		}
		if report.ControlInterruptions != 0 {
			t.Fatalf("control interruptions = %d, want 0 on verified targeted cutoff path", report.ControlInterruptions)
		}
	} else if os.Getenv("XUI_DEPLETION_FORCE_FALLBACK") == "1" && report.Replacements != rounds {
		t.Fatalf("replacements = %d, want %d on forced fallback path", report.Replacements, rounds)
	}
}

func clientDepletionLifecycleInfo() (count int, latestMs float64) {
	parsedLatest := false
	for _, line := range logger.GetLogs(10240, "INFO") {
		if !strings.Contains(line, "xray_lifecycle ") ||
			!strings.Contains(line, "origin=client_depletion") {
			continue
		}
		count++
		for _, field := range strings.Fields(line) {
			if value, ok := strings.CutPrefix(field, "duration_ms="); ok && !parsedLatest {
				if ms, err := strconv.ParseFloat(value, 64); err == nil {
					latestMs = ms
					parsedLatest = true
				}
			}
		}
	}
	return count, latestMs
}
