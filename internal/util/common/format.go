package common

import (
	"math"
	"strconv"
	"unicode/utf8"
)

// FirstUseDays is a start-after-first-use period, stored as negative milliseconds, in days
// the way the panel's client list shows it: two decimals, "<0.01" below that.
func FirstUseDays(expiryTime int64) string {
	days := float64(-expiryTime) / 86400000
	if days < 0.01 {
		return "<0.01"
	}
	return strconv.FormatFloat(math.Round(days*100)/100, 'f', -1, 64)
}

// FormatTraffic formats traffic bytes into human-readable units (B, KB, MB, GB, TB, PB).
func FormatTraffic(trafficBytes int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB", "PB"}
	unitIndex := 0
	size := float64(trafficBytes)

	for size >= 1024 && unitIndex < len(units)-1 {
		size /= 1024
		unitIndex++
	}
	return strconv.FormatFloat(size, 'f', 2, 64) + units[unitIndex]
}

// maxStatusTextBytes bounds an error text a third party shapes before it is stored as a
// row's status; legitimate messages are a line or two.
const maxStatusTextBytes = 1024

// TruncateStatusText cuts s to maxStatusTextBytes on a UTF-8 boundary.
func TruncateStatusText(s string) string {
	if len(s) <= maxStatusTextBytes {
		return s
	}
	return CutText(s, maxStatusTextBytes) + "... (truncated)"
}

// CutText cuts s to at most size bytes without splitting a character.
func CutText(s string, size int) string {
	if len(s) <= size {
		return s
	}
	for size > 0 && !utf8.RuneStart(s[size]) {
		size--
	}
	return s[:size]
}
