package wirecodec

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
)

const maxStageJSONDepth = 32

var (
	// ErrStageMembershipLimit reports an inbound settings payload exceeding the membership bound.
	ErrStageMembershipLimit = errors.New("wirecodec: inbound memberships exceed staged limit")
	// ErrStageSettingsInvalid reports malformed or overly nested inbound settings JSON.
	ErrStageSettingsInvalid = errors.New("wirecodec: inbound settings JSON is invalid")
)

// IsStagedInboundProtocol reports whether a protocol is qualified for v1 staged reconciliation.
func IsStagedInboundProtocol(protocol string) bool {
	return protocol == "vless"
}

// CountInboundSettingsMemberships streams every top-level membership array,
// matching downstream case-insensitive keys and summing duplicates.
func CountInboundSettingsMemberships(settings string, maxMemberships int) (int, error) {
	trimmed := strings.TrimSpace(settings)
	if trimmed == "" {
		return 0, nil
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return 0, ErrStageSettingsInvalid
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return 0, ErrStageSettingsInvalid
	}
	total := 0
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return 0, ErrStageSettingsInvalid
		}
		key, ok := keyTok.(string)
		if !ok {
			return 0, ErrStageSettingsInvalid
		}
		if isStageMembershipKey(key) {
			n, err := countStageJSONArray(dec, maxMemberships, total, 1)
			if err != nil {
				return 0, err
			}
			total += n
			continue
		}
		if err := skipStageJSONValue(dec, 1); err != nil {
			return 0, err
		}
	}
	if _, err := dec.Token(); err != nil {
		return 0, ErrStageSettingsInvalid
	}
	if _, err := dec.Token(); err != io.EOF {
		return 0, ErrStageSettingsInvalid
	}
	return total, nil
}

func isStageMembershipKey(key string) bool {
	return strings.EqualFold(key, "clients") || strings.EqualFold(key, "peers") || strings.EqualFold(key, "accounts")
}

func countStageJSONArray(dec *json.Decoder, maxItems, prior, depth int) (int, error) {
	tok, err := dec.Token()
	if err != nil {
		return 0, ErrStageSettingsInvalid
	}
	if tok == nil {
		return 0, nil
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '[' {
		return 0, ErrStageSettingsInvalid
	}
	count := 0
	for dec.More() {
		count++
		if maxItems >= 0 && prior+count > maxItems {
			return 0, ErrStageMembershipLimit
		}
		if err := skipStageJSONValue(dec, depth+1); err != nil {
			return 0, err
		}
	}
	if _, err := dec.Token(); err != nil {
		return 0, ErrStageSettingsInvalid
	}
	return count, nil
}

func skipStageJSONValue(dec *json.Decoder, depth int) error {
	if depth > maxStageJSONDepth {
		return ErrStageSettingsInvalid
	}
	tok, err := dec.Token()
	if err != nil {
		return ErrStageSettingsInvalid
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		for dec.More() {
			if _, err := dec.Token(); err != nil {
				return ErrStageSettingsInvalid
			}
			if err := skipStageJSONValue(dec, depth+1); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil {
			return ErrStageSettingsInvalid
		}
	case '[':
		for dec.More() {
			if err := skipStageJSONValue(dec, depth+1); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil {
			return ErrStageSettingsInvalid
		}
	default:
		return ErrStageSettingsInvalid
	}
	return nil
}
