package tsubasamesh

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMeshGuardExactPolicy(t *testing.T) {
	p := fixtureProfile(t)
	entries := expectedGuard(p)
	rows := []guardObject{{"metainfo": guardObject{"json_schema_version": 1}}}
	for i, obj := range entries {
		key := "rule"
		if i == 0 {
			key = "table"
		} else if i < 4 {
			key = "chain"
		}
		rows = append(rows, guardObject{key: obj})
	}
	raw, err := json.Marshal(guardObject{"nftables": rows})
	if err != nil || verifyGuardJSON(raw, p) != nil {
		t.Fatal("exact guard policy rejected")
	}
	for name, value := range map[string]string{
		"accept policy": strings.Replace(string(raw), `"policy":"drop"`, `"policy":"accept"`, 1),
		"wrong wire":    strings.Replace(string(raw), `"right":"mesh-wire"`, `"right":"eth0"`, 1),
		"wrong peer":    strings.Replace(string(raw), `"right":"10.222.10.2"`, `"right":"10.222.10.3"`, 1),
		"unknown port":  strings.Replace(string(raw), `"right":18080`, `"right":18081`, 1),
		"duplicate key": strings.Replace(string(raw), `"policy":"drop"`, `"policy":"accept","policy":"drop"`, 1),
		"extra chain":   strings.Replace(string(raw), `"nftables":[`, `"nftables":[{"chain":{"family":"inet","table":"evil","name":"forward","type":"filter","hook":"forward","prio":0,"policy":"accept"}},`, 1),
		"extra table":   strings.Replace(string(raw), `"nftables":[`, `"nftables":[{"table":{"family":"ip","name":"nat"}},`, 1),
		"trailing":      string(raw) + "{}",
	} {
		t.Run(name, func(t *testing.T) {
			if verifyGuardJSON([]byte(value), p) == nil {
				t.Fatal("ambiguous or weaker guard accepted")
			}
		})
	}
	rows = rows[:len(rows)-1]
	missing, err := json.Marshal(guardObject{"nftables": rows})
	if err != nil || verifyGuardJSON(missing, p) == nil {
		t.Fatal("missing exact rule accepted")
	}
}
