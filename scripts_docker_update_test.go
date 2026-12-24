package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUpdateChecksServiceUnitBeforeInstallingPackages(t *testing.T) {
	bash := requireBash(t)
	source, err := os.ReadFile("update.sh")
	if err != nil {
		t.Fatal(err)
	}
	const entry = "\necho -e \"${green}Running...${plain}\"\n"
	_, body, ok := strings.Cut(string(source), entry)
	if !ok {
		t.Fatal("update.sh: missing entry point")
	}
	driver := `red= green= plain= curl_bin=curl
xui_folder="$TEST_ROOT/x-ui" xui_service="$TEST_ROOT/systemd" release="$TEST_RELEASE"
load_xui_env() { :; }
normalize_xui_folder() { printf '%s\n' "$1"; }
require_writable_update_paths() { :; }
install_base() { echo "packages installed"; }
update_x-ui() { echo "update started"; }
` + scriptFunction(t, "update.sh", "_fail") + scriptFunction(t, "update.sh", "prepare_update_environment") +
		scriptFunction(t, "update.sh", "require_service_unit") + body
	driver = strings.NewReplacer(
		"/etc/init.d/x-ui", "$TEST_ROOT/init.d/x-ui",
		"/.dockerenv", "$TEST_ROOT/.dockerenv",
		"/run/.containerenv", "$TEST_ROOT/.containerenv",
	).Replace(driver)

	for _, tc := range []struct {
		name, release, unit, marker, inDocker, want string
		wantExit                                    int
	}{
		{"official image", "alpine", "", "", "true", "docker compose pull", 2},
		{"official image with stale alpine unit", "alpine", "init.d/x-ui", ".dockerenv", "true", "docker compose pull", 2},
		{"official image with stale systemd unit", "ubuntu", "systemd/x-ui.service", ".dockerenv", "true", "docker compose pull", 2},
		{"dockerenv marker without a unit", "alpine", "", ".dockerenv", "", "docker compose pull", 2},
		{"containerenv marker without a unit", "ubuntu", "", ".containerenv", "", "docker compose pull", 2},
		{"init-bearing container with dockerenv and systemd unit", "ubuntu", "systemd/x-ui.service", ".dockerenv", "", "packages installed\nupdate started\n", 0},
		{"init-bearing container with containerenv and alpine unit", "alpine", "init.d/x-ui", ".containerenv", "", "packages installed\nupdate started\n", 0},
		{"alpine host without a unit", "alpine", "", "", "", "ERROR: x-ui service unit not installed.", 2},
		{"systemd host without a unit", "ubuntu", "", "", "", "ERROR: x-ui service unit not installed.", 2},
		{"alpine install", "alpine", "init.d/x-ui", "", "", "packages installed\nupdate started\n", 0},
		{"systemd install", "ubuntu", "systemd/x-ui.service", "", "", "packages installed\nupdate started\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.unit != "" {
				path := filepath.Join(dir, tc.unit)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.marker != "" {
				if err := os.WriteFile(filepath.Join(dir, tc.marker), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bash, "-c", driver)
			cmd.Env = append(filterEnv(os.Environ(), "XUI_", "TEST_"),
				"TEST_ROOT="+dir, "TEST_RELEASE="+tc.release, "XUI_IN_DOCKER="+tc.inDocker)
			out, err := cmd.CombinedOutput()
			exit := 0
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				exit = exitErr.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if exit != tc.wantExit || !strings.Contains(string(out), tc.want) {
				t.Fatalf("exit = %d, want %d with %q in:\n%s", exit, tc.wantExit, tc.want, out)
			}
			if tc.wantExit != 0 && strings.Contains(string(out), "packages installed") {
				t.Fatalf("packages were installed before the update was refused:\n%s", out)
			}
		})
	}
}

func TestMenuRefusesInPlaceUpdateInDockerImage(t *testing.T) {
	bash := requireBash(t)
	source, err := os.ReadFile("x-ui.sh")
	if err != nil {
		t.Fatal(err)
	}
	var guard string
	if strings.Contains(string(source), "\nrefuse_update_in_docker_image() {\n") {
		guard = scriptFunction(t, "x-ui.sh", "refuse_update_in_docker_image")
	}
	for _, fn := range []string{"update", "update_dev", "legacy_version"} {
		t.Run(fn, func(t *testing.T) {
			driver := `red= plain=
LOGE() { echo "$*"; }
LOGI() { echo "$*"; }
confirm() { return 0; }
before_show_menu() { :; }
curl() { printf 'echo "script ran"\n'; }
` + guard + scriptFunction(t, "x-ui.sh", fn) + fn + " 0\n"
			for _, tc := range []struct {
				name, inDocker, want, reject string
				wantFail                     bool
			}{
				{"image", "true", "docker compose pull", "script ran", true},
				{"host", "", "script ran", "docker compose pull", false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
					defer cancel()
					cmd := exec.CommandContext(ctx, bash, "-c", driver)
					cmd.Stdin = strings.NewReader("2.4.0\n")
					cmd.Env = append(filterEnv(os.Environ(), "XUI_"), "XUI_IN_DOCKER="+tc.inDocker)
					out, err := cmd.CombinedOutput()
					if !strings.Contains(string(out), tc.want) || strings.Contains(string(out), tc.reject) {
						t.Fatalf("want %q and not %q in:\n%s", tc.want, tc.reject, out)
					}
					if (err != nil) != tc.wantFail {
						t.Fatalf("err = %v, want failure %v\n%s", err, tc.wantFail, out)
					}
				})
			}
		})
	}
}
