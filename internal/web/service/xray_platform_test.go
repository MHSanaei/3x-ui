package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
)

func TestXrayReleaseAssetNames(t *testing.T) {
	for _, tc := range []struct {
		name       string
		goos       string
		goarch     string
		supportsV3 bool
		want       []string
	}{
		{
			name: "linux amd64 v3 host prefers v3 with v1 fallback", goos: "linux", goarch: "amd64", supportsV3: true,
			want: []string{"Xray-linux-64-v3.zip", "Xray-linux-64.zip"},
		},
		{
			name: "linux amd64 v1 host keeps v1", goos: "linux", goarch: "amd64",
			want: []string{"Xray-linux-64.zip"},
		},
		{
			name: "linux arm64 never gets the v3 asset", goos: "linux", goarch: "arm64", supportsV3: true,
			want: []string{"Xray-linux-arm64-v8a.zip"},
		},
		{
			name: "linux 386 never gets the v3 asset", goos: "linux", goarch: "386", supportsV3: true,
			want: []string{"Xray-linux-32.zip"},
		},
		{
			name: "darwin amd64 never gets the v3 asset", goos: "darwin", goarch: "amd64", supportsV3: true,
			want: []string{"Xray-macos-64.zip"},
		},
		{
			name: "windows amd64 never gets the v3 asset", goos: "windows", goarch: "amd64", supportsV3: true,
			want: []string{"Xray-windows-64.zip"},
		},
		{
			name: "linux s390x keeps its asset", goos: "linux", goarch: "s390x",
			want: []string{"Xray-linux-s390x.zip"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := xrayReleaseAssetNames(tc.goos, tc.goarch, tc.supportsV3); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("xrayReleaseAssetNames(%q, %q, %t) = %v, want %v", tc.goos, tc.goarch, tc.supportsV3, got, tc.want)
			}
		})
	}
}

func TestSupportsX86_64V3CPUInfo(t *testing.T) {
	const required = "pni ssse3 cx16 sse4_1 sse4_2 popcnt lahf_lm avx avx2 bmi1 bmi2 f16c fma movbe xsave"
	without := func(flag string) string {
		var kept []string
		for _, f := range strings.Fields(required) {
			if f != flag {
				kept = append(kept, f)
			}
		}
		return strings.Join(kept, " ")
	}
	for _, tc := range []struct {
		name    string
		cpuinfo string
		want    bool
	}{
		{
			name:    "lzcnt satisfies the abm-or-lzcnt requirement",
			cpuinfo: "processor\t: 0\nflags\t\t: fpu " + required + " lzcnt\n",
			want:    true,
		},
		{
			name:    "abm satisfies the abm-or-lzcnt requirement",
			cpuinfo: "processor\t: 0\nflags\t\t: fpu " + required + " abm\n",
			want:    true,
		},
		{
			name:    "missing avx2 is not v3",
			cpuinfo: "processor\t: 0\nflags\t\t: " + without("avx2") + " lzcnt\n",
			want:    false,
		},
		{
			name:    "missing sse3 is not v3",
			cpuinfo: "processor\t: 0\nflags\t\t: " + without("pni") + " lzcnt\n",
			want:    false,
		},
		{
			name:    "missing ssse3 is not v3",
			cpuinfo: "processor\t: 0\nflags\t\t: " + without("ssse3") + " lzcnt\n",
			want:    false,
		},
		{
			name:    "missing sse4.1 is not v3",
			cpuinfo: "processor\t: 0\nflags\t\t: " + without("sse4_1") + " lzcnt\n",
			want:    false,
		},
		{
			name:    "missing lahf/sahf is not v3",
			cpuinfo: "processor\t: 0\nflags\t\t: " + without("lahf_lm") + " lzcnt\n",
			want:    false,
		},
		{
			name:    "missing both abm and lzcnt is not v3",
			cpuinfo: "processor\t: 0\nflags\t\t: " + required + "\n",
			want:    false,
		},
		{
			name:    "cpuinfo without a flags line is not v3",
			cpuinfo: "processor\t: 0\nmodel name\t: test\n",
			want:    false,
		},
		{
			name:    "the first processor's flags decide",
			cpuinfo: "processor\t: 0\nflags\t\t: " + required + " lzcnt\nprocessor\t: 1\nflags\t\t: fpu\n",
			want:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := supportsX86_64V3CPUInfo(tc.cpuinfo); got != tc.want {
				t.Fatalf("supportsX86_64V3CPUInfo(%q) = %t, want %t", tc.cpuinfo, got, tc.want)
			}
		})
	}
}

func TestXrayPrefersAMD64V3HonorsOptOut(t *testing.T) {
	previous := xrayHostSupportsAMD64V3
	xrayHostSupportsAMD64V3 = func() bool { return true }
	t.Cleanup(func() { xrayHostSupportsAMD64V3 = previous })

	t.Setenv("XUI_AMD64_V3", "0")
	if xrayPrefersAMD64V3() {
		t.Fatal("XUI_AMD64_V3=0 did not disable the v3 preference")
	}
	t.Setenv("XUI_AMD64_V3", "1")
	if !xrayPrefersAMD64V3() {
		t.Fatal("XUI_AMD64_V3=1 did not keep the v3 preference")
	}
}

// xrayAssetTestServer serves the named assets and their .dgst sidecars. It
// returns the request paths in order so tests can assert what was attempted.
func xrayAssetTestServer(t *testing.T, assets map[string][]byte, badDigest map[string]bool) (*httptest.Server, func() []string) {
	t.Helper()
	var (
		mu       sync.Mutex
		requests []string
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		name := path.Base(r.URL.Path)
		mu.Lock()
		requests = append(requests, name)
		mu.Unlock()

		if base, ok := strings.CutSuffix(name, ".dgst"); ok {
			payload, found := assets[base]
			if !found {
				http.NotFound(w, r)
				return
			}
			sum := sha256.Sum256(payload)
			if badDigest[base] {
				sum[0] ^= 0xff
			}
			fmt.Fprintf(w, "SHA2-256= %s\n", hex.EncodeToString(sum[:]))
			return
		}
		payload, found := assets[name]
		if !found {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(payload)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	previous := xrayDownloadURL
	xrayDownloadURL = srv.URL
	t.Cleanup(func() { xrayDownloadURL = previous })

	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), requests...)
	}
}

func TestDownloadXRayReleasePrefersV3AndFallsBack(t *testing.T) {
	const v1Name = "Xray-linux-64.zip"
	const v3Name = "Xray-linux-64-v3.zip"
	v1Payload := xrayReleaseZip(t, "v1-core")
	v3Payload := xrayReleaseZip(t, "v3-core")

	for _, tc := range []struct {
		name         string
		assets       map[string][]byte
		badDigest    map[string]bool
		wantFile     string
		wantPayload  []byte
		wantRequests []string
		wantErr      string
	}{
		{
			name:         "prefers the v3 asset when it is available",
			assets:       map[string][]byte{v1Name: v1Payload, v3Name: v3Payload},
			wantFile:     v3Name,
			wantPayload:  v3Payload,
			wantRequests: []string{v3Name, v3Name + ".dgst"},
		},
		{
			name:         "falls back to v1 when the v3 asset is missing",
			assets:       map[string][]byte{v1Name: v1Payload},
			wantFile:     v1Name,
			wantPayload:  v1Payload,
			wantRequests: []string{v3Name, v1Name, v1Name + ".dgst"},
		},
		{
			name:         "v3 digest failure does not fall back to v1",
			assets:       map[string][]byte{v1Name: v1Payload, v3Name: v3Payload},
			badDigest:    map[string]bool{v3Name: true},
			wantRequests: []string{v3Name, v3Name + ".dgst"},
			wantErr:      "does not match the official SHA-256 checksum",
		},
		{
			name:         "no asset is an error",
			assets:       map[string][]byte{},
			wantRequests: []string{v3Name, v1Name},
			wantErr:      "unexpected HTTP 404",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			t.Setenv("TMP", tmp)
			t.Setenv("TEMP", tmp)
			srv, requests := xrayAssetTestServer(t, tc.assets, tc.badDigest)

			path, err := (&ServerService{}).downloadXRayRelease(context.Background(), srv.Client(), "v26.12.22", []string{v3Name, v1Name})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("downloadXRayRelease error = %v, want it to contain %q", err, tc.wantErr)
				}
			} else {
				if err != nil {
					t.Fatalf("downloadXRayRelease: %v", err)
				}
				got, readErr := os.ReadFile(path)
				if readErr != nil {
					t.Fatal(readErr)
				}
				if string(got) != string(tc.wantPayload) {
					t.Fatalf("downloaded payload is not the %s archive", tc.wantFile)
				}
				_ = os.Remove(path)
			}
			if got := requests(); !reflect.DeepEqual(got, tc.wantRequests) {
				t.Fatalf("requests = %v, want %v", got, tc.wantRequests)
			}
			if entries, readErr := os.ReadDir(tmp); readErr != nil {
				t.Fatal(readErr)
			} else if len(entries) != 0 {
				t.Fatalf("download left temp files behind: %v", entries)
			}
		})
	}
}

func TestDownloadXRayContextSelectsV3AssetOnLinuxAMD64(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("the host asset mapping is only relevant on linux/amd64")
	}
	t.Setenv("XUI_AMD64_V3", "1")
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
	previous := xrayHostSupportsAMD64V3
	xrayHostSupportsAMD64V3 = func() bool { return true }
	t.Cleanup(func() { xrayHostSupportsAMD64V3 = previous })

	const v3Name = "Xray-linux-64-v3.zip"
	_, requests := xrayAssetTestServer(t, map[string][]byte{v3Name: xrayReleaseZip(t, "v3-core")}, nil)
	path, err := (&ServerService{}).downloadXRayContext(context.Background(), "v26.12.22")
	if err != nil {
		t.Fatalf("downloadXRayContext: %v", err)
	}
	defer os.Remove(path)
	if got := requests(); len(got) == 0 || got[0] != v3Name {
		t.Fatalf("first asset request = %v, want %s", got, v3Name)
	}
}
