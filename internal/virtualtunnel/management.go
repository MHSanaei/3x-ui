package virtualtunnel

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"time"
)

const (
	openVPNManagementSocketName = "management.sock"
	openVPNManagementTimeout    = 2 * time.Second
	maxOpenVPNKillAttempts      = 32
)

var dialOpenVPNManagement = func(dir string) (net.Conn, error) {
	return net.DialTimeout("unix", openVPNManagementSocketPath(dir), openVPNManagementTimeout)
}

func openVPNManagementSocketPath(dir string) string {
	return filepath.Join(dir, openVPNManagementSocketName)
}

type openVPNManagementResponseError string

func (e openVPNManagementResponseError) Error() string { return string(e) }

func isOpenVPNAbsentClientError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "ERROR:") && strings.Contains(msg, "not found")
}

func openVPNManagementCommand(dir, command string) (string, error) {
	if strings.ContainsAny(command, "\r\n") {
		return "", errors.New("invalid OpenVPN management command")
	}
	conn, err := dialOpenVPNManagement(dir)
	if err != nil {
		return "", fmt.Errorf("dial OpenVPN management: %w", err)
	}
	defer conn.Close()
	return executeOpenVPNManagement(conn, command)
}

func executeOpenVPNManagement(conn net.Conn, command string) (string, error) {
	_ = conn.SetDeadline(time.Now().Add(openVPNManagementTimeout))
	reader := bufio.NewReader(conn)
	if _, err := reader.ReadString('\n'); err != nil {
		return "", fmt.Errorf("read OpenVPN management greeting: %w", err)
	}
	if _, err := fmt.Fprintf(conn, "%s\n", command); err != nil {
		return "", fmt.Errorf("write OpenVPN management command: %w", err)
	}
	var response strings.Builder
	for {
		line, readErr := reader.ReadString('\n')
		if line != "" {
			response.WriteString(line)
			trimmed := strings.TrimRight(line, "\r\n")
			switch {
			case strings.HasPrefix(trimmed, "SUCCESS:"):
				return response.String(), nil
			case strings.HasPrefix(trimmed, "ERROR:"):
				return response.String(), openVPNManagementResponseError(trimmed)
			case trimmed == "END":
				return response.String(), nil
			}
		}
		if readErr != nil {
			if response.Len() > 0 {
				return response.String(), openVPNManagementResponseError(strings.TrimSpace(response.String()))
			}
			return "", fmt.Errorf("read OpenVPN management response: %w", readErr)
		}
	}
}

func killOpenVPNClient(dir, email string) error {
	if strings.TrimSpace(email) == "" || strings.ContainsAny(email, "\r\n") {
		return fmt.Errorf("invalid OpenVPN client name %q", email)
	}
	for attempt := 0; attempt < maxOpenVPNKillAttempts; attempt++ {
		_, err := openVPNManagementCommand(dir, "kill "+email)
		if err == nil {
			continue
		}
		if isOpenVPNAbsentClientError(err) {
			return nil
		}
		return fmt.Errorf("kill OpenVPN client %q: %w", email, err)
	}
	return fmt.Errorf("kill OpenVPN client %q: still present after %d attempts", email, maxOpenVPNKillAttempts)
}
