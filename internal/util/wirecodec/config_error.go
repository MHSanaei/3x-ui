package wirecodec

import (
	"errors"
	"net/http"
)

// ConfigError describes an envelope failure without including request content.
type ConfigError struct {
	Code    string
	Status  int
	Message string
}

var configErrors = [...]ConfigError{
	{"CONFIG_UNSUPPORTED_ENCODING", http.StatusUnsupportedMediaType, "config envelope uses an unsupported encoding"},
	{"CONFIG_UNSUPPORTED_METHOD", http.StatusBadRequest, "config envelope is not supported for this method"},
	{"CONFIG_READ_FAILED", http.StatusBadRequest, "config envelope body could not be read"},
	{ConfigTooLargeCode, http.StatusRequestEntityTooLarge, "config envelope exceeds the size limit"},
	{"CONFIG_DECODE_FAILED", http.StatusBadRequest, "config envelope could not be decompressed"},
	{"CONFIG_HASH_MISMATCH", http.StatusBadRequest, "config envelope integrity check failed"},
	{StageTooLargeCode, http.StatusRequestEntityTooLarge, "staged inbound config exceeds negotiated bounds"},
	{StageBusyCode, http.StatusTooManyRequests, "receiver staging capacity is busy"},
	{StageDisabledCode, http.StatusConflict, "large inbound synchronization is disabled on the receiving panel"},
	{StageStaleCode, http.StatusConflict, "staged inbound handle or target baseline is stale"},
	{StageIntegrityFailedCode, http.StatusBadRequest, "staged inbound chunk or payload integrity check failed"},
	{StageInvalidRequestCode, http.StatusBadRequest, "staged inbound request is invalid"},
}

// LookupConfigError recognizes only the codes and statuses the transport defines.
func LookupConfigError(code string, status int) (ConfigError, bool) {
	for _, e := range configErrors {
		if e.Code == code && e.Status == status {
			return e, true
		}
	}
	return ConfigError{}, false
}

// InboundConfigRejection is an allowlisted reason inside the legacy HTTP 200
// failure envelope. Its message is safe to expose without peer-supplied details.
type InboundConfigRejection string

const (
	InboundPortConflict          InboundConfigRejection = "INBOUND_PORT_CONFLICT"
	InboundValidationFailed      InboundConfigRejection = "INBOUND_VALIDATION_FAILED"
	InboundFallbackInvalid       InboundConfigRejection = "INBOUND_FALLBACK_INVALID"
	InboundTLSInvalid            InboundConfigRejection = "INBOUND_TLS_INVALID"
	InboundCapabilityUnsupported InboundConfigRejection = "INBOUND_CAPABILITY_UNSUPPORTED"
	InboundApplyFailed           InboundConfigRejection = "INBOUND_APPLY_FAILED"
)

func (r InboundConfigRejection) Error() string {
	switch r {
	case InboundPortConflict:
		return "port already occupied on the receiving node"
	case InboundValidationFailed:
		return "receiver rejected inbound validation"
	case InboundFallbackInvalid:
		return "receiver rejected VLESS fallback settings"
	case InboundTLSInvalid:
		return "receiver rejected inbound TLS settings"
	case InboundCapabilityUnsupported:
		return "receiver does not support the inbound configuration"
	default:
		return "receiver could not apply the inbound configuration"
	}
}

func ParseInboundConfigRejection(code string) (InboundConfigRejection, bool) {
	r := InboundConfigRejection(code)
	switch r {
	case InboundPortConflict, InboundValidationFailed, InboundFallbackInvalid, InboundTLSInvalid, InboundCapabilityUnsupported, InboundApplyFailed:
		return r, true
	default:
		return "", false
	}
}

// WithInboundConfigRejection adds a safe wire reason without changing the
// detailed diagnostic returned to a local administrator.
func WithInboundConfigRejection(err error, reason InboundConfigRejection) error {
	return inboundConfigRejectionError{error: err, reason: reason}
}

type inboundConfigRejectionError struct {
	error
	reason InboundConfigRejection
}

func (e inboundConfigRejectionError) Unwrap() []error { return []error{e.error, e.reason} }

// InboundConfigReason strips details from an error returned by a receiver.
func InboundConfigReason(err error) InboundConfigRejection {
	if reason, ok := errors.AsType[InboundConfigRejection](err); ok {
		return reason
	}
	return InboundApplyFailed
}
