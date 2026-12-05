package database

import (
	"sync"

	"gorm.io/gorm"
)

var (
	initHooksMu sync.Mutex
	initHooks   []func(*gorm.DB) error
)

// RegisterInitHook registers a callback run on every newly opened DB before publishing.
// Register from package init so hooks install before concurrent traffic uses the DB.
func RegisterInitHook(fn func(*gorm.DB) error) {
	if fn == nil {
		return
	}
	initHooksMu.Lock()
	initHooks = append(initHooks, fn)
	initHooksMu.Unlock()
}

func runInitHooks(d *gorm.DB) error {
	if d == nil {
		return nil
	}
	initHooksMu.Lock()
	hooks := append([]func(*gorm.DB) error(nil), initHooks...)
	initHooksMu.Unlock()
	for _, fn := range hooks {
		if err := fn(d); err != nil {
			return err
		}
	}
	return nil
}
