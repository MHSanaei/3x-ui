package virtualtunnel

import (
	"errors"
	"os"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/externalapp"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
)

// manager supervises every tunnel daemon; logs live under bin/virtual-tunnels.
var manager = externalapp.NewManager("virtual-tunnels")

// Supported reports whether protocol has an adapter.
func Supported(protocol string) bool {
	for _, item := range Protocols {
		if item == protocol {
			return true
		}
	}
	return false
}

func quoteArg(arg string) string {
	if arg == "" {
		return `""`
	}
	if !strings.ContainsAny(arg, " \t\n\"'\\") {
		return arg
	}
	replacer := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return `"` + replacer.Replace(arg) + `"`
}

func joinArgs(args []string) string {
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, quoteArg(arg))
	}
	return strings.Join(quoted, " ")
}

// Start prepares config files and launches the daemon.
func Start(t *model.VirtualTunnel) error {
	spec, err := Prepare(t)
	if err != nil {
		return err
	}
	return manager.Start(&model.ExternalApp{
		Id:      t.Id,
		Name:    t.Name,
		Command: spec.Command,
		Args:    joinArgs(spec.Args),
		WorkDir: spec.WorkDir,
		Env:     strings.Join(spec.Env, "\n"),
	})
}

// Stop terminates the daemon.
func Stop(id int) error { return manager.Stop(id) }

// Restart stops then starts the daemon.
func Restart(t *model.VirtualTunnel) error {
	if err := manager.Stop(t.Id); err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	for manager.Status(t.Id).Running && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if manager.Status(t.Id).Running {
		return errors.New("tunnel did not stop in time")
	}
	return Start(t)
}

// Status returns the live process state.
func Status(id int) externalapp.Status { return manager.Status(id) }

// Logs returns the tunnel's recent output.
func Logs(id int) string { return manager.Logs(id) }

// List returns every tunnel.
func List() ([]model.VirtualTunnel, error) {
	tunnels := []model.VirtualTunnel{}
	err := database.GetDB().Order("id").Find(&tunnels).Error
	return tunnels, err
}

// Get loads one tunnel.
func Get(id int) (*model.VirtualTunnel, error) {
	tunnel := &model.VirtualTunnel{}
	if err := database.GetDB().First(tunnel, id).Error; err != nil {
		return nil, err
	}
	return tunnel, nil
}

func uniqueName(name string, exceptID int) error {
	var count int64
	q := database.GetDB().Model(&model.VirtualTunnel{}).Where("name = ?", name)
	if exceptID > 0 {
		q = q.Where("id <> ?", exceptID)
	}
	if err := q.Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return errors.New("a tunnel with this name already exists")
	}
	return nil
}

func normalize(t *model.VirtualTunnel) error {
	t.Name = strings.TrimSpace(t.Name)
	if t.Name == "" {
		return errors.New("name can not be empty")
	}
	if !Supported(t.Protocol) {
		return errors.New("unsupported tunnel protocol")
	}
	return nil
}

// Create validates the settings by generating its files once, then stores the row.
func Create(t *model.VirtualTunnel) error {
	if err := normalize(t); err != nil {
		return err
	}
	if err := uniqueName(t.Name, 0); err != nil {
		return err
	}
	if err := database.GetDB().Create(t).Error; err != nil {
		return err
	}
	if _, err := Prepare(t); err != nil {
		_ = database.GetDB().Delete(&model.VirtualTunnel{}, t.Id).Error
		_ = os.RemoveAll(tunnelDir(t.Id))
		return err
	}
	return nil
}

// Update regenerates files before writing, so a bad setting never replaces a good row.
func Update(t *model.VirtualTunnel) error {
	if err := normalize(t); err != nil {
		return err
	}
	if err := uniqueName(t.Name, t.Id); err != nil {
		return err
	}
	previous, err := Get(t.Id)
	if err != nil {
		return err
	}
	// A protocol switch must not leave the old daemon's keys and configs behind.
	if previous.Protocol != t.Protocol {
		if err := os.RemoveAll(tunnelDir(t.Id)); err != nil {
			return err
		}
	}
	if _, err := Prepare(t); err != nil {
		return err
	}
	return database.GetDB().Model(&model.VirtualTunnel{}).Where("id = ?", t.Id).Updates(map[string]any{
		"name":       t.Name,
		"protocol":   t.Protocol,
		"config":     t.Config,
		"auto_start": t.AutoStart,
	}).Error
}

// Delete stops the daemon, removes the row and wipes its keys and configs.
func Delete(id int) error {
	_ = manager.Stop(id)
	deadline := time.Now().Add(5 * time.Second)
	for manager.Status(id).Running && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if err := database.GetDB().Delete(&model.VirtualTunnel{}, id).Error; err != nil {
		return err
	}
	return os.RemoveAll(tunnelDir(id))
}

// StartAutoStart launches every tunnel flagged for boot.
func StartAutoStart() {
	if database.GetDB() == nil {
		return
	}
	tunnels := []model.VirtualTunnel{}
	if err := database.GetDB().Where("auto_start = ?", true).Find(&tunnels).Error; err != nil {
		logger.Warning("virtual tunnels autostart:", err)
		return
	}
	for i := range tunnels {
		if err := Start(&tunnels[i]); err != nil {
			logger.Warningf("virtual tunnel %q autostart: %v", tunnels[i].Name, err)
		}
	}
}

// StopAll terminates every tunnel when the panel shuts down.
func StopAll() { manager.StopAll() }
