package runtime

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
)

func isInboundConfigPush(method, path string) bool {
	return method == http.MethodPost && (path == "panel/api/inbounds/add" || strings.HasPrefix(path, "panel/api/inbounds/update/"))
}

const (
	inboundConfigLimitPreflight = "preflight"
	inboundConfigLimitReceiver  = "receiver"
)

// InboundConfigTooLargeError reports the full form size before compression.
// It contains no inbound settings or peer response text.
type InboundConfigTooLargeError struct {
	EncodedBytes int
	LimitBytes   int
	Origin       string
}

func (e *InboundConfigTooLargeError) Error() string {
	return fmt.Sprintf("%s: %s rejected inbound config of %d encoded bytes (limit %d bytes)",
		wirecodec.ConfigTooLargeCode, e.Origin, e.EncodedBytes, e.LimitBytes)
}

func parseInboundConfigRejection(body []byte, contentType, header string, encodedBytes int) *InboundConfigTooLargeError {
	var (
		code  string
		limit int
	)
	if wirecodec.IsProtobufMediaType(contentType) {
		pbEnv, err := nodepb.UnmarshalEnvelopeBounded(body, nodepb.DefaultEnvelopeLimits)
		if err != nil || pbEnv.Success {
			return nil
		}
		code = pbEnv.Code
		if rej := pbEnv.GetConfigTooLarge(); rej != nil {
			limit = int(rej.LimitBytes)
		}
	} else {
		var response struct {
			Success *bool  `json:"success"`
			Code    string `json:"code"`
			Limit   int    `json:"limitBytes"`
		}
		if json.Unmarshal(body, &response) != nil || response.Success == nil || *response.Success {
			return nil
		}
		code = response.Code
		limit = response.Limit
	}
	if code != wirecodec.ConfigTooLargeCode || limit <= 0 || limit >= encodedBytes {
		return nil
	}
	// The payload limit can stand on its own if a proxy stripped the header.
	if header != "" && advertisedConfigLimit(header) != limit {
		return nil
	}
	return &InboundConfigTooLargeError{EncodedBytes: encodedBytes, LimitBytes: limit, Origin: inboundConfigLimitReceiver}
}

type inboundConfigTransportError struct {
	method, path string
	cause        error
}

func (e inboundConfigTransportError) Error() string {
	return e.method + " " + e.path + ": inbound config request did not complete"
}

func (e inboundConfigTransportError) Unwrap() error { return e.cause }

// Old panels include the port conflict in a localized wrapper with a fixed
// English detail. Only recognize the shape and return a static diagnostic.
var legacyInboundPortConflict = regexp.MustCompile(`(?:^|\()(?:relay )?port [0-9]{1,5} \((?:tcp|udp|tcpudp|any)\) already (?:used by (?:inbound |this panel's own )|forwarded on inbound )`)

// The guard of v3.12.0, before refusals had a code.
const legacyFallbackRefusal = "a pushed inbound may not set fallback dest to "

func inboundConfigAPIError(method, path string, env *envelope) error {
	code, msg := env.Code, env.Msg
	reason, known := wirecodec.ParseInboundConfigRejection(code)
	if refused := refusedFallbacks(env); reason == wirecodec.InboundFallbackInvalid && len(refused) > 0 {
		return fmt.Errorf("%s %s: %s: %w", method, path, string(reason), refused)
	}
	if !known {
		reason = wirecodec.InboundApplyFailed
		// Only an untyped legacy response can use the legacy classifier.
		if code == "" && len(msg) <= errBodyDiagBytes {
			switch {
			case msg == "port already occupied" || legacyInboundPortConflict.MatchString(msg):
				reason = wirecodec.InboundPortConflict
			case strings.Contains(msg, legacyFallbackRefusal):
				reason = wirecodec.InboundFallbackInvalid
			case msg == "request body failed validation":
				reason = wirecodec.InboundValidationFailed
			}
		}
	}
	return fmt.Errorf("%s %s: %s: %w", method, path, string(reason), reason)
}

// refusedFallbacks is empty for a node that does not tell which rules it refused.
func refusedFallbacks(env *envelope) wirecodec.RefusedFallbacks {
	if env.pb != nil {
		return env.pb.GetStringList().GetValues()
	}
	var refused wirecodec.RefusedFallbacks
	if json.Unmarshal(env.Obj, &refused) != nil {
		return nil
	}
	return refused
}

func inboundConfigHTTPError(method, path string, status int, contentType string, body []byte) error {
	var code string
	if wirecodec.IsProtobufMediaType(contentType) {
		if pbEnv, err := nodepb.UnmarshalEnvelopeBounded(body, nodepb.DefaultEnvelopeLimits); err == nil {
			code = pbEnv.Code
		}
	} else {
		var failure struct{ Code string }
		if json.Unmarshal(body, &failure) == nil {
			code = failure.Code
		}
	}
	if code != "" {
		if known, ok := wirecodec.LookupConfigError(code, status); ok {
			return &remoteHTTPError{code: status, err: fmt.Errorf("%s %s: HTTP %d %s: %s", method, path, status, known.Code, known.Message)}
		}
	}
	// Older receivers and intermediaries may return an empty body or HTML.
	// Neither arbitrary response text nor a peer-supplied message belongs in logs.
	hint := "node or intermediary rejected the inbound config"
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		hint = "node refused authorization for the inbound config push"
	case http.StatusRequestEntityTooLarge:
		hint = "inbound config exceeded the receiver or intermediary request limit"
	case http.StatusTooManyRequests:
		hint = "node or intermediary throttled the inbound config push"
	default:
		if status >= http.StatusInternalServerError {
			hint = "node or intermediary could not process the inbound config push"
		}
	}
	return &remoteHTTPError{code: status, err: fmt.Errorf("%s %s: HTTP %d: %s", method, path, status, hint)}
}
