package service

import (
	"context"
	"errors"
	"fmt"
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

var xrayGeofileFetches = &geofileFetches{inFlight: map[string]*geofileFetch{}, failures: map[string]string{}}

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

type xrayBinaryVersionCache struct {
	mu      sync.Mutex
	entries map[string]string
}

const maxXrayBinaryVersionCacheEntries = 16

var (
	xrayCandidateVersions  = &xrayBinaryVersionCache{entries: map[string]string{}}
	probeXrayBinaryVersion = xray.ProbeVersion
	xrayBinaryIdentity     = xray.ExecutableIdentityForPath
)

func (c *xrayBinaryVersionCache) get(digest string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	version, ok := c.entries[digest]
	return version, ok
}

func (c *xrayBinaryVersionCache) set(digest, version string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= maxXrayBinaryVersionCacheEntries {
		clear(c.entries)
	}
	c.entries[digest] = version
}

// xrayBinaryVersion probes binaryPath and caches the result only for its exact SHA-256 identity.
func xrayBinaryVersion(ctx context.Context, binaryPath string) (string, error) {
	digestBefore, err := xrayBinaryIdentity(binaryPath)
	if err != nil {
		return "", err
	}
	if cached, ok := xrayCandidateVersions.get(digestBefore); ok {
		return cached, nil
	}
	version, err := probeXrayBinaryVersion(ctx, binaryPath)
	if err != nil {
		return "", err
	}
	if _, ok := compareXrayCoreVersions(version, unscheduledGeodataStatRemovedVersion); !ok {
		return "", errors.New("unrecognized xray core version")
	}
	digestAfter, err := xrayBinaryIdentity(binaryPath)
	if err != nil || digestAfter != digestBefore {
		return "", errors.New("xray binary changed during version probe")
	}
	xrayCandidateVersions.set(digestBefore, version)
	return version, nil
}

func xrayBinaryRequiresUnscheduledGeodata(ctx context.Context, binaryPath string) (bool, error) {
	version, err := xrayBinaryVersion(ctx, binaryPath)
	if err != nil {
		return false, err
	}
	return xrayCoreRequiresUnscheduledGeodata(version), nil
}

// missingGeofiles lists the databases cfg names that the panel has yet to download.
func missingGeofiles(cfg *xray.Config) []string {
	return missingGeofilesForBinary(context.Background(), cfg, xray.GetBinaryPath())
}

func missingGeofilesForBinary(ctx context.Context, cfg *xray.Config, binaryPath string) []string {
	named := map[string]struct{}{}
	add := func(name string) { named[name] = struct{}{} }
	scanXrayConfigFiles(cfg, map[string]struct{}{}, add)
	visitScheduledGeofiles(cfg, add)

	var unscheduledMissing []string
	unscheduledSeen := map[string]struct{}{}
	visitUnscheduledGeofiles(cfg, func(name string) {
		if _, ok := named[name]; ok {
			return
		}
		if _, ok := unscheduledSeen[name]; ok {
			return
		}
		unscheduledSeen[name] = struct{}{}
		if fetchedOnDemand(name) {
			unscheduledMissing = append(unscheduledMissing, name)
		}
	})
	if len(unscheduledMissing) > 0 {
		if legacy, err := xrayBinaryRequiresUnscheduledGeodata(ctx, binaryPath); err != nil {
			logger.Warningf("skipping unscheduled geodata lookup: unable to determine candidate xray version: %v", err)
		} else if legacy {
			for _, name := range unscheduledMissing {
				named[name] = struct{}{}
			}
		}
	}

	var missing []string
	for name := range named {
		if fetchedOnDemand(name) {
			missing = append(missing, name)
		}
	}
	slices.Sort(missing)
	return missing
}

// downloadMissingGeofilesContext coalesces concurrent geofile downloads through
// xrayGeofileFetches and stops waiting if ctx is canceled.
func downloadMissingGeofilesContext(ctx context.Context, cfg *xray.Config) error {
	return downloadMissingGeofilesForBinaryContext(ctx, cfg, xray.GetBinaryPath())
}

func downloadMissingGeofilesForBinaryContext(ctx context.Context, cfg *xray.Config, binaryPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	missing := missingGeofilesForBinary(ctx, cfg, binaryPath)
	if err := ctx.Err(); err != nil {
		return err
	}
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
	missing := missingGeofiles(cfg)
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
