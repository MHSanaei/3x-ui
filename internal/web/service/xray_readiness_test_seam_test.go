package service

import (
	"context"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// useFakeReadiness skips the control API probe for a shell stand-in core.
func useFakeReadiness(t *testing.T) {
	t.Helper()
	previous := xrayReadiness
	xrayReadiness = func(context.Context, *xray.Process) error { return nil }
	t.Cleanup(func() { xrayReadiness = previous })
}
