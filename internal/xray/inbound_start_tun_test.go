package xray

import (
	"testing"

	"github.com/xtls/xray-core/proxy/tun"
)

// On Windows the core panics on such a name, and on every other system it never reads the list.
func TestTunDNSIsJudgedWhereTheCoreReadsIt(t *testing.T) {
	config := &tun.Config{Gateway: []string{"10.0.0.1/24"}, DNS: []string{"dns.example.com"}}
	if err := checkTunAddresses(config, true); err == nil || err.Error() != `TUN dns: "dns.example.com" is not an IP address` {
		t.Errorf("on Windows: got %v", err)
	}
	if err := checkTunAddresses(config, false); err != nil {
		t.Errorf("elsewhere: got %v", err)
	}
}
