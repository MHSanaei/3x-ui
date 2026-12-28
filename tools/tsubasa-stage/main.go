// tsubasa-stage verifies and stages an independently obtained signed upstream
// release. It does not download, activate, replace or bundle upstream binaries.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/mhsanaei/3x-ui/v3/internal/tsubasa"
)

func readBounded(path string, ceiling int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > ceiling {
		return nil, errors.New("release asset is not a bounded regular file")
	}
	b, err := io.ReadAll(io.LimitReader(f, ceiling+1))
	if err != nil || int64(len(b)) > ceiling {
		return nil, errors.New("could not read bounded release asset")
	}
	return b, nil
}

func run() error {
	directory := flag.String("dir", "", "existing administrator-controlled absolute staging directory")
	version := flag.String("version", "", "official release version, without v prefix")
	manifest := flag.String("manifest", "", "official signed SHA256SUMS release manifest")
	signature := flag.String("signature", "", "official manifest .sig file")
	archive := flag.String("archive", "", "official Linux release archive for this architecture")
	flag.Parse()
	if flag.NArg() != 0 || *directory == "" || *version == "" || *manifest == "" || *signature == "" || *archive == "" {
		return errors.New("provide -dir, -version, -manifest, -signature and -archive")
	}
	m, e := readBounded(*manifest, 64<<10)
	if e != nil {
		return e
	}
	s, e := readBounded(*signature, 256)
	if e != nil {
		return e
	}
	a, e := readBounded(*archive, 64<<20)
	if e != nil {
		return e
	}
	path, e := tsubasa.StageSignedRelease(context.Background(), *directory, *version, m, s, a)
	if e != nil {
		return e
	}
	fmt.Printf("Verified and staged %s\nNo running process or panel configuration was changed.\n", path)
	return nil
}

func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
