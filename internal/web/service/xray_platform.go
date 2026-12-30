package service

import (
	"fmt"
	"os"
	"runtime"
	"strings"
)

// x86_64V3RequiredFlags are the CPU flags GOAMD64=v3 requires; abm or lzcnt
// covers the LZCNT/TZCNT part of the level.
var x86_64V3RequiredFlags = []string{
	"sse4_2", "popcnt", "cx16", "avx", "avx2", "bmi1", "bmi2", "f16c", "fma", "movbe", "xsave",
}

func supportsX86_64V3CPUInfo(cpuinfo string) bool {
	for line := range strings.SplitSeq(cpuinfo, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(key) != "flags" {
			continue
		}
		have := make(map[string]bool, 64)
		for _, flag := range strings.Fields(value) {
			have[flag] = true
		}
		for _, flag := range x86_64V3RequiredFlags {
			if !have[flag] {
				return false
			}
		}
		return have["abm"] || have["lzcnt"]
	}
	return false
}

func hostSupportsX86_64V3() bool {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return false
	}
	data, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return false
	}
	return supportsX86_64V3CPUInfo(string(data))
}

// xrayHostSupportsAMD64V3 is a seam: tests choose the asset list independently
// of the runner's CPU.
var xrayHostSupportsAMD64V3 = hostSupportsX86_64V3

func xrayReleaseAssetNames(goos, goarch string, supportsV3 bool) []string {
	osName := goos
	switch osName {
	case "darwin":
		osName = "macos"
	case "windows":
		osName = "windows"
	}
	arch := goarch
	switch arch {
	case "amd64":
		arch = "64"
	case "arm64":
		arch = "arm64-v8a"
	case "armv7":
		arch = "arm32-v7a"
	case "armv6":
		arch = "arm32-v6"
	case "armv5":
		arch = "arm32-v5"
	case "386":
		arch = "32"
	case "s390x":
		arch = "s390x"
	}
	asset := fmt.Sprintf("Xray-%s-%s.zip", osName, arch)
	if goos == "linux" && goarch == "amd64" && supportsV3 {
		return []string{"Xray-linux-64-v3.zip", asset}
	}
	return []string{asset}
}
