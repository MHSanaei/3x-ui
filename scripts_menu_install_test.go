package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

var menuFunctionPattern = regexp.MustCompile(`(?ms)^[A-Za-z0-9_]+\(\) \{ ?\n.*?^\}\n`)

const menuInstallStubs = `#!/bin/bash
name=${0##*/}
case "$name" in
    install)
        echo "install $*" >> "$TEST_DIR/events"
        if [[ "$1" == -d ]]; then mkdir -p "${@: -1}"; else cp "${@: -2:1}" "${@: -1}"; fi
        ;;
    curl)
        case "$*" in
            *3x-ui/main/install.sh*) echo "panel installer" >> "$TEST_DIR/events" ;;
            *releases/latest*) echo '{}' ;;
            *) while [[ "$1" != -o ]]; do shift; done; cp "$TEST_DIR/release.tar.gz" "$2" ;;
        esac
        ;;
    jq)
        case "$*" in
            *tag_name*) echo 1.0.15 ;;
            *checksum*) ;;
            *digest*) echo "sha256:$(sha256sum < "$TEST_DIR/release.tar.gz" | cut -d ' ' -f 1)" ;;
            *) echo https://example.invalid/librespeed.tar.gz ;;
        esac
        ;;
    id) echo 0 ;;
esac
`

// Loads every menu function at once, as the real script does, so that one named
// after a system tool shadows it here too.
func TestMenuUsesTheInstallTool(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal("bash is required for the menu regression tests")
	}
	source, err := os.ReadFile("x-ui.sh")
	if err != nil {
		t.Fatal(err)
	}
	functions := strings.Join(menuFunctionPattern.FindAllString(string(source), -1), "")

	for _, tc := range []struct {
		name, release, call, input, event, file, content string
	}{
		{
			name: "librespeed binary", release: "ubuntu", call: "run_librespeed", input: "2\n",
			event: "-o root -g root -m 0755 ", file: "librespeed-cli", content: "librespeed\n",
		},
		{
			name: "postgres settings", release: "ubuntu", call: "pg_write_env postgres://db",
			event: "-d -m 755 ", file: "default/x-ui", content: "XUI_DB_TYPE=postgres\nXUI_DB_DSN=postgres://db\n",
		},
		{
			name: "openSUSE data directory", release: "opensuse-leap", call: "pg_install_local",
			event: "-d -o postgres -g postgres -m 700 ", file: "pgsql/data",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			if err := os.Mkdir(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"install", "curl", "jq", "id", "runuser", "zypper", "su", "sudo", "systemctl", "psql"} {
				if err := os.WriteFile(filepath.Join(bin, name), []byte(menuInstallStubs), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "librespeed-cli"), []byte("librespeed\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			archive := filepath.Join(dir, "release.tar.gz")
			if out, err := exec.Command("tar", "-czf", archive, "-C", dir, "librespeed-cli").CombinedOutput(); err != nil {
				t.Fatalf("tar: %v\n%s", err, out)
			}
			if err := os.Remove(filepath.Join(dir, "librespeed-cli")); err != nil {
				t.Fatal(err)
			}

			body := strings.NewReplacer(
				"/usr/local/bin/librespeed-cli", filepath.Join(dir, "librespeed-cli"),
				"/usr/bin/librespeed-cli", filepath.Join(dir, "old-librespeed-cli"),
				"/etc/default/x-ui", filepath.Join(dir, "default/x-ui"),
				"/var/lib/pgsql", filepath.Join(dir, "pgsql"),
			).Replace(functions)
			driver := "\nred= green= yellow= blue= plain=\nLOGE() { :; }\nsleep() { :; }\nrelease=" + tc.release + "\n" + tc.call + "\n"
			menu := filepath.Join(dir, "menu.sh")
			if err := os.WriteFile(menu, []byte(body+driver), 0o644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(bash, menu)
			cmd.Env = append(os.Environ(), "TEST_DIR="+dir, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			cmd.Stdin = strings.NewReader(tc.input)
			out, runErr := cmd.CombinedOutput()

			events, _ := os.ReadFile(filepath.Join(dir, "events"))
			if got := string(events); strings.Count(got, "\n") != 1 || !strings.HasPrefix(got, "install "+tc.event) {
				t.Errorf("events = %q, want one install %scall (%v)\n%s", got, tc.event, runErr, out)
			}
			target := filepath.Join(dir, tc.file)
			if tc.content == "" {
				if info, err := os.Stat(target); err != nil || !info.IsDir() {
					t.Errorf("directory %s was not created: %v", tc.file, err)
				}
				return
			}
			if got, err := os.ReadFile(target); err != nil || string(got) != tc.content {
				t.Errorf("%s = %q, %v, want %q", tc.file, got, err, tc.content)
			}
		})
	}
}
