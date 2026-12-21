// Package externalapp supervises user-managed processes started from the panel.
package externalapp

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
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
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

// Manager owns the processes of one feature area (external apps or tunnels).
type Manager struct {
	mu        sync.Mutex
	instances map[int]*instance
	namespace string
}

// NewManager returns an isolated supervisor whose logs live under its own folder.
func NewManager(namespace string) *Manager {
	return &Manager{instances: map[int]*instance{}, namespace: namespace}
}

var defaultManager = NewManager("external-apps")

// Default returns the process-wide manager.
func Default() *Manager { return defaultManager }

func (m *Manager) logPath(id int) string {
	namespace := m.namespace
	if namespace == "" {
		namespace = "external-apps"
	}
	return filepath.Join(config.GetBinFolderPath(), namespace, fmt.Sprintf("%d.log", id))
}

// Start launches the app unless it is already running.
func (m *Manager) Start(app *model.ExternalApp) error {
	if app == nil {
		return errors.New("external app is nil")
	}
	command := strings.TrimSpace(app.Command)
	if command == "" {
		return errors.New("command is empty")
	}
	args, err := Tokenize(app.Args)
	if err != nil {
		return err
	}

	m.mu.Lock()
	inst := m.instances[app.Id]
	if inst != nil && inst.running {
		m.mu.Unlock()
		return errors.New("external app is already running")
	}
	if inst == nil {
		inst = &instance{log: &ringBuffer{}}
		m.instances[app.Id] = inst
	}
	cmd := exec.Command(command, args...)
	if dir := strings.TrimSpace(app.WorkDir); dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), ParseEnv(app.Env)...)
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

// Stop terminates the app's process tree and returns at once.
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

// Status reports one app.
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

// StartAutoStart launches every app flagged for boot.
func (m *Manager) StartAutoStart() {
	if database.GetDB() == nil {
		return
	}
	apps := []model.ExternalApp{}
	if err := database.GetDB().Where("auto_start = ?", true).Find(&apps).Error; err != nil {
		logger.Warning("external apps autostart:", err)
		return
	}
	for i := range apps {
		if err := m.Start(&apps[i]); err != nil {
			logger.Warningf("external app %q autostart: %v", apps[i].Name, err)
		}
	}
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

// ParseEnv turns KEY=value lines into process environment entries.
func ParseEnv(raw string) []string {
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

// Tokenize splits an argument string, honouring single and double quotes
// and backslash escapes.
func Tokenize(raw string) ([]string, error) {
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

// List returns every configured app.
func List() ([]model.ExternalApp, error) {
	apps := []model.ExternalApp{}
	err := database.GetDB().Order("id").Find(&apps).Error
	return apps, err
}

// Get loads one app by id.
func Get(id int) (*model.ExternalApp, error) {
	app := &model.ExternalApp{}
	if err := database.GetDB().First(app, id).Error; err != nil {
		return nil, err
	}
	return app, nil
}

func normalize(app *model.ExternalApp) error {
	app.Name = strings.TrimSpace(app.Name)
	app.Command = strings.TrimSpace(app.Command)
	if app.Name == "" {
		return errors.New("name can not be empty")
	}
	if app.Command == "" {
		return errors.New("command can not be empty")
	}
	if _, err := Tokenize(app.Args); err != nil {
		return err
	}
	return nil
}

func uniqueName(name string, exceptID int) error {
	var count int64
	q := database.GetDB().Model(&model.ExternalApp{}).Where("name = ?", name)
	if exceptID > 0 {
		q = q.Where("id <> ?", exceptID)
	}
	if err := q.Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return errors.New("an app with this name already exists")
	}
	return nil
}

// Create stores a new app after validating its fields.
func Create(app *model.ExternalApp) error {
	if err := normalize(app); err != nil {
		return err
	}
	if err := uniqueName(app.Name, 0); err != nil {
		return err
	}
	return database.GetDB().Create(app).Error
}

// Update rewrites a stored app; a running one keeps the old process until restarted.
func Update(app *model.ExternalApp) error {
	if err := normalize(app); err != nil {
		return err
	}
	if err := uniqueName(app.Name, app.Id); err != nil {
		return err
	}
	return database.GetDB().Model(&model.ExternalApp{}).Where("id = ?", app.Id).Updates(map[string]any{
		"name":       app.Name,
		"command":    app.Command,
		"args":       app.Args,
		"work_dir":   app.WorkDir,
		"env":        app.Env,
		"auto_start": app.AutoStart,
	}).Error
}

// Delete stops the process, then removes the row.
func Delete(id int) error {
	_ = Default().Stop(id)
	return database.GetDB().Delete(&model.ExternalApp{}, id).Error
}

// Restart stops the app, waits briefly for exit, then starts it again.
func (m *Manager) Restart(app *model.ExternalApp) error {
	if err := m.Stop(app.Id); err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	for m.Status(app.Id).Running && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if m.Status(app.Id).Running {
		return errors.New("process did not stop in time")
	}
	return m.Start(app)
}
