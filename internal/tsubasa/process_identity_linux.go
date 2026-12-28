//go:build linux

package tsubasa

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

func readBootIDAt(procRoot string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(procRoot, "sys", "kernel", "random", "boot_id"))
	if err != nil {
		return "", errors.New("cannot read Linux boot identity")
	}
	value := strings.TrimSpace(string(raw))
	parsed, err := uuid.Parse(value)
	if err != nil || parsed == uuid.Nil || parsed.String() != value {
		return "", errors.New("invalid Linux boot identity")
	}
	return value, nil
}

// readPIDNamespaceAt verifies the proc PID namespace and rejects inherited ancestor proc mounts.
// NSpid has one ID per namespace, starting at the procfs mount namespace.
func readPIDNamespaceAt(procRoot string) (string, error) {
	self, err := os.Readlink(filepath.Join(procRoot, "self", "ns", "pid"))
	if err != nil || !validPIDNamespace(self) {
		return "", errors.New("cannot read Linux PID namespace")
	}
	status, err := os.ReadFile(filepath.Join(procRoot, "self", "status"))
	if err != nil || !procStatusHasSinglePID(string(status)) {
		return "", errors.New("Linux proc namespace could not be verified")
	}
	return self, nil
}

func procStatusHasSinglePID(status string) bool {
	found := false
	for _, line := range strings.Split(status, "\n") {
		if !strings.HasPrefix(line, "NSpid:") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "NSpid:"))
		if found || len(fields) != 1 {
			return false
		}
		pid, err := strconv.ParseUint(fields[0], 10, 32)
		if err != nil || pid == 0 || strconv.FormatUint(pid, 10) != fields[0] {
			return false
		}
		found = true
	}
	return found
}

// Linux proc stat comm may contain spaces and parentheses: use the last closing parenthesis.
// Field 22 (starttime) is index 19 after field 2; ignore all other details.
func parseProcStartTicks(data string, pid int) (uint64, error) {
	bad := errors.New("invalid Linux process start identity")
	open, close := strings.IndexByte(data, '('), strings.LastIndexByte(data, ')')
	if open <= 0 || close <= open || strings.TrimSpace(data[:open]) != strconv.Itoa(pid) {
		return 0, bad
	}
	fields := strings.Fields(data[close+1:])
	if len(fields) <= 19 || len(fields[0]) != 1 || !strings.Contains("RSDZTWtXxKWPIN", fields[0]) {
		return 0, bad
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil || ticks == 0 {
		return 0, bad
	}
	return ticks, nil
}

func readStartTicksAt(procRoot string, pid int) (uint64, error) {
	if pid <= 0 {
		return 0, errors.New("invalid Linux process identifier")
	}
	raw, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, err
	}
	return parseProcStartTicks(string(raw), pid)
}

func readOwnedProcessIdentity(pid int) (ProcessIdentity, error) {
	boot, err := readBootIDAt("/proc")
	if err != nil {
		return ProcessIdentity{}, err
	}
	ns, err := readPIDNamespaceAt("/proc")
	if err != nil {
		return ProcessIdentity{}, err
	}
	ticks, err := readStartTicksAt("/proc", pid)
	if err != nil {
		return ProcessIdentity{}, errors.New("cannot read owned Tsubasa process identity")
	}
	id := ProcessIdentity{BootID: boot, PIDNamespace: ns, PID: pid, StartTicks: ticks}
	if !id.valid() {
		return ProcessIdentity{}, errors.New("invalid owned Tsubasa process identity")
	}
	return id, nil
}

// OwnedProcessGone proves old boot, missing PID or reused start tick in the same namespace.
// Unknown evidence fails closed; never signal or scan processes.
func OwnedProcessGone(identity ProcessIdentity) (bool, error) {
	return ownedProcessGoneAt("/proc", identity)
}

func ownedProcessGoneAt(procRoot string, identity ProcessIdentity) (bool, error) {
	if !identity.validBase() {
		return false, errors.New("invalid saved Tsubasa process identity")
	}
	boot, err := readBootIDAt(procRoot)
	if err != nil {
		return false, err
	}
	if boot != identity.BootID {
		return true, nil
	}
	ns, err := readPIDNamespaceAt(procRoot)
	if err != nil || ns != identity.PIDNamespace || !validPIDNamespace(identity.PIDNamespace) {
		return false, errors.New("cannot verify prior Tsubasa PID namespace")
	}
	ticks, err := readStartTicksAt(procRoot, identity.PID)
	if os.IsNotExist(err) {
		// A procfs disappearance is not proof: verify the readable boot identity
		// again before accepting a missing PID as gone.
		currentBoot, e := readBootIDAt(procRoot)
		if e != nil || currentBoot != boot {
			return false, errors.New("cannot reconfirm Linux boot identity")
		}
		currentNS, e := readPIDNamespaceAt(procRoot)
		if e != nil || currentNS != ns {
			return false, errors.New("cannot reconfirm Linux PID namespace")
		}
		return true, nil
	}
	if err != nil {
		return false, errors.New("cannot verify prior Tsubasa process identity")
	}
	return ticks != identity.StartTicks, nil
}
