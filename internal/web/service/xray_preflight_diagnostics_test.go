package service

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestXrayNamedGeodataScansActiveTokens(t *testing.T) {
	cfg := &xray.Config{
		RouterConfig:    json_util.RawMessage(`{"domainStrategy":"IPIfNonMatch","rules":[{"domain":["geosite:google"],"ip":["!geoip:private"],"outboundTag":"proxy"}]}`),
		DNSConfig:       json_util.RawMessage(`{"servers":[{"address":"localhost","domains":["ext:geosite_IR.dat:ir"]}]}`),
		OutboundConfigs: json_util.RawMessage(`[{"protocol":"freedom","tag":"direct"}]`),
		InboundConfigs: []xray.InboundConfig{{
			StreamSettings: json_util.RawMessage(`{}`),
			Sniffing:       json_util.RawMessage(`{"enabled":true,"domainsExcluded":["geosite:ads"]}`),
		}},
	}
	named := xrayNamedGeodata(cfg)
	for _, want := range []string{"geoip.dat", "geosite.dat", "geosite_IR.dat"} {
		if _, ok := named[want]; !ok {
			t.Errorf("xrayNamedGeodata misses %q, got %v", want, named)
		}
	}
	if len(named) != 3 {
		t.Fatalf("xrayNamedGeodata = %v, want exactly the three named databases", named)
	}
}

// An asset only listed in the geodata schedule is not in use: it must not be
// named, or an unused modern asset would be reported as a failure cause.
func TestXrayNamedGeodataSkipsScheduledSection(t *testing.T) {
	cfg := &xray.Config{
		Geodata: json_util.RawMessage(`{"assets":[{"url":"https://example.com/geoip.dat","file":"geoip_IR.dat"}]}`),
	}
	if named := xrayNamedGeodata(cfg); len(named) != 0 {
		t.Fatalf("scheduled-only assets named as active: %v", named)
	}
}

func TestXrayPreflightReasonKeepsFixedCategories(t *testing.T) {
	cfg := &xray.Config{}
	if got := xrayPreflightReason(nil, cfg); got != xray.ConfigTestRejected.String() {
		t.Fatalf("nil error reason = %q, want the generic rejection", got)
	}
	if got := xrayPreflightReason(errors.New("raw core text: secret"), cfg); got != xray.ConfigTestRejected.String() {
		t.Fatalf("untyped reason = %q, want the generic rejection", got)
	}
	for category, want := range map[xray.ConfigTestCategory]string{
		xray.ConfigTestTimeout:     xray.ConfigTestTimeout.String(),
		xray.ConfigTestExecutable:  xray.ConfigTestExecutable.String(),
		xray.ConfigTestPreparation: xray.ConfigTestPreparation.String(),
	} {
		if got := xrayPreflightReason(&xray.ConfigTestFailure{Category: category}, cfg); got != want {
			t.Errorf("category %v reason = %q, want %q", category, got, want)
		}
	}
}

// An absent allowlisted asset the candidate actively names is the one provable
// fact added to the rejection; the panel does not manage this asset folder, so
// it can never fetch the file itself.
func TestXrayPreflightReasonNamesMissingAllowlistedAsset(t *testing.T) {
	assetDir, binDir := t.TempDir(), t.TempDir()
	t.Setenv("XRAY_LOCATION_ASSET", assetDir)
	t.Setenv("XUI_BIN_FOLDER", binDir)
	cfg := &xray.Config{
		RouterConfig: json_util.RawMessage(`{"rules":[{"domain":["ext:geoip_IR.dat:ir"],"outboundTag":"proxy"}]}`),
	}
	rejected := &xray.ConfigTestFailure{Category: xray.ConfigTestRejected}
	if err := os.WriteFile(filepath.Join(assetDir, "geoip_IR.dat"), []byte("asset"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := xrayPreflightReason(rejected, cfg); got != xray.ConfigTestRejected.String() {
		t.Fatalf("reason with the asset present = %q, want the generic rejection", got)
	}
	if err := os.Remove(filepath.Join(assetDir, "geoip_IR.dat")); err != nil {
		t.Fatal(err)
	}
	want := xray.ConfigTestRejected.String() + "; the asset folder is missing geodata it names: geoip_IR.dat"
	if got := xrayPreflightReason(rejected, cfg); got != want {
		t.Fatalf("reason = %q, want %q", got, want)
	}
}

// A file the panel downloads on demand is awaited before the preflight, so it
// must never be named as a rejection cause here.
func TestXrayPreflightReasonSkipsOnDemandAssets(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XRAY_LOCATION_ASSET", dir)
	t.Setenv("XUI_BIN_FOLDER", dir)
	cfg := &xray.Config{
		RouterConfig: json_util.RawMessage(`{"rules":[{"domain":["ext:geoip_IR.dat:ir"],"outboundTag":"proxy"}]}`),
	}
	rejected := &xray.ConfigTestFailure{Category: xray.ConfigTestRejected}
	if got := xrayPreflightReason(rejected, cfg); got != xray.ConfigTestRejected.String() {
		t.Fatalf("on-demand asset reason = %q, want the generic rejection", got)
	}
}

// A custom asset name is untrusted user content: it is counted, never named.
func TestXrayPreflightReasonWithholdsCustomAssetNames(t *testing.T) {
	assetDir, binDir := t.TempDir(), t.TempDir()
	t.Setenv("XRAY_LOCATION_ASSET", assetDir)
	t.Setenv("XUI_BIN_FOLDER", binDir)
	cfg := &xray.Config{
		RouterConfig: json_util.RawMessage(`{"rules":[{"domain":["ext:secret-custom.geo.dat:ir"],"outboundTag":"proxy"}]}`),
	}
	rejected := &xray.ConfigTestFailure{Category: xray.ConfigTestRejected}
	want := xray.ConfigTestRejected.String() + "; the asset folder is missing geodata it names: 1 unnamed custom asset"
	if got := xrayPreflightReason(rejected, cfg); got != want {
		t.Fatalf("reason = %q, want %q", got, want)
	}
}

// A category that says nothing about geodata never grows the missing-asset
// detail, even when an asset is provably absent.
func TestXrayPreflightReasonEnrichesRejectionOnly(t *testing.T) {
	assetDir, binDir := t.TempDir(), t.TempDir()
	t.Setenv("XRAY_LOCATION_ASSET", assetDir)
	t.Setenv("XUI_BIN_FOLDER", binDir)
	cfg := &xray.Config{
		RouterConfig: json_util.RawMessage(`{"rules":[{"domain":["ext:geoip_IR.dat:ir"],"outboundTag":"proxy"}]}`),
	}
	if got := xrayPreflightReason(&xray.ConfigTestFailure{Category: xray.ConfigTestTimeout}, cfg); got != xray.ConfigTestTimeout.String() {
		t.Fatalf("timeout reason = %q, want the fixed timeout message", got)
	}
}
