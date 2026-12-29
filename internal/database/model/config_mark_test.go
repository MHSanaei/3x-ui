package model

import "testing"

func TestConfigMarkTellsReplacedDataFromProgress(t *testing.T) {
	seen := NewConfigMark("data", "run-1", 3, 12)
	bare := ConfigMark{Sequence: 12}
	for _, tc := range []struct {
		name string
		now  ConfigMark
		seen ConfigMark
		want bool
	}{
		{"more changes", NewConfigMark("data", "run-1", 3, 20), seen, false},
		{"a report that arrives late", NewConfigMark("data", "run-1", 3, 11), seen, false},
		{"a restart", NewConfigMark("data", "run-2", 12, 12), seen, false},
		{"a restart after changes nobody saw", NewConfigMark("data", "run-2", 15, 16), seen, false},
		{"an older file", NewConfigMark("data", "run-2", 5, 6), seen, true},
		{"an older file that has caught up", NewConfigMark("data", "run-2", 5, 40), seen, true},
		{"an imported backup with a higher count", NewConfigMark("other", "run-2", 90, 91), seen, true},
		{"data from before the count", NewConfigMark("other", "run-2", 0, 12), seen, true},
		{"the first run that is named", NewConfigMark("data", "run-1", 12, 14), bare, false},
		{"the first run that is named, on an older file", NewConfigMark("data", "run-1", 4, 14), bare, true},
		{"a build that sends only the count", ConfigMark{Sequence: 11}, bare, true},
		{"the same, further on", ConfigMark{Sequence: 13}, bare, false},
		{"a server never seen", NewConfigMark("data", "run-1", 3, 4), ConfigMark{}, false},
		{"a build that tells nothing", ConfigMark{}, seen, false},
	} {
		if got := tc.now.WentBackSince(tc.seen); got != tc.want {
			t.Errorf("%s: went back = %t, want %t", tc.name, got, tc.want)
		}
	}
}
