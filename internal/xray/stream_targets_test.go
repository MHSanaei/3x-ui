package xray

import (
	"fmt"
	"slices"
	"testing"
)

// The caller compares ports and addresses, so each must be the one that the core dials.
func TestReadStreamTargetsNamesTheDialedServer(t *testing.T) {
	const (
		tls   = `{"tlsSettings":{"echConfigList":"%s"}}`
		xdns  = `{"finalmask":{"udp":[{"type":"xdns","settings":{"resolvers":[{"addrs":["%s"]}]}}]}}`
		realm = `{"finalmask":{"udp":[{"type":"realm","settings":{"url":"%s"}}]}}`
		xmc   = `{"finalmask":{"tcp":[{"type":"XMC","settings":{"yggdrasil":{"api":"%s"}}}]}}`
	)
	for _, c := range []struct {
		stream, value string
		want          []string
	}{
		{tls, "https://1.1.1.1/dns-query", []string{"1.1.1.1:443"}},
		{tls, "h2c://1.1.1.1/dns-query", []string{"1.1.1.1:443"}},
		{tls, "a.example.com+udp://1.1.1.1", []string{"1.1.1.1:53"}},
		{tls, "udp://[2606:4700::1111]:5353", []string{"[2606:4700::1111]:5353"}},
		{tls, "AEX+DQBB", nil},
		{tls, "https://[::1/dns-query", []string{""}},
		{xdns, "1.1.1.1", []string{"1.1.1.1:53"}},
		{xdns, "tcp://1.1.1.1", []string{"1.1.1.1:53"}},
		{xdns, "https://dns.example.com/dns-query", []string{"dns.example.com:443"}},
		{realm, "realm://token@r.example.com/id", []string{"r.example.com:443"}},
		{realm, "realm+http://token@r.example.com/id", []string{"r.example.com:80"}},
		{xmc, " http://１２７。0.0.1/api", []string{"127.0.0.1:80"}},
	} {
		if got := ReadStreamTargets(fmt.Appendf(nil, c.stream, c.value)).Servers; !slices.Equal(got, c.want) {
			t.Errorf("%s with %q names %q, want %q", c.stream, c.value, got, c.want)
		}
	}
}
