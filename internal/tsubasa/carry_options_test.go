package tsubasa

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTsubasaCarryOptions(t *testing.T) {
	var o CarryOptions
	if err := json.Unmarshal([]byte(`{"enabled":false,"port":15332,"portEnd":15363,"password":"isolated-carry-password"}`), &o); err != nil {
		t.Fatal(err)
	}
	mainEnd := 15331
	server := &ServerOptions{PortEnd: &mainEnd, Transport: "faketcp"}
	clients := []Client{{Name: "peer", Password: "isolated-client-password"}}
	if err := ValidateCarryOptions(&o, 15300, server, clients); err != nil {
		t.Fatal(err)
	}
	if first, last, err := o.PortRange(); err != nil || first != 15332 || last != 15363 {
		t.Fatal("carry range not preserved")
	}
	if o.RuntimeOptions() != nil {
		t.Fatal("disabled carry profile affects runtime")
	}
	if raw, err := o.ServerTOML("192.0.2.1", 15300, server, clients); err != nil || raw != "" {
		t.Fatal("disabled carry profile emitted listener")
	}
	o.Enabled = true
	want := "carry-listen = \"192.0.2.1:15332-15363\"\ncarry-password = \"isolated-carry-password\"\n"
	if raw, err := o.ServerTOML("192.0.2.1", 15300, server, clients); err != nil || raw != want {
		t.Fatal("incorrect carry server config")
	}
	if raw, err := o.ServerTOML("fd00::1", 15300, server, clients); err != nil || !strings.Contains(raw, `"[fd00::1]:15332-15363"`) {
		t.Fatal("IPv6 literal listener not formatted")
	}
	if raw, err := o.ServerTOML("192.0.2.1\npath=bad", 15300, server, clients); err == nil || raw != "" {
		t.Fatal("invalid bind accepted")
	}
	enabled := o.RuntimeOptions()
	if enabled == nil || enabled == &o || enabled.PortEnd == o.PortEnd {
		t.Fatal("runtime options alias saved object")
	}
	end := o.Port
	o.PortEnd = &end
	if normalized := o.RuntimeOptions(); normalized == nil || normalized.PortEnd != nil || o.PortEnd == nil {
		t.Fatal("single port normalization mutated saved config")
	}
	nilOptions := (*CarryOptions)(nil)
	if raw, err := nilOptions.ServerTOML("", 15300, nil, clients); err != nil || raw != "" || nilOptions.RuntimeOptions() != nil {
		t.Fatal("absent carry profile changed default")
	}
}

func TestTsubasaCarryRejectInvalid(t *testing.T) {
	for _, raw := range []string{
		`{}`, `null`, `[]`,
		`{"enabled":true,"port":15332,"password":"isolated-carry-password","path":"/etc"}`,
		`{"enabled":true,"enabled":false,"port":15332,"password":"isolated-carry-password"}`,
		`{"Enabled":true,"port":15332,"password":"isolated-carry-password"}`,
		`{"enabled":true,"port":15332,"portEnd":null,"password":"isolated-carry-password"}`,
		`{"enabled":null,"port":15332,"password":"isolated-carry-password"}`,
		`{"enabled":true,"port":15332.2,"password":"isolated-carry-password"}`,
	} {
		var o CarryOptions
		if json.Unmarshal([]byte(raw), &o) == nil {
			t.Fatalf("ambiguous carry JSON accepted: %s", raw)
		}
	}
	p := func(v int) *int { return &v }
	for name, o := range map[string]CarryOptions{
		"invalid start":    {Port: 0, Password: "isolated-carry-password"},
		"overlap disabled": {Port: 15331, Password: "isolated-carry-password"},
		"overlap range":    {Port: 15299, PortEnd: p(15300), Password: "isolated-carry-password"},
		"invalid end":      {Port: 15332, PortEnd: p(15331), Password: "isolated-carry-password"},
		"range too large":  {Port: 15332, PortEnd: p(15364), Password: "isolated-carry-password"},
		"outside port":     {Port: 65536, Password: "isolated-carry-password"},
		"short":            {Port: 15332, Password: "short"},
		"too long":         {Port: 15332, Password: strings.Repeat("a", 257)},
		"control":          {Port: 15332, Password: "isolated\ncarry-password"},
		"invalid UTF8":     {Port: 15332, Password: "isolated-carry-password\xff"},
		"peer password":    {Port: 15332, Password: "isolated-client-password"},
	} {
		t.Run(name, func(t *testing.T) {
			server := &ServerOptions{PortEnd: p(15331)}
			clients := []Client{{Name: "peer", Password: "isolated-client-password"}}
			if err := ValidateCarryOptions(&o, 15300, server, clients); err == nil {
				t.Fatal("invalid carry settings accepted")
			}
			if raw, err := o.ServerTOML("", 15300, server, clients); err == nil || raw != "" {
				t.Fatal("invalid carry settings emitted TOML")
			}
		})
	}
}

func TestTsubasaCarrySecretEscaping(t *testing.T) {
	o := &CarryOptions{Enabled: true, Port: 15332, Password: "isolated-\"carry\\password"}
	raw, err := o.ServerTOML("", 15300, nil, nil)
	if err != nil || !strings.Contains(raw, `carry-password = "isolated-\"carry\\password"`) {
		t.Fatal("carry credential not escaped")
	}
}
