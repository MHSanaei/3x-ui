package sub

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// tunnelConfGolden is one fixture under frontend/src/test/golden/fixtures/tunnel-conf: a stored
// inbound and the .conf lines its client downloads, recorded from the panel's former TS builders.
type tunnelConfGolden struct {
	Inbound struct {
		Protocol string          `json:"protocol"`
		Port     int             `json:"port"`
		Remark   string          `json:"remark"`
		Settings json.RawMessage `json:"settings"`
	} `json:"inbound"`
	Email   string     `json:"email"`
	Address string     `json:"address"`
	Configs [][]string `json:"configs"`
}

func TestTunnelConfGoldenFixtures(t *testing.T) {
	dir := filepath.Join("..", "..", "frontend", "src", "test", "golden", "fixtures", "tunnel-conf")
	names, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(names) == 0 {
		t.Fatalf("no fixtures under %s: %v", dir, err)
	}
	sort.Strings(names)
	for _, path := range names {
		t.Run(strings.TrimSuffix(filepath.Base(path), ".json"), func(t *testing.T) {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var fixture tunnelConfGolden
			if err := json.Unmarshal(raw, &fixture); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			inbound := &model.Inbound{
				Protocol: model.Protocol(fixture.Inbound.Protocol),
				Port:     fixture.Inbound.Port,
				Remark:   fixture.Inbound.Remark,
				Settings: string(fixture.Inbound.Settings),
			}
			s := &SubService{address: fixture.Address, hostsLoaded: map[int]bool{0: true}}
			got := [][]string{}
			for _, config := range s.tunnelConfigs(inbound, settingsClient(t, inbound, fixture.Email)) {
				got = append(got, confLines(config.Text))
			}
			if !reflect.DeepEqual(got, fixture.Configs) {
				gotJSON, _ := json.MarshalIndent(got, "", "  ")
				wantJSON, _ := json.MarshalIndent(fixture.Configs, "", "  ")
				t.Fatalf("configs differ\n got: %s\nwant: %s", gotJSON, wantJSON)
			}
		})
	}
}

// confLines drops blank lines and the "# remark" comment, which follows the remark template here.
func confLines(text string) []string {
	lines := []string{}
	for line := range strings.SplitSeq(text, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	return lines
}
