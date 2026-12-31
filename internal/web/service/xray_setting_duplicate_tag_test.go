package service

import (
	"strings"
	"testing"
)

// Xray refuses its whole config over one repeated tag, so such a template must not be stored.
func TestSaveXraySettingRefusesADuplicateOutboundTag(t *testing.T) {
	const freedom = `{"tag":"direct","protocol":"freedom"}`
	cases := []struct {
		name, outbounds, refusedTag string
	}{
		{name: "two enabled", outbounds: freedom + `,{"tag":"a","protocol":"blackhole"},{"tag":"a","protocol":"freedom"}`, refusedTag: "a"},
		{name: "one of them switched on", outbounds: freedom + `,{"tag":"a","protocol":"blackhole","enabled":true},{"tag":"a","protocol":"freedom"}`, refusedTag: "a"},
		{name: "core spelling of the key", outbounds: freedom + `,{"Tag":"a","protocol":"blackhole"},{"tag":"a","protocol":"freedom"}`, refusedTag: "a"},
		{name: "a switched off spare", outbounds: freedom + `,{"tag":"a","protocol":"blackhole","enabled":false},{"tag":"a","protocol":"freedom"}`},
		{name: "a balancer loopback ignores the switch", outbounds: freedom + `,{"tag":"_bl_x","protocol":"loopback","settings":{"inboundTag":"_bl_x"},"enabled":false},{"tag":"_bl_x","protocol":"loopback","settings":{"inboundTag":"_bl_x"}}`, refusedTag: "_bl_x"},
		{name: "no tags", outbounds: `{"protocol":"freedom"},{"protocol":"blackhole"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupSettingTestDB(t)
			s := &XraySettingService{}
			err := s.SaveXraySetting(`{"outbounds":[` + tc.outbounds + `]}`)
			if tc.refusedTag == "" {
				if err != nil {
					t.Fatalf("save = %v, want it stored", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), `share the tag "`+tc.refusedTag+`"`) {
				t.Fatalf("save = %v, want the shared tag %q refused", err, tc.refusedTag)
			}
		})
	}
}
