package openvpn

import (
	"errors"
	"slices"
	"strings"

	"github.com/hamedsanaei/openvpn-go/profile"
)

const maxPreflightEntries = 256

// OpenVPNFinding is the redacted subset of the library's diagnostic metadata.
type OpenVPNFinding struct {
	Line       int    `json:"line"`
	Directive  string `json:"directive,omitempty"`
	Capability string `json:"capability"`
	Code       string `json:"code,omitempty"`
}

// OpenVPNPreflightReport contains only registry names, line numbers and stable codes.
// Terminal is the first strict validation failure, even if inspection also found it.
type OpenVPNPreflightReport struct {
	Entries   []OpenVPNFinding `json:"entries"`
	Inspected bool             `json:"inspected"`
	Validated bool             `json:"validated"`
	Truncated bool             `json:"truncated"`
	Terminal  *OpenVPNFinding  `json:"terminal,omitempty"`
}

// Preflight inspects a single draft and runs the same profile and runtime
// validation as Save. It does not mutate the template or start a tunnel.
func Preflight(settings Settings) OpenVPNPreflightReport {
	result := OpenVPNPreflightReport{Entries: make([]OpenVPNFinding, 0)}
	if settings.validProfileInput() && looksLikeWireGuardProfile(settings.Profile) {
		result.Inspected = true
		result.Terminal = &OpenVPNFinding{Capability: string(profile.Rejected), Code: string(errWireGuardProfile.code)}
		return result
	}
	if settings.validProfileInput() && (settings.ProfileMode == "" || settings.ProfileMode == expressVPNManual) {
		opts := settings.parserOptions()
		report, err := profile.InspectWithOptions(strings.NewReader(settings.Profile), opts)
		result.Inspected = err == nil && !report.Incomplete
		result.Truncated = len(report.Entries) > maxPreflightEntries
		// Preserve warning and failure visibility when there are many valid lines.
		for _, supported := range []bool{false, true} {
			for _, entry := range report.Entries {
				if len(result.Entries) == maxPreflightEntries {
					break
				}
				if (entry.Capability == profile.Supported) != supported {
					continue
				}
				if entry.Capability == profile.Ignored && !allowsHint(entry.Directive, opts.ExpressVPNManual) {
					entry.Capability, entry.Code = profile.PolicyDisabled, profile.CodeUnsupported
				}
				// The library emits only names from its registry, never raw tokens.
				result.Entries = append(result.Entries, OpenVPNFinding{
					Line: entry.Line, Directive: entry.Directive, Capability: string(entry.Capability), Code: string(entry.Code),
				})
			}
		}
		slices.SortStableFunc(result.Entries, func(a, b OpenVPNFinding) int { return a.Line - b.Line })
	}

	config, err := settings.clientConfig()
	if err == nil {
		err = validateRuntime(config)
	}
	result.Validated = err == nil
	if err != nil {
		entry := OpenVPNFinding{Capability: string(profile.Rejected), Code: string(profile.CodeRead)}
		var diagnostic *profile.Diagnostic
		var validation validationError
		switch {
		case errors.As(err, &diagnostic):
			entry.Line, entry.Directive, entry.Code = diagnostic.Line, diagnostic.Directive, string(diagnostic.Code)
		case errors.As(err, &validation):
			entry.Code = string(validation.code)
		}
		result.Terminal = &entry
	}
	return result
}
