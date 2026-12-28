// tsubasa-mesh-launcher enters an administrator-provisioned isolated namespace
// before executing the verified upstream mesh core; not an interactive CLI.
package main

import (
	"fmt"
	"os"
	"runtime"

	"github.com/mhsanaei/3x-ui/v3/internal/tsubasamesh"
)

// Keep the exec-created Linux task with its parent-death signal.
// Go init runs on the startup thread; main must remain on it.
func init() { runtime.LockOSThread() }

func main() {
	if err := tsubasamesh.RunLauncher(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "Tsubasa mesh launcher refused the isolated process")
		os.Exit(1)
	}
}
