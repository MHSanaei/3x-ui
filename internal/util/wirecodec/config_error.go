package wirecodec

import "net/http"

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
	{"CONFIG_TOO_LARGE", http.StatusRequestEntityTooLarge, "config envelope exceeds the size limit"},
	{"CONFIG_DECODE_FAILED", http.StatusBadRequest, "config envelope could not be decompressed"},
	{"CONFIG_HASH_MISMATCH", http.StatusBadRequest, "config envelope integrity check failed"},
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
