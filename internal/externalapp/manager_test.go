package externalapp

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestTokenize(t *testing.T) {
	cases := []struct {
		name, raw string
		want      []string
		wantErr   bool
	}{
		{name: "plain", raw: "-a --b c", want: []string{"-a", "--b", "c"}},
		{name: "double quotes", raw: `--msg "hello world"`, want: []string{"--msg", "hello world"}},
		{name: "single quotes", raw: `--msg 'hello world'`, want: []string{"--msg", "hello world"}},
		{name: "escaped space", raw: `a\ b`, want: []string{"a b"}},
		{name: "empty quoted token", raw: `""`, want: []string{""}},
		{name: "unterminated", raw: `"oops`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Tokenize(tc.raw)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Tokenize(%q) error = %v, wantErr %v", tc.raw, err, tc.wantErr)
			}
			if !tc.wantErr && !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Tokenize(%q) = %#v, want %#v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestParseEnv(t *testing.T) {
	got := ParseEnv("A=1\n# comment\n\nBAD\n B=two words ")
	want := []string{"A=1", "B=two words"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseEnv = %#v, want %#v", got, want)
	}
}

// The test binary re-enters itself as a long-running child process.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("EXTERNALAPP_HELPER") != "1" {
		return
	}
	time.Sleep(30 * time.Second)
	os.Exit(0)
}

func waitStopped(t *testing.T, m *Manager, id int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for m.Status(id).Running && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if m.Status(id).Running {
		t.Fatal("process did not stop")
	}
}

func TestManagerLifecycle(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	app := &model.ExternalApp{
		Name:    "helper",
		Command: os.Args[0],
		Args:    "-test.run=TestHelperProcess",
		Env:     "EXTERNALAPP_HELPER=1",
	}
	if err := Create(app); err != nil {
		t.Fatalf("Create: %v", err)
	}
	m := &Manager{instances: map[int]*instance{}}
	if err := m.Start(app); err != nil {
		t.Fatalf("Start: %v", err)
	}
	status := m.Status(app.Id)
	if !status.Running || status.Pid <= 0 {
		t.Fatalf("status after start = %+v", status)
	}
	if err := m.Start(app); err == nil {
		t.Fatal("started the same app twice")
	}
	if err := m.Stop(app.Id); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitStopped(t, m, app.Id)
	if log := m.Logs(app.Id); !strings.Contains(log, "[process exited") {
		t.Fatalf("log missing exit marker: %q", log)
	}
	if err := Delete(app.Id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	apps, err := List()
	if err != nil || len(apps) != 0 {
		t.Fatalf("List after delete = %v, %v", apps, err)
	}
}
