package amneziawgkern

import (
	"context"
	"errors"
	"strings"
)

// HasClient pairs the running peer keys with panel-owned configuration.
func (m *Manager) HasClient(ctx context.Context, email string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids, err := ownedConfigIDs(m.confDir)
	if err != nil {
		return false, err
	}
	check := make(map[int]struct{}, len(ids)+len(m.ifaces))
	for _, id := range ids {
		check[id] = struct{}{}
	}
	for id := range m.ifaces {
		check[id] = struct{}{}
	}
	for id := range check {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		name := ownedInterfaceName(id)
		if !m.host.linkExists(name) {
			continue
		}
		peers, err := m.host.run("", "awg", "show", name, "peers")
		if err != nil {
			return false, errors.New("cannot verify running kernel AmneziaWG peers")
		}
		config, _, err := readOwnedConfig(m.confDir, id)
		if err != nil {
			return false, err
		}
		names := kernelPeerNames(config)
		var applied map[string]string
		if mg := m.ifaces[id]; mg != nil {
			applied = kernelPeerNames(mg.spec.conf)
		}
		for _, key := range strings.Fields(peers) {
			persistedLabel, persisted := names[key]
			appliedLabel, tracked := applied[key]
			if !persisted && !tracked {
				return false, errors.New("running kernel AmneziaWG peer has no owned identity")
			}
			if persistedLabel == email || appliedLabel == email {
				return true, nil
			}
		}
	}
	return false, ctx.Err()
}

func kernelPeerNames(config string) map[string]string {
	names := make(map[string]string)
	var label string
	var peer bool
	for line := range strings.SplitSeq(config, "\n") {
		switch {
		case line == "[Peer]":
			peer, label = true, ""
		case peer && strings.HasPrefix(line, "# "):
			label = strings.TrimPrefix(line, "# ")
		case peer && strings.HasPrefix(line, "PublicKey = "):
			names[strings.TrimPrefix(line, "PublicKey = ")] = label
			peer = false
		}
	}
	return names
}
