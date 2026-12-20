package xray

import (
	"debug/buildinfo"
	"runtime/debug"
	"testing"
)

func TestBuildIdentityFromInfo(t *testing.T) {
	const revision = "d19d06ffaeff5fba72efdbbae80f9f4f0311453b"
	for _, tc := range []struct {
		name string
		info *buildinfo.BuildInfo
		want string
	}{
		{
			name: "clean git revision",
			info: &buildinfo.BuildInfo{
				Main: debug.Module{Path: xrayCoreModulePath, Version: "v0.0.0-20261220213842-d19d06ffaeff"},
				Settings: []debug.BuildSetting{
					{Key: "GOOS", Value: "linux"},
					{Key: "GOARCH", Value: "amd64"},
					{Key: "vcs.revision", Value: revision},
					{Key: "vcs.modified", Value: "false"},
				},
			},
			want: "linux/amd64:git:" + revision,
		},
		{
			name: "dirty git revision",
			info: &buildinfo.BuildInfo{
				Main: debug.Module{Path: xrayCoreModulePath, Version: "v0.0.0-20261220213842-d19d06ffaeff"},
				Settings: []debug.BuildSetting{
					{Key: "GOOS", Value: "linux"},
					{Key: "GOARCH", Value: "amd64"},
					{Key: "vcs.revision", Value: revision},
					{Key: "vcs.modified", Value: "true"},
				},
			},
		},
		{
			name: "custom build flags",
			info: &buildinfo.BuildInfo{
				Main: debug.Module{Path: xrayCoreModulePath, Version: "(devel)"},
				Settings: []debug.BuildSetting{
					{Key: "GOOS", Value: "linux"},
					{Key: "GOARCH", Value: "amd64"},
					{Key: "vcs.revision", Value: revision},
					{Key: "-ldflags", Value: "-X main.build=custom"},
				},
			},
		},
		{
			name: "module version fallback",
			info: &buildinfo.BuildInfo{
				Main: debug.Module{Path: xrayCoreModulePath, Version: "v1.260327.1-0.20261109052709-676eaf66f8f0"},
				Settings: []debug.BuildSetting{
					{Key: "GOOS", Value: "linux"},
					{Key: "GOARCH", Value: "amd64"},
				},
			},
			want: "linux/amd64:module:v1.260327.1-0.20261109052709-676eaf66f8f0",
		},
		{
			name: "replace rejects fork",
			info: &buildinfo.BuildInfo{
				Main: debug.Module{Path: xrayCoreModulePath, Version: "(devel)", Replace: &debug.Module{Path: "example.com/fork"}},
				Settings: []debug.BuildSetting{
					{Key: "GOOS", Value: "linux"},
					{Key: "GOARCH", Value: "amd64"},
					{Key: "vcs.revision", Value: revision},
				},
			},
		},
		{
			name: "different module path",
			info: &buildinfo.BuildInfo{
				Main: debug.Module{Path: "example.com/fork", Version: "v1.0.0"},
				Settings: []debug.BuildSetting{
					{Key: "GOOS", Value: "linux"},
					{Key: "GOARCH", Value: "amd64"},
				},
			},
		},
		{
			name: "missing platform",
			info: &buildinfo.BuildInfo{
				Main: debug.Module{Path: xrayCoreModulePath, Version: "v1.0.0"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: revision},
				},
			},
		},
		{
			name: "devel without revision",
			info: &buildinfo.BuildInfo{
				Main: debug.Module{Path: xrayCoreModulePath, Version: "(devel)"},
				Settings: []debug.BuildSetting{
					{Key: "GOOS", Value: "linux"},
					{Key: "GOARCH", Value: "amd64"},
				},
			},
		},
		{
			name: "malformed revision",
			info: &buildinfo.BuildInfo{
				Main: debug.Module{Path: xrayCoreModulePath, Version: "(devel)"},
				Settings: []debug.BuildSetting{
					{Key: "GOOS", Value: "linux"},
					{Key: "GOARCH", Value: "amd64"},
					{Key: "vcs.revision", Value: "not-a-commit"},
				},
			},
		},
		{name: "nil info"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := buildIdentityFromInfo(tc.info); got != tc.want {
				t.Fatalf("buildIdentityFromInfo = %q, want %q", got, tc.want)
			}
		})
	}
}
