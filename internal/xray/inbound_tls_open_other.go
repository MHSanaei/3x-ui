//go:build !unix

package xray

import "os"

func openInboundTLSFile(path string) (*os.File, error) {
	return os.Open(path)
}
