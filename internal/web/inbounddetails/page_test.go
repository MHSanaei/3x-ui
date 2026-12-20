package inbounddetails

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseBoundaries(t *testing.T) {
	q, err := Parse("", "", "", "")
	if err != nil || q.Category != All || q.PageSize != 50 || q.Offset != 0 {
		t.Fatalf("defaults: %+v %v", q, err)
	}
	q, err = Parse("online", "3", "100", strings.Repeat("a", 64))
	if err != nil || q.Offset != 200 {
		t.Fatalf("offset: %+v %v", q, err)
	}
	for _, args := range [][3]string{{"other", "1", "50"}, {"all", "0", "50"}, {"all", "1", "101"}, {"all", "1", "-1"}, {"all", "999999999999999999999", "50"}} {
		if _, err := Parse(args[0], args[1], args[2], ""); err == nil {
			t.Fatalf("accepted invalid query %+v", args)
		}
	}
}

func TestBuildPage(t *testing.T) {
	q, _ := Parse("active", "2", "2", "")
	p, err := BuildPage(q, []InboundBadgeClient{{Email: "third"}}, 3, 123)
	if err != nil || p.HasMore || p.Total != 3 || len(p.Items) != 1 {
		t.Fatalf("last page: %+v %v", p, err)
	}
	if _, err := BuildPage(q, make([]InboundBadgeClient, 3), 10, 123); err == nil {
		t.Fatal("accepted unbounded result")
	}
	if _, err := BuildPage(q, nil, 10, 123); err == nil {
		t.Fatal("accepted inconsistent count")
	}
	q, _ = Parse("all", "3", "2", "")
	p, err = BuildPage(q, nil, 3, 123)
	if err != nil || p.HasMore {
		t.Fatalf("past end: %+v %v", p, err)
	}
	raw, err := json.Marshal(p)
	if err != nil || !strings.Contains(string(raw), `"items":[]`) {
		t.Fatalf("empty page JSON: %s %v", raw, err)
	}
}
