package sub

import "testing"

func TestDaysLeftLabelRoundsUp(t *testing.T) {
	const now = int64(1_700_000_000)
	cases := []struct {
		name     string
		expiryMs int64
		want     string
	}{
		{"unlimited", 0, "∞"},
		{"thirty days less a few seconds", (now + 30*86400 - 5) * 1000, "30"},
		{"exactly thirty days", (now + 30*86400) * 1000, "30"},
		{"a second past thirty days", (now + 30*86400 + 1) * 1000, "31"},
		{"one day less a few seconds", (now + 86400 - 5) * 1000, "1"},
		{"an hour left", (now + 3600) * 1000, "1"},
		{"expired", (now - 10) * 1000, "0"},
		{"delayed start of ten days", -864_000_000, "10"},
	}
	for _, c := range cases {
		if got := daysLeftLabelAt(c.expiryMs, now); got != c.want {
			t.Errorf("%s: daysLeftLabelAt(%d, %d) = %q, want %q", c.name, c.expiryMs, now, got, c.want)
		}
	}
}
