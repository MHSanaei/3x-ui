// tsubasa-mesh-launcher enters an administrator-provisioned isolated namespace
// before executing the verified upstream mesh core; not an interactive CLI.
package main

import (
	"fmt"
	"os"

	"github.com/mhsanaei/3x-ui/v3/internal/tsubasamesh"
)

func main() {
	if err := tsubasamesh.RunLauncher(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "Tsubasa mesh launcher refused the isolated process")
		os.Exit(1)
	}
}
