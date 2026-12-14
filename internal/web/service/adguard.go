package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/netsafe"
	"github.com/mhsanaei/3x-ui/v3/internal/xray/geodata"
)

const adGuardTimeout = 20 * time.Second

var adGuardClient = &http.Client{
	Timeout: adGuardTimeout,
	Transport: &http.Transport{
		DialContext:       netsafe.SSRFGuardedDialContext,
		DisableKeepAlives: true,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if req.URL.Scheme != "https" || req.URL.User != nil || req.URL.Hostname() == "" {
			return errors.New("redirect must use HTTPS without credentials")
		}
		return nil
	},
}

func adGuardFile(source string) string {
	sum := sha256.Sum256([]byte(source))
	return fmt.Sprintf("geosite_3xui_adguard_%x.dat", sum[:16])
}

func adGuardToken(source string) (string, error) {
	file := adGuardFile(source)
	page, err := assetStore().Categories(file, "", 0, 1)
	if err != nil {
		return "", err
	}
	if page.Total != 1 || page.Items[0].Entries == 0 || !strings.HasPrefix(strings.ToUpper(page.Items[0].Code), "BLOCK-") {
		return "", errors.New("invalid AdGuard database")
	}
	return "ext:" + file + ":" + page.Items[0].Code, nil
}

func (s *SettingService) storedAdGuardLists() ([]string, error) {
	raw, err := s.GetXrayConfigTemplate()
	if err != nil {
		return nil, err
	}
	var template struct {
		AdGuardLists []string `json:"adGuardLists"`
	}
	// A malformed old template must not prevent saving a repaired one.
	if json.Unmarshal([]byte(UnwrapXrayTemplateConfig(raw)), &template) != nil {
		return nil, nil
	}
	var sources []string
	for _, url := range template.AdGuardLists {
		if source, remote, err := common.ParseRemoteRoutingURL(url); err == nil && remote {
			sources = append(sources, source)
		}
	}
	return sources, nil
}

// Serialize template publication and cleanup, but never hold this during a background download.
var adGuardSaves = semaphore.NewWeighted(1)

func removeAdGuardAssets(sources, keep []string) {
	for _, source := range sources {
		if slices.Contains(keep, source) {
			continue
		}
		path := filepath.Join(assetDir(), adGuardFile(source))
		for _, file := range []string{path, path + ".stats"} {
			if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
				logger.Warningf("Could not remove AdGuard asset: %v", err)
			}
		}
	}
}

func (s *SettingService) saveAdGuardTemplate(ctx context.Context, raw string, sources []string) error {
	ctx, cancel := context.WithTimeout(ctx, adGuardTimeout)
	defer cancel()
	if err := adGuardSaves.Acquire(ctx, 1); err != nil {
		return err
	}
	defer adGuardSaves.Release(1)
	previous, err := s.storedAdGuardLists()
	if err != nil {
		return err
	}
	if err := importAdGuardLists(ctx, sources, previous); err != nil {
		removeAdGuardAssets(sources, previous)
		return err
	}
	if err := s.saveSetting("xrayTemplateConfig", raw); err != nil {
		removeAdGuardAssets(sources, previous)
		return err
	}
	removeAdGuardAssets(previous, sources)
	return nil
}

func importAdGuardLists(ctx context.Context, sources, previous []string) error {
	for i, source := range sources {
		// Startup and daily refresh own recovery of missing assets, not routing edits.
		if slices.Contains(previous, source) {
			continue
		}
		if _, err := updateAdGuardList(ctx, source, false); err != nil {
			return fmt.Errorf("AdGuard list %d: %w", i+1, err)
		}
	}
	return ctx.Err()
}

// Serialize compiles across concurrent saves and refreshes to bound peak memory.
var adGuardUpdates = semaphore.NewWeighted(1)

func updateAdGuardList(ctx context.Context, source string, refresh bool) (bool, error) {
	source, remote, err := common.ParseRemoteRoutingURL(source)
	if err != nil || !remote {
		return false, errors.New("expected an HTTPS filter URL without credentials")
	}
	if !refresh {
		if _, err := adGuardToken(source); err == nil {
			return false, nil
		}
	}
	if err := adGuardUpdates.Acquire(ctx, 1); err != nil {
		return false, err
	}
	defer adGuardUpdates.Release(1)
	// Another save may have installed this list while we waited.
	if !refresh {
		if _, err := adGuardToken(source); err == nil {
			return false, nil
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return false, errors.New("invalid filter URL")
	}
	resp, err := adGuardClient.Do(req)
	if err != nil {
		// The outer url.Error can contain a signed URL.
		return false, fmt.Errorf("download filter: %w", errors.Unwrap(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("download filter: HTTP %d", resp.StatusCode)
	}
	data, stats, err := geodata.CompileAdGuard(resp.Body)
	if err != nil {
		return false, err
	}
	file := adGuardFile(source)
	changed, err := installAdGuardAsset(file, data)
	if err != nil {
		return false, err
	}
	// Count-only changes must not invalidate Xray's matcher cache.
	metadata, err := json.Marshal(stats)
	if err == nil {
		_, err = installAdGuardAsset(file+".stats", metadata)
	}
	if err != nil {
		logger.Warningf("Could not save AdGuard import statistics: %v", err)
	}
	return changed, nil
}

// AdGuardImportStats returns only counters that match the installed category.
// Keep these outside the editable template and never download on a settings read.
func AdGuardImportStats(raw string) map[string]geodata.AdGuardStats {
	var template struct {
		AdGuardLists []string `json:"adGuardLists"`
	}
	if json.Unmarshal([]byte(raw), &template) != nil || len(template.AdGuardLists) > 8 {
		return nil
	}
	result := make(map[string]geodata.AdGuardStats)
	for _, url := range template.AdGuardLists {
		source, remote, err := common.ParseRemoteRoutingURL(url)
		if err != nil || !remote {
			continue
		}
		file := adGuardFile(source)
		f, err := os.OpenInRoot(assetDir(), file+".stats")
		if err != nil {
			continue
		}
		var stats geodata.AdGuardStats
		err = json.NewDecoder(io.LimitReader(f, 1024)).Decode(&stats)
		f.Close()
		if err != nil || stats.Accepted < stats.Active || stats.Skipped < 0 || stats.Active < 1 {
			continue
		}
		if category, err := assetStore().Lookup(file, stats.Code); err == nil && category.Entries == stats.Active {
			result[url] = stats
		}
	}
	return result
}

func installAdGuardAsset(file string, data []byte) (bool, error) {
	dir := assetDir()
	path := filepath.Join(dir, file)
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Size() == int64(len(data)) {
		if previous, err := os.ReadFile(path); err == nil && bytes.Equal(previous, data) {
			return false, nil
		}
	}
	tmp, err := os.CreateTemp(dir, ".adguard-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(data)
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return false, err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return false, err
	}
	return true, nil
}

func (t *xrayTemplate) validateAdGuardLists() error {
	if len(t.AdGuardLists) == 0 {
		return nil
	}
	if len(t.AdGuardLists) > 8 {
		return errors.New("at most 8 AdGuard lists are supported")
	}
	for i, raw := range t.AdGuardLists {
		source, remote, err := common.ParseRemoteRoutingURL(raw)
		if err != nil || !remote {
			return fmt.Errorf("AdGuard list %d: expected an HTTPS filter URL without credentials", i+1)
		}
		if slices.Contains(t.AdGuardLists[:i], source) {
			return fmt.Errorf("AdGuard list %d: duplicate URL", i+1)
		}
		t.AdGuardLists[i] = source
	}
	var outbounds []struct{ Tag, Protocol string }
	if err := json.Unmarshal(t.OutboundConfigs, &outbounds); err == nil {
		for _, outbound := range outbounds {
			if outbound.Tag == "blocked" && strings.EqualFold(outbound.Protocol, "blackhole") {
				return nil
			}
		}
	}
	return errors.New("AdGuard lists require a blackhole outbound tagged blocked")
}

func (t *xrayTemplate) adGuardTokens() []string {
	if err := t.validateAdGuardLists(); err != nil {
		logger.Warning("AdGuard lists:", err)
		return nil
	}
	var tokens []string
	for i, source := range t.AdGuardLists {
		token, err := adGuardToken(source)
		if err != nil {
			// A restored database may precede the asset download. Keep other routes usable.
			logger.Warningf("AdGuard list %d unavailable: %v", i+1, err)
			continue
		}
		tokens = append(tokens, token)
	}
	return tokens
}

// RefreshAdGuardLists restores missing databases on startup and checks all lists daily.
// Each download stands alone so one unavailable host cannot hold up the others.
func (s *XrayService) RefreshAdGuardLists(ctx context.Context, refresh bool) error {
	raw, err := s.settingService.GetXrayConfigTemplate()
	if err != nil {
		return err
	}
	var template xrayTemplate
	if err := json.Unmarshal([]byte(raw), &template); err != nil {
		return err
	}
	if err := template.validateAdGuardLists(); err != nil {
		return err
	}
	var failures []error
	for i, source := range template.AdGuardLists {
		changed, err := updateAdGuardList(ctx, source, refresh)
		if err != nil {
			failures = append(failures, fmt.Errorf("AdGuard list %d: %w", i+1, err))
		}
		if changed {
			s.SetToNeedReconcile()
		}
	}
	// A save may have removed a URL while its database or statistics were downloading.
	if len(template.AdGuardLists) != 0 {
		if err := adGuardSaves.Acquire(ctx, 1); err != nil {
			return errors.Join(append(failures, err)...)
		}
		defer adGuardSaves.Release(1)
		current, err := s.settingService.storedAdGuardLists()
		if err != nil {
			return errors.Join(append(failures, err)...)
		}
		removeAdGuardAssets(template.AdGuardLists, current)
	}
	return errors.Join(failures...)
}
