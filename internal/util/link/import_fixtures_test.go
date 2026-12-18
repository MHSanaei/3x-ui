package link

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The fixtures hold what the panel's former TypeScript importer made of each link, corrected
// only where it was wrong; this parser replaced it, so a field it drops is a regression.
func TestParseLinkMatchesImportFixtures(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("testdata", "import", "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no import fixtures: %v", err)
	}
	for _, path := range paths {
		t.Run(strings.TrimSuffix(filepath.Base(path), ".json"), func(t *testing.T) {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var fixture struct {
				Link     string `json:"link"`
				Outbound any    `json:"outbound"`
			}
			if err := json.Unmarshal(raw, &fixture); err != nil {
				t.Fatal(err)
			}
			res, err := ParseLink(fixture.Link)
			if err != nil {
				t.Fatalf("ParseLink: %v", err)
			}
			got := jsonRoundTrip(t, res.Outbound)
			if diffs := jsonDiff("", fixture.Outbound, got); len(diffs) > 0 {
				t.Errorf("outbound differs from the fixture:\n%s", strings.Join(diffs, "\n"))
			}
		})
	}
}

func jsonRoundTrip(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func jsonDiff(path string, want, got any) []string {
	wantMap, wantIsMap := want.(map[string]any)
	gotMap, gotIsMap := got.(map[string]any)
	if wantIsMap && gotIsMap {
		var diffs []string
		for k, w := range wantMap {
			g, ok := gotMap[k]
			if !ok {
				diffs = append(diffs, path+"."+k+": missing, want "+jsonString(w))
				continue
			}
			diffs = append(diffs, jsonDiff(path+"."+k, w, g)...)
		}
		for k, g := range gotMap {
			if _, ok := wantMap[k]; !ok {
				diffs = append(diffs, path+"."+k+": unexpected "+jsonString(g))
			}
		}
		return diffs
	}
	if !reflect.DeepEqual(want, got) {
		return []string{path + ": got " + jsonString(got) + ", want " + jsonString(want)}
	}
	return nil
}

func jsonString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
