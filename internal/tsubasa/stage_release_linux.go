//go:build linux

package tsubasa

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// StageSignedRelease writes a new signed versioned executable offline, without changing the running core.
// Activation/rollback use XUI_TSUBASA_BINARY; the administrator accepts upstream's license separately.
func StageSignedRelease(ctx context.Context, directory, version string, manifest, signature, archive []byte) (string, error) {
	if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory {
		return "", errors.New("release staging requires a clean absolute directory")
	}
	resolved, err := filepath.EvalSymlinks(directory)
	if err != nil || resolved != directory {
		return "", errors.New("release staging directory cannot use symbolic links")
	}
	for current := directory; ; current = filepath.Dir(current) {
		st, e := os.Stat(current)
		if e != nil || !st.IsDir() || st.Mode().Perm()&0o022 != 0 {
			return "", errors.New("release staging directory is not administrator-controlled")
		}
		sys, ok := st.Sys().(*syscall.Stat_t)
		if !ok || (sys.Uid != 0 && sys.Uid != uint32(os.Geteuid())) {
			return "", errors.New("release staging directory is not administrator-controlled")
		}
		if current == "/" {
			break
		}
	}
	binary, err := VerifyReleaseExecutable(version, runtime.GOARCH, manifest, signature, archive)
	if err != nil {
		return "", err
	}
	target := filepath.Join(directory, "tsubasa-tun-"+version)
	if _, err = os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("versioned release destination already exists or cannot be inspected")
	}
	f, err := os.CreateTemp(directory, ".tsubasa-stage-")
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
	if _, err = f.Write(binary); err != nil {
		return "", err
	}
	if err = f.Chmod(0o755); err != nil {
		return "", err
	}
	if err = f.Sync(); err != nil {
		return "", err
	}
	if err = f.Close(); err != nil {
		return "", err
	}
	trusted, err := ResolveTrustedBinary(f.Name())
	if err != nil {
		return "", err
	}
	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(checkCtx, trusted, "-version")
	cmd.Env = cleanEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", errors.New("could not inspect staged Tsubasa binary")
	}
	if err = validateBinaryVersionOutput(string(out)); err != nil || !strings.HasPrefix(string(out), "tsubasa-tun "+version+" (") {
		return "", errors.New("staged Tsubasa binary reports the wrong release or wire protocol")
	}
	// Link is atomic and refuses to overwrite, including a concurrent creator.
	if err = os.Link(f.Name(), target); err != nil {
		return "", fmt.Errorf("could not publish versioned release: %w", err)
	}
	return target, nil
}
