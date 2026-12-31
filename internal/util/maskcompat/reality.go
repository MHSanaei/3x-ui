package maskcompat

import "strings"

// RealityAcceptsTCPMask reports whether a finalmask.tcp mask can sit under REALITY. The core asserts
// CloseWrite on the accepted connection unchecked, so any other mask panics it (Xray-core#6453).
func RealityAcceptsTCPMask(mask any) bool {
	entry, _ := mask.(map[string]any)
	maskType, _ := entry["type"].(string)
	switch strings.ToLower(maskType) {
	case "filter", "proxy-protocol", "sudoku":
		return true
	}
	return false
}
