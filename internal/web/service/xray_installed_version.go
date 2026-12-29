package service

import (
	"context"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const (
	unknownXrayVersion       = "Unknown"
	installedCoreRetryPeriod = time.Minute
)

// installedXrayCore remembers what the core on disk answered: the status page asks every two seconds.
type installedXrayCore struct {
	mu       sync.Mutex
	snapshot xray.ExecutableSnapshot
	version  string
	retryAt  time.Time
}

var installedCore installedXrayCore

func (c *installedXrayCore) currentVersion() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	onDisk, err := xray.SnapshotExecutable(xray.GetBinaryPath())
	if err != nil {
		return unknownXrayVersion
	}
	unchanged := c.snapshot.Path == onDisk.Path && c.snapshot.MatchesCurrent()
	if unchanged && (c.version != unknownXrayVersion || time.Now().Before(c.retryAt)) {
		return c.version
	}
	version, probed, err := xray.ProbeVersion(context.Background(), onDisk.Path)
	if err != nil {
		version, probed = unknownXrayVersion, onDisk
		c.retryAt = time.Now().Add(installedCoreRetryPeriod)
	}
	c.version, c.snapshot = version, probed
	return version
}

// replace runs swap while nothing reads the version: Windows cannot replace an executable that runs.
func (c *installedXrayCore) replace(swap func() error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return swap()
}
