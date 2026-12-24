//go:build !linux

package virtualtunnel

import "github.com/mhsanaei/3x-ui/v3/internal/database/model"

// ApplyNetworkRules is a no-op where the panel cannot manage host forwarding.
func ApplyNetworkRules(*model.Inbound) error { return nil }

// RemoveNetworkRules is a no-op where the panel cannot manage host forwarding.
func RemoveNetworkRules(int) error { return nil }
