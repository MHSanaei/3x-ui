package sub

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// shareLinkGolden is one fixture under frontend/src/test/golden/fixtures/share-link:
// a stored inbound and the links every generator must produce for one of its clients.
type shareLinkGolden struct {
	Inbound struct {
		Protocol       string          `json:"protocol"`
		Port           int             `json:"port"`
		Remark         string          `json:"remark"`
		Settings       json.RawMessage `json:"settings"`
		StreamSettings json.RawMessage `json:"streamSettings"`
	} `json:"inbound"`
	Email   string `json:"email"`
	Address string `json:"address"`
	Links   []any  `json:"links"`
}

// share-link-golden.test.ts runs the WireGuard and AmneziaWG fixtures through the panel's own
// peer-link builders in frontend/src/lib/xray/inbound-link.ts; the panel shows every other
// link from here.
func TestShareLinkGoldenFixtures(t *testing.T) {
	dir := filepath.Join("..", "..", "frontend", "src", "test", "golden", "fixtures", "share-link")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) == ".json" {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		t.Fatalf("no fixtures under %s", dir)
	}
	for _, name := range names {
		t.Run(strings.TrimSuffix(name, ".json"), func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("read %s: %v", name, err)
			}
			var fixture shareLinkGolden
			if err := json.Unmarshal(raw, &fixture); err != nil {
				t.Fatalf("unmarshal %s: %v", name, err)
			}
			inbound := &model.Inbound{
				Protocol:       model.Protocol(fixture.Inbound.Protocol),
				Port:           fixture.Inbound.Port,
				Remark:         fixture.Inbound.Remark,
				Settings:       string(fixture.Inbound.Settings),
				StreamSettings: string(fixture.Inbound.StreamSettings),
			}
			s := &SubService{address: fixture.Address}
			got := []any{}
			for link := range strings.SplitSeq(s.GetLink(inbound, fixture.Email), "\n") {
				if link != "" {
					got = append(got, canonicalShareLink(t, link))
				}
			}
			gotJSON, _ := json.MarshalIndent(got, "", "  ")
			var gotDecoded []any
			if err := json.Unmarshal(gotJSON, &gotDecoded); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotDecoded, fixture.Links) {
				wantJSON, _ := json.MarshalIndent(fixture.Links, "", "  ")
				t.Fatalf("links differ\n got: %s\nwant: %s", gotJSON, wantJSON)
			}
		})
	}
}

// jsonShareParams hold JSON documents, compared decoded because key order is not part of the link.
var jsonShareParams = map[string]bool{"extra": true, "fm": true}

// canonicalShareLink splits a link into the fields a client reads. The remark is left
// out: the subscription renders it from a template, the panel from the inbound remark.
func canonicalShareLink(t *testing.T, link string) map[string]any {
	t.Helper()
	if body, ok := strings.CutPrefix(link, "vmess://"); ok {
		decoded, err := base64.StdEncoding.DecodeString(body)
		if err != nil {
			t.Fatalf("vmess body: %v", err)
		}
		obj := map[string]any{}
		if err := json.Unmarshal(decoded, &obj); err != nil {
			t.Fatalf("vmess json: %v", err)
		}
		delete(obj, "ps")
		for key, value := range obj {
			if text, ok := value.(string); ok && jsonShareParams[key] {
				obj[key] = decodeJSONParam(t, text)
			}
		}
		return map[string]any{"scheme": "vmess", "json": obj}
	}
	if body, ok := strings.CutPrefix(link, "vpn://"); ok {
		decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(body, "="))
		if err != nil {
			t.Fatalf("vpn body: %v", err)
		}
		// AmneziaWG carries the client .conf; blank lines and the "# remark" comment are dropped.
		conf := []any{}
		for line := range strings.SplitSeq(string(decoded), "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "#") {
				conf = append(conf, line)
			}
		}
		return map[string]any{"scheme": "vpn", "conf": conf}
	}
	u, err := url.Parse(link)
	if err != nil {
		t.Fatalf("parse %q: %v", link, err)
	}
	userinfo, err := url.PathUnescape(u.User.String())
	if err != nil {
		t.Fatalf("userinfo of %q: %v", link, err)
	}
	port, _ := strconv.Atoi(u.Port())
	params := map[string]any{}
	for key, values := range u.Query() {
		switch {
		case len(values) > 1:
			params[key] = values
		case jsonShareParams[key]:
			params[key] = decodeJSONParam(t, values[0])
		default:
			params[key] = values[0]
		}
	}
	return map[string]any{"scheme": u.Scheme, "userinfo": userinfo, "host": u.Hostname(), "port": port, "params": params}
}

func decodeJSONParam(t *testing.T, value string) any {
	t.Helper()
	var decoded any
	if err := json.Unmarshal([]byte(value), &decoded); err != nil {
		t.Fatalf("param %q is not JSON: %v", value, err)
	}
	return decoded
}
