//go:build linux

package xray

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func processSocketInodes(pid int) (map[uint64]struct{}, error) {
	if pid <= 0 {
		return nil, fmt.Errorf("%w: invalid pid %d", ErrSocketOwnershipUnavailable, pid)
	}
	fdDir := fmt.Sprintf("/proc/%d/fd", pid)
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		// An exited pid owns nothing: an exit for the caller to see, not an inspection it cannot run.
		if procShowsExit(pid) {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: read %s: %w", ErrSocketOwnershipUnavailable, fdDir, err)
	}
	inodes := make(map[uint64]struct{}, len(entries))
	for _, entry := range entries {
		target, err := os.Readlink(filepath.Join(fdDir, entry.Name()))
		if err != nil {
			continue
		}
		if !strings.HasPrefix(target, "socket:[") || !strings.HasSuffix(target, "]") {
			continue
		}
		inode, err := strconv.ParseUint(target[len("socket:["):len(target)-1], 10, 64)
		if err == nil && inode != 0 {
			inodes[inode] = struct{}{}
		}
	}
	return inodes, nil
}

// procShowsExit reports a pid that /proc no longer lists, or lists without an address space:
// until such a pid is reaped its fd directory belongs to root, and a non-root panel gets EACCES.
func procShowsExit(pid int) bool {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		_, procErr := os.Stat("/proc/self/stat")
		return procErr == nil && (errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH))
	}
	// vsize is the 23rd field, the 21st after the command name, which may itself hold ")".
	fields := bytes.Fields(stat[bytes.LastIndexByte(stat, ')')+1:])
	return len(fields) > 20 && string(fields[20]) == "0"
}

// VerifyConnectedTCPPeer proves that the peer side of localAddr->remoteAddr belongs to pid.
func VerifyConnectedTCPPeer(pid int, localAddr, remoteAddr *net.TCPAddr) error {
	clientIP, clientPort, ok := tcpAddrToIPPort(localAddr)
	if !ok {
		return fmt.Errorf("%w: invalid local TCP address", ErrXrayEndpointOwnership)
	}
	serverIP, serverPort, ok := tcpAddrToIPPort(remoteAddr)
	if !ok {
		return fmt.Errorf("%w: invalid remote TCP address", ErrXrayEndpointOwnership)
	}
	inodes, err := processSocketInodes(pid)
	if err != nil {
		return err
	}
	if len(inodes) == 0 {
		return fmt.Errorf("%w: pid %d owns no sockets", ErrXrayEndpointOwnership, pid)
	}
	for _, spec := range []struct {
		path string
		ipv6 bool
	}{
		{"/proc/net/tcp", false},
		{"/proc/net/tcp6", true},
	} {
		found, err := matchEstablishedTCPInode(spec.path, spec.ipv6, inodes, serverIP, serverPort, clientIP, clientPort)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) && spec.ipv6 {
				continue
			}
			return fmt.Errorf("%w: %w", ErrSocketOwnershipUnavailable, err)
		}
		if found {
			return nil
		}
	}
	return fmt.Errorf("%w: pid %d does not own %s:%d<-%s:%d", ErrXrayEndpointOwnership, pid, serverIP, serverPort, clientIP, clientPort)
}

// ProcessListeningSockets returns all listening TCP, UDP, and Unix sockets owned by pid.
func ProcessListeningSockets(pid int) ([]OwnedSocket, error) {
	inodes, err := processSocketInodes(pid)
	if err != nil {
		return nil, err
	}
	var out []OwnedSocket
	if len(inodes) == 0 {
		return out, nil
	}
	specs := []struct {
		path, network string
		ipv6, tcp     bool
	}{
		{"/proc/net/tcp", "tcp", false, true},
		{"/proc/net/tcp6", "tcp6", true, true},
		{"/proc/net/udp", "udp", false, false},
		{"/proc/net/udp6", "udp6", true, false},
	}
	for _, spec := range specs {
		sockets, err := parseProcNetInet(spec.path, spec.network, spec.ipv6, spec.tcp, inodes)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) && spec.ipv6 {
				continue
			}
			return nil, fmt.Errorf("%w: %w", ErrSocketOwnershipUnavailable, err)
		}
		out = append(out, sockets...)
	}
	unixSockets, err := parseProcNetUnix("/proc/net/unix", inodes)
	if err == nil {
		out = append(out, unixSockets...)
	}
	return out, nil
}

func matchEstablishedTCPInode(path string, ipv6 bool, inodes map[uint64]struct{}, serverIP netip.Addr, serverPort uint16, clientIP netip.Addr, clientPort uint16) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return false, sc.Err()
	}
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 10 || fields[3] != "01" {
			continue
		}
		inode, err := strconv.ParseUint(fields[9], 10, 64)
		if err != nil {
			continue
		}
		if _, owned := inodes[inode]; !owned {
			continue
		}
		lip, lport, ok := parseProcHexAddr(fields[1], ipv6)
		if !ok || lport != serverPort || lip.Unmap() != serverIP {
			continue
		}
		rip, rport, ok := parseProcHexAddr(fields[2], ipv6)
		if !ok || rport != clientPort || rip.Unmap() != clientIP {
			continue
		}
		return true, nil
	}
	return false, sc.Err()
}

func parseProcNetInet(path, network string, ipv6, tcp bool, inodes map[uint64]struct{}) ([]OwnedSocket, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var sockets []OwnedSocket
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return nil, sc.Err()
	}
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 10 {
			continue
		}
		if tcp {
			if fields[3] != "0A" {
				continue
			}
		} else if fields[3] != "07" {
			continue
		}
		inode, err := strconv.ParseUint(fields[9], 10, 64)
		if err != nil {
			continue
		}
		if _, owned := inodes[inode]; !owned {
			continue
		}
		lip, lport, ok := parseProcHexAddr(fields[1], ipv6)
		if !ok || lport == 0 {
			continue
		}
		sockets = append(sockets, OwnedSocket{
			Network:   network,
			LocalIP:   lip,
			LocalPort: lport,
			Listening: true,
		})
	}
	return sockets, sc.Err()
}

func parseProcNetUnix(path string, inodes map[uint64]struct{}) ([]OwnedSocket, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var sockets []OwnedSocket
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return nil, sc.Err()
	}
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 8 {
			continue
		}
		inode, err := strconv.ParseUint(fields[6], 10, 64)
		if err != nil {
			continue
		}
		if _, owned := inodes[inode]; !owned {
			continue
		}
		// Listening stream sockets carry flags 00010000 and state 01 (SS_UNCONNECTED).
		if fields[5] != "01" || (fields[3] != "00010000" && fields[4] != "0002") {
			continue
		}
		sockets = append(sockets, OwnedSocket{
			Network:   "unix",
			UnixPath:  fields[7],
			Listening: true,
		})
	}
	return sockets, sc.Err()
}

func parseProcHexAddr(raw string, ipv6 bool) (netip.Addr, uint16, bool) {
	ipHex, portHex, ok := strings.Cut(raw, ":")
	if !ok {
		return netip.Addr{}, 0, false
	}
	port64, err := strconv.ParseUint(portHex, 16, 16)
	if err != nil {
		return netip.Addr{}, 0, false
	}
	b, err := hex.DecodeString(ipHex)
	if err != nil {
		return netip.Addr{}, 0, false
	}
	if !ipv6 {
		if len(b) != 4 {
			return netip.Addr{}, 0, false
		}
		var ip4 [4]byte
		binary.NativeEndian.PutUint32(ip4[:], binary.BigEndian.Uint32(b))
		return netip.AddrFrom4(ip4), uint16(port64), true
	}
	if len(b) != 16 {
		return netip.Addr{}, 0, false
	}
	var raw16 [16]byte
	for word := 0; word < 16; word += 4 {
		binary.NativeEndian.PutUint32(raw16[word:word+4], binary.BigEndian.Uint32(b[word:word+4]))
	}
	return netip.AddrFrom16(raw16), uint16(port64), true
}
