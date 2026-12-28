// tsubasa-mesh-guard renders the fixed administrator-provisioned guard.
// It never enters a namespace, starts the core or applies firewall rules.
package main

import (
	"fmt"
	"os"

	"github.com/mhsanaei/3x-ui/v3/internal/tsubasamesh"
)

func main() {
	profile, configured, err := tsubasamesh.LoadConfiguredProfile()
	if len(os.Args) != 1 || err != nil || !configured {
		fmt.Fprintln(os.Stderr, "A trusted Tsubasa mesh profile is required")
		os.Exit(1)
	}
	rules, err := tsubasamesh.GuardRules(profile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Tsubasa mesh guard rendering refused")
		os.Exit(1)
	}
	fmt.Print(rules)
}
