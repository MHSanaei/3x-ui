package xray

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
)

// GetBinaryName returns the Xray binary filename for the current OS and architecture.
func GetBinaryName() string {
	arch := runtime.GOARCH
	if arch == "arm" {
		arch = "arm32"
	}
	return fmt.Sprintf("xray-%s-%s", runtime.GOOS, arch)
}

// GetBinaryPath returns the full path to the Xray binary executable.
func GetBinaryPath() string {
	return config.GetBinFolderPath() + "/" + GetBinaryName()
}

// GetConfigPath returns the path to the Xray configuration file in the binary folder.
func GetConfigPath() string {
	return config.GetBinFolderPath() + "/config.json"
}

// GetGeositePath returns the path to the geosite data file used by Xray.
func GetGeositePath() string {
	return config.GetBinFolderPath() + "/geosite.dat"
}

// GetGeoipPath returns the path to the geoip data file used by Xray.
func GetGeoipPath() string {
	return config.GetBinFolderPath() + "/geoip.dat"
}

// GetIPLimitLogPath returns the path to the IP limit log file.
func GetIPLimitLogPath() string {
	return config.GetLogFolder() + "/3xipl.log"
}

// GetIPLimitBannedLogPath returns the path to the banned IP log file.
func GetIPLimitBannedLogPath() string {
	return config.GetLogFolder() + "/3xipl-banned.log"
}

// GetIPLimitBannedPrevLogPath returns the path to the previous banned IP log file.
func GetIPLimitBannedPrevLogPath() string {
	return config.GetLogFolder() + "/3xipl-banned.prev.log"
}

func getLogPath(key string) (string, error) {
	config, err := os.ReadFile(GetConfigPath())
	if errors.Is(err, os.ErrNotExist) {
		// The file is written at the first launch: until then Xray logs nowhere.
		return "", nil
	}
	if err != nil {
		logger.Warningf("Failed to read configuration file: %s", err)
		return "", err
	}

	jsonConfig := map[string]any{}
	err = json.Unmarshal(config, &jsonConfig)
	if err != nil {
		logger.Warningf("Failed to parse JSON configuration: %s", err)
		return "", err
	}

	if jsonLog, ok := jsonConfig["log"].(map[string]any); ok {
		if logPath, ok := jsonLog[key].(string); ok {
			return logPath, nil
		}
	}
	return "", nil
}

// GetAccessLogPath reads the Xray config and returns the access log file path.
func GetAccessLogPath() (string, error) {
	return getLogPath("access")
}

// GetErrorLogPath reads the Xray config and returns the error log file path.
func GetErrorLogPath() (string, error) {
	return getLogPath("error")
}

// stopProcess calls Stop on the given Process instance.
func stopProcess(p *Process) {
	_ = p.Stop()
}

// Process wraps an Xray process instance and provides management methods.
type Process struct {
	*process
}

// NewProcess creates a new Xray process and sets up cleanup on garbage collection.
func NewProcess(xrayConfig *Config) *Process {
	p := &Process{newProcess(xrayConfig)}
	p.managed = true
	runtime.SetFinalizer(p, stopProcess)
	return p
}

// NewTestProcess creates a new Xray process that uses a specific config file path.
// Used for test runs (e.g. outbound test) so the main config.json is not overwritten.
// The config file at configPath is removed when the process is stopped.
func NewTestProcess(xrayConfig *Config, configPath string) *Process {
	p := &Process{newTestProcess(xrayConfig, configPath)}
	runtime.SetFinalizer(p, stopProcess)
	return p
}

type process struct {
	// mu guards the process lifecycle fields (cmd, done, exitErr) plus version,
	// apiPort, and config, which are written by Start/startCommand/refreshVersion/
	// refreshAPIPort/SetConfig
	// while being read concurrently by IsRunning/GetErr/GetResult/GetXrayVersion/
	// GetAPIPort/Stop from other goroutines (status endpoint, check-xray-running
	// and traffic jobs). Snapshot under the lock, then do any blocking syscall
	// (Wait/Signal/Kill) on the local copy without holding it.
	mu           sync.RWMutex
	cmd          *exec.Cmd
	done         chan struct{}
	pid          int
	processState *os.ProcessState
	managed      bool

	version             string
	execIdentity        string
	execIdentityChecked bool
	apiPort             int

	// onlineClients is the set of emails active on THIS panel's own xray
	// within the online grace window. It is derived from local Xray and sidecar
	// traffic polls, never from remote-node
	// snapshots — so a client connected solely to a remote node is not
	// reported online on local inbounds.
	onlineClients                 []string
	localOnlineMinAt              int64
	localXraySampleAt             int64
	localSidecarLastOnline        map[string]int64
	localSidecarInboundLastActive map[string]int64
	// localActiveInbounds is the set of THIS panel's inbound tags that
	// carried traffic within the same grace window. Xray's user>>>email
	// stat aggregates across every inbound a client is attached to, so an
	// online email alone can't say which inbound it actually used. Pairing
	// it with the inbound>>>tag stat lets the per-inbound view drop a
	// multi-inbound client from inbounds that saw no traffic this window.
	localActiveInbounds []string
	localInboundMinAt   int64
	// localLastOnline records, per email, the last time this panel's own
	// xray reported traffic for it. RefreshLocalOnline rebuilds
	// onlineClients from this map each tick, keeping the local online set
	// independent of the shared client_traffics.last_online column — that
	// column is bumped by remote-node syncs too and would otherwise leak
	// remote-only clients into the local set.
	localLastOnline map[string]int64
	// localInboundLastActive mirrors localLastOnline for inbound tags: the
	// last tick this panel's xray reported traffic through each tag.
	// Rebuilt into localActiveInbounds under the same grace window so the
	// two signals stay aligned — an email within grace always has the
	// inbound it used within grace too.
	localInboundLastActive map[string]int64
	// nodeOnlineTrees holds, per direct remote node (keyed by that node's
	// panel-local id), the GUID-keyed online-emails subtree that node
	// reported — its own clients under its panelGuid plus every descendant
	// under theirs. Keying the stored value by GUID (not node id) lets the
	// master attribute a deeply nested client to the node that physically
	// hosts it across a chain (#4983); the outer node-id key is only so a
	// failed probe can drop that whole branch's contribution. NodeTrafficSyncJob
	// populates entries per cron tick and clears them when a probe fails. The
	// mutex guards this map, onlineClients, and localLastOnline above so the
	// online getters never see a torn read.
	nodeOnlineTrees map[int]map[string][]string
	// nodeActiveInboundTrees mirrors nodeOnlineTrees for active inbound tags:
	// each direct node reports a GUID-keyed subtree of inbound tags that carried
	// traffic within its own grace window. The inbounds page combines this with
	// nodeOnlineTrees so a multi-inbound client is not shown on an idle inbound.
	nodeActiveInboundTrees map[int]map[string][]string
	// nodeOnlineTotals is, per direct node id, how many clients that node reported online
	// on its own core: a number only, since most are not this panel's clients.
	nodeOnlineTotals        map[int]int
	nodeOnlineSamples       map[int]nodeOnlineSample
	nodeOnlineGenerations   map[int]uint64
	nodePresenceGenerations map[int]uint64
	nodePresenceCapable     map[int]bool
	nodeOnlineSequence      uint64
	onlineMu                sync.RWMutex

	// onlineAPISupport caches whether the running core implements the
	// online-stats RPCs (GetUsersStats). A new process is created on every
	// restart/version switch, so the flag resets to Unknown and is re-probed
	// lazily by the first caller.
	onlineAPISupport atomic.Int32

	config                 *Config
	servedEmails           map[string]struct{}
	servedEmailLimit       int
	servedEmailsIncomplete bool
	// liveAuthorization is initialized on the first runtime credential edit
	// and thereafter follows API results independently of the config snapshot.
	liveAuthorization     runtimeAuthorization
	authorizationRevision uint64
	authorizationGrants   int
	authorizationLimit    int
	authorizationUnknown  bool
	configPath            string // if set, use this path instead of GetConfigPath() and remove on Stop
	logWriter             *LogWriter
	exitErr               error
	startTime             time.Time
	intentionalStop       atomic.Bool
	retired               atomic.Bool
	retireMu              sync.Mutex
	nextRetireID          uint64
	retireHooks           map[uint64]func()
}

// OnlineAPISupport describes whether the running Xray core implements the
// online-stats API (statsUserOnline + GetUsersStats).
type OnlineAPISupport int32

const (
	// OnlineAPIUnknown means support has not been probed yet for this process.
	OnlineAPIUnknown OnlineAPISupport = iota
	// OnlineAPISupported means the core answered the online-stats RPC.
	OnlineAPISupported
	// OnlineAPIUnsupported means the core returned Unimplemented (older binary).
	OnlineAPIUnsupported
)

// OnlineAPISupport returns the cached online-stats capability of this process.
func (p *process) OnlineAPISupport() OnlineAPISupport {
	return OnlineAPISupport(p.onlineAPISupport.Load())
}

// SetOnlineAPISupport records the probed online-stats capability of this process.
func (p *process) SetOnlineAPISupport(v OnlineAPISupport) {
	p.onlineAPISupport.Store(int32(v))
}

var (
	xrayGracefulStopTimeout = 5 * time.Second
	xrayForceStopTimeout    = 2 * time.Second
	xrayVersionTimeout      = 5 * time.Second
	// OnCrash is called when xray crashes unexpectedly. Set from web layer.
	OnCrash func(err error)
	// ErrXrayNotRunning reports an operation that requires a running core when xray is stopped.
	ErrXrayNotRunning = errors.New("xray is not running")
	// ErrExecutableNotRegular reports a candidate binary path that is not a regular file.
	ErrExecutableNotRegular = errors.New("xray executable is not a regular file")
	// ErrExecutableChanged reports a binary whose stat identity changed while being probed.
	ErrExecutableChanged = errors.New("xray executable changed during probe")
	// ErrUnrecognizedVersionOutput reports -version output that does not name an Xray version.
	ErrUnrecognizedVersionOutput = errors.New("unrecognized xray -version output")
)

// Keep the initial roster plus a bounded number of dynamically served emails.
const maxAdditionalServedEmails = 65_536

// newProcess creates a new internal process struct for Xray.
func newProcess(config *Config) *process {
	emails := ClientEmails(config)
	return &process{
		version:          "Unknown",
		config:           config,
		apiPort:          configAPIPort(config),
		servedEmails:     emails,
		servedEmailLimit: len(emails) + maxAdditionalServedEmails,
		logWriter:        NewLogWriter(),
		startTime:        time.Now(),
	}
}

// newTestProcess creates a process that writes and runs with a specific config path.
func newTestProcess(config *Config, configPath string) *process {
	p := newProcess(config)
	p.configPath = configPath
	if config != nil {
		p.refreshAPIPort()
	}
	return p
}

// IsRunning returns true if the Xray process is currently running.
func (p *process) IsRunning() bool {
	p.mu.RLock()
	cmd, done := p.cmd, p.done
	p.mu.RUnlock()
	if cmd == nil || cmd.Process == nil {
		return false
	}
	// done is closed by the waitForCommand goroutine exactly when cmd.Wait
	// returns, i.e. when the process has exited; it is the race-free signal here
	// (reading cmd.ProcessState would race with that Wait).
	if done != nil {
		select {
		case <-done:
			return false
		default:
		}
	}
	return true
}

// Done returns the channel closed after cmd.Wait reaps the child, or nil if unstarted.
func (p *process) Done() <-chan struct{} {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	done := p.done
	p.mu.RUnlock()
	return done
}

// PID returns the launched OS process ID, or 0 before start.
func (p *process) PID() int {
	if p == nil {
		return 0
	}
	p.mu.RLock()
	pid := p.pid
	p.mu.RUnlock()
	return pid
}

// Retired reports whether this process has been retired from serving new RPCs.
func (p *process) Retired() bool {
	if p == nil {
		return true
	}
	return p.retired.Load()
}

// Retire marks this process retired and runs any registered transport cleanup hooks once.
func (p *process) Retire() {
	if p == nil {
		return
	}
	p.retired.Store(true)
	p.retireMu.Lock()
	hooks := p.retireHooks
	p.retireHooks = nil
	p.retireMu.Unlock()
	for _, fn := range hooks {
		fn()
	}
}

// OnRetire registers fn to run when this process retires and returns an unregister function.
func (p *process) OnRetire(fn func()) func() {
	if p == nil || fn == nil {
		return func() {}
	}
	p.retireMu.Lock()
	if p.retired.Load() {
		p.retireMu.Unlock()
		fn()
		return func() {}
	}
	if p.retireHooks == nil {
		p.retireHooks = make(map[uint64]func())
	}
	id := p.nextRetireID
	p.nextRetireID++
	p.retireHooks[id] = fn
	p.retireMu.Unlock()
	return func() {
		p.retireMu.Lock()
		delete(p.retireHooks, id)
		p.retireMu.Unlock()
	}
}

// RetireHookCount reports active retire subscriptions for leak verification in tests.
func (p *process) RetireHookCount() int {
	if p == nil {
		return 0
	}
	p.retireMu.Lock()
	n := len(p.retireHooks)
	p.retireMu.Unlock()
	return n
}

// CheckStartup observes the child for a short startup window. It detects early
// exits independently of whether starting the OS process succeeded.
func (p *process) CheckStartup(window time.Duration) error {
	p.mu.RLock()
	done := p.done
	p.mu.RUnlock()
	if done == nil {
		return errors.New("Xray process did not start")
	}
	timer := time.NewTimer(window)
	defer timer.Stop()
	select {
	case <-done:
		return errors.New("Xray exited during startup")
	case <-timer.C:
		if !p.IsRunning() {
			return errors.New("Xray exited during startup")
		}
		return nil
	}
}

// GetErr returns the last error encountered by the Xray process.
func (p *process) GetErr() error {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.exitErr
}

// GetResult returns the last log line or error from the Xray process.
func (p *process) GetResult() string {
	p.mu.RLock()
	exitErr := p.exitErr
	p.mu.RUnlock()
	lastLine := p.logWriter.LastLine()
	if len(lastLine) == 0 && exitErr != nil {
		return exitErr.Error()
	}
	return lastLine
}

// GetXrayVersion returns the version string of the Xray process.
func (p *process) GetXrayVersion() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.version
}

// ExecutableIdentity returns the SHA-256 digest of the exact running child executable.
func (p *Process) ExecutableIdentity() string {
	if p == nil {
		return ""
	}
	p.mu.RLock()
	cmd, done, pid := p.cmd, p.done, p.pid
	checked, cached := p.execIdentityChecked, p.execIdentity
	p.mu.RUnlock()
	if cmd == nil || done == nil || pid <= 0 {
		return ""
	}
	select {
	case <-done:
		return ""
	default:
	}
	if checked {
		return cached
	}
	identity := readRunningExecutableIdentity(pid)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd != cmd || p.done != done || p.pid != pid {
		return ""
	}
	select {
	case <-done:
		return ""
	default:
	}
	p.execIdentity = identity
	p.execIdentityChecked = true
	return identity
}

// GetAPIPort returns the API port used by the Xray process.
func (p *Process) GetAPIPort() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.apiPort
}

// GetConfig returns the configuration used by the Xray process.
func (p *Process) GetConfig() *Config {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.config
}

// SetConfig replaces the stored configuration snapshot after the running
// process has been reconciled with it through the gRPC API (hot apply), so
// later change detection compares against what is actually running.
func (p *Process) SetConfig(config *Config) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// A hot diff can leave users added outside its snapshot untouched.
	p.config = config
	if !p.servedEmailsIncomplete {
		p.mergeServedEmailsLocked(ClientEmails(config))
	}
}

// RecordServedEmail records a client dynamically added to this running core.
func (p *Process) RecordServedEmail(email string) {
	if p == nil || email == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.recordServedEmailLocked(email)
}

// RecordServedInbound tracks an add independently of the running config snapshot.
func (p *Process) RecordServedInbound(inbound *InboundConfig) {
	if p == nil || inbound == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.servedEmailsIncomplete {
		p.mergeServedEmailsLocked(InboundClientEmails(inbound))
	}
	for email, user := range handlerAuthorization(inbound) {
		for _, key := range user.keys {
			p.noteAuthorizationGrantLocked(inbound.Tag, email, key)
		}
	}
}

// HasServedInactiveEmail reports whether an email excluded from the desired
// config might still have a live session. With no candidates, check all history.
func (p *Process) HasServedInactiveEmail(active map[string]struct{}, candidates []string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(candidates) == 0 {
		if p.servedEmailsIncomplete {
			return true
		}
		for email := range p.servedEmails {
			if _, stillActive := active[email]; !stillActive {
				return true
			}
		}
		return false
	}
	for _, email := range candidates {
		_, stillActive := active[email]
		_, served := p.servedEmails[email]
		if email != "" && !stillActive && (served || p.servedEmailsIncomplete) {
			return true
		}
	}
	return false
}

func (p *process) mergeServedEmailsLocked(emails map[string]struct{}) {
	for email := range emails {
		p.recordServedEmailLocked(email)
		if p.servedEmailsIncomplete {
			return
		}
	}
}

func (p *process) recordServedEmailLocked(email string) {
	if p.servedEmailsIncomplete {
		return
	}
	if len(p.servedEmails) >= p.servedEmailLimit {
		if _, alreadyServed := p.servedEmails[email]; alreadyServed {
			return
		}
		// Removed credentials can leave draining sessions. On overflow,
		// treat the roster as unknown until a replacement closes them.
		p.servedEmails = nil
		p.servedEmailsIncomplete = true
		return
	}
	p.servedEmails[email] = struct{}{}
}

// PutInbound records an inbound a runtime op placed in the running core, so the next
// reconcile compares against it instead of adding the tag a second time.
func (p *Process) PutInbound(inbound *InboundConfig) {
	p.editInbounds(func(inbounds []InboundConfig) []InboundConfig {
		if p.liveAuthorization != nil {
			users := handlerAuthorization(inbound)
			for email := range users {
				p.bumpAuthorizationRevision(users, email)
			}
			prior := grantCount(p.liveAuthorization[inbound.Tag])
			p.liveAuthorization[inbound.Tag] = users
			p.adjustAuthorizationGrantsLocked(grantCount(users) - prior)
		}
		if !p.servedEmailsIncomplete {
			p.mergeServedEmailsLocked(InboundClientEmails(inbound))
		}
		for i := range inbounds {
			if inbounds[i].Tag == inbound.Tag {
				inbounds[i] = *inbound
				return inbounds
			}
		}
		return append(inbounds, *inbound)
	})
}

// DropInbound records that a runtime op removed the tag's inbound from the running core.
func (p *Process) DropInbound(tag string) {
	p.editInbounds(func(inbounds []InboundConfig) []InboundConfig {
		p.forgetInboundAuthorizationLocked(tag)
		return slices.DeleteFunc(inbounds, func(inbound InboundConfig) bool { return inbound.Tag == tag })
	})
}

// HasInboundTag reports whether the process's config snapshot or live authorization includes tag.
func (p *Process) HasInboundTag(tag string) bool {
	if p == nil || tag == "" {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.authorizationUnknown {
		return true
	}
	if p.config != nil {
		for i := range p.config.InboundConfigs {
			if p.config.InboundConfigs[i].Tag == tag {
				return true
			}
		}
	}
	return len(p.liveAuthorization[tag]) > 0
}

// LiveInboundMatches reports whether this running process is proven to serve expected
// with no unverified or divergent dynamic credential mutations for its tag.
func (p *Process) LiveInboundMatches(expected *InboundConfig) bool {
	if p == nil || expected == nil || expected.Tag == "" {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.liveInboundMatchesLocked(p.config, expected)
}

// LiveInboundMatchesConfig verifies expected against a caller-captured config pointer.
func (p *Process) LiveInboundMatchesConfig(expectedCfg *Config, expected *InboundConfig) bool {
	if p == nil || expectedCfg == nil || expected == nil || expected.Tag == "" {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.liveInboundMatchesLocked(expectedCfg, expected)
}

func (p *Process) liveInboundMatchesLocked(expectedCfg *Config, expected *InboundConfig) bool {
	if p.retired.Load() || p.config == nil || p.config != expectedCfg || p.authorizationUnknown {
		return false
	}
	var applied *InboundConfig
	for i := range p.config.InboundConfigs {
		if p.config.InboundConfigs[i].Tag == expected.Tag {
			applied = &p.config.InboundConfigs[i]
			break
		}
	}
	if applied == nil || !xrayEffectiveInboundEqual(applied, expected) {
		return false
	}
	if p.liveAuthorization != nil {
		return inboundAuthorizationEqual(p.liveAuthorization[expected.Tag], handlerAuthorization(expected))
	}
	return true
}

// UpdateInboundConfigSnapshot advances an existing inbound's stored config snapshot
// after verified staged hot user ops when config and grant ownership remain intact.
func (p *Process) UpdateInboundConfigSnapshot(previous *Config, updated *InboundConfig) bool {
	if p == nil || previous == nil || updated == nil || updated.Tag == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.retired.Load() || p.config == nil || p.config != previous || p.authorizationUnknown {
		return false
	}
	if p.liveAuthorization != nil && !inboundAuthorizationEqual(p.liveAuthorization[updated.Tag], handlerAuthorization(updated)) {
		return false
	}
	idx := -1
	for i := range p.config.InboundConfigs {
		if p.config.InboundConfigs[i].Tag == updated.Tag {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	next := *p.config
	inbounds := slices.Clone(p.config.InboundConfigs)
	inbounds[idx] = *updated
	next.InboundConfigs = inbounds
	p.config = &next
	if !p.servedEmailsIncomplete {
		p.mergeServedEmailsLocked(InboundClientEmails(updated))
	}
	return true
}

// DropInboundUsers records successful per-user removals from the running core.
// The remaining settings and clients retain their existing values and order.
func (p *Process) DropInboundUsers(removed map[string]map[string]struct{}) bool {
	changed := false
	p.editInbounds(func(inbounds []InboundConfig) []InboundConfig {
		for i := range inbounds {
			inbound := &inbounds[i]
			emails := removed[inbound.Tag]
			if len(emails) == 0 {
				continue
			}
			var settings map[string]json.RawMessage
			if json.Unmarshal(inbound.Settings, &settings) != nil {
				continue
			}
			var clients []json.RawMessage
			if json.Unmarshal(settings["clients"], &clients) != nil {
				continue
			}
			count := len(clients)
			clients = slices.DeleteFunc(clients, func(client json.RawMessage) bool {
				var address struct {
					Email string `json:"email"`
				}
				if json.Unmarshal(client, &address) != nil {
					return false
				}
				_, remove := emails[address.Email]
				return remove
			})
			if len(clients) == count {
				continue
			}
			// Removing the last client keeps an empty array.
			settings["clients"], _ = json.Marshal(clients)
			inbound.Settings, _ = json.Marshal(settings)
			changed = true
		}
		return inbounds
	})
	return changed
}

// editInbounds swaps in a copy: readers keep the snapshot GetConfig handed them.
func (p *Process) editInbounds(edit func([]InboundConfig) []InboundConfig) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.config == nil {
		return
	}
	next := *p.config
	next.InboundConfigs = edit(slices.Clone(p.config.InboundConfigs))
	p.config = &next
}

// PersistConfig writes the current configuration snapshot to the config file,
// keeping it in step after a hot apply (Start only writes it on a cold start).
func (p *Process) PersistConfig() error {
	p.mu.RLock()
	data, err := json.MarshalIndent(p.config.Redacted(), "", "  ")
	path := p.configPath
	p.mu.RUnlock()
	if err != nil {
		return common.NewErrorf("Failed to generate XRAY configuration files: %v", err)
	}
	if path == "" {
		path = GetConfigPath()
	}
	return writeFileAtomic(path, data, 0o600)
}

// GetOnlineClients returns the union of locally-online clients and
// node-online clients from every registered remote panel. Dedupes by
// email so a client connected to both a local and a node-managed inbound
// surfaces once. Cheap allocation — typical online sets are small and
// the union is recomputed on demand.
func (p *Process) GetOnlineClients() []string {
	p.onlineMu.RLock()
	defer p.onlineMu.RUnlock()

	if len(p.nodeOnlineTrees) == 0 {
		// Hot path for single-panel deployments: avoid the map+dedupe
		// work entirely and return the local slice as-is.
		return p.onlineClients
	}

	return p.mergeOnlineClientsLocked(p.onlineClients, time.Now())
}

// GetOnlineClientsAt returns live local and remote-node online emails at now.
func (p *Process) GetOnlineClientsAt(now time.Time, graceMs int64) []string {
	p.onlineMu.RLock()
	defer p.onlineMu.RUnlock()

	ms := now.UnixMilli()
	local := liveOnlineKeys(p.onlineClients, p.localLastOnline, p.localOnlineMinAt, ms, graceMs)
	if len(p.nodeOnlineTrees) == 0 {
		if len(local) == 0 && !p.hasFreshXrayOnlineSample(ms, graceMs) {
			return nil
		}
		return local
	}
	return p.mergeOnlineClientsLocked(local, now)
}

func (p *Process) mergeOnlineClientsLocked(local []string, now time.Time) []string {
	seen := make(map[string]struct{}, len(local))
	out := make([]string, 0, len(local))
	add := func(emails []string) {
		for _, email := range emails {
			if _, dup := seen[email]; dup {
				continue
			}
			seen[email] = struct{}{}
			out = append(out, email)
		}
	}
	add(local)
	for id, tree := range p.nodeOnlineTrees {
		if !p.nodeLiveAt(id, now) {
			continue
		}
		for guid, emails := range tree {
			if p.nodeHostLiveAt(id, guid, now) {
				add(emails)
			}
		}
	}
	return out
}

// GetLocalOnlineClientsAt returns local online emails still within graceMs at now.
func (p *Process) GetLocalOnlineClientsAt(now, graceMs int64) []string {
	p.onlineMu.RLock()
	defer p.onlineMu.RUnlock()
	live := liveOnlineKeys(p.onlineClients, p.localLastOnline, p.localOnlineMinAt, now, graceMs)
	if len(live) == 0 {
		return nil
	}
	return live
}

// GetLocalOnlineClients returns a copy of the emails online on THIS panel's own
// xray within the grace window. The service layer keys these under the panel's
// own GUID when assembling the per-node online view.
func (p *Process) GetLocalOnlineClients() []string {
	p.onlineMu.RLock()
	defer p.onlineMu.RUnlock()
	if len(p.onlineClients) == 0 {
		return nil
	}
	out := make([]string, len(p.onlineClients))
	copy(out, p.onlineClients)
	return out
}

// GetMergedNodeTrees returns online emails grouped by their physical node,
// including explicit empty results from nodes that reported a successful poll.
func (p *Process) GetMergedNodeTrees() map[string][]string {
	p.onlineMu.RLock()
	defer p.onlineMu.RUnlock()
	return p.mergeNodeOnlineTrees(p.nodeOnlineTrees, false, time.Now())
}

func (p *Process) mergeNodeOnlineTrees(trees map[int]map[string][]string, inboundActivity bool, now time.Time) map[string][]string {
	out := make(map[string][]string)
	seen := make(map[string]map[string]struct{})
	complete := make(map[string]struct{})
	for id, tree := range trees {
		if !p.nodeLiveAt(id, now) {
			continue
		}
		for guid, values := range tree {
			if guid == "" || !p.nodeHostLiveAt(id, guid, now) {
				continue
			}
			if values == nil {
				if _, known := out[guid]; inboundActivity && !known {
					out[guid] = nil
				}
				continue
			}
			if inboundActivity && !slices.Contains(values, PartialInboundActivityTag) {
				complete[guid] = struct{}{}
			}
			dedup := seen[guid]
			if dedup == nil {
				dedup = make(map[string]struct{}, len(values))
				seen[guid] = dedup
				out[guid] = make([]string, 0, len(values))
			}
			for _, value := range values {
				if value == "" {
					continue
				}
				if _, ok := dedup[value]; ok {
					continue
				}
				dedup[value] = struct{}{}
				out[guid] = append(out[guid], value)
			}
		}
	}
	for guid := range complete {
		if _, partial := seen[guid][PartialInboundActivityTag]; partial {
			out[guid] = slices.DeleteFunc(out[guid], func(tag string) bool { return tag == PartialInboundActivityTag })
		}
	}
	return out
}

// GetLocalActiveInbounds returns a copy of THIS panel's inbound tags that
// carried traffic within the grace window. The service layer keys these under
// the panel's own GUID before merging them with remote-node active-inbound
// subtrees.
func (p *Process) GetLocalActiveInbounds() []string {
	p.onlineMu.RLock()
	defer p.onlineMu.RUnlock()
	if len(p.localActiveInbounds) == 0 {
		return nil
	}
	out := make([]string, len(p.localActiveInbounds))
	copy(out, p.localActiveInbounds)
	return out
}

// GetMergedActiveInboundTrees returns the union of every direct node's reported
// active-inbound subtree, keyed by the panelGuid of the node that physically
// hosts each inbound. Duplicate tags reported through multiple paths are
// deduped per GUID.
func (p *Process) GetMergedActiveInboundTrees() map[string][]string {
	p.onlineMu.RLock()
	defer p.onlineMu.RUnlock()
	return p.mergeNodeOnlineTrees(p.nodeActiveInboundTrees, true, time.Now())
}

// PartialInboundActivityTag marks a report whose listed tags are known but
// whose other inbounds are unknown. Use a reserved nonempty value so older
// panels that drop empty tags can still forward it.
const PartialInboundActivityTag = "\x00"

// HasFreshXrayOnlineSample reports whether this core has a usable Xray sample.
func (p *Process) HasFreshXrayOnlineSample(now, graceMs int64) bool {
	p.onlineMu.RLock()
	defer p.onlineMu.RUnlock()
	return p.hasFreshXrayOnlineSample(now, graceMs)
}

func (p *Process) hasFreshXrayOnlineSample(now, graceMs int64) bool {
	return p.localXraySampleAt > 0 && graceMs > 0 && now-p.localXraySampleAt < graceMs
}

// LocalOnlineSnapshot reports the full window when Xray is fresh. Otherwise
// only independently observed sidecar inbounds can be attributed.
func (p *Process) LocalOnlineSnapshot(now, graceMs int64) (emails, tags []string) {
	p.onlineMu.RLock()
	defer p.onlineMu.RUnlock()
	if p.hasFreshXrayOnlineSample(now, graceMs) {
		return liveOnlineKeys(p.onlineClients, p.localLastOnline, p.localOnlineMinAt, now, graceMs),
			liveOnlineKeys(p.localActiveInbounds, p.localInboundLastActive, p.localInboundMinAt, now, graceMs)
	}
	tags = recentOnlineObservations(p.localSidecarInboundLastActive, now, graceMs)
	if len(tags) == 0 {
		return nil, nil
	}
	emails = recentOnlineObservations(p.localSidecarLastOnline, now, graceMs)
	return emails, append(tags, PartialInboundActivityTag)
}

// XrayOnlineSample carries traffic and connection observations with original Unix ms timestamps.
type XrayOnlineSample struct {
	TrafficEmails      []string
	TrafficInboundTags []string
	TrafficAt          int64
	HasTrafficCoverage bool
	ConnectionEmails   []string
	ConnectionAt       int64
	HasConnections     bool
}

// RecordXrayOnlineSample records a successful poll, including an idle one.
func (p *Process) RecordXrayOnlineSample(activeEmails, activeInboundTags []string, now, graceMs int64) {
	p.RecordXrayOnlineObservations(XrayOnlineSample{
		TrafficEmails:      activeEmails,
		TrafficInboundTags: activeInboundTags,
		TrafficAt:          now,
		HasTrafficCoverage: true,
	}, now, graceMs)
}

// RecordXrayOnlineObservations records timestamped Xray observations and prunes against now.
func (p *Process) RecordXrayOnlineObservations(sample XrayOnlineSample, now, graceMs int64) {
	if p == nil || now <= 0 || graceMs <= 0 {
		return
	}
	p.onlineMu.Lock()
	defer p.onlineMu.Unlock()

	trafficValid := sample.HasTrafficCoverage && sample.TrafficAt > 0 && sample.TrafficAt <= now && now-sample.TrafficAt < graceMs
	connValid := sample.HasConnections && sample.ConnectionAt > 0 && sample.ConnectionAt <= now && now-sample.ConnectionAt < graceMs
	if !trafficValid && !connValid && len(p.localLastOnline) == 0 && len(p.localInboundLastActive) == 0 {
		return
	}

	if trafficValid {
		coverageAt := sample.TrafficAt
		if connValid && sample.ConnectionAt < coverageAt {
			coverageAt = sample.ConnectionAt
		}
		if coverageAt > p.localXraySampleAt {
			p.localXraySampleAt = coverageAt
		}
		recordOnlineObservations(&p.localLastOnline, sample.TrafficEmails, sample.TrafficAt, now, graceMs)
		recordOnlineObservations(&p.localInboundLastActive, sample.TrafficInboundTags, sample.TrafficAt, now, graceMs)
	}
	if connValid {
		recordOnlineObservations(&p.localLastOnline, sample.ConnectionEmails, sample.ConnectionAt, now, graceMs)
	}
	pruneOnlineObservations(p.localLastOnline, now, graceMs)
	pruneOnlineObservations(p.localInboundLastActive, now, graceMs)
	p.rebuildLocalOnlineLocked()
}

// RefreshLocalOnline merges sidecar activity or prunes old observations without
// marking the local Xray core as polled.
func (p *Process) RefreshLocalOnline(activeEmails, activeInboundTags []string, now, graceMs int64) {
	p.onlineMu.Lock()
	defer p.onlineMu.Unlock()
	recordOnlineObservations(&p.localSidecarLastOnline, activeEmails, now, now, graceMs)
	pruneOnlineObservations(p.localSidecarLastOnline, now, graceMs)
	recordOnlineObservations(&p.localSidecarInboundLastActive, activeInboundTags, now, now, graceMs)
	pruneOnlineObservations(p.localSidecarInboundLastActive, now, graceMs)
	recordOnlineObservations(&p.localLastOnline, activeEmails, now, now, graceMs)
	pruneOnlineObservations(p.localLastOnline, now, graceMs)
	recordOnlineObservations(&p.localInboundLastActive, activeInboundTags, now, now, graceMs)
	pruneOnlineObservations(p.localInboundLastActive, now, graceMs)
	p.rebuildLocalOnlineLocked()
}

func (p *Process) rebuildLocalOnlineLocked() {
	p.onlineClients, p.localOnlineMinAt = snapshotOnlineKeys(p.localLastOnline)
	p.localActiveInbounds, p.localInboundMinAt = snapshotOnlineKeys(p.localInboundLastActive)
}

func snapshotOnlineKeys(last map[string]int64) ([]string, int64) {
	if len(last) == 0 {
		return []string{}, 0
	}
	keys := make([]string, 0, len(last))
	var minAt int64
	first := true
	for value, ts := range last {
		keys = append(keys, value)
		if first || ts < minAt {
			minAt = ts
			first = false
		}
	}
	return keys, minAt
}

func liveOnlineKeys(cached []string, last map[string]int64, minAt, now, graceMs int64) []string {
	if len(cached) == 0 {
		return []string{}
	}
	if graceMs > 0 && now-minAt < graceMs {
		return slices.Clone(cached)
	}
	return recentOnlineObservations(last, now, graceMs)
}

func recordOnlineObservations(last *map[string]int64, active []string, observedAt, now, graceMs int64) {
	if len(active) == 0 || graceMs <= 0 || observedAt > now || now-observedAt >= graceMs {
		return
	}
	if *last == nil {
		*last = make(map[string]int64, len(active))
	}
	for _, value := range active {
		if value == "" || value == PartialInboundActivityTag {
			continue
		}
		if prev, ok := (*last)[value]; !ok || observedAt > prev {
			(*last)[value] = observedAt
		}
	}
}

func pruneOnlineObservations(last map[string]int64, now, graceMs int64) {
	maps.DeleteFunc(last, func(_ string, ts int64) bool { return now-ts >= graceMs })
}

func recentOnlineObservations(last map[string]int64, now, graceMs int64) []string {
	recent := make([]string, 0, len(last))
	for value, ts := range last {
		if now-ts < graceMs {
			recent = append(recent, value)
		}
	}
	return recent
}

// SetNodeOnlineTree records the GUID-keyed online subtree one direct remote
// node reported (its own clients under its panelGuid plus every descendant
// under theirs). Replaces any previous entry for that node — NodeTrafficSyncJob
// always sends the full subtree per tick.
func (p *Process) SetNodeOnlineTree(nodeID int, tree map[string][]string) {
	p.onlineMu.Lock()
	defer p.onlineMu.Unlock()
	p.setNodeOnlineTree(nodeID, tree)
}

func (p *Process) setNodeOnlineTree(nodeID int, tree map[string][]string) {
	if len(tree) == 0 {
		delete(p.nodeOnlineTrees, nodeID)
		return
	}
	if p.nodeOnlineTrees == nil {
		p.nodeOnlineTrees = map[int]map[string][]string{}
	}
	p.nodeOnlineTrees[nodeID] = tree
}

// SetNodeActiveInboundTree records the GUID-keyed active-inbound subtree one
// direct remote node reported. Replaces any previous entry for that node.
func (p *Process) SetNodeActiveInboundTree(nodeID int, tree map[string][]string) {
	p.onlineMu.Lock()
	defer p.onlineMu.Unlock()
	p.setNodeActiveInboundTree(nodeID, tree)
}

func (p *Process) setNodeActiveInboundTree(nodeID int, tree map[string][]string) {
	if len(tree) == 0 {
		delete(p.nodeActiveInboundTrees, nodeID)
		return
	}
	if p.nodeActiveInboundTrees == nil {
		p.nodeActiveInboundTrees = map[int]map[string][]string{}
	}
	p.nodeActiveInboundTrees[nodeID] = tree
}

// SetNodeOnlineTotal records how many clients a direct node reported online on its own
// core, replacing the previous tick's number.
func (p *Process) SetNodeOnlineTotal(nodeID, total int) {
	p.onlineMu.Lock()
	defer p.onlineMu.Unlock()
	p.setNodeOnlineTotal(nodeID, total)
	if sample, ok := p.nodeOnlineSamples[nodeID]; ok && !sample.ownAt.IsZero() {
		sample.ownAt = time.Time{}
		p.nodeOnlineSamples[nodeID] = sample
	}
}

func (p *Process) setNodeOnlineTotal(nodeID, total int) {
	if total <= 0 {
		delete(p.nodeOnlineTotals, nodeID)
		return
	}
	if p.nodeOnlineTotals == nil {
		p.nodeOnlineTotals = map[int]int{}
	}
	p.nodeOnlineTotals[nodeID] = total
}

// GetNodeOnlineTotals returns a copy of the per-node totals SetNodeOnlineTotal recorded.
func (p *Process) GetNodeOnlineTotals() map[int]int {
	p.onlineMu.RLock()
	defer p.onlineMu.RUnlock()
	out := make(map[int]int, len(p.nodeOnlineTotals))
	now := time.Now()
	for nodeID, total := range p.nodeOnlineTotals {
		ownAt := p.nodeOnlineSamples[nodeID].ownAt
		if p.nodeLiveAt(nodeID, now) && (ownAt.IsZero() || now.Sub(ownAt) < nodeOnlineFreshFor) {
			out[nodeID] = total
		}
	}
	return out
}

// ClearNodeOnlineClients drops a direct node's whole subtree contribution.
// Called when a probe fails so a downed node — and everything behind it — doesn't
// keep its clients listed as "online" until the next successful probe.
func (p *Process) ClearNodeOnlineClients(nodeID int) {
	p.onlineMu.Lock()
	defer p.onlineMu.Unlock()
	p.clearNodeOnlineClients(nodeID)
}

func (p *Process) clearNodeOnlineClients(nodeID int) {
	delete(p.nodeOnlineTrees, nodeID)
	delete(p.nodeActiveInboundTrees, nodeID)
	delete(p.nodeOnlineTotals, nodeID)
}

func (p *Process) InvalidateNodeOnlinePolls(nodeID int) {
	p.onlineMu.Lock()
	defer p.onlineMu.Unlock()
	p.clearNodeOnlineClients(nodeID)
	delete(p.nodeOnlineSamples, nodeID)
	delete(p.nodeOnlineGenerations, nodeID)
	delete(p.nodePresenceGenerations, nodeID)
	delete(p.nodePresenceCapable, nodeID)
}

// RetainNodeOnlineClients drops the subtree of every direct node keep rejects: nodes
// the master stopped syncing without a failed probe (disabled, offline, deleted).
func (p *Process) RetainNodeOnlineClients(keep func(nodeID int) bool) {
	p.onlineMu.Lock()
	defer p.onlineMu.Unlock()
	for nodeID := range p.nodeOnlineTrees {
		if !keep(nodeID) {
			delete(p.nodeOnlineTrees, nodeID)
		}
	}
	for nodeID := range p.nodeActiveInboundTrees {
		if !keep(nodeID) {
			delete(p.nodeActiveInboundTrees, nodeID)
		}
	}
	for nodeID := range p.nodeOnlineTotals {
		if !keep(nodeID) {
			delete(p.nodeOnlineTotals, nodeID)
		}
	}
	for id := range p.nodeOnlineGenerations {
		if !keep(id) {
			delete(p.nodeOnlineGenerations, id)
			delete(p.nodeOnlineSamples, id)
		}
	}
	for id := range p.nodePresenceGenerations {
		if !keep(id) {
			delete(p.nodePresenceGenerations, id)
			delete(p.nodePresenceCapable, id)
			delete(p.nodeOnlineSamples, id)
		}
	}
	now := time.Now()
	for id, sample := range p.nodeOnlineSamples {
		if now.Sub(sample.liveAt) >= nodeOnlineFreshFor {
			p.clearNodeOnlineClients(id)
		}
	}
}

// GetUptime returns the uptime of the Xray process in seconds.
func (p *Process) GetUptime() uint64 {
	return uint64(time.Since(p.startTime).Seconds())
}

// refreshAPIPort updates the API port from the inbound configs.
func (p *process) refreshAPIPort() {
	p.mu.Lock()
	p.apiPort = configAPIPort(p.config)
	p.mu.Unlock()
}

func configAPIPort(config *Config) int {
	if config != nil {
		for _, inbound := range config.InboundConfigs {
			if inbound.Tag == "api" {
				return inbound.Port
			}
		}
	}
	return 0
}

// xrayCheckTimeout bounds `run -test`, which loads the config and its geo files but opens
// no listeners, so it can run while the live core holds the ports.
const xrayCheckTimeout = 30 * time.Second

// CheckConfig runs the core at binaryPath in test mode against cfg. Updates call it first,
// so a core that rejects cfg never replaces the running one.
func CheckConfig(binaryPath string, cfg *Config) error {
	return checkConfig(context.Background(), binaryPath, cfg, true)
}

// CheckConfigContext runs CheckConfig bounded by both ctx and xrayCheckTimeout.
func CheckConfigContext(ctx context.Context, binaryPath string, cfg *Config) error {
	return checkConfig(ctx, binaryPath, cfg, true)
}

// PreflightConfig runs the installed core's config test without retaining
// process diagnostics, which can include configuration or credential details.
func PreflightConfig(cfg *Config) error {
	return preflightConfig(GetBinaryPath(), cfg, xrayCheckTimeout)
}

// preflightConfig bounds the shared engine and classifies its failure: the status page
// names how the test ended, and the cause stays reachable through Unwrap.
func preflightConfig(binaryPath string, cfg *Config, timeout time.Duration) error {
	if _, _, err := ResolveExecutablePath(binaryPath); err != nil {
		return &ConfigTestFailure{Category: ConfigTestExecutable, err: err}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := checkConfig(ctx, binaryPath, cfg, false)
	if err == nil {
		return nil
	}
	return &ConfigTestFailure{Category: categorizeConfigTest(err), err: err}
}

func checkConfig(parent context.Context, binaryPath string, cfg *Config, diagnostics bool) error {
	if parent == nil {
		parent = context.Background()
	}
	if err := parent.Err(); err != nil {
		return err
	}
	// The test run builds every outbound. A kernel-TUN WireGuard one would add a second wg
	// device and IPv6 policy rules to the host, and the run exits without removing the rules.
	checked := *cfg
	checked.OutboundConfigs, _ = ForceUserspaceWireGuardTun(cfg.OutboundConfigs)
	data, err := json.Marshal(&checked)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, xrayCheckTimeout)
	defer cancel()
	formatCheckErr := func(err error, out []byte) error {
		trimmed := bytes.TrimSpace(out)
		if ctxErr := ctx.Err(); ctxErr != nil {
			if !diagnostics || len(trimmed) == 0 {
				return ctxErr
			}
			return fmt.Errorf("%w: %s", ctxErr, trimmed)
		}
		if !diagnostics {
			return err
		}
		return fmt.Errorf("%w: %s", err, trimmed)
	}
	if cfg.OpenVPN != nil {
		cmd := exec.CommandContext(ctx, binaryPath, "run", "-test", "-c", "stdin:")
		cmd.Stdin = bytes.NewReader(data)
		if !diagnostics {
			if err := cmd.Run(); err != nil {
				return formatCheckErr(err, nil)
			}
			return nil
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			return formatCheckErr(err, cfg.OpenVPN.SanitizeOutput(out))
		}
		return nil
	}
	// CreateTemp creates the file as 0600; the config holds client credentials.
	file, err := os.CreateTemp(filepath.Dir(binaryPath), ".config-check-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, binaryPath, "run", "-test", "-c", file.Name())
	if !diagnostics {
		if err := cmd.Run(); err != nil {
			return formatCheckErr(err, nil)
		}
		return nil
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return formatCheckErr(err, out)
	}
	return nil
}

// ExecutableSnapshot records stat metadata for one regular candidate executable.
type ExecutableSnapshot struct {
	Path string
	info os.FileInfo
}

// SameExecutableFileInfo reports whether two stat results describe the same unchanged file.
func SameExecutableFileInfo(a, b os.FileInfo) bool {
	return a != nil && b != nil &&
		os.SameFile(a, b) &&
		a.Mode() == b.Mode() &&
		a.Size() == b.Size() &&
		a.ModTime().Equal(b.ModTime())
}

// ResolveExecutablePath locates a regular executable, trying a .exe suffix on Windows.
func ResolveExecutablePath(binaryPath string) (string, os.FileInfo, error) {
	if binaryPath == "" {
		return "", nil, os.ErrNotExist
	}
	info, err := os.Stat(binaryPath)
	if err != nil && os.IsNotExist(err) && runtime.GOOS == "windows" && !strings.EqualFold(filepath.Ext(binaryPath), ".exe") {
		alt := binaryPath + ".exe"
		if altInfo, altErr := os.Stat(alt); altErr == nil {
			binaryPath, info, err = alt, altInfo, nil
		}
	}
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() {
		return "", nil, ErrExecutableNotRegular
	}
	return binaryPath, info, nil
}

// SnapshotExecutable captures stat metadata for binaryPath as a regular file.
func SnapshotExecutable(binaryPath string) (ExecutableSnapshot, error) {
	resolved, info, err := ResolveExecutablePath(binaryPath)
	if err != nil {
		return ExecutableSnapshot{}, err
	}
	return ExecutableSnapshot{Path: resolved, info: info}, nil
}

// MatchesCurrent reports whether the snapshotted path still points to the same regular file.
func (s ExecutableSnapshot) MatchesCurrent() bool {
	if s.Path == "" || s.info == nil {
		return false
	}
	resolved, cur, err := ResolveExecutablePath(s.Path)
	return err == nil && resolved == s.Path && SameExecutableFileInfo(s.info, cur)
}

func parseVersionOutput(data []byte) (string, error) {
	firstLine, _, _ := bytes.Cut(bytes.TrimSpace(data), []byte("\n"))
	fields := bytes.Fields(firstLine)
	if len(fields) < 2 || !bytes.EqualFold(fields[0], []byte("Xray")) {
		return "", ErrUnrecognizedVersionOutput
	}
	return string(fields[1]), nil
}

// ProbeVersion runs binaryPath -version under xrayVersionTimeout and verifies that the
// executable's stat identity did not change across the probe.
func ProbeVersion(ctx context.Context, binaryPath string) (string, ExecutableSnapshot, error) {
	resolved, before, err := ResolveExecutablePath(binaryPath)
	if err != nil {
		return "", ExecutableSnapshot{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, xrayVersionTimeout)
	defer cancel()
	data, err := exec.CommandContext(probeCtx, resolved, "-version").Output()
	if err != nil {
		if probeCtx.Err() != nil {
			return "", ExecutableSnapshot{}, probeCtx.Err()
		}
		return "", ExecutableSnapshot{}, err
	}
	version, err := parseVersionOutput(data)
	if err != nil {
		return "", ExecutableSnapshot{}, err
	}
	resolvedAfter, after, err := ResolveExecutablePath(binaryPath)
	if err != nil || resolvedAfter != resolved || !SameExecutableFileInfo(before, after) {
		return "", ExecutableSnapshot{}, ErrExecutableChanged
	}
	return version, ExecutableSnapshot{Path: resolved, info: after}, nil
}

// refreshVersion updates the version string by running the Xray binary with -version.
func (p *process) refreshVersion() {
	version := "Unknown"
	if probed, _, err := ProbeVersion(context.Background(), GetBinaryPath()); err == nil && probed != "" {
		version = probed
	}
	p.mu.Lock()
	p.version = version
	p.mu.Unlock()
}

// Start launches the Xray process with the current configuration.
func (p *process) Start() error {
	return p.StartFenced(nil)
}

// StartFenced lets recovery authorize config publication and OS process launch
// together. Preparation and the subsequent version probe stay outside the fence.
func (p *process) StartFenced(fence func(launch func() error) error) (err error) {
	if p.IsRunning() {
		return errors.New("xray is already running")
	}
	p.mu.Lock()
	p.execIdentity = ""
	p.execIdentityChecked = false
	p.liveAuthorization = nil
	p.authorizationGrants = 0
	p.authorizationLimit = 0
	p.authorizationUnknown = false
	p.mu.Unlock()

	defer func() {
		if err != nil {
			logger.Error("Failure in running xray-core process: ", err)
			p.setExitErr(err)
		}
	}()

	p.mu.RLock()
	cfg := p.config
	customConfigPath := p.configPath
	p.mu.RUnlock()

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return common.NewErrorf("Failed to generate XRAY configuration files: %v", err)
	}

	err = os.MkdirAll(config.GetLogFolder(), 0o770)
	if err != nil {
		logger.Warningf("Failed to create log folder: %s", err)
	}

	configPath := GetConfigPath()
	if customConfigPath != "" {
		configPath = customConfigPath
	}
	launch := func() error {
		argument := configPath
		snapshot := data
		if cfg != nil && cfg.OpenVPN != nil {
			var err error
			snapshot, err = json.MarshalIndent(cfg.Redacted(), "", "  ")
			if err != nil {
				return err
			}
			argument = "stdin:"
		}
		if cfg == nil || cfg.OpenVPN == nil || p.managed {
			if err := writeFileAtomic(configPath, snapshot, 0o600); err != nil {
				return common.NewErrorf("Failed to write configuration file: %v", err)
			}
		}
		cmd := exec.CommandContext(context.Background(), GetBinaryPath(), "-c", argument)
		if argument == "stdin:" {
			cmd.Stdin = bytes.NewReader(data)
		}
		cmd.Stdout = p.logWriter
		cmd.Stderr = p.logWriter
		return p.startCommand(cmd)
	}
	if fence == nil {
		err = launch()
	} else {
		err = fence(launch)
	}
	if err != nil {
		return err
	}

	p.refreshVersion()
	p.refreshAPIPort()

	return nil
}

// writeFileAtomic writes data to path via a same-directory temp file that is
// permissioned, synced, and renamed into place, so a crash can never leave a
// partial config; the config holds credentials, hence the 0600 perm. After the
// rename the parent directory is fsynced to persist the directory entry. That
// final step is skipped on Windows, where directory fsync is unsupported and
// os.Rename already uses replace-existing semantics.
func writeFileAtomic(path string, data []byte, perm os.FileMode) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		if err != nil {
			_ = os.Remove(tmpPath)
		}
	}()
	if err = tmp.Chmod(perm); err != nil {
		return err
	}
	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = renameFile(tmpPath, path); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	dirHandle, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = dirHandle.Sync()
	_ = dirHandle.Close()
	return err
}

var renameFile = os.Rename

func (p *process) startCommand(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}

	attachChildLifetime(cmd)
	done := make(chan struct{})
	p.mu.Lock()
	p.cmd = cmd
	p.done = done
	p.pid = cmd.Process.Pid
	p.execIdentity = ""
	p.execIdentityChecked = false
	p.processState = nil
	p.exitErr = nil
	p.intentionalStop.Store(false)
	p.mu.Unlock()

	go p.waitForCommand(cmd, done)
	return nil
}

func (p *process) setExitErr(err error) {
	p.mu.Lock()
	p.exitErr = err
	p.mu.Unlock()
}

func (p *process) waitForCommand(cmd *exec.Cmd, done chan struct{}) {
	defer func() {
		p.Retire()
		close(done)
	}()

	err := cmd.Wait()
	p.mu.Lock()
	p.processState = cmd.ProcessState
	p.mu.Unlock()
	p.logWriter.Flush()
	if p.intentionalStop.Load() {
		return
	}
	if p.managed {
		LifecycleEvent{
			Event: "unexpected_exit", Origin: "child", Reason: "process_exit",
			OldPID: cmd.Process.Pid, Duration: time.Since(p.startTime),
			HotApply: "not_attempted", Exit: cmd.ProcessState,
		}.Log(true)
	}
	if err == nil {
		return
	}

	// On Windows, killing the process results in "exit status 1" which isn't an error for us.
	if runtime.GOOS == "windows" {
		errStr := strings.ToLower(err.Error())
		if strings.Contains(errStr, "exit status 1") {
			p.setExitErr(err)
			return
		}
	}

	logger.Error("Failure in running xray-core:", err)
	p.setExitErr(err)
	if OnCrash != nil {
		OnCrash(err)
	}
}

// Stop terminates the running Xray process.
func (p *process) Stop() error {
	if !p.IsRunning() {
		p.Retire()
		return ErrXrayNotRunning
	}
	p.intentionalStop.Store(true)

	// Snapshot cmd once, then run the blocking Signal/Kill/Wait on the local copy
	// without holding the lock.
	p.mu.RLock()
	cmd := p.cmd
	p.mu.RUnlock()
	if cmd == nil || cmd.Process == nil {
		p.Retire()
		return ErrXrayNotRunning
	}

	// Remove temporary config file used for test runs so main config is never touched
	if p.configPath != "" {
		if p.configPath != GetConfigPath() {
			// Check if file exists before removing
			if _, err := os.Stat(p.configPath); err == nil {
				_ = os.Remove(p.configPath)
			}
		}
	}

	if runtime.GOOS == "windows" {
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return err
		}
		err := p.waitForExit(xrayForceStopTimeout)
		if err == nil {
			p.Retire()
		}
		return err
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		if errors.Is(err, os.ErrProcessDone) {
			err = p.waitForExit(xrayForceStopTimeout)
			if err == nil {
				p.Retire()
			}
			return err
		}
		return err
	}

	if err := p.waitForExit(xrayGracefulStopTimeout); err == nil {
		p.Retire()
		return nil
	}

	logger.Warning("xray-core did not stop after SIGTERM, killing process")
	if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	err := p.waitForExit(xrayForceStopTimeout)
	if err == nil {
		p.Retire()
	}
	return err
}

func (p *process) waitForExit(timeout time.Duration) error {
	p.mu.RLock()
	done := p.done
	p.mu.RUnlock()
	if done == nil {
		return nil
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-done:
		return nil
	case <-timer.C:
		return common.NewErrorf("timed out waiting for xray-core process to stop after %s", timeout)
	}
}

const (
	crashReportPrefix = "core_crash_"
	crashReportSuffix = ".log"
	maxCrashReports   = 10
)

// writeCrashReport persists a captured xray crash to the log folder; CreateTemp's
// random suffix keeps restart-loop bursts within one second from overwriting each other.
func writeCrashReport(m []byte) error {
	dir := config.GetLogFolder()
	if err := os.MkdirAll(dir, 0o770); err != nil {
		return err
	}
	pruneOldCrashReports(dir, maxCrashReports-1)
	pattern := crashReportPrefix + time.Now().Format("20060102_150405") + "_*" + crashReportSuffix
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return err
	}
	_, err = f.Write(m)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), 0o640)
	}
	return err
}

func pruneOldCrashReports(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var reports []string
	for _, e := range entries {
		n := e.Name()
		if !e.IsDir() && strings.HasPrefix(n, crashReportPrefix) && strings.HasSuffix(n, crashReportSuffix) {
			reports = append(reports, n)
		}
	}
	if len(reports) <= keep {
		return
	}
	sort.Strings(reports)
	for _, old := range reports[:len(reports)-keep] {
		_ = os.Remove(filepath.Join(dir, old))
	}
}
