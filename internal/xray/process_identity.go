package xray

import (
	"debug/buildinfo"
	"strings"
)

const xrayCoreModulePath = "github.com/xtls/xray-core"

func buildIdentityFromInfo(info *buildinfo.BuildInfo) string {
	if info == nil || info.Main.Path != xrayCoreModulePath || info.Main.Replace != nil {
		return ""
	}
	settings := make(map[string]string, len(info.Settings))
	for _, setting := range info.Settings {
		settings[setting.Key] = setting.Value
	}
	for _, flag := range []string{"-ldflags", "-tags", "-gcflags", "-asmflags"} {
		if settings[flag] != "" {
			return ""
		}
	}
	goos, goarch := settings["GOOS"], settings["GOARCH"]
	if goos == "" || goarch == "" {
		return ""
	}
	revision, modified := settings["vcs.revision"], settings["vcs.modified"]
	if modified == "true" {
		return ""
	}
	if revision != "" {
		if len(revision) == 40 && isLowerHex(revision) {
			return goos + "/" + goarch + ":git:" + revision
		}
		return ""
	}
	if info.Main.Version != "" && info.Main.Version != "(devel)" {
		return goos + "/" + goarch + ":module:" + info.Main.Version
	}
	return ""
}

func isLowerHex(value string) bool {
	return value != "" && strings.Trim(value, "0123456789abcdef") == ""
}
