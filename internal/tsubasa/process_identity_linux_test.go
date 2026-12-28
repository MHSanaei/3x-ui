//go:build linux

package tsubasa

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func fixtureProcStat(pid int, ticks uint64) string {
	fields := make([]string, 20)
	fields[0] = "S"
	for i := 1; i < len(fields); i++ {
		fields[i] = "1"
	}
	fields[19] = strconv.FormatUint(ticks, 10)
	return fmt.Sprintf("%d (name with spaces and ) chars) %s\n", pid, strings.Join(fields, " "))
}

func TestProcessIdentityStartTicks(t *testing.T) {
	if got, err := parseProcStartTicks(fixtureProcStat(42, 555), 42); err != nil || got != 555 {
		t.Fatalf("valid proc stat rejected: %v", err)
	}
	for _, row := range []string{
		fixtureProcStat(43, 555), fixtureProcStat(42, 0), "42 (truncated) S 1 2", "42 no parentheses",
		strings.Replace(fixtureProcStat(42, 555), " S ", " broken ", 1),
	} {
		if _, err := parseProcStartTicks(row, 42); err == nil {
			t.Fatalf("malformed stat accepted: %q", row)
		}
	}
}

func TestProcessIdentityPIDNamespace(t *testing.T) {
	if !validPIDNamespace("pid:[4026531836]") {
		t.Fatal("canonical namespace rejected")
	}
	for _, bad := range []string{"", "pid:[]", "pid:[0]", "pid:[00042]", "pid:[+42]", "net:[42]", "pid:[18446744073709551616]", "pid:[42] ", "pid:[42"} {
		if validPIDNamespace(bad) {
			t.Fatalf("invalid namespace accepted: %q", bad)
		}
	}
	if !procStatusHasSinglePID("Name:\tself\nNSpid:\t42\n") {
		t.Fatal("single proc namespace rejected")
	}
	for _, bad := range []string{"", "NSpid:\t0\n", "NSpid:\t+4\n", "NSpid:\t4\t42\n", "NSpid:\t4\nNSpid:\t5\n", "NSpid:\tfoo\n"} {
		if procStatusHasSinglePID(bad) {
			t.Fatalf("ambiguous proc mount accepted: %q", bad)
		}
	}
}

func TestOwnedProcessGoneFixture(t *testing.T) {
	root := t.TempDir()
	const oldBoot = "11111111-1111-4111-8111-111111111111"
	const newBoot = "22222222-2222-4222-8222-222222222222"
	bootPath := filepath.Join(root, "sys", "kernel", "random", "boot_id")
	statPath := filepath.Join(root, "42", "stat")
	nsPath := filepath.Join(root, "self", "ns", "pid")
	statusPath := filepath.Join(root, "self", "status")
	const ns = "pid:[4026531836]"
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := func(value string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(nsPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(nsPath); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := os.Symlink(value, nsPath); err != nil {
			t.Fatal(err)
		}
	}
	id := ProcessIdentity{BootID: oldBoot, PIDNamespace: ns, PID: 42, StartTicks: 555}
	link(ns)
	write(statusPath, "NSpid:\t77\n")
	write(bootPath, oldBoot+"\n")
	write(statPath, fixtureProcStat(42, 555))
	assert := func(wantGone, wantError bool) {
		t.Helper()
		got, err := ownedProcessGoneAt(root, id)
		if got != wantGone || (err != nil) != wantError {
			t.Fatalf("gone=%v err=%v want=%v/%v", got, err, wantGone, wantError)
		}
	}
	assert(false, false)
	write(statPath, fixtureProcStat(42, 556))
	assert(true, false)
	write(statPath, "42 (malformed) S")
	assert(false, true)
	if err := os.Remove(statPath); err != nil {
		t.Fatal(err)
	}
	assert(true, false)
	// A missing PID is not evidence of death from another or inherited
	// namespace, even though the boot ID has not changed.
	link("pid:[4026539999]")
	assert(false, true)
	link(ns)
	write(statusPath, "NSpid:\t1234\t77\n")
	assert(false, true)
	write(statusPath, "NSpid:\t77\n")
	if err := os.Remove(nsPath); err != nil {
		t.Fatal(err)
	}
	assert(false, true)
	link(ns)
	id.PIDNamespace = ""
	assert(false, true)
	id.PIDNamespace = "not-a-namespace"
	assert(false, true)
	id.PIDNamespace = ns
	assert(true, false)
	write(bootPath, "malformed-boot")
	assert(false, true)
	write(bootPath, newBoot)
	assert(true, false)
	id.PIDNamespace = ""
	assert(true, false)
	id.PID = 0
	assert(false, true)
}
