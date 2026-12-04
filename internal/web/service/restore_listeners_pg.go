package service

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
)

// pg_restore prints one such header per table, schema-qualified, then its rows.
var pgCopyHeaderPattern = regexp.MustCompile(`^COPY (?:"?[^".\s]+"?\.)?"?([^".\s(]+)"? \((.*)\) FROM stdin;$`)

// pgCopyRows parses the COPY blocks of a pg_restore data script: per table, one
// column-to-value map per row. A NULL column is left out of its row.
func pgCopyRows(r io.Reader) (map[string][]map[string]string, error) {
	tables := make(map[string][]map[string]string)
	reader := bufio.NewReader(r)
	var table string
	var columns []string
	for {
		line, readErr := reader.ReadString('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, readErr
		}
		atEOF := errors.Is(readErr, io.EOF)
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		switch {
		case atEOF && line == "":
		case table == "":
			if header := pgCopyHeaderPattern.FindStringSubmatch(line); header != nil {
				table = header[1]
				columns = columns[:0]
				for column := range strings.SplitSeq(header[2], ",") {
					columns = append(columns, strings.Trim(strings.TrimSpace(column), `"`))
				}
			}
		case line == `\.`:
			table = ""
		default:
			fields := strings.Split(line, "\t")
			if len(fields) != len(columns) {
				return nil, common.NewErrorf("table %s: a row has %d fields for %d columns", table, len(fields), len(columns))
			}
			row := make(map[string]string, len(columns))
			for i, field := range fields {
				if field == `\N` {
					continue
				}
				row[columns[i]] = pgCopyUnescape(field)
			}
			tables[table] = append(tables[table], row)
		}
		if atEOF {
			return tables, nil
		}
	}
}

var pgCopyEscapes = map[byte]byte{'b': '\b', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t', 'v': '\v'}

// pgCopyUnescape undoes COPY's text-format backslash escapes; COPY TO writes only
// the named ones and a doubled backslash, any other escaped byte stands for itself.
func pgCopyUnescape(field string) string {
	if !strings.Contains(field, `\`) {
		return field
	}
	var out strings.Builder
	out.Grow(len(field))
	for i := 0; i < len(field); i++ {
		if field[i] != '\\' || i+1 == len(field) {
			out.WriteByte(field[i])
			continue
		}
		i++
		if replacement, named := pgCopyEscapes[field[i]]; named {
			out.WriteByte(replacement)
			continue
		}
		out.WriteByte(field[i])
	}
	return out.String()
}

func inboundFromPgCopyRow(row map[string]string) (*model.Inbound, error) {
	id, err := strconv.Atoi(row["id"])
	if err != nil {
		return nil, common.NewErrorf("inbound id %q is not a number", row["id"])
	}
	port, err := strconv.Atoi(row["port"])
	if err != nil {
		return nil, common.NewErrorf("inbound #%d: port %q is not a number", id, row["port"])
	}
	inbound := &model.Inbound{
		Id: id, Remark: row["remark"], Tag: row["tag"], Enable: row["enable"] == "t",
		Listen: row["listen"], Port: port, Protocol: model.Protocol(row["protocol"]),
		Settings: row["settings"], StreamSettings: row["stream_settings"],
	}
	if raw, hosted := row["node_id"]; hosted {
		nodeID, err := strconv.Atoi(raw)
		if err != nil {
			return nil, common.NewErrorf("inbound #%d: node id %q is not a number", id, raw)
		}
		inbound.NodeID = &nodeID
	}
	return inbound, nil
}

// checkPgDumpRestoreListeners runs restoreListenerConflict over a pg_dump archive:
// pg_restore writes the two tables as a data script, which needs no connection.
func checkPgDumpRestoreListeners(ctx context.Context, bin, dumpPath string, kept hostBoundSnapshot) error {
	script, err := os.CreateTemp("", "x-ui-pg-preflight-*.sql")
	if err != nil {
		return common.NewErrorf("Error creating temporary file: %v", err)
	}
	scriptPath := script.Name()
	defer os.Remove(scriptPath)
	if err := script.Close(); err != nil {
		return common.NewErrorf("Error creating temporary file: %v", err)
	}

	cmd := exec.CommandContext(ctx, bin,
		"--data-only", "--table=inbounds", "--table=settings", "--file="+scriptPath, dumpPath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return common.NewErrorf("pg_restore cannot read the inbounds of this dump file: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	data, err := os.Open(scriptPath)
	if err != nil {
		return common.NewErrorf("Error reading the dump's inbounds: %v", err)
	}
	defer data.Close()
	tables, err := pgCopyRows(data)
	if err != nil {
		return common.NewErrorf("Error reading the dump's inbounds: %v", err)
	}

	inbounds := make([]*model.Inbound, 0, len(tables["inbounds"]))
	for _, row := range tables["inbounds"] {
		inbound, err := inboundFromPgCopyRow(row)
		if err != nil {
			return common.NewErrorf("Error reading the dump's inbounds: %v", err)
		}
		inbounds = append(inbounds, inbound)
	}
	slices.SortFunc(inbounds, func(a, b *model.Inbound) int { return a.Id - b.Id })
	settings := make(map[string]string, len(tables["settings"]))
	for _, row := range tables["settings"] {
		settings[row["key"]] = row["value"]
	}
	return restoreListenerConflict(inbounds, settings, kept)
}
