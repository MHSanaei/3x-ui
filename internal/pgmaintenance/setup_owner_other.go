//go:build !unix

package pgmaintenance

import "os"

func fileOwnerUIDGID(_ os.FileInfo) (int, int) {
	return -1, -1
}
