package runtime

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
)

func inboundConfigHTTPError(method, path string, status int, body []byte) error {
	var failure struct{ Code string }
	if json.Unmarshal(body, &failure) == nil {
		if known, ok := wirecodec.LookupConfigError(failure.Code, status); ok {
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
