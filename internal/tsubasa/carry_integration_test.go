package tsubasa

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestTsubasaCarryInboundRuntime(t *testing.T) {
	d := serverOptionsDraft(t, "")
	var s InboundSettings
	if err := json.Unmarshal([]byte(d.Settings), &s); err != nil {
		t.Fatal(err)
	}
	derive := func() (Config, bool, error) {
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		d.Settings = string(raw)
		return ConfigForInbound(d, time.Now())
	}
	legacy, on, err := derive()
	if err != nil || !on || legacy.Carry != nil {
		t.Fatal("legacy draft did not retain original behavior")
	}
	s.Carry = &CarryOptions{Port: 15332, Password: "isolated-final-carry-password"}
	off, on, err := derive()
	if err != nil || !on || !rosterOnlyChange(legacy, off) || off.Carry != nil {
		t.Fatal("disabled carry changed runtime")
	}
	s.Carry.Enabled = true
	active, on, err := derive()
	if err != nil || !on || active.Carry == nil || rosterOnlyChange(legacy, active) {
		t.Fatal("enabled carry omitted from runtime fingerprint")
	}
	s.Relay = &RelayLinkOptions{
		Enabled: true, Endpoint: "relay.example.net:15301", Password: "isolated-first-relay-password",
		Clients: []string{s.Clients[0].Email},
	}
	linkOnly, on, err := derive()
	if err != nil || !on || !rosterOnlyChange(active, linkOnly) {
		t.Fatal("relay link-only profile changed server runtime")
	}
	p, err := Prepare(t.TempDir(), active)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	conf, err := os.ReadFile(p.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	peers, err := os.ReadFile(p.PeersPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(conf), `carry-listen = ":15332"`) ||
		!strings.Contains(string(conf), `carry-password = "isolated-final-carry-password"`) ||
		strings.Contains(string(conf), "\npassword =") ||
		strings.Contains(string(conf), s.Relay.Password) ||
		strings.Contains(string(peers), s.Carry.Password) || strings.Contains(string(peers), s.Relay.Password) {
		t.Fatal("carry configuration or secret isolation failed")
	}
	s.Clients[0].Enable = false
	s.Clients[0].Password = s.Carry.Password
	if _, _, err := derive(); err == nil {
		t.Fatal("disabled peer carry credential collision accepted")
	}
	s.Clients[0].Password = "isolated-restored-peer-password"
	s.Carry.Enabled = false
	if _, _, err := derive(); err == nil {
		t.Fatal("enabled relay accepted without enabled carry")
	}
	s.Relay.Enabled = false
	if _, _, err := derive(); err != nil {
		t.Fatal("disabled relay/carry not permitted")
	}
}

func TestTsubasaCarryAmbientCredentials(t *testing.T) {
	for _, k := range []string{"TSUBASA_PASSWORD", "TSUBASA_CARRY_PASSWORD", "TSUBASA_VIA_PASSWORD", "TSUBASA_UP_PASSWORD"} {
		t.Setenv(k, "dummy-ambient-secret")
	}
	t.Setenv("OTHER_FIXTURE_SETTING", "kept")
	env := strings.Join(cleanEnv(), "\n")
	if strings.Contains(env, "dummy-ambient-secret") || !strings.Contains(env, "OTHER_FIXTURE_SETTING=kept") {
		t.Fatal("ambient credential scrub failed")
	}
}

func TestTsubasaCarryTopLevelAmbiguous(t *testing.T) {
	const valid = `{"enabled":false,"port":15332,"password":"isolated-carry-password"}`
	for _, extra := range []string{
		`,"carry":null`,
		`,"carry":` + valid + `,"carry":` + valid,
		`,"Carry":` + valid,
		`,"relay":null`,
		`,"Relay":{"enabled":false,"endpoint":"relay.example.net:15301","password":"isolated-relay-password"}`,
	} {
		d := serverOptionsDraft(t, extra)
		if _, _, err := ConfigForInbound(d, time.Now()); err == nil {
			t.Fatalf("ambiguous top-level carry/relay settings accepted")
		}
	}
}
