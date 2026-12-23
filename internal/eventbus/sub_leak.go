package eventbus

import (
	"strconv"
	"strings"
	"unicode"
)

const subLeakLabelRuneCap = 128

// CleanSubLeakLabel normalizes control characters and bounds a foreign label
// before it enters an alert body or external provider.
func CleanSubLeakLabel(value string) string {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, value)
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	runes := []rune(cleaned)
	if len(runes) > subLeakLabelRuneCap {
		return string(runes[:subLeakLabelRuneCap]) + "…"
	}
	return cleaned
}

// DistinctIPsLabel marks saturated detector counts as a lower bound.
func (d *SubLeakData) DistinctIPsLabel() string {
	label := strconv.Itoa(d.DistinctIPs)
	if d.DistinctIPsLowerBound {
		label += "+"
	}
	return label
}

// MoreEmailsLabel returns the overflow suffix, marking row-based counts approximate.
func (d *SubLeakData) MoreEmailsLabel() string {
	if d.MoreEmails <= 0 {
		return ""
	}
	label := strconv.Itoa(d.MoreEmails)
	if d.MoreEmailsApprox {
		label += " approx"
	}
	return label
}
