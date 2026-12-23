package pgmaintenance

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

const maxStateFileBytes = 64 << 10

func randomSuffix() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func checkDirectory(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%s is not a real directory", dir)
	}
	if runtime.GOOS == "linux" && info.Mode().Perm()&0o002 != 0 {
		return fmt.Errorf("%s must not be world-writable", dir)
	}
	return nil
}

func checkRegularTarget(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	return nil
}

func atomicWriteJSON(path string, value any, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := checkDirectory(dir); err != nil {
		return err
	}
	if err := checkRegularTarget(path); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	suffix, err := randomSuffix()
	if err != nil {
		return err
	}
	temp := filepath.Join(dir, "."+filepath.Base(path)+"."+suffix)
	file, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	renamed := false
	cleanup := func() {
		_ = file.Close()
		if !renamed {
			_ = os.Remove(temp)
		}
	}
	if _, err := file.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := file.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := file.Chmod(mode); err != nil {
		cleanup()
		return err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(temp)
		return err
	}
	if err := checkRegularTarget(path); err != nil {
		_ = os.Remove(temp)
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		_ = os.Remove(temp)
		return err
	}
	renamed = true
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func readJSONFile(path string, target any) error {
	if err := checkRegularTarget(path); err != nil {
		return err
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxStateFileBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxStateFileBytes {
		return fmt.Errorf("%s exceeds state size limit", path)
	}
	if err := json.Unmarshal(data, target); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	return nil
}

func ReadState(path string) (State, error) {
	var state State
	if err := readJSONFile(path, &state); err != nil {
		return State{}, err
	}
	if err := state.Validate(); err != nil {
		return State{}, err
	}
	if !ValidOutcome(state.Outcome) {
		return State{}, fmt.Errorf("unknown maintenance outcome %q", state.Outcome)
	}
	return state, nil
}

func WriteState(path string, state State) error {
	if state.Version == 0 {
		state.Version = StateVersion
	}
	if state.UpdatedUTC.IsZero() {
		state.UpdatedUTC = time.Now().UTC()
	}
	if err := state.Validate(); err != nil {
		return err
	}
	return atomicWriteJSON(path, state, 0o640)
}

func ReadEnrollment(path string) (Enrollment, error) {
	var enrollment Enrollment
	if err := readJSONFile(path, &enrollment); err != nil {
		return Enrollment{}, err
	}
	if err := enrollment.Validate(); err != nil {
		return Enrollment{}, err
	}
	return enrollment, nil
}

func WriteEnrollment(path string, enrollment Enrollment) error {
	if enrollment.Version == 0 {
		enrollment.Version = EnrollmentVersion
	}
	if enrollment.EnrolledUTC.IsZero() {
		enrollment.EnrolledUTC = time.Now().UTC()
	}
	if err := enrollment.Validate(); err != nil {
		return err
	}
	if filepath.Clean(filepath.Dir(path)) == filepath.Clean(StateDir()) {
		if err := provisionHostLock(enrollment); err != nil {
			return err
		}
	}
	return atomicWriteJSON(path, enrollment, 0o640)
}

// MarkerInfo is stored inside an active operation marker.
type MarkerInfo struct {
	Version     int       `json:"version"`
	Kind        string    `json:"kind"`
	OperationID string    `json:"operation_id"`
	StartedUTC  time.Time `json:"started_utc"`
	Target      string    `json:"target,omitempty"`
}

type MarkerState int

const (
	MarkerAbsent MarkerState = iota
	MarkerActive
	MarkerStale
	MarkerCorrupt
)

// MarkerStatus describes a durable operation marker and whether its lifetime lock is held.
type MarkerStatus struct {
	State MarkerState
	Info  MarkerInfo
	Err   error
}

// Marker holds an exclusive kernel lock on a durable operation file. The lock
// survives in an inherited child descriptor even if the coordinator dies.
type Marker struct {
	path string
	file *os.File
}

// BeginMarker atomically creates a locked marker file without replacing an existing one.
func BeginMarker(path, kind, operationID, target string) (*Marker, error) {
	dir := filepath.Dir(path)
	if err := checkDirectory(dir); err != nil {
		return nil, err
	}
	if status := InspectMarker(path); status.State != MarkerAbsent {
		if status.Err != nil {
			return nil, errors.Join(ErrMarkerExists, status.Err)
		}
		return nil, ErrMarkerExists
	}
	suffix, err := randomSuffix()
	if err != nil {
		return nil, err
	}
	temp := filepath.Join(dir, "."+filepath.Base(path)+"."+suffix)
	file, err := os.OpenFile(temp, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o660)
	if err != nil {
		return nil, err
	}
	linked := false
	cleanup := func() {
		_ = file.Close()
		_ = os.Remove(temp)
		if linked {
			_ = os.Remove(path)
		}
	}
	if err := file.Chmod(0o660); err != nil {
		cleanup()
		return nil, err
	}
	if err := lockMarkerFile(file); err != nil {
		cleanup()
		return nil, err
	}
	info := MarkerInfo{Version: 1, Kind: kind, OperationID: operationID, StartedUTC: time.Now().UTC(), Target: target}
	data, err := json.Marshal(info)
	if err != nil {
		cleanup()
		return nil, err
	}
	if _, err := file.Write(append(data, '\n')); err != nil {
		cleanup()
		return nil, err
	}
	if err := file.Sync(); err != nil {
		cleanup()
		return nil, err
	}
	if err := os.Link(temp, path); err != nil {
		cleanup()
		if errors.Is(err, os.ErrExist) {
			return nil, ErrMarkerExists
		}
		return nil, err
	}
	linked = true
	if err := os.Remove(temp); err != nil {
		cleanup()
		return nil, err
	}
	return &Marker{path: path, file: file}, nil
}

func (m *Marker) File() *os.File {
	if m == nil {
		return nil
	}
	return m.file
}

func (m *Marker) Path() string {
	if m == nil {
		return ""
	}
	return m.path
}

// Abandon releases the lock descriptor without removing the durable marker.
func (m *Marker) Abandon() error {
	if m == nil || m.file == nil {
		return nil
	}
	err := m.file.Close()
	m.file = nil
	return err
}

// Complete removes the marker while its lock is still held, then releases the descriptor.
func (m *Marker) Complete() error {
	if m == nil {
		return nil
	}
	removeErr := os.Remove(m.path)
	if errors.Is(removeErr, os.ErrNotExist) {
		removeErr = nil
	}
	closeErr := m.file.Close()
	m.file = nil
	return errors.Join(removeErr, closeErr)
}

// InspectMarker checks whether marker path exists and if a process still holds its lock.
func InspectMarker(path string) MarkerStatus {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return MarkerStatus{State: MarkerAbsent}
	}
	if err != nil {
		return MarkerStatus{State: MarkerCorrupt, Err: err}
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return MarkerStatus{State: MarkerCorrupt, Err: errors.New("maintenance marker is not a regular file")}
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		// A read-only panel mount (/etc) still inspects the marker without writing.
		file, err = os.OpenFile(path, os.O_RDONLY, 0)
	}
	if err != nil {
		return MarkerStatus{State: MarkerCorrupt, Err: err}
	}
	defer file.Close()
	var decoded MarkerInfo
	data, err := io.ReadAll(io.LimitReader(file, maxStateFileBytes+1))
	if err != nil || len(data) > maxStateFileBytes || json.Unmarshal(data, &decoded) != nil ||
		decoded.Version != 1 || decoded.Kind == "" || decoded.OperationID == "" {
		return MarkerStatus{State: MarkerCorrupt, Err: errors.New("maintenance marker is corrupt")}
	}
	locked, err := markerFileLocked(file)
	if err != nil {
		return MarkerStatus{State: MarkerCorrupt, Info: decoded, Err: err}
	}
	if locked {
		return MarkerStatus{State: MarkerActive, Info: decoded}
	}
	return MarkerStatus{State: MarkerStale, Info: decoded}
}

// CheckNoActiveMarkers refuses runner observations or enrollment while any marker exists.
func CheckNoActiveMarkers() error {
	path := CompactionMarkerPath()
	if status := InspectMarker(path); status.State != MarkerAbsent {
		return fmt.Errorf("%w (%s)", ErrMaintenanceActive, filepath.Base(path))
	}
	return nil
}

// MarkerContention classifies the compaction marker for the runner before it starts work.
func MarkerContention() (active bool, recovery bool, err error) {
	status := InspectMarker(CompactionMarkerPath())
	switch status.State {
	case MarkerAbsent:
	case MarkerActive:
		active = true
	case MarkerStale, MarkerCorrupt:
		recovery = true
		err = errors.Join(err, status.Err)
	}
	return active, recovery, err
}

func lockMarkerFile(file *os.File) error {
	return flockExclusive(file)
}

func markerFileLocked(file *os.File) (bool, error) {
	return flockIsHeld(file)
}

// ClearStaleMarker removes a marker only when it exists and no process holds its lock.
func ClearStaleMarker(path string) error {
	status := InspectMarker(path)
	switch status.State {
	case MarkerAbsent:
		return nil
	case MarkerActive:
		return ErrMaintenanceActive
	case MarkerCorrupt:
		if status.Err != nil && errors.Is(status.Err, syscall.EWOULDBLOCK) {
			return ErrMaintenanceActive
		}
		return status.Err
	case MarkerStale:
		return os.Remove(path)
	default:
		return errors.New("unknown marker state")
	}
}
