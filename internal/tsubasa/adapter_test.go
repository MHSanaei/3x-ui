package tsubasa

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sample(t *testing.T) Config {
	t.Helper()
	return Config{Binary: filepath.Join(t.TempDir(), "tsubasa-tun"), Port: 15300, TunnelAddress: "10.9.0.1/24", Clients: []Client{{Name: "laptop", Password: "test-secret-12345", IP: "10.9.0.2"}, {Name: "phone", Password: "test-secret-67890", IP: "10.9.0.3"}}}
}

func TestPreparePrivateFiles(t *testing.T) {
	c := sample(t)
	p, e := Prepare(t.TempDir(), c)
	if e != nil {
		t.Fatal(e)
	}
	defer p.Close()
	for _, name := range []string{p.ConfigPath, p.PeersPath} {
		f, e := os.Stat(name)
		if e != nil || f.Mode().Perm() != 0o600 {
			t.Fatalf("credentials file permissions: %v %v", f, e)
		}
	}
	d, _ := os.Stat(p.Dir)
	if d.Mode().Perm() != 0o700 {
		t.Fatalf("directory permissions: %v", d.Mode())
	}
	conf, _ := os.ReadFile(p.ConfigPath)
	peers, _ := os.ReadFile(p.PeersPath)
	for _, want := range []string{`mode = "server"`, `listen = ":15300"`, `tun-addr = "10.9.0.1/24"`, `gateway = false`, `firewall = false`, `streams = true`, `fec = true`, `multi = true`, `control = "unix:`} {
		if !strings.Contains(string(conf), want) {
			t.Fatalf("missing config field %s", want)
		}
	}
	for _, client := range c.Clients {
		if strings.Contains(string(conf), client.Password) || !strings.Contains(string(peers), client.Password) {
			t.Fatal("credentials must occur only in peer file")
		}
	}
	if strings.Contains(string(conf), `control = "127.0.0.1`) {
		t.Fatal("control interface must not be TCP")
	}
}

func TestRejectInvalidConfig(t *testing.T) {
	cases := map[string]func(*Config){"relative binary": func(c *Config) { c.Binary = "tsubasa-tun" }, "port zero": func(c *Config) { c.Port = 0 }, "duplicate ip": func(c *Config) { c.Clients[1].IP = c.Clients[0].IP }, "duplicate pw": func(c *Config) { c.Clients[1].Password = c.Clients[0].Password }, "unsafe name": func(c *Config) { c.Clients[0].Name = "bad]\n[bad" }, "server ip": func(c *Config) { c.Clients[0].IP = "10.9.0.1" }, "broadcast": func(c *Config) { c.Clients[0].IP = "10.9.0.255" }, "network": func(c *Config) { c.Clients[0].IP = "10.9.0.0" }, "out of subnet": func(c *Config) { c.Clients[0].IP = "10.10.0.2" }, "empty secret": func(c *Config) { c.Clients[0].Password = "" }, "newline secret": func(c *Config) { c.Clients[0].Password = "long-secret-12345\n" }}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			c := sample(t)
			mut(&c)
			if e := c.Validate(); e == nil {
				t.Fatal("invalid input accepted")
			}
		})
	}
}

func TestExternalBinaryContract(t *testing.T) {
	c := sample(t)
	c.Clients[0].Password = "test secret+#@/12345"
	first := "laptop  tsubasa://" + url.User(c.Clients[0].Password).String() + "@example.net:15300?ip=10.9.0.2%2F24#laptop"
	second := "phone  tsubasa://" + url.User(c.Clients[1].Password).String() + "@example.net:15300?ip=10.9.0.3%2F24#phone"
	// TEST-ONLY stub: verifies CLI shape, environment isolation, link validation,
	// and child process lifecycle. It does not implement a tunnel.
	script := "#!/bin/sh\n[ -z \"${TSUBASA_PASSWORD+x}\" ] || exit 3\n[ \"$1\" = -config ] && [ -f \"$2\" ] || exit 4\ncase \"$3\" in\n-check) exit 0;;\n-link) [ \"$4\" = example.net ] || exit 5; printf '%s\\n' '" + first + "' '" + second + "';;\n'') exec sleep 30;;\n*) exit 6;;\nesac\n"
	if e := os.WriteFile(c.Binary, []byte(script), 0o700); e != nil {
		t.Fatal(e)
	}
	t.Setenv("TSUBASA_PASSWORD", "should-not-be-inherited")
	p, e := Prepare(t.TempDir(), c)
	if e != nil {
		t.Fatal(e)
	}
	defer p.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if e = p.Check(ctx); e != nil {
		t.Fatal(e)
	}
	links, e := p.Links(ctx, "example.net")
	if e != nil || len(links) != 2 {
		t.Fatalf("link generation failed: %v", e)
	}
	if _, e = p.Links(ctx, "bad.example --flag"); e == nil {
		t.Fatal("host injection accepted")
	}
	var m Manager
	if e = m.Start(ctx, p); e != nil {
		t.Fatal(e)
	}
	defer m.Stop(context.Background())
	if !m.Running() {
		t.Fatal("process not running")
	}
	if e = m.Start(ctx, p); e == nil {
		t.Fatal("duplicate process accepted")
	}
	if e = m.Stop(ctx); e != nil {
		t.Fatal(e)
	}
	if m.Running() {
		t.Fatal("process still running")
	}
}
