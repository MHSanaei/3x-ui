package openvpn

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hamedsanaei/openvpn-go/client"
)

func TestExpressVPNPreflightAndManagedCandidate(t *testing.T) {
	t.Setenv("XUI_EXPERIMENTAL_OPENVPN", "")
	source := "fast-io\ncomp-lzo no\nfragment 1300\nmssfix 1200\nns-cert-type server\n" +
		"verify-x509-name hidden-peer- name-prefix\nauth-user-pass\nauth SHA512\ncipher AES-256-GCM\nkey-direction 1\n" +
		testProfile(t, false) + "<tls-auth>\n-----BEGIN OpenVPN Static key V1-----\n" +
		strings.Repeat(strings.Repeat("12", 16)+"\n", 16) + "-----END OpenVPN Static key V1-----\n</tls-auth>\n"
	source = strings.Repeat("# synthetic profile\n", 140-strings.Count(source, "\n")) + source
	settings := Settings{
		Profile:  strings.ReplaceAll(source, "\n", "\r\n"),
		Username: "fixture-user", Password: "fixture-secret",
	}
	report := Preflight(settings)
	if !report.Validated || !report.Inspected || report.Terminal != nil || report.Truncated {
		t.Fatalf("ExpressVPN-style profile validation failed without vendor mode: %+v", report.Terminal)
	}
	// Legacy stored outbounds carrying deprecated profileMode must remain accepted.
	legacy := settings
	legacy.ProfileMode = expressVPNManual
	if legacyReport := Preflight(legacy); !legacyReport.Validated || !legacyReport.Inspected || legacyReport.Terminal != nil {
		t.Fatalf("legacy expressvpn-manual profile failed: %+v", legacyReport.Terminal)
	}
	for _, expected := range [...]struct{ directive, capability string }{
		{"fast-io", "ignored"},
		{"mssfix", "ignored"},
		{"cipher", "ignored"},
		{"comp-lzo", "supported"},
		{"fragment", "supported"},
		{"ns-cert-type", "supported"},
		{"verify-x509-name", "supported"},
	} {
		if !slices.ContainsFunc(report.Entries, func(entry OpenVPNFinding) bool {
			return entry.Directive == expected.directive && entry.Capability == expected.capability
		}) {
			t.Fatalf("missing %s finding for %s", expected.capability, expected.directive)
		}
	}
	config, err := settings.clientConfig()
	if err != nil {
		t.Fatal(err)
	}
	if endpoint := config.Endpoints[0]; endpoint.ExpressVPNFragmentSize != 1300 ||
		endpoint.VerifyX509Name.Mode != client.X509CommonNamePrefix ||
		config.Control.Mode != client.ControlTLSAuth || !config.TLS.RequireServerUsage || config.TLS.AllowPasswordOnly {
		t.Fatal("transport or authentication policy was lost")
	}
	entry := func(s Settings) json.RawMessage {
		raw, err := json.Marshal(configuredOutbound{Tag: "vpn", Protocol: Protocol, Settings: s})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	decoded, _, err := parseOutbound(entry(legacy))
	if err != nil || decoded.Settings != legacy {
		t.Fatalf("legacy profile settings did not round-trip: %v", err)
	}
	managed := []json.RawMessage{entry(settings)}
	if err := ValidateOutbounds(managed); err != nil {
		t.Fatal(err)
	}
	withoutTLSAuth := settings
	profileWithoutTLSAuth, _, found := strings.Cut(settings.Profile, "<tls-auth>\r\n")
	if !found {
		t.Fatal("fixture is missing the TLS-auth block")
	}
	withoutTLSAuth.Profile = strings.Replace(profileWithoutTLSAuth, "key-direction 1\r\n", "", 1)
	if report := Preflight(withoutTLSAuth); report.Validated || report.Terminal == nil ||
		report.Terminal.Directive != "fragment" || report.Terminal.Code != "conflicting_directive" {
		t.Fatalf("preflight did not reject fragmentation without TLS-auth: %+v", report.Terminal)
	}
	if err := ValidateOutbounds([]json.RawMessage{entry(withoutTLSAuth)}); err == nil {
		t.Fatal("save accepted fragmentation without TLS-auth")
	}
	var manager Manager
	t.Cleanup(manager.Close)
	raw, err := json.Marshal(managed)
	if err != nil {
		t.Fatal(err)
	}
	_, candidate, err := manager.Transform(raw)
	if err != nil || candidate == nil {
		t.Fatalf("candidate preparation failed: %v", err)
	}
	manager.Release(candidate)
	if len(manager.Statuses()) != 0 {
		t.Fatal("releasing an unapplied candidate left a runtime")
	}
	for _, tc := range []struct{ from, to string }{
		{"verify-x509-name hidden-peer- name-prefix", "verify-x509-name hidden-peer- name"},
		{"comp-lzo no", "comp-lzo yes"},
		{"comp-lzo no", "comp-lzo adaptive"},
		{"cipher AES-256-GCM", "cipher AES-256-GCM:AES-128-GCM"},
		{"auth-user-pass", "auth-user-pass /private/fixture-secret"},
		{"auth-user-pass", "auth-nocache"},
		{"fast-io", "up /private/fixture-secret"},
		{"fast-io", "plugin /private/fixture-secret"},
		{"fast-io", "tls-version-min 1.0"},
		{"fast-io", "fixture-secret unknown"},
		{"<ca>", "<ca>\r\ninvalid"},
		{"</ca>", ""},
		{"<key>", "<key>\r\ninvalid"},
		{"</key>", ""},
		{"<tls-auth>", "<tls-auth>\r\ninvalid"},
	} {
		invalid := settings
		invalid.Profile = strings.Replace(invalid.Profile, tc.from, tc.to, 1)
		if report := Preflight(invalid); report.Validated || report.Terminal == nil {
			t.Errorf("preflight accepted invalid edit to %q", tc.from)
		}
		if err := ValidateOutbounds([]json.RawMessage{entry(invalid)}); err == nil {
			t.Errorf("save accepted invalid edit to %q", tc.from)
		}
	}
	settings.Password = ""
	if report := Preflight(settings); report.Validated || report.Terminal == nil || report.Terminal.Code != "credentials_required" {
		t.Fatal("missing separate credentials was accepted")
	}
}

func TestGenericNamePrefixPreservesSANAndUpgradeCompatibility(t *testing.T) {
	source := testProfile(t, false) + "verify-x509-name vpn- name-prefix\n"
	for _, tc := range []struct{ name, profile string }{
		{"explicit server usage", source},
		{"implicit server usage", strings.Replace(source, "remote-cert-tls server\n", "", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := Settings{Profile: tc.profile}
			cfg, err := settings.clientConfig()
			if err != nil {
				t.Fatal(err)
			}
			endpoint := cfg.Endpoints[0]
			want := client.X509Name{Mode: client.X509NamePrefix, Value: "vpn-"}
			if endpoint.VerifyX509Name != want || endpoint.ExpressVPNFragmentSize != 0 ||
				!cfg.TLS.RequireServerUsage || !cfg.AdvertiseDNS {
				t.Fatal("generic profile lost strict prefix verification or panel defaults")
			}
			report := Preflight(settings)
			if !report.Validated || !report.Inspected || report.Terminal != nil ||
				slices.ContainsFunc(report.Entries, func(entry OpenVPNFinding) bool {
					return entry.Capability == "rejected" || entry.Capability == "policy-disabled"
				}) {
				t.Fatalf("generic profile preflight failed: %+v", report)
			}
			direct := json.RawMessage(`{"tag":"direct","protocol":"freedom","settings":{}}`)
			blockedVPN := json.RawMessage(`{"protocol":"blackhole","settings":{},"tag":"vpn"}`)
			for _, disabled := range []bool{false, true} {
				settings.Disabled = disabled
				managed, err := json.Marshal(configuredOutbound{Tag: "vpn", Protocol: Protocol, Settings: settings})
				if err != nil {
					t.Fatal(err)
				}
				outbounds := []json.RawMessage{direct, managed}
				if err := ValidateOutbounds(outbounds); err != nil {
					t.Fatalf("validate with disabled=%t: %v", disabled, err)
				}
				raw, err := json.Marshal(outbounds)
				if err != nil {
					t.Fatal(err)
				}
				transformed, err := (&Manager{}).TransformRedacted(raw)
				if err != nil {
					t.Fatalf("transform with disabled=%t: %v", disabled, err)
				}
				var entries []json.RawMessage
				if err := json.Unmarshal(transformed, &entries); err != nil {
					t.Fatal(err)
				}
				if len(entries) != 2 || string(entries[0]) != string(direct) || string(entries[1]) != string(blockedVPN) {
					t.Fatalf("unexpected transformed outbounds with disabled=%t", disabled)
				}
			}
		})
	}
}

func TestProtonAndServerNameCapabilityImport(t *testing.T) {
	proton := "setenv CLIENT_CERT 0\nblock-outside-dns\nmssfix 0\n" +
		"script-security 2\nup /etc/openvpn/update-resolv-conf\ndown /etc/openvpn/update-resolv-conf\n" +
		"cipher AES-256-CBC\nreneg-sec 2592000\n" +
		testProfile(t, true) + "<tls-crypt>\n-----BEGIN OpenVPN Static key V1-----\n" +
		strings.Repeat(strings.Repeat("ab", 16)+"\n", 16) + "-----END OpenVPN Static key V1-----\n</tls-crypt>\n"

	settings := Settings{
		Profile:    proton,
		Username:   "proton-user",
		Password:   "proton-pass",
		ServerName: "node-de-01.protonvpn.net",
	}
	report := Preflight(settings)
	if !report.Validated || !report.Inspected || report.Terminal != nil {
		t.Fatalf("ProtonVPN-style profile failed: %+v", report.Terminal)
	}
	for _, directive := range []string{"setenv", "block-outside-dns", "mssfix", "script-security", "up", "down", "cipher", "reneg-sec"} {
		if !slices.ContainsFunc(report.Entries, func(entry OpenVPNFinding) bool {
			return entry.Directive == directive && entry.Capability == "ignored"
		}) {
			t.Errorf("expected ignored warning for %s, entries=%+v", directive, report.Entries)
		}
	}
	cfg, err := settings.clientConfig()
	if err != nil {
		t.Fatal(err)
	}
	if want := (client.X509Name{Mode: client.X509CommonName, Value: "node-de-01.protonvpn.net"}); cfg.Endpoints[0].VerifyX509Name != want {
		t.Fatalf("VerifyX509Name = %+v, want %+v", cfg.Endpoints[0].VerifyX509Name, want)
	}
	if cfg.RekeyInterval != 7*24*time.Hour {
		t.Fatalf("RekeyInterval = %v, want 168h", cfg.RekeyInterval)
	}

	// Partial DNS hook triplet must still be rejected.
	partial := settings
	partial.Profile = strings.Replace(proton, "down /etc/openvpn/update-resolv-conf\n", "", 1)
	if rep := Preflight(partial); rep.Validated || rep.Terminal == nil {
		t.Fatal("partial DNS hook triplet was accepted")
	}

	// Invalid ServerName values must be rejected with invalid_server_name.
	for _, bad := range []string{"bad name", "bad\nname", strings.Repeat("a", 256)} {
		invalid := settings
		invalid.ServerName = bad
		rep := Preflight(invalid)
		if rep.Validated || rep.Terminal == nil || rep.Terminal.Code != "invalid_server_name" {
			t.Errorf("bad ServerName %q returned %+v", bad, rep.Terminal)
		}
	}

	// Unknown profileMode remains rejected.
	badMode := settings
	badMode.ProfileMode = "unknown-vendor"
	if rep := Preflight(badMode); rep.Validated || rep.Terminal == nil || rep.Terminal.Code != "invalid_profile_mode" {
		t.Fatalf("unknown profileMode returned %+v", rep.Terminal)
	}
}

func TestWireGuardProfileGetsOneDiagnostic(t *testing.T) {
	for _, tc := range []struct{ name, profile string }{
		{"export", "[Interface]\nPrivateKey = fixture-private\n\n[Peer]\nPublicKey = fixture-public\n"},
		{"BOM and comments", "\uFEFF# exported profile\r\n  [Interface] \r\n[Peer] # first peer\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := Settings{Profile: tc.profile}
			want := OpenVPNFinding{Capability: "rejected", Code: "wireguard_profile_detected"}
			report := Preflight(settings)
			if !report.Inspected || report.Validated || report.Truncated || report.Entries == nil ||
				len(report.Entries) != 0 || report.Terminal == nil || *report.Terminal != want {
				t.Fatalf("unexpected WireGuard report: %+v (terminal %+v)", report, report.Terminal)
			}
			raw, err := json.Marshal(configuredOutbound{Tag: "vpn", Protocol: Protocol, Settings: settings})
			if err != nil {
				t.Fatal(err)
			}
			err = ValidateOutbounds([]json.RawMessage{raw})
			var validation validationError
			if !errors.As(err, &validation) || string(validation.code) != want.Code {
				t.Fatalf("save returned %v, want %s", err, want.Code)
			}
		})
	}

	settings := Settings{Profile: testProfile(t, false) + "# [Interface]\n# [Peer]\n"}
	if report := Preflight(settings); !report.Validated {
		t.Fatalf("OpenVPN profile with section names in comments failed: %+v", report.Terminal)
	}
}

func TestPreflightRedactionAndLimits(t *testing.T) {
	report := Preflight(Settings{Profile: "verb 3\ncompress lz4\nSECRET_UNKNOWN secret-argument\nremote \"bad-argument\n" +
		"<ca>\nSECRET_CA\n</ca>\n"})
	if report.Validated || !report.Inspected || len(report.Entries) != 5 || report.Terminal == nil {
		t.Fatalf("incomplete directive report: %+v", report)
	}
	for i, expected := range []string{"ignored", "policy-disabled", "rejected", "rejected", "supported"} {
		if report.Entries[i].Capability != expected {
			t.Errorf("entry %d got %q, want %q", i, report.Entries[i].Capability, expected)
		}
	}
	raw, err := json.Marshal(report)
	if err != nil || strings.Contains(string(raw), "SECRET") || strings.Contains(string(raw), "argument") {
		t.Fatal("preflight report exposed profile data")
	}
	material := Settings{Profile: "client\ndev tun\nremote hidden-peer.test\n<ca>\nSECRET_CA\n</ca>\n"}
	if report := Preflight(material); report.Validated || !report.Inspected || report.Terminal == nil ||
		report.Terminal.Code != "invalid_material" || report.Terminal.Directive != "ca" {
		t.Fatalf("missing separate material failure: %+v", report.Terminal)
	}
	report = Preflight(Settings{Profile: strings.Repeat("verb 3\n", maxPreflightEntries+1)})
	if len(report.Entries) != maxPreflightEntries || !report.Truncated || report.Validated {
		t.Fatal("preflight report did not respect the entry limit")
	}
	unterminated := Preflight(Settings{Profile: "client\n<ca>\nSECRET_CA\n"})
	if unterminated.Inspected || unterminated.Validated || unterminated.Terminal == nil ||
		unterminated.Terminal.Code != "invalid_syntax" || unterminated.Terminal.Directive != "ca" {
		t.Fatalf("unterminated inline block was marked inspected: %+v", unterminated)
	}
	for _, invalid := range []string{strings.Repeat("x", MaxProfileBytes+1), "\xff"} {
		if report := Preflight(Settings{Profile: invalid}); report.Inspected || report.Validated || report.Terminal == nil ||
			report.Terminal.Code != "invalid_profile" {
			t.Fatal("invalid input passed profile bounds")
		}
	}
}
