package geodata

import (
	"bufio"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	core "github.com/xtls/xray-core/common/geodata"
	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/util/netsafe"
)

const (
	maxAdGuardBytes = 16 << 20
	maxAdGuardRules = 400000
)

// CompileAdGuard converts the domain-only subset of a DNS filter into a geosite database.
func CompileAdGuard(r io.Reader) ([]byte, error) {
	limited := &io.LimitedReader{R: r, N: maxAdGuardBytes + 1}
	scanner := bufio.NewScanner(limited)
	blocked := make(map[string]core.Domain_Type)
	allowed := make(map[string]bool)
	for scanner.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(scanner.Text(), "\ufeff"))
		if strings.ContainsRune(line, '\x00') || strings.HasPrefix(line, "<") {
			return nil, errors.New("expected a text filter list")
		}
		line, exception := strings.CutPrefix(line, "@@")
		host, kind := adGuardDomain(line)
		if host == "" {
			continue
		}
		if exception {
			allowed[host] = true
		} else if blocked[host] != core.Domain_Domain {
			blocked[host] = kind
		}
		if len(blocked)+len(allowed) > maxAdGuardRules {
			return nil, errors.New("filter list exceeds 400000 rules")
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read filter list: %w", err)
	}
	if limited.N == 0 {
		return nil, errors.New("filter list exceeds 16 MiB")
	}

	// A geosite cannot express a hole in a suffix. Drop overlapping suffixes
	// instead of forcing an exception through a different outbound.
	for host := range allowed {
		for parent := parentDomain(host); parent != ""; parent = parentDomain(parent) {
			if blocked[parent] == core.Domain_Domain {
				delete(blocked, parent)
			}
		}
	}
	site := &core.GeoSite{}
	digest := sha256.New()
	for _, host := range slices.Sorted(maps.Keys(blocked)) {
		if len(allowed) > 0 && adGuardAllowed(host, allowed) {
			continue
		}
		kind := blocked[host]
		site.Domain = append(site.Domain, &core.Domain{Type: kind, Value: host})
		digest.Write([]byte{byte(kind)})
		_, _ = io.WriteString(digest, host)
	}
	if len(site.Domain) == 0 {
		return nil, errors.New("filter list has no supported blocking rules")
	}
	// Xray's matcher cache is keyed by file and category, even across hot reloads.
	site.Code = fmt.Sprintf("BLOCK-%X", digest.Sum(nil)[:12])
	return proto.Marshal(&core.GeoSiteList{Entry: []*core.GeoSite{site}})
}

func parentDomain(host string) string {
	_, parent, _ := strings.Cut(host, ".")
	return parent
}

func adGuardAllowed(host string, allowed map[string]bool) bool {
	for ; host != ""; host = parentDomain(host) {
		if allowed[host] {
			return true
		}
	}
	return false
}

func adGuardDomain(line string) (string, core.Domain_Type) {
	kind := core.Domain_Full
	switch {
	case line == "", strings.HasPrefix(line, "!"), strings.HasPrefix(line, "#"), strings.HasPrefix(line, "["):
		return "", 0
	case strings.HasPrefix(line, "||") && strings.HasSuffix(line, "^"):
		line = line[2 : len(line)-1]
		kind = core.Domain_Domain
	case strings.ContainsAny(line, " \t"):
		before, _, _ := strings.Cut(line, "#")
		fields := strings.Fields(before)
		if len(fields) != 2 || (fields[0] != "0.0.0.0" && fields[0] != "127.0.0.1" && fields[0] != "::") {
			return "", 0
		}
		line = fields[1]
	}
	host := strings.ToLower(strings.TrimSuffix(line, "."))
	if !strings.Contains(host, ".") || strings.Trim(host, "0123456789.") == "" {
		return "", 0
	}
	if normalized, err := netsafe.NormalizeHost(host); err != nil || normalized != host || strings.Contains(host, ":") {
		return "", 0
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) > 63 {
			return "", 0
		}
	}
	return host, kind
}
