package xray

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

var readRunningExecutableIdentity = runningExecutableIdentity

// ExecutableIdentityForPath returns the SHA-256 identity of the executable at binaryPath.
func ExecutableIdentityForPath(binaryPath string) (string, error) {
	resolved, err := resolveExecutablePath(binaryPath)
	if err != nil {
		return "", err
	}
	digest := executableDigestFromFile(resolved)
	if digest == "" {
		return "", errors.New("read executable identity")
	}
	return digest, nil
}

func resolveExecutablePath(binaryPath string) (string, error) {
	if binaryPath == "" {
		return "", errors.New("empty xray binary path")
	}
	candidate := binaryPath
	info, err := os.Stat(candidate)
	if err != nil && runtime.GOOS == "windows" && filepath.Ext(candidate) == "" && errors.Is(err, os.ErrNotExist) {
		candidate += ".exe"
		info, err = os.Stat(candidate)
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("xray binary path is not a regular file")
	}
	return candidate, nil
}

func executableDigestFromFile(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}
