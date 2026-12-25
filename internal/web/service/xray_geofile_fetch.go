package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// ErrGeofileDownloading marks a config that is saved and waits only for a database the
// panel is downloading; it is applied as soon as the file is on disk.
var ErrGeofileDownloading = errors.New("downloading a geo database the config uses")

type geofileDownloadingError struct{ names string }

func (e *geofileDownloadingError) Error() string {
	return "config refused: downloading geo database " + e.names + ", which the config uses"
}

func (e *geofileDownloadingError) Is(target error) bool { return target == ErrGeofileDownloading }

type geofileFetch struct {
	done       chan struct{}
	err        string
	localNames map[string]struct{}
}

// geofileFetches tracks the databases being downloaded for a config that names them and
// why the last attempt failed, so a refused config can say whether to wait or what broke.
type geofileFetches struct {
	mu       sync.Mutex
	running  sync.WaitGroup
	inFlight map[string]*geofileFetch
	failures map[string]string
}

var (
	xrayGeofileFetches = &geofileFetches{inFlight: map[string]*geofileFetch{}, failures: map[string]string{}}
	probeXrayVersion   = xray.ProbeVersion
)

// claim marks the names nobody is downloading yet as in flight and returns them,
// any already-running fetches to await, and the previous failure if any.
func (f *geofileFetches) claim(names []string, localXray bool) (claimed []string, own *geofileFetch, wait []*geofileFetch, lastFailure string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	seen := map[*geofileFetch]struct{}{}
	for _, name := range names {
		if xrayAssetExists(name) {
			continue
		}
		if failure := f.failures[name]; failure != "" {
			lastFailure = failure
		}
		if existing, busy := f.inFlight[name]; busy {
			if localXray {
				existing.localNames[name] = struct{}{}
			}
			if _, added := seen[existing]; !added {
				seen[existing] = struct{}{}
				wait = append(wait, existing)
			}
			continue
		}
		if own == nil {
			own = &geofileFetch{done: make(chan struct{}), localNames: map[string]struct{}{}}
		}
		if localXray {
			own.localNames[name] = struct{}{}
		}
		f.inFlight[name] = own
		claimed = append(claimed, name)
	}
	if len(claimed) > 0 {
		f.running.Add(1)
	}
	return claimed, own, wait, lastFailure
}

// release publishes the batch result before any local lifecycle action runs.
func (f *geofileFetches) release(names []string, own *geofileFetch, failure string) (notify, retry bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	own.err = failure
	for _, name := range names {
		if f.inFlight[name] == own {
			delete(f.inFlight, name)
			delete(f.failures, name)
			if failure != "" && !xrayAssetExists(name) {
				f.failures[name] = failure
			}
		}
	}
	for name := range own.localNames {
		if !xrayAssetExists(name) {
			retry = true
		}
	}
	close(own.done)
	return len(own.localNames) > 0, retry
}

// geofilesInstallIntoCoreAssets reports whether a database the panel downloads lands where
// the core reads it: an operator who moved XRAY_LOCATION_ASSET manages that folder.
func geofilesInstallIntoCoreAssets() bool {
	core, err := filepath.Abs(xrayAssetDirs()[0])
	if err != nil {
		return false
	}
	panel, err := filepath.Abs(config.GetBinFolderPath())
	return err == nil && core == panel
}

func xrayAssetExists(name string) bool {
	for _, dir := range xrayAssetDirs() {
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// fetchedOnDemand reports a database that is absent only because nothing has used it yet:
// the panel knows its upstream and downloads it when a config first names it.
func fetchedOnDemand(name string) bool {
	if _, known := geofileAllowlist[name]; !known {
		return false
	}
	return geofilesInstallIntoCoreAssets() && !xrayAssetExists(name)
}

// missingGeofiles lists the databases cfg names that the panel has yet to download.
func missingGeofiles(cfg *xray.Config) []string {
	named := map[string]struct{}{}
	// Plain "geoip:"/"geosite:" rules name databases every build ships; only ext: rules
	// and the scheduled geodata name files the panel may still have to download.
	scanXrayConfigFiles(cfg, map[string]struct{}{}, func(name string, shipped bool) {
		if !shipped {
			named[name] = struct{}{}
		}
	})
	visitScheduledGeofiles(cfg, func(name string) { named[name] = struct{}{} })
	var missing []string
	for name := range named {
		if fetchedOnDemand(name) {
			missing = append(missing, name)
		}
	}
	slices.Sort(missing)
	return missing
}

// visitNeededGeofiles names every database the core reads for cfg, shipped or not: the
// preflight refusal reports absent ones even when a rebuild of the panel ships them.
func visitNeededGeofiles(cfg *xray.Config, visit func(name string, shipped bool)) {
	scanXrayConfigFiles(cfg, map[string]struct{}{}, visit)
	visitScheduledGeofiles(cfg, func(name string) { visit(name, false) })
}

// preflightRefusal explains a failed config test. A database the config uses and the core cannot
// find is named only when the panel knows it: another file name is the operator's own text.
func preflightRefusal(err error, cfg *xray.Config) string {
	reason := "config refused: " + err.Error()
	if failure, ok := errors.AsType[*xray.ConfigTestFailure](err); !ok || failure.Category != xray.ConfigTestRejected {
		return reason
	}
	known, custom := map[string]struct{}{}, map[string]struct{}{}
	visitNeededGeofiles(cfg, func(name string, _ bool) {
		if xrayAssetExists(name) {
			return
		}
		if _, listed := geofileAllowlist[name]; listed {
			known[name] = struct{}{}
		} else {
			custom[name] = struct{}{}
		}
	})
	missing := slices.Sorted(maps.Keys(known))
	if len(custom) > 0 {
		missing = append(missing, fmt.Sprintf("custom files (%d)", len(custom)))
	}
	if len(missing) == 0 {
		return reason
	}
	return reason + "; the asset folder lacks geo databases it uses: " + strings.Join(missing, ", ")
}

func isSafeXrayAssetName(name string) bool {
	return name != "." && fs.ValidPath(name) && !strings.ContainsAny(name, "\\:")
}

func safeUnscheduledGeofiles(cfg *xray.Config) []string {
	named := map[string]struct{}{}
	visitUnscheduledGeofiles(cfg, func(name string) {
		if isSafeXrayAssetName(name) {
			named[name] = struct{}{}
		}
	})
	if len(named) == 0 {
		return nil
	}
	out := make([]string, 0, len(named))
	for name := range named {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func missingSafeUnscheduledGeofiles(cfg *xray.Config) []string {
	var missing []string
	for _, name := range safeUnscheduledGeofiles(cfg) {
		if !xrayAssetExists(name) {
			missing = append(missing, name)
		}
	}
	return missing
}

func downloadableUnscheduledGeofiles(cfg *xray.Config) []string {
	var missing []string
	for _, name := range safeUnscheduledGeofiles(cfg) {
		if fetchedOnDemand(name) {
			missing = append(missing, name)
		}
	}
	return missing
}

func mergeGeofileNames(groups ...[]string) []string {
	seen := map[string]struct{}{}
	for _, group := range groups {
		for _, name := range group {
			seen[name] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// classifyCandidateUnscheduledGeofiles probes binaryPath once only when cfg names missing
// safe unscheduled assets. Unknown or modern cores add no legacy downloads.
func classifyCandidateUnscheduledGeofiles(ctx context.Context, cfg *xray.Config, binaryPath string) (tracked, downloadable []string, snap xray.ExecutableSnapshot, legacy bool) {
	missingSafe := missingSafeUnscheduledGeofiles(cfg)
	if len(missingSafe) == 0 {
		return nil, nil, xray.ExecutableSnapshot{}, false
	}
	version, snap, err := probeXrayVersion(ctx, binaryPath)
	if err != nil {
		logger.Warning("xray version probe failed for candidate binary; skipping unscheduled geodata auto-fetch")
		return nil, nil, xray.ExecutableSnapshot{}, false
	}
	if _, ok := parseXrayCoreVersionParts(version); !ok {
		logger.Warning("xray version probe returned unrecognized version; skipping unscheduled geodata auto-fetch")
		return nil, nil, xray.ExecutableSnapshot{}, false
	}
	if !xrayCoreRequiresUnscheduledGeodata(version) {
		return nil, nil, snap, false
	}
	if !snap.MatchesCurrent() {
		logger.Warning("xray candidate binary changed during version probe; skipping unscheduled geodata auto-fetch")
		return nil, nil, xray.ExecutableSnapshot{}, false
	}
	tracked = safeUnscheduledGeofiles(cfg)
	for _, name := range missingSafe {
		if fetchedOnDemand(name) {
			downloadable = append(downloadable, name)
		}
	}
	return tracked, downloadable, snap, true
}

// downloadMissingGeofilesContext coalesces concurrent geofile downloads through
// xrayGeofileFetches and stops waiting if ctx is canceled.
func downloadMissingGeofilesContext(ctx context.Context, cfg *xray.Config) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return downloadGeofileNamesContext(ctx, missingGeofiles(cfg))
}

func downloadGeofileNamesContext(ctx context.Context, names []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	missing := mergeGeofileNames(names)
	if len(missing) == 0 {
		return nil
	}
	claimed, own, wait, _ := xrayGeofileFetches.claim(missing, false)
	if len(claimed) > 0 {
		wait = append(wait, own)
		go (&XrayService{}).fetchGeofiles(claimed, own)
	}
	var failures []string
	for _, entry := range wait {
		select {
		case <-entry.done:
			if entry.err != "" {
				failures = append(failures, entry.err)
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	missing = slices.DeleteFunc(missing, xrayAssetExists)
	if len(missing) > 0 {
		if len(failures) == 0 {
			failures = append(failures, "file still missing after download")
		}
		return fmt.Errorf("geo database %s could not be downloaded: %s", strings.Join(missing, ", "), strings.Join(failures, "; "))
	}
	return nil
}

// awaitGeofiles refuses a config whose databases are still missing and downloads them in
// the background: the caller holds the Xray lifecycle lock, and one database is 87 MB.
func (s *XrayService) awaitGeofiles(cfg *xray.Config) error {
	return s.awaitGeofileNames(missingGeofiles(cfg))
}

func (s *XrayService) awaitGeofilesForInstalledBinary(cfg *xray.Config) ([]string, error) {
	tracked, downloadable, snap, legacy := classifyCandidateUnscheduledGeofiles(context.Background(), cfg, xray.GetBinaryPath())
	missing := missingGeofiles(cfg)
	if legacy && len(downloadable) > 0 && snap.MatchesCurrent() {
		missing = mergeGeofileNames(missing, downloadable)
	}
	return tracked, s.awaitGeofileNames(missing)
}

func (s *XrayService) awaitGeofileNames(missing []string) error {
	if len(missing) == 0 {
		return nil
	}
	claimed, own, wait, lastFailure := xrayGeofileFetches.claim(missing, true)
	if len(claimed) == 0 && len(wait) == 0 {
		return nil
	}
	if len(claimed) > 0 {
		go s.fetchGeofiles(claimed, own)
	}
	names := strings.Join(missing, ", ")
	if lastFailure != "" {
		return fmt.Errorf("config refused: geo database %s could not be downloaded, retrying: %s", names, lastFailure)
	}
	return &geofileDownloadingError{names: names}
}

func (s *XrayService) fetchGeofiles(names []string, own *geofileFetch) {
	defer xrayGeofileFetches.running.Done()
	wanted := make(map[string]geofileEntry, len(names))
	for _, name := range names {
		wanted[name] = geofileAllowlist[name]
	}
	_, failures := (&ServerService{}).installGeofiles(wanted)
	failure := strings.Join(failures, "; ")
	if failure == "" && slices.ContainsFunc(names, func(name string) bool { return !xrayAssetExists(name) }) {
		failure = "file still missing after download"
	}
	notify, retry := xrayGeofileFetches.release(names, own, failure)
	if !notify {
		return
	}
	if failure != "" {
		logger.Warningf("geo database %s could not be downloaded: %s", strings.Join(names, ", "), failure)
	}
	if retry {
		// The config stays refused until a later attempt gets the file.
		s.SetToNeedReconcile()
		return
	}
	logger.Info("downloaded the geo databases needed by the local Xray config")
	if s.IsXrayRunning() {
		s.ReconcileNow()
		return
	}
	if err := s.RestartXrayFrom(false, XrayOriginGeodataUpdate); err != nil && !errors.Is(err, ErrXrayCandidateDeferred) {
		logger.Warning("start Xray after a geo database download failed:", err)
	}
}
