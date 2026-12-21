package virtualtunnel

import (
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/externalapp"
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

// StopAll terminates every tunnel when the panel shuts down.
func StopAll() { manager.StopAll() }
