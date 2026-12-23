package service

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
)

var postgresRestoreExcludedExtensions = map[string]bool{
	"pg_repack":   true,
	"pgstattuple": true,
}

func excludedPostgresRestoreTOCLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, ";") {
		return false
	}
	index := strings.IndexByte(trimmed, ';')
	if index < 0 {
		return false
	}
	fields := strings.Fields(trimmed[index+1:])
	if len(fields) < 5 {
		return false
	}
	switch fields[2] {
	case "EXTENSION":
		return postgresRestoreExcludedExtensions[fields[4]]
	case "COMMENT":
		return len(fields) >= 6 && fields[4] == "EXTENSION" && postgresRestoreExcludedExtensions[fields[5]]
	default:
		return false
	}
}

func filterPostgresRestoreTOCList(input []byte) []byte {
	var out bytes.Buffer
	for line := range strings.SplitSeq(string(input), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if excludedPostgresRestoreTOCLine(line) {
			continue
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return out.Bytes()
}

func createFilteredPostgresRestoreTOC(ctx context.Context, bin, dumpPath string) (string, error) {
	cmd := exec.CommandContext(ctx, bin, "--list", dumpPath)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if contextErr := ctx.Err(); contextErr != nil {
			return "", fmt.Errorf("list PostgreSQL restore archive: %w", contextErr)
		}
		return "", fmt.Errorf("list PostgreSQL restore archive: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	temp, err := os.CreateTemp("", "x-ui-pg-restore-toc-*.list")
	if err != nil {
		return "", fmt.Errorf("create PostgreSQL restore TOC file: %w", err)
	}
	path := temp.Name()
	cleanup := func() { _ = os.Remove(path) }
	if _, err := temp.Write(filterPostgresRestoreTOCList(stdout.Bytes())); err != nil {
		_ = temp.Close()
		cleanup()
		return "", fmt.Errorf("write PostgreSQL restore TOC file: %w", err)
	}
	if err := temp.Close(); err != nil {
		cleanup()
		return "", fmt.Errorf("close PostgreSQL restore TOC file: %w", err)
	}
	return path, nil
}

func renderPostgresRestoreSQL(ctx context.Context, bin, dumpPath, sqlPath string) error {
	tocPath, err := createFilteredPostgresRestoreTOC(ctx, bin, dumpPath)
	if err != nil {
		return err
	}
	defer os.Remove(tocPath)
	cmd := exec.CommandContext(ctx, bin, "--clean", "--if-exists", "--no-owner", "--no-privileges",
		"--exclude-schema="+database.PostgresMaintenanceSchema, "--use-list", tocPath,
		"--file", sqlPath, dumpPath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if contextErr := ctx.Err(); contextErr != nil {
			return fmt.Errorf("render PostgreSQL restore: %w", contextErr)
		}
		return fmt.Errorf("render PostgreSQL restore: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}
