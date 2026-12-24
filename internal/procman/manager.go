// Package procman supervises the local VPN daemon processes started by virtual tunnel inbounds.
package procman

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
)

const logLimit = 64 << 10

// Status is the live view of one supervised process.
type Status struct {
	Id        int    `json:"id"`
	Running   bool   `json:"running"`
	Pid       int    `json:"pid"`
	StartedAt int64  `json:"startedAt"`
	ExitCode  int    `json:"exitCode"`
	Error     string `json:"error"`
}

// Spec is the command and environment needed to launch one supervised process.
type Spec struct {
	Id      int
	Name    string
	Command string
	Args    string
	WorkDir string
	Env     string
}

type ringBuffer struct {
	mu   sync.Mutex
	data []byte
}

func (r *ringBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.data = append(r.data, p...)
	if len(r.data) > logLimit {
		r.data = append([]byte(nil), r.data[len(r.data)-logLimit:]...)
	}
	return len(p), nil
}

func (r *ringBuffer) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.data)
}

type instance struct {
	cmd       *exec.Cmd
	logFile   *os.File
	log       *ringBuffer
	startedAt time.Time
	running   bool
	exitCode  int
	errText   string
}

// Manager owns the processes of one feature area.
type Manager struct {
	mu        sync.Mutex
	instances map[int]*instance
	namespace string
}

// NewManager returns an isolated supervisor whose logs live under its own folder.
func NewManager(namespace string) *Manager {
	return &Manager{instances: map[int]*instance{}, namespace: namespace}
}

func (m *Manager) logPath(id int) string {
	namespace := m.namespace
	if namespace == "" {
		namespace = "virtual-tunnels"
	}
	return filepath.Join(config.GetBinFolderPath(), namespace, fmt.Sprintf("%d.log", id))
}

// Start launches the process unless it is already running.
func (m *Manager) Start(app *Spec) error {
	if app == nil {
		return errors.New("process is nil")
	}
	command := strings.TrimSpace(app.Command)
	if command == "" {
		return errors.New("command is empty")
	}
	args, err := parseArguments(app.Args)
	if err != nil {
		return err
	}

	m.mu.Lock()
	inst := m.instances[app.Id]
	if inst != nil && inst.running {
		m.mu.Unlock()
		return errors.New("process is already running")
	}
	if inst == nil {
		inst = &instance{log: &ringBuffer{}}
		m.instances[app.Id] = inst
	}
	cmd := exec.Command(command, args...)
	if dir := strings.TrimSpace(app.WorkDir); dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), parseEnv(app.Env)...)
	configureProcess(cmd)

	writers := []io.Writer{inst.log}
	if err := os.MkdirAll(filepath.Dir(m.logPath(app.Id)), 0o755); err == nil {
		if file, openErr := os.OpenFile(m.logPath(app.Id), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); openErr == nil {
			inst.logFile = file
			writers = append(writers, file)
		}
	}
	cmd.Stdout = io.MultiWriter(writers...)
	cmd.Stderr = cmd.Stdout
	fmt.Fprintf(inst.log, "\n[starting %s at %s]\n", command, time.Now().Format(time.RFC3339))
	if err := cmd.Start(); err != nil {
		inst.errText = err.Error()
		if inst.logFile != nil {
			_ = inst.logFile.Close()
			inst.logFile = nil
		}
		m.mu.Unlock()
		return err
	}
	inst.cmd = cmd
	inst.running = true
	inst.startedAt = time.Now()
	inst.exitCode = 0
	inst.errText = ""
	m.mu.Unlock()

	go m.wait(app.Id, cmd)
	return nil
}

func (m *Manager) wait(id int, cmd *exec.Cmd) {
	err := cmd.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	inst := m.instances[id]
	if inst == nil || inst.cmd != cmd {
		return
	}
	inst.running = false
	if cmd.ProcessState != nil {
		inst.exitCode = cmd.ProcessState.ExitCode()
	}
	if err != nil {
		inst.errText = err.Error()
	}
	if inst.logFile != nil {
		_ = inst.logFile.Close()
		inst.logFile = nil
	}
	fmt.Fprintf(inst.log, "[process exited at %s with code %d]\n", time.Now().Format(time.RFC3339), inst.exitCode)
}

// Stop terminates the process tree and returns at once.
func (m *Manager) Stop(id int) error {
	m.mu.Lock()
	inst := m.instances[id]
	if inst == nil || !inst.running || inst.cmd == nil {
		m.mu.Unlock()
		return nil
	}
	cmd := inst.cmd
	m.mu.Unlock()
	return terminate(cmd)
}

// Status reports one process.
func (m *Manager) Status(id int) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	inst := m.instances[id]
	if inst == nil {
		return Status{Id: id}
	}
	status := Status{Id: id, Running: inst.running, ExitCode: inst.exitCode, Error: inst.errText}
	if inst.running && inst.cmd != nil && inst.cmd.Process != nil {
		status.Pid = inst.cmd.Process.Pid
		status.StartedAt = inst.startedAt.Unix()
	}
	return status
}

// Logs returns the tail kept in memory, falling back to the on-disk log.
func (m *Manager) Logs(id int) string {
	m.mu.Lock()
	inst := m.instances[id]
	m.mu.Unlock()
	if inst != nil {
		if text := inst.log.String(); text != "" {
			return text
		}
	}
	data, err := os.ReadFile(m.logPath(id))
	if err != nil {
		return ""
	}
	if len(data) > logLimit {
		data = data[len(data)-logLimit:]
	}
	return string(data)
}

// StopAll terminates every process, used when the panel shuts down.
func (m *Manager) StopAll() {
	m.mu.Lock()
	ids := make([]int, 0, len(m.instances))
	for id, inst := range m.instances {
		if inst.running {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	for _, id := range ids {
		_ = m.Stop(id)
	}
}

func parseEnv(raw string) []string {
	out := []string{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
			continue
		}
		out = append(out, line)
	}
	return out
}

// Tokenize splits an argument string, honouring single and double quotes and backslash escapes.
func parseArguments(raw string) ([]string, error) {
	args := []string{}
	var current strings.Builder
	inSingle, inDouble, escaped, hasToken := false, false, false, false
	for _, r := range raw {
		if escaped {
			current.WriteRune(r)
			escaped, hasToken = false, true
			continue
		}
		switch {
		case r == '\\' && !inSingle:
			escaped = true
		case r == '\'' && !inDouble:
			inSingle = !inSingle
			hasToken = true
		case r == '"' && !inSingle:
			inDouble = !inDouble
			hasToken = true
		case (r == ' ' || r == '\t' || r == '\n') && !inSingle && !inDouble:
			if hasToken {
				args = append(args, current.String())
				current.Reset()
				hasToken = false
			}
		default:
			current.WriteRune(r)
			hasToken = true
		}
	}
	if escaped || inSingle || inDouble {
		return nil, errors.New("unterminated quote or escape in arguments")
	}
	if hasToken {
		args = append(args, current.String())
	}
	return args, nil
}
