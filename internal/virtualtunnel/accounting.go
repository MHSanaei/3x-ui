package virtualtunnel

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
)

type OpenVPNClientUsage struct {
	Email    string
	Up, Down int64
}

type OpenVPNUsage struct {
	InboundID int
	Tag       string
	Up, Down  int64
	Clients   []OpenVPNClientUsage
}

type openVPNSession struct {
	Key      string
	Email    string
	BytesIn  int64
	BytesOut int64
}

var usageMu sync.Mutex
var lastOpenVPNSessions = map[int]map[string]openVPNSession{}

func parseOpenVPNSessions(raw string) (map[string]openVPNSession, error) {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	headerSeen := false
	endSeen := false
	sessions := map[string]openVPNSession{}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Common Name,Real Address,Bytes Received,Bytes Sent,Connected Since") {
			headerSeen = true
			continue
		}
		if trimmed == "END" {
			endSeen = true
			break
		}
		if !headerSeen {
			continue
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "ROUTING TABLE") || strings.HasPrefix(trimmed, "GLOBAL STATS") {
			if trimmed != "" {
				headerSeen = false
			}
			continue
		}
		parts := strings.SplitN(trimmed, ",", 5)
		if len(parts) != 5 {
			continue
		}
		rx, err1 := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 64)
		tx, err2 := strconv.ParseInt(strings.TrimSpace(parts[3]), 10, 64)
		if err1 != nil || err2 != nil || strings.TrimSpace(parts[0]) == "" {
			continue
		}
		key := parts[1] + "\x00" + parts[4]
		sessions[key] = openVPNSession{Key: key, Email: strings.TrimSpace(parts[0]), BytesIn: rx, BytesOut: tx}
	}
	if !endSeen {
		return nil, fmt.Errorf("incomplete OpenVPN status file")
	}
	return sessions, nil
}

func openVPNUsageDelta(previous, current map[string]openVPNSession) (map[string]OpenVPNClientUsage, int64, int64) {
	byEmail := map[string]OpenVPNClientUsage{}
	var up, down int64
	for key, session := range current {
		prior, ok := previous[key]
		if !ok {
			continue
		}
		deltaIn := session.BytesIn - prior.BytesIn
		deltaOut := session.BytesOut - prior.BytesOut
		if deltaIn < 0 {
			deltaIn = 0
		}
		if deltaOut < 0 {
			deltaOut = 0
		}
		if deltaIn == 0 && deltaOut == 0 {
			continue
		}
		client := byEmail[session.Email]
		client.Email = session.Email
		client.Up += deltaIn
		client.Down += deltaOut
		byEmail[session.Email] = client
		up += deltaIn
		down += deltaOut
	}
	return byEmail, up, down
}

// CollectOpenVPNUsage reads OpenVPN status snapshots and returns byte deltas since the last call.
func CollectOpenVPNUsage() ([]OpenVPNUsage, error) {
	if database.GetDB() == nil {
		return nil, nil
	}
	var rows []struct {
		Id  int
		Tag string
	}
	if err := database.GetDB().Table("inbounds").Select("id, tag").Where("protocol = ? AND enable = ?", "openvpn", true).Order("id").Scan(&rows).Error; err != nil {
		return nil, err
	}
	usageMu.Lock()
	defer usageMu.Unlock()
	enabled := make(map[int]bool, len(rows))
	result := make([]OpenVPNUsage, 0, len(rows))
	for _, row := range rows {
		enabled[row.Id] = true
		raw, err := os.ReadFile(filepath.Join(tunnelDir(row.Id), "status.log"))
		if err != nil {
			continue
		}
		sessions, err := parseOpenVPNSessions(string(raw))
		if err != nil {
			continue
		}
		previous := lastOpenVPNSessions[row.Id]
		byEmail, up, down := openVPNUsageDelta(previous, sessions)
		lastOpenVPNSessions[row.Id] = sessions
		clients := make([]OpenVPNClientUsage, 0, len(byEmail))
		for _, client := range byEmail {
			clients = append(clients, client)
		}
		if up == 0 && down == 0 {
			continue
		}
		result = append(result, OpenVPNUsage{InboundID: row.Id, Tag: row.Tag, Up: up, Down: down, Clients: clients})
	}
	for id := range lastOpenVPNSessions {
		if !enabled[id] {
			delete(lastOpenVPNSessions, id)
		}
	}
	return result, nil
}

// OpenVPNOnline returns currently connected OpenVPN emails and their inbound tags.
func OpenVPNOnline() ([]string, []string, error) {
	if database.GetDB() == nil {
		return nil, nil, nil
	}
	var rows []struct {
		Id  int
		Tag string
	}
	if err := database.GetDB().Table("inbounds").Select("id, tag").Where("protocol = ? AND enable = ?", "openvpn", true).Order("id").Scan(&rows).Error; err != nil {
		return nil, nil, err
	}
	emailSet := map[string]struct{}{}
	tags := make([]string, 0, len(rows))
	for _, row := range rows {
		raw, err := os.ReadFile(filepath.Join(tunnelDir(row.Id), "status.log"))
		if err != nil {
			continue
		}
		sessions, err := parseOpenVPNSessions(string(raw))
		if err != nil || len(sessions) == 0 {
			continue
		}
		tags = append(tags, row.Tag)
		for _, session := range sessions {
			if session.Email != "" {
				emailSet[session.Email] = struct{}{}
			}
		}
	}
	emails := make([]string, 0, len(emailSet))
	for email := range emailSet {
		emails = append(emails, email)
	}
	return emails, tags, nil
}
