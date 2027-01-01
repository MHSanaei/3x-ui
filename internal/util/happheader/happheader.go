// Package happheader parses the custom Happ subscription headers an admin types
// into the settings (#7626) and knows which names the panel keeps for itself.
package happheader

import (
	"errors"
	"strings"

	"golang.org/x/net/http/httpguts"

	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
)

// Bounds what the field adds to the response headers. A proxy counts the panel's own
// headers too, so nginx may still need a larger proxy_buffer_size.
const (
	maxHeaders = 64
	maxBytes   = 4096
)

type Header struct {
	Name  string
	Value string
}

// Each header needs a single source, so names the panel sends stay reserved even
// while their own setting is empty.
var reservedNames = nameSet(
	// Sent for every client.
	"Subscription-Userinfo", "Support-Url", "Announce", "Routing", "Routing-Enable", "Hide-Settings",
	// Sent by the Happ settings.
	"ProviderID", "New-Url", "Fallback-Url",
	"Sub-Info-Color", "Sub-Info-Text", "Sub-Info-Button-Text", "Sub-Info-Button-Link",
	"Sub-Expire", "Sub-Expire-Button-Link", "Notification-Subs-Expire",
	"No-Limit-Enabled", "Subscription-Always-Hwid-Enable",
	"Tun-Mode", "Tun-Type", "Exclude-Routes", "Exclude-Apns-Enable",
	"Color-Profile", "Ping-Type", "Proxy-Ping-Mode", "Subscription-Autoconnect", "Subscription-Autoconnect-Type",
	"Socks-Auth-Mode", "Http-Auth-Mode", "Per-App-Proxy-Mode", "Per-App-Proxy-List",
	// Owned by the HTTP server, caches and reverse proxies.
	"Transfer-Encoding", "Connection", "Keep-Alive", "Upgrade", "Trailer", "TE",
	"Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection",
	"Date", "Server", "Location", "Set-Cookie", "Alt-Svc", "X-Sendfile",
	"Cache-Control", "Pragma", "Expires", "Vary", "ETag", "Last-Modified", "Retry-After",
	"Strict-Transport-Security", "X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy",
)

var reservedPrefixes = []string{"profile-", "x-hwid-", "content-", "access-control-", "x-accel-"}

func nameSet(names ...string) map[string]struct{} {
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		set[strings.ToLower(name)] = struct{}{}
	}
	return set
}

// IsReserved reports whether a custom header may not use this name.
func IsReserved(name string) bool {
	name = strings.ToLower(name)
	if _, ok := reservedNames[name]; ok {
		return true
	}
	for _, prefix := range reservedPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// Parse reads one "name: value" header per line and fails on the first bad line.
func Parse(raw string) ([]Header, error) {
	if len(raw) > maxBytes {
		return nil, common.NewErrorf("the field is %d bytes long, the limit is %d", len(raw), maxBytes)
	}
	headers, problems := parseLines(raw)
	if len(problems) > 0 {
		return nil, problems[0]
	}
	return headers, nil
}

// ParseStored keeps the valid lines of a value that may have reached the database
// without passing Parse, and reports the dropped ones in the error.
func ParseStored(raw string) ([]Header, error) {
	headers, problems := parseLines(raw)
	return headers, errors.Join(problems...)
}

func parseLines(raw string) (headers []Header, problems []error) {
	firstLine := make(map[string]int)
	lineNo, end := 0, 0
	for line := range strings.SplitSeq(raw, "\n") {
		lineNo++
		end += len(line)
		if strings.TrimSpace(line) != "" {
			if end > maxBytes {
				return headers, append(problems, common.NewErrorf("line %d: the field exceeds %d bytes", lineNo, maxBytes))
			}
			header, err := parseLine(line)
			key := strings.ToLower(header.Name)
			switch {
			case err != nil:
				problems = append(problems, common.NewErrorf("line %d: %v", lineNo, err))
			case firstLine[key] != 0:
				problems = append(problems, common.NewErrorf("line %d: header %q is already set on line %d", lineNo, header.Name, firstLine[key]))
			case len(headers) == maxHeaders:
				return headers, append(problems, common.NewErrorf("line %d: more than %d headers", lineNo, maxHeaders))
			default:
				firstLine[key] = lineNo
				headers = append(headers, header)
			}
		}
		end++ // the newline
	}
	return headers, problems
}

func parseLine(line string) (Header, error) {
	// "#" is a legal token character, so "#name: value" would pass the name check.
	if strings.HasPrefix(strings.TrimSpace(line), "#") {
		return Header{}, errors.New(`lines starting with "#" are not supported`)
	}
	name, value, found := strings.Cut(line, ":")
	name, value = strings.TrimSpace(name), strings.TrimSpace(value)
	switch {
	case !found:
		return Header{}, errors.New(`expected "name: value"`)
	case name == "":
		return Header{}, errors.New("the header name is empty")
	case !httpguts.ValidHeaderFieldName(name):
		return Header{}, common.NewErrorf("%q is not a valid header name", name)
	case IsReserved(name):
		return Header{}, common.NewErrorf("header %q is managed by the panel or the web server and cannot be set here", name)
	case value == "":
		return Header{}, common.NewErrorf("header %q has no value", name)
	case !httpguts.ValidHeaderFieldValue(value):
		return Header{}, common.NewErrorf("the value of %q contains a control character", name)
	}
	return Header{Name: name, Value: value}, nil
}
