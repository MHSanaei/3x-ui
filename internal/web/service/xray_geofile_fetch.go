package service

import (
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

// geofileFetches tracks the databases being downloaded for a config that names them and
// why the last attempt failed, so a refused config can say whether to wait or what broke.
type geofileFetches struct {
	mu       sync.Mutex
	running  sync.WaitGroup
	inFlight map[string]struct{}
	failures map[string]string
}

var xrayGeofileFetches = &geofileFetches{inFlight: map[string]struct{}{}, failures: map[string]string{}}

// claim marks the names nobody is downloading yet as in flight and returns them, with the
// failure of the previous attempt at any of the names.
func (f *geofileFetches) claim(names []string) (claimed []string, lastFailure string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, name := range names {
		if failure := f.failures[name]; failure != "" {
			lastFailure = failure
		}
		if _, busy := f.inFlight[name]; busy {
			continue
		}
		f.inFlight[name] = struct{}{}
		claimed = append(claimed, name)
	}
	if len(claimed) > 0 {
		f.running.Add(1)
	}
	return claimed, lastFailure
}

func (f *geofileFetches) release(names []string, failure string) {
	f.mu.Lock()
	for _, name := range names {
		delete(f.inFlight, name)
		delete(f.failures, name)
		if failure != "" {
			f.failures[name] = failure
		}
	}
	f.mu.Unlock()
	f.running.Done()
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
	scanXrayConfigFiles(cfg, map[string]struct{}{}, func(name string) { named[name] = struct{}{} })
	var missing []string
	for name := range named {
		if fetchedOnDemand(name) {
			missing = append(missing, name)
		}
	}
	slices.Sort(missing)
	return missing
}

// downloadMissingGeofiles fetches the databases cfg names for a caller that asks the core
// about cfg itself and does not hold the Xray lifecycle lock.
func downloadMissingGeofiles(cfg *xray.Config) error {
	missing := missingGeofiles(cfg)
	if len(missing) == 0 {
		return nil
	}
	wanted := make(map[string]geofileEntry, len(missing))
	for _, name := range missing {
		wanted[name] = geofileAllowlist[name]
	}
	if _, failures := (&ServerService{}).installGeofiles(wanted); len(failures) > 0 {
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
	claimed, lastFailure := xrayGeofileFetches.claim(missing)
	if len(claimed) > 0 {
		wanted := make(map[string]geofileEntry, len(claimed))
		for _, name := range claimed {
			wanted[name] = geofileAllowlist[name]
		}
		go s.fetchGeofiles(claimed, wanted)
	}
	names := strings.Join(missing, ", ")
	if lastFailure != "" {
		return fmt.Errorf("config refused: geo database %s could not be downloaded, retrying: %s", names, lastFailure)
	}
	return &geofileDownloadingError{names: names}
}

func (s *XrayService) fetchGeofiles(names []string, wanted map[string]geofileEntry) {
	failure := ""
	defer func() { xrayGeofileFetches.release(names, failure) }()
	_, failures := (&ServerService{}).installGeofiles(wanted)
	failure = strings.Join(failures, "; ")
	if failure != "" {
		logger.Warningf("geo database %s could not be downloaded: %s", strings.Join(names, ", "), failure)
		// The config stays refused until a later attempt gets the file.
		s.SetToNeedReconcile()
		return
	}
	logger.Infof("downloaded geo database %s for the Xray config", strings.Join(names, ", "))
	if s.IsXrayRunning() {
		s.ReconcileNow()
		return
	}
	if err := s.RestartXrayFrom(false, XrayOriginGeodataUpdate); err != nil && !errors.Is(err, ErrXrayCandidateDeferred) {
		logger.Warning("start Xray after a geo database download failed:", err)
	}
}
