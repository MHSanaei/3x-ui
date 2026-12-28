package tsubasa

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func testReleaseArchive(t *testing.T, entry string, kind byte, repeat bool) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	payload := []byte{0x7f, 'E', 'L', 'F', 1, 2, 3}
	for i := 0; i < 1 || repeat && i < 2; i++ {
		h := &tar.Header{Name: entry, Mode: 0o755, Typeflag: kind}
		if kind == tar.TypeReg {
			h.Size = int64(len(payload))
		} else {
			h.Linkname = "elsewhere"
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if kind == tar.TypeReg {
			if _, err := tw.Write(payload); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestSignedReleaseVerifier(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	name := "tsubasa-313.43-linux-amd64.tar.gz"
	target := "tsubasa-313.43-linux-amd64/tsubasa-tun"
	sign := func(m []byte) []byte { return []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, m)) + "\n") }
	makeManifest := func(b []byte) []byte { return []byte(fmt.Sprintf("%x *%s\n", sha256.Sum256(b), name)) }
	archive := testReleaseArchive(t, target, tar.TypeReg, false)
	m := makeManifest(archive)
	payload, e := verifyReleaseExecutable(pub, "313.43", "amd64", m, sign(m), archive)
	if e != nil || !bytes.Equal(payload, []byte{0x7f, 'E', 'L', 'F', 1, 2, 3}) {
		t.Fatalf("verified archive: %v", e)
	}
	for _, tc := range []struct {
		name, version, arch          string
		manifest, signature, archive []byte
	}{
		{"wrong key", "313.43", "amd64", m, []byte("wrong"), archive},
		{"wrong version", "313.44", "amd64", m, sign(m), archive},
		{"wrong architecture", "313.43", "arm64", m, sign(m), archive},
		{"unsupported generation", "314.1", "amd64", m, sign(m), archive},
		{"modified archive", "313.43", "amd64", m, sign(m), append(bytes.Clone(archive), 0)},
		{"modified manifest", "313.43", "amd64", append(bytes.Clone(m), ' '), sign(m), archive},
		{"duplicate manifest", "313.43", "amd64", append(bytes.Clone(m), m...), sign(append(bytes.Clone(m), m...)), archive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, e := verifyReleaseExecutable(pub, tc.version, tc.arch, tc.manifest, tc.signature, tc.archive); e == nil {
				t.Fatal("accepted invalid release")
			}
		})
	}
	for _, tc := range []struct {
		name, entry string
		kind        byte
		repeat      bool
	}{
		{"missing exact target", "../tsubasa-tun", tar.TypeReg, false},
		{"symlink target", target, tar.TypeSymlink, false},
		{"duplicate target", target, tar.TypeReg, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := testReleaseArchive(t, tc.entry, tc.kind, tc.repeat)
			m := makeManifest(b)
			if _, e := verifyReleaseExecutable(pub, "313.43", "amd64", m, sign(m), b); e == nil {
				t.Fatal("accepted invalid executable")
			}
		})
	}
}

func TestOfficialSignedReleaseArchive(t *testing.T) {
	root := os.Getenv("TSUBASA_TEST_RELEASE_DIR")
	if root == "" {
		t.Skip("official release assets not supplied")
	}
	read := func(name string) []byte {
		t.Helper()
		v, e := os.ReadFile(filepath.Join(root, name))
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	binary, e := VerifyReleaseExecutable("313.43", "amd64", read("SHA256SUMS-313.43"), read("SHA256SUMS-313.43.sig"), read("tsubasa-313.43-linux-amd64.tar.gz"))
	if e != nil {
		t.Fatal(e)
	}
	expected := read("tsubasa-313.43-linux-amd64/tsubasa-tun")
	if !bytes.Equal(binary, expected) {
		t.Fatal("verified bytes differ from exact upstream release executable")
	}
}
