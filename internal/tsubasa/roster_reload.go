package tsubasa

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// rosterOnlyChange requires every non-roster setting to remain identical.
func rosterOnlyChange(previous, desired Config) bool {
	previous.Clients, desired.Clients = nil, nil
	return reflect.DeepEqual(previous, desired)
}

type rosterChange struct{ added, changed, removed []string }

func expectedRosterChange(previous, desired []Client) rosterChange {
	old := make(map[string]Client, len(previous))
	next := make(map[string]Client, len(desired))
	var diff rosterChange
	for _, c := range previous {
		old[c.Name] = c
	}
	for _, c := range desired {
		next[c.Name] = c
		if prior, ok := old[c.Name]; !ok {
			diff.added = append(diff.added, c.Name)
		} else if prior != c {
			diff.changed = append(diff.changed, c.Name)
		}
	}
	for _, c := range previous {
		if _, ok := next[c.Name]; !ok {
			diff.removed = append(diff.removed, c.Name)
		}
	}
	return diff
}

func samePeerSet(a, b []string) bool {
	left, right := slices.Clone(a), slices.Clone(b)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right)
}

func (r rosterChange) matches(result ControlReloadResult) bool {
	return samePeerSet(r.added, result.Added) &&
		samePeerSet(r.changed, result.Changed) &&
		samePeerSet(r.removed, result.Removed)
}

func rosterPeerNamesMatch(clients []Client, users []ControlUser) bool {
	if len(clients) != len(users) {
		return false
	}
	names := make(map[string]bool, len(clients))
	for _, c := range clients {
		names[c.Name] = true
	}
	for _, user := range users {
		if !names[user.Name] {
			return false
		}
		delete(names, user.Name)
	}
	return len(names) == 0
}

// renderPeerRoster preserves the official TOML array and escaped credentials.
// Only validated Client entries are accepted by Prepare or reloadRoster.
func renderPeerRoster(clients []Client) string {
	var peers strings.Builder
	for _, cl := range clients {
		ips := strconv.Quote(cl.IP)
		if cl.IPv6 != "" {
			ips += ", " + strconv.Quote(cl.IPv6)
		}
		fmt.Fprintf(&peers, "[%s]\npassword = %s\nips = [%s]\n\n", cl.Name, strconv.Quote(cl.Password), ips)
	}
	return peers.String()
}

func replaceOwnedPeers(p *Prepared, contents string) error {
	if p == nil || !filepath.IsAbs(p.Dir) ||
		filepath.Join(p.Dir, "peers.toml") != p.PeersPath {
		return errors.New("invalid Tsubasa peers path")
	}
	dir, err := os.Lstat(p.Dir)
	if err != nil || !dir.IsDir() || dir.Mode().Perm()&0o077 != 0 {
		return errors.New("Tsubasa peers directory is not private")
	}
	prev, err := os.Lstat(p.PeersPath)
	if err != nil || !prev.Mode().IsRegular() || prev.Mode().Perm()&0o077 != 0 {
		return errors.New("Tsubasa peers file is not private")
	}
	file, err := os.CreateTemp(p.Dir, ".peers-")
	if err != nil {
		return errors.New("cannot prepare Tsubasa peers file")
	}
	temp := file.Name()
	defer os.Remove(temp)
	if _, err = file.WriteString(contents); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		return errors.New("cannot persist Tsubasa peers file")
	}
	if err := os.Rename(temp, p.PeersPath); err != nil {
		return errors.New("cannot replace Tsubasa peers file")
	}
	handle, err := os.Open(p.Dir)
	if err != nil {
		return errors.New("cannot open Tsubasa peers directory")
	}
	defer handle.Close()
	if err := handle.Sync(); err != nil {
		return errors.New("cannot persist Tsubasa peers directory")
	}
	return nil
}

// reloadRoster may be called only while the controller owns a healthy process.
// Any error after a requested replacement must stop that process. An uncertain
// POST cannot be retried safely, and old credentials must not remain serving.
func (p *Prepared) reloadRoster(ctx context.Context, desired Config) (ControlReloadResult, error) {
	var empty ControlReloadResult
	if ctx == nil || p == nil || !rosterOnlyChange(p.Config, desired) {
		return empty, errors.New("Tsubasa reload requires unchanged server settings")
	}
	if err := desired.Validate(); err != nil {
		return empty, err
	}
	diff := expectedRosterChange(p.Config.Clients, desired.Clients)
	if len(diff.added)+len(diff.changed)+len(diff.removed) == 0 {
		return empty, nil
	}
	if err := replaceOwnedPeers(p, renderPeerRoster(desired.Clients)); err != nil {
		return empty, err
	}
	ack, err := p.PostReload(ctx)
	if err != nil || !diff.matches(ack) {
		return empty, errors.New("Tsubasa reload acknowledgement did not match requested roster")
	}
	users, err := p.ReadUsers(ctx)
	if err != nil || !rosterPeerNamesMatch(desired.Clients, users) {
		return empty, errors.New("Tsubasa reloaded roster was not confirmed")
	}
	p.Config = desired
	return ack, nil
}
