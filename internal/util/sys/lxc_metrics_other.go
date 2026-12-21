//go:build !linux

package sys

import "time"

// LXCReader keeps the Linux reader's fields so callers and tests compile on every OS.
type LXCReader struct {
	ProcRoot, CgroupRoot string
}

func (r *LXCReader) Read(now time.Time) (*LXCStats, error) { return nil, nil }
func (r *LXCReader) UseScopedHistory() bool                { return false }
