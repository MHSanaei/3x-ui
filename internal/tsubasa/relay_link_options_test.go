package tsubasa

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTsubasaRelayAssignedLinkProfile(t *testing.T) {
	o := &RelayLinkOptions{Enabled: true, Endpoint: "relay.example.net:15300", Password: "first-hop-test-secret", Transport: "auto", Mode: "quic", Hostname: "relay.example.net", Clients: []string{"assigned@test"}}
	clients := []RosterClient{{Email: "assigned@test", Password: "peer-test-secret-0001"}, {Email: "other@test", Password: "peer-test-secret-0002"}}
	if err := o.ValidateRoster("carry-test-secret-000", true, clients); err != nil {
		t.Fatal(err)
	}
	host, query, err := o.LinkProfile("assigned@test")
	if err != nil || host != "relay.example.net:15300" || query.Get("via") != o.Password ||
		query.Get("transport") != "faketcp-auto" || query.Get("look") != "quic" || query.Get("sni") != o.Hostname ||
		query.Get("also") != "" || query.Get("obfs") != "" {
		t.Fatal("relay URI incorrectly rendered")
	}
	if strings.Contains(query.Encode(), "carry-test-secret") || strings.Contains(query.Encode(), "peer-test-secret") {
		t.Fatal("first-hop URI leaked other credentials")
	}
	if _, _, err := o.LinkProfile("other@test"); err == nil {
		t.Fatal("unassigned peer acquired relay link")
	}
	if err := o.ValidateRoster("carry-test-secret-000", false, clients); err == nil {
		t.Fatal("relay link accepted without carry listener")
	}
	if err := o.ValidateRoster(o.Password, true, clients); err == nil {
		t.Fatal("shared carry and relay key accepted")
	}
	clients[0].Password = o.Password
	if err := o.ValidateRoster("carry-test-secret-000", true, clients); err == nil {
		t.Fatal("shared end and relay key accepted")
	}
}

func TestTsubasaRelayLinkValidation(t *testing.T) {
	base := RelayLinkOptions{Enabled: true, Endpoint: "[2606:4700::1111]:15301", Password: "first-hop-test-secret", Clients: []string{"one@test"}}
	if _, _, err := base.LinkProfile("one@test"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"localhost:15300", "127.0.0.1:15300", "10.9.0.2:15300", "[fd09::2]:15300", "example.net:0", "example.net:015300", "https://example.net:15300", "[fe80::1%eth0]:15300"} {
		o := base
		o.Endpoint = bad
		if err := o.Validate(); err == nil {
			t.Fatal("invalid relay authority accepted")
		}
	}
	for _, mutate := range []func(*RelayLinkOptions){
		func(o *RelayLinkOptions) { o.Password = "short" },
		func(o *RelayLinkOptions) { o.Password = "secret\nwith-control" },
		func(o *RelayLinkOptions) { o.Mode = "tls"; o.Transport = "udp"; o.Hostname = "relay.example.net" },
		func(o *RelayLinkOptions) { o.Mode = "quic"; o.Transport = "faketcp"; o.Hostname = "relay.example.net" },
		func(o *RelayLinkOptions) { o.Mode = "obfs"; o.Hostname = "relay.example.net" },
		func(o *RelayLinkOptions) { o.Clients = nil },
		func(o *RelayLinkOptions) { o.Clients = []string{"one@test", "ONE@test"} },
	} {
		o := base
		mutate(&o)
		if err := o.Validate(); err == nil {
			t.Fatal("invalid relay profile accepted")
		}
	}
	o := base
	o.Enabled = false
	if _, _, err := o.LinkProfile("one@test"); err == nil {
		t.Fatal("disabled relay link exported")
	}
}

func TestTsubasaRelayJSONRejectAmbiguous(t *testing.T) {
	for _, raw := range []string{
		`{}`,
		`{"enabled":true,"endpoint":"relay.example.net:15300","password":"test-first-hop-secret","clients":null}`,
		`{"enabled":true,"endpoint":"relay.example.net:15300","password":"test-first-hop-secret","password":"test-second-secret"}`,
		`{"enabled":true,"endpoint":"relay.example.net:15300","password":"test-first-hop-secret","also":[]}`,
		`{"Enabled":true,"endpoint":"relay.example.net:15300","password":"test-first-hop-secret"}`,
	} {
		var o RelayLinkOptions
		if json.Unmarshal([]byte(raw), &o) == nil {
			t.Fatal("ambiguous relay settings accepted")
		}
	}
}
