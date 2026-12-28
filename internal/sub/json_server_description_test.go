package sub

import (
	"reflect"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// #7709: JSON configs dropped the host's Description, so Happ showed its technical
// caption in JSON mode. A host without a description must render no meta key.
func TestJsonSubHostServerDescriptionMeta(t *testing.T) {
	seedSubDB(t)
	ib := seedSubInbound(t, "s1", "vl", 4493, 1, wsTLSStream)
	seedHost(t, &model.Host{InboundId: ib.Id, SortOrder: 0, Remark: "A", Address: "a.example.com", ServerDescription: "Berlin"})
	seedHost(t, &model.Host{InboundId: ib.Id, SortOrder: 1, Remark: "B", Address: "b.example.com"})

	body, _, err := NewSubJsonService("", "", "", "", NewSubService("")).GetJson("s1", "sub.example.com", true)
	if err != nil {
		t.Fatalf("GetJson: %v", err)
	}
	docs := parseSubJsonDocs(t, body)
	byAddress := make(map[string]map[string]any, len(docs))
	for _, doc := range docs {
		outbounds, _ := doc["outbounds"].([]any)
		first, _ := outbounds[0].(map[string]any)
		settings, _ := first["settings"].(map[string]any)
		address, _ := settings["address"].(string)
		byAddress[address] = doc
	}
	if len(byAddress) != 2 || byAddress["a.example.com"] == nil || byAddress["b.example.com"] == nil {
		t.Fatalf("want one config per host, got:\n%s", body)
	}

	wantMeta := map[string]any{"serverDescription": "Berlin"}
	if got := byAddress["a.example.com"]["meta"]; !reflect.DeepEqual(got, wantMeta) {
		t.Fatalf("described host meta = %#v, want %#v", got, wantMeta)
	}
	if got, ok := byAddress["b.example.com"]["meta"]; ok {
		t.Fatalf("host without a description got meta = %#v, want no key", got)
	}
}
