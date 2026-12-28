package tsubasamesh

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func configuredProfileFixture(t *testing.T) []byte {
	t.Helper()
	p := fixtureProfile(t)
	root := filepath.VolumeName(p.AdminRoot) + string(filepath.Separator)
	p.AdminRoot = filepath.Join(root, "mesh")
	p.Binary = filepath.Join(root, "bin", "tun")
	p.Launcher = filepath.Join(root, "bin", "launcher")
	p.GuardBinary = filepath.Join(root, "bin", "nft")
	p.NamespacePath = filepath.Join(root, "run", "netns", "mesh")
	raw, err := json.Marshal(p)
	if err != nil || p.Validate() != nil {
		t.Fatal("invalid profile fixture")
	}
	return raw
}

func TestConfiguredMeshProfileStrictSchema(t *testing.T) {
	valid := configuredProfileFixture(t)
	p, err := decodeConfiguredProfile(valid)
	if err != nil || p.ID != "anchor" || p.ShareTCPPorts[0] != 18080 {
		t.Fatal("exact administrator profile rejected")
	}
	body := string(valid)
	secret := "private-fixture-credential-should-not-appear"
	for name, raw := range map[string][]byte{
		"unknown":           []byte(body[:len(body)-1] + ",\"arbitraryCommand\":\"" + secret + "\"}"),
		"case":              []byte(strings.Replace(body, `"ID"`, `"id"`, 1)),
		"duplicate":         []byte(body[:len(body)-1] + `,"ID":"other"}`),
		"escaped duplicate": []byte(body[:len(body)-1] + `,"\u0049D":"other"}`),
		"missing":           []byte(strings.Replace(body, `"ID":"anchor",`, "", 1)),
		"null":              []byte(strings.Replace(body, `"ID":"anchor"`, `"ID":null`, 1)),
		"trailing":          append(append([]byte(nil), valid...), []byte("{}")...),
		"wrong type":        []byte(strings.Replace(body, `"ListenPort":16400`, `"ListenPort":"16400"`, 1)),
		"fractional port":   []byte(strings.Replace(body, `"ListenPort":16400`, `"ListenPort":16400.5`, 1)),
		"unknown host":      []byte(strings.Replace(body, `10.222.10.2:16401`, `example.net:16401`, 1)),
		"duplicate shares":  []byte(strings.Replace(body, `"ShareTCPPorts":[18080]`, `"ShareTCPPorts":[18080,18080]`, 1)),
		"invalid UTF8":      {0xff},
		"oversize":          []byte(strings.Repeat(" ", maxConfiguredProfile+1)),
		"null document":     []byte("null"),
		"empty document":    {},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decodeConfiguredProfile(raw)
			if err == nil || strings.Contains(err.Error(), secret) || err.Error() != errConfiguredProfile.Error() {
				t.Fatal("unsafe or ambiguous configured profile was not safely rejected")
			}
		})
	}
}

func TestConfiguredMeshProfileAbsentAndExplicitInvalid(t *testing.T) {
	t.Setenv(configuredProfileEnv, "unused")
	if err := os.Unsetenv(configuredProfileEnv); err != nil {
		t.Fatal(err)
	}
	if _, on, err := LoadConfiguredProfile(); err != nil || on {
		t.Fatal("absent mesh profile enabled the feature")
	}
	if m, on, err := StartConfiguredMesh(context.Background()); err != nil || on || m != nil {
		t.Fatal("absent configured profile started a manager")
	}
	for _, value := range []string{"", "relative-profile.json", filepath.Join(t.TempDir(), "private-fixture-path-not-found.json")} {
		t.Setenv(configuredProfileEnv, value)
		_, on, err := LoadConfiguredProfile()
		if err == nil || !on || err.Error() != errConfiguredProfile.Error() {
			t.Fatal("explicitly invalid profile silently disabled or exposed raw path")
		}
	}
}
