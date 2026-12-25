package tgbot

import (
	"strings"
	"testing"
)

func TestInlineCardCountsAFirstUsePeriodInDays(t *testing.T) {
	localizeWithRealBundle(t)
	tb, _ := newScreenTgbot(t, false)
	days := tb.I18nBot("tgbot.days")

	tests := []struct {
		name   string
		expiry int64
		want   string
	}{
		{"a week", -7 * 86400000, "7 " + days},
		{"a day and a half", -36 * 3600000, "1.5 " + days},
		{"six hours", -6 * 3600000, "0.25 " + days},
		{"a minute", -60000, "<0.01 " + days},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			card := tb.clientCardLines("remark", 0, 0, tc.expiry, true, false)
			if want := "📅 " + tc.want + " ("; !strings.Contains(card, want) {
				t.Errorf("card %q lacks %q", card, want)
			}
		})
	}
}
