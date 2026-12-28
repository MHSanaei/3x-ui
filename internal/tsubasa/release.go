package tsubasa

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// The public release-signing key published by upstream v313.43. Key rotation
// requires an explicit reviewed change, never a key fetched from a release.
const releaseSigningKey = "7tXwC482GPdghpxmsA3+QikhSb1YNlTJG3cONZZF/pc="

const (
	maxReleaseManifest   = 64 << 10
	maxReleaseArchive    = 64 << 20
	maxReleaseExpanded   = 256 << 20
	maxReleaseExecutable = 64 << 20
)

func releaseArchiveName(version, arch string) (string, error) {
	patch, ok := strings.CutPrefix(version, "313.")
	n, err := strconv.ParseUint(patch, 10, 32)
	if !ok || err != nil || n < 33 || strconv.FormatUint(n, 10) != patch || (arch != "amd64" && arch != "arm64") {
		return "", errors.New("unsupported Tsubasa release version or architecture")
	}
	return fmt.Sprintf("tsubasa-%s-linux-%s.tar.gz", version, arch), nil
}

// VerifyReleaseExecutable reads only the regular tsubasa-tun in a signed administrator-supplied archive.
// It never downloads, executes, replaces, activates or distributes a core.
func VerifyReleaseExecutable(version, arch string, manifest, signature, archive []byte) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(releaseSigningKey)
	if err != nil {
		return nil, errors.New("invalid pinned release key")
	}
	return verifyReleaseExecutable(ed25519.PublicKey(key), version, arch, manifest, signature, archive)
}

func verifyReleaseExecutable(key ed25519.PublicKey, version, arch string, manifest, signature, archive []byte) ([]byte, error) {
	name, err := releaseArchiveName(version, arch)
	if err != nil {
		return nil, err
	}
	if len(manifest) == 0 || len(manifest) > maxReleaseManifest || len(signature) > 256 || len(archive) == 0 || len(archive) > maxReleaseArchive || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("invalid size of Tsubasa release assets")
	}
	sig, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(string(signature)))
	if err != nil || len(sig) != ed25519.SignatureSize || !ed25519.Verify(key, manifest, sig) {
		return nil, errors.New("Tsubasa release signature verification failed")
	}
	var digest []byte
	seen := make(map[string]bool)
	for _, line := range strings.Split(strings.TrimSuffix(string(manifest), "\n"), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || len(fields[0]) != 64 {
			return nil, errors.New("malformed Tsubasa release manifest")
		}
		entry := strings.TrimPrefix(fields[1], "*")
		sum, e := hex.DecodeString(fields[0])
		if e != nil || entry == "" || strings.ContainsAny(entry, "/\\") || seen[entry] {
			return nil, errors.New("invalid or duplicate release manifest entry")
		}
		seen[entry] = true
		if entry == name {
			digest = sum
		}
	}
	actual := sha256.Sum256(archive)
	if digest == nil || !bytes.Equal(digest, actual[:]) {
		return nil, errors.New("Tsubasa archive checksum does not match signed manifest")
	}
	zr, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, errors.New("invalid Tsubasa release archive")
	}
	defer zr.Close()
	limited := &io.LimitedReader{R: zr, N: maxReleaseExpanded + 1}
	tr := tar.NewReader(limited)
	target := strings.TrimSuffix(name, ".tar.gz") + "/tsubasa-tun"
	var executable []byte
	for {
		h, e := tr.Next()
		if errors.Is(e, io.EOF) {
			break
		}
		if e != nil || limited.N <= 0 {
			return nil, errors.New("invalid or oversized Tsubasa archive contents")
		}
		if h.Name != target {
			continue
		}
		if executable != nil || h.Typeflag != tar.TypeReg || h.Size < 4 || h.Size > maxReleaseExecutable || h.Mode&0o111 == 0 {
			return nil, errors.New("invalid or duplicate Tsubasa executable in release archive")
		}
		executable, e = io.ReadAll(io.LimitReader(tr, maxReleaseExecutable+1))
		if e != nil || int64(len(executable)) != h.Size || !bytes.HasPrefix(executable, []byte{0x7f, 'E', 'L', 'F'}) {
			return nil, errors.New("invalid release executable bytes")
		}
	}
	// Drain the whole compressed stream: reject truncated data and bound all
	// decompressed bytes (not just the selected file), including trailing data.
	if _, e := io.Copy(io.Discard, limited); e != nil || limited.N <= 0 {
		return nil, errors.New("invalid or oversized Tsubasa archive contents")
	}
	if executable == nil {
		return nil, errors.New("Tsubasa release executable missing")
	}
	return executable, nil
}
