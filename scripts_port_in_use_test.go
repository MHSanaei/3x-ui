package main

import (
	"os"
	"os/exec"
	"testing"
)

func TestMenuPortInUseReportsListener(t *testing.T) {
	bash := requireBash(t)
	driver := `command() { [[ "$1" == -v && "$2" == "$TEST_BACKEND" ]]; }
ss() {
    printf 'State  Recv-Q Send-Q Local Address:Port Peer Address:Port\n'
    printf 'LISTEN 0      4096   0.0.0.0:8080       0.0.0.0:*\n'
}
netstat() {
    printf 'Proto Recv-Q Send-Q Local Address Foreign Address State\n'
    printf 'tcp   0      0      0.0.0.0:8080  0.0.0.0:*       LISTEN\n'
}
` + scriptFunction(t, "x-ui.sh", "is_port_in_use") + `if is_port_in_use "$TEST_PORT"; then printf busy; else printf free; fi
`

	for _, tc := range []struct {
		name, backend, port, want string
	}{
		{"ss listener", "ss", "8080", "busy"},
		{"netstat listener", "netstat", "8080", "busy"},
		{"ss port that ends another port", "ss", "80", "free"},
		{"netstat port that ends another port", "netstat", "80", "free"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), bash, "-c", driver)
			cmd.Env = append(filterEnv(os.Environ(), "TEST_"), "TEST_BACKEND="+tc.backend, "TEST_PORT="+tc.port)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("driver failed: %v\n%s", err, out)
			}
			if got := string(out); got != tc.want {
				t.Errorf("port %s with %s = %q, want %q", tc.port, tc.backend, got, tc.want)
			}
		})
	}
}
