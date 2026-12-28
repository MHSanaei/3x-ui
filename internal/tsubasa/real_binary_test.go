package tsubasa

import (
	"context"
	"os"
	"testing"
	"time"
)

// This only asks a user-provided executable to validate configuration and emit
// share links. It never starts the tunnel or changes a host's networking.
func TestOfficialBinaryDryRun(t *testing.T) {
	binary := os.Getenv("TSUBASA_TEST_BINARY")
	if binary == "" {
		t.Skip("supply verified upstream binary to enable dry run")
	}
	c := sample(t)
	c.Binary = binary
	c.Clients[0].Password = "dummy secret+#@/12345"
	p, err := Prepare(t.TempDir(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err = p.Check(ctx); err != nil {
		t.Fatal(err)
	}
	links, err := p.Links(ctx, "example.net")
	if err != nil || len(links) != 2 {
		t.Fatalf("official binary link check: %v", err)
	}
}
