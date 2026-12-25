package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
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

// Keep the existing service tests on the same filename contract.
var adGuardFile = geodata.AdGuardFile

func adGuardToken(source string) (string, error) {
	file := geodata.AdGuardFile(source)
	page, err := assetStore().Categories(file, "", 0, 1)
	if err != nil {
		return "", err
	}
	if page.Total != 1 || !strings.HasPrefix(strings.ToUpper(page.Items[0].Code), "BLOCK-") {
		return "", errors.New("invalid AdGuard database")
	}
	if page.Items[0].Entries == 0 {
		return "", nil
	}
	return "ext:" + file + ":" + page.Items[0].Code, nil
}

func storedAdGuardLists(raw string) []string {
	var template struct {
		AdGuardLists []string `json:"adGuardLists"`
	}
	// A malformed old template must not prevent saving a repaired one.
	if json.Unmarshal([]byte(UnwrapXrayTemplateConfig(raw)), &template) != nil {
		return nil
	}
	var sources []string
	for _, url := range template.AdGuardLists {
		if source, remote, err := common.ParseRemoteRoutingURL(url); err == nil && remote {
			sources = append(sources, source)
		}
	}
	return sources
}

// Builds pin one share through apply. Only changes to asset files need all shares;
// unrelated template writes take only adGuardSaves, never the download slot.
const adGuardExclusive = 1 << 30

var (
	adGuardAssets  = semaphore.NewWeighted(adGuardExclusive)
	adGuardSaves   = semaphore.NewWeighted(1)
	adGuardUpdates = semaphore.NewWeighted(1)
)

func removeAdGuardAssets(sources, keep []string) {
	for _, source := range sources {
		if slices.Contains(keep, source) {
			continue
		}
		name := geodata.AdGuardFile(source)
		path := filepath.Join(assetDir(), name)
		assetStore().Invalidate(name)
		for _, file := range []string{path, path + ".stats"} {
			if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
				logger.Warningf("Could not remove AdGuard asset: %v", err)
			}
		}
	}
}

var errXrayTemplateConflict = errors.New("Xray settings changed concurrently; reload and retry")

func (s *SettingService) saveAdGuardTemplate(ctx context.Context, base, raw string, sources []string) error {
	ctx, cancel := context.WithTimeout(ctx, adGuardTimeout)
	defer cancel()
	previous := storedAdGuardLists(base)
	var staged []*stagedAdGuardList
	if slices.ContainsFunc(sources, func(source string) bool { return !slices.Contains(previous, source) }) {
		if err := adGuardUpdates.Acquire(ctx, 1); err != nil {
			return err
		}
		defer adGuardUpdates.Release(1)
	}
	for i, source := range sources {
		// Only startup and daily refresh recover missing assets for existing URLs.
		if slices.Contains(previous, source) {
			continue
		}
		if _, err := adGuardToken(source); err == nil {
			continue
		}
		list, err := stageAdGuardList(ctx, source)
		if err != nil {
			return fmt.Errorf("AdGuard list %d: %w", i+1, err)
		}
		defer os.RemoveAll(list.dir)
		staged = append(staged, list)
	}
	if !slices.Equal(previous, sources) {
		if err := adGuardAssets.Acquire(ctx, adGuardExclusive); err != nil {
			return err
		}
		defer adGuardAssets.Release(adGuardExclusive)
	}
	if err := adGuardSaves.Acquire(ctx, 1); err != nil {
		return err
	}
	defer adGuardSaves.Release(1)
	current, err := s.GetXrayConfigTemplate()
	if err != nil {
		return err
	}
	if current != base {
		return errXrayTemplateConflict
	}
	var affected []string
	for _, list := range staged {
		if list.changed {
			affected = append(affected, list.file)
		}
	}
	for _, source := range previous {
		if !slices.Contains(sources, source) {
			affected = append(affected, geodata.AdGuardFile(source))
		}
	}
	if len(affected) > 0 {
		if err := checkMasterAdGuardReferences(ctx, affected...); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var installed []string
	for _, list := range staged {
		if err := list.publish(); err != nil {
			removeAdGuardAssets(installed, nil)
			return err
		}
		installed = append(installed, list.source)
	}
	if err := s.saveSetting("xrayTemplateConfig", raw); err != nil {
		removeAdGuardAssets(installed, nil)
		return err
	}
	removeAdGuardAssets(previous, sources)
	return nil
}

type stagedAdGuardList struct {
	dir, file, source string
	changed           bool
	active            int
}

func stageAdGuardList(ctx context.Context, source string) (*stagedAdGuardList, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return nil, errors.New("invalid filter URL")
	}
	resp, err := adGuardClient.Do(req)
	if err != nil {
		// The outer url.Error can contain a signed URL.
		if urlErr, ok := errors.AsType[*url.Error](err); ok && urlErr.Err != nil {
			return nil, fmt.Errorf("download filter: %w", urlErr.Err)
		}
		return nil, errors.New("download filter: request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download filter: HTTP %d", resp.StatusCode)
	}
	data, stats, err := geodata.CompileAdGuard(resp.Body)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	metadata, err := json.Marshal(stats)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(assetDir(), ".adguard-*")
	if err != nil {
		return nil, err
	}
	list := &stagedAdGuardList{dir: dir, file: geodata.AdGuardFile(source), source: source, changed: true, active: stats.Active}
	path := filepath.Join(assetDir(), list.file)
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Size() == int64(len(data)) {
		old, err := os.ReadFile(path)
		list.changed = err != nil || !bytes.Equal(old, data)
	}
	if list.changed {
		err = os.WriteFile(filepath.Join(dir, list.file), data, 0o600)
	}
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, list.file+".stats"), metadata, 0o600)
	}
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	return list, nil
}

func (list *stagedAdGuardList) publish() error {
	from, to := filepath.Join(list.dir, list.file), filepath.Join(assetDir(), list.file)
	if list.changed {
		if err := os.Rename(from, to); err != nil {
			return err
		}
		assetStore().Invalidate(list.file)
	}
	if err := os.Rename(from+".stats", to+".stats"); err != nil {
		logger.Warningf("Could not save AdGuard import statistics: %v", err)
	}
	return nil
}

func updateAdGuardList(ctx context.Context, source string, refresh bool) (bool, error) {
	source, remote, err := common.ParseRemoteRoutingURL(source)
	if err != nil || !remote {
		return false, errors.New("expected an HTTPS filter URL without credentials")
	}
	if err := adGuardUpdates.Acquire(ctx, 1); err != nil {
		return false, err
	}
	defer adGuardUpdates.Release(1)
	previous, err := adGuardToken(source)
	if !refresh && err == nil {
		return false, nil
	}
	list, err := stageAdGuardList(ctx, source)
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(list.dir)
	if err := adGuardAssets.Acquire(ctx, adGuardExclusive); err != nil {
		return false, err
	}
	defer adGuardAssets.Release(adGuardExclusive)
	current, err := (&SettingService{}).GetXrayConfigTemplate()
	if err != nil {
		return false, err
	}
	var template xrayTemplate
	if err := json.Unmarshal([]byte(UnwrapXrayTemplateConfig(current)), &template); err != nil {
		return false, err
	}
	if !slices.ContainsFunc(template.AdGuardLists, func(raw string) bool {
		url, remote, err := common.ParseRemoteRoutingURL(raw)
		return err == nil && remote && url == source
	}) {
		return false, nil
	}
	if err := template.checkAdGuardReferences(list.file); err != nil {
		return false, err
	}
	if err := checkMasterAdGuardReferences(ctx, list.file); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := list.publish(); err != nil {
		return false, err
	}
	return list.changed && (previous != "" || list.active != 0), nil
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
	_ = adGuardAssets.Acquire(context.Background(), 1)
	defer adGuardAssets.Release(1)
	result := make(map[string]geodata.AdGuardStats)
	for _, url := range template.AdGuardLists {
		source, remote, err := common.ParseRemoteRoutingURL(url)
		if err != nil || !remote {
			continue
		}
		file := geodata.AdGuardFile(source)
		f, err := os.OpenInRoot(assetDir(), file+".stats")
		if err != nil {
			continue
		}
		var stats geodata.AdGuardStats
		err = json.NewDecoder(io.LimitReader(f, 1024)).Decode(&stats)
		f.Close()
		if err != nil || stats.Accepted < stats.Active || stats.Skipped < 0 || stats.Active < 0 {
			continue
		}
		if category, err := assetStore().Lookup(file, stats.Code); err == nil && category.Entries == stats.Active {
			result[url] = stats
		}
	}
	return result
}

// reservedAdGuardFile reports a panel-owned database, limited to files when any are given.
func reservedAdGuardFile(name string, files []string) bool {
	file := filepath.Base(name)
	return geodata.IsAdGuardFile(file) && (len(files) == 0 ||
		slices.ContainsFunc(files, func(target string) bool { return strings.EqualFold(target, file) }))
}

// rejectAdGuardSelectors inspects decoded strings, so neither an escaped name nor the
// comma form the core splits can pin a generated category.
func rejectAdGuardSelectors(raw []byte, files ...string) error {
	if !bytes.Contains(raw, []byte("ext")) && !bytes.Contains(raw, []byte(`\u`)) {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		value, ok := token.(string)
		if !ok {
			continue
		}
		for selector := range strings.SplitSeq(value, ",") {
			if ref, _ := geodata.ParseReference(selector, geodata.KindSite); ref.File != "" && reservedAdGuardFile(ref.File, files) {
				return fmt.Errorf("%s is reserved for AdGuard; remove the manual reference or use a separate geodata file", ref.File)
			}
		}
	}
}

// checkMasterAdGuardReferences protects rules a master pushed before admission refused these
// selectors: they live outside the template and would lose their category with the file.
func checkMasterAdGuardReferences(ctx context.Context, files ...string) error {
	rows, err := masterRoutingRows(database.GetDB().WithContext(ctx))
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := rejectAdGuardSelectors([]byte(row.Rules), files...); err != nil {
			return fmt.Errorf("routing rules from master %s: %w", row.MasterGuid, err)
		}
	}
	return nil
}

func (t *xrayTemplate) checkAdGuardReferences(files ...string) error {
	for _, raw := range [][]byte{t.RouterConfig, t.DNSConfig} {
		if err := rejectAdGuardSelectors(raw, files...); err != nil {
			return err
		}
	}
	var config struct{ Assets []struct{ File string } }
	if len(t.Geodata) != 0 && json.Unmarshal(t.Geodata, &config) == nil {
		for _, asset := range config.Assets {
			if reservedAdGuardFile(asset.File, files) {
				return fmt.Errorf("%s is reserved for AdGuard; use a different geodata filename", asset.File)
			}
		}
	}
	return nil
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
		if token != "" {
			tokens = append(tokens, token)
		}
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
	return errors.Join(failures...)
}
