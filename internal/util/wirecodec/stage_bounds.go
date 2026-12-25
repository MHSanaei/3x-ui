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
	// ErrStageMetadataLimit reports staged non-roster or per-client JSON exceeding byte or token bounds.
	ErrStageMetadataLimit = errors.New("wirecodec: staged metadata exceeds limit")
	// ErrStageSettingsInvalid reports malformed, ambiguous, or overly nested staged JSON.
	ErrStageSettingsInvalid = errors.New("wirecodec: inbound settings JSON is invalid")
)

// IsStagedInboundProtocol reports whether a protocol is qualified for v1 staged reconciliation.
func IsStagedInboundProtocol(protocol string) bool {
	return protocol == "vless"
}

// CountInboundSettingsMemberships validates canonical VLESS settings and counts its clients array.
func CountInboundSettingsMemberships(settings string, maxMemberships int) (int, error) {
	return ValidateStagedVLESSPayload(settings, "", "", maxMemberships, -1, -1, StageMaxClientTokens)
}

// ValidateStagedVLESSPayload enforces canonical VLESS roster and per-client shape within bounded JSON budgets.
func ValidateStagedVLESSPayload(settings, streamSettings, sniffing string, maxMemberships, maxMetadataBytes, maxNonRosterTokens, maxClientTokens int) (int, error) {
	trimmed := strings.TrimSpace(settings)
	if trimmed == "" {
		return 0, ErrStageSettingsInvalid
	}
	budget := stageJSONBudget{maxBytes: maxMetadataBytes, maxTokens: maxNonRosterTokens}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return 0, ErrStageSettingsInvalid
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return 0, ErrStageSettingsInvalid
	}
	var (
		hasClients bool
		hasFlow    bool
		total      int
	)
	for dec.More() {
		keyStart := dec.InputOffset()
		keyTok, err := dec.Token()
		if err != nil {
			return 0, ErrStageSettingsInvalid
		}
		key, ok := keyTok.(string)
		if !ok {
			return 0, ErrStageSettingsInvalid
		}
		if strings.EqualFold(key, "clients") {
			if hasClients || key != "clients" {
				return 0, ErrStageSettingsInvalid
			}
			hasClients = true
			n, err := countStageVLESSClients(dec, maxMemberships, maxClientTokens, 1)
			if err != nil {
				return 0, err
			}
			total = n
			continue
		}
		if isCompetingStageRosterKey(key) {
			return 0, ErrStageSettingsInvalid
		}
		if strings.EqualFold(key, "flow") {
			if hasFlow || key != "flow" {
				return 0, ErrStageSettingsInvalid
			}
			hasFlow = true
		}
		if err := budget.addToken(); err != nil {
			return 0, err
		}
		if err := skipStageJSONValue(dec, 1, &budget); err != nil {
			return 0, err
		}
		if err := budget.addBytes(int(dec.InputOffset() - keyStart)); err != nil {
			return 0, err
		}
	}
	if _, err := dec.Token(); err != nil {
		return 0, ErrStageSettingsInvalid
	}
	if _, err := dec.Token(); err != io.EOF {
		return 0, ErrStageSettingsInvalid
	}
	if !hasClients {
		return 0, ErrStageSettingsInvalid
	}
	if err := validateOptionalStageJSONBlob(streamSettings, &budget); err != nil {
		return 0, err
	}
	if err := validateOptionalStageJSONBlob(sniffing, &budget); err != nil {
		return 0, err
	}
	return total, nil
}

type stageJSONBudget struct {
	maxBytes  int
	maxTokens int
	bytes     int
	tokens    int
}

func (b *stageJSONBudget) addBytes(n int) error {
	if b == nil || b.maxBytes < 0 || n <= 0 {
		return nil
	}
	b.bytes += n
	if b.bytes > b.maxBytes {
		return ErrStageMetadataLimit
	}
	return nil
}

func (b *stageJSONBudget) addToken() error {
	if b == nil || b.maxTokens < 0 {
		return nil
	}
	b.tokens++
	if b.tokens > b.maxTokens {
		return ErrStageMetadataLimit
	}
	return nil
}

func isCompetingStageRosterKey(key string) bool {
	return strings.EqualFold(key, "users") || strings.EqualFold(key, "peers") || strings.EqualFold(key, "accounts")
}

func validateOptionalStageJSONBlob(raw string, budget *stageJSONBudget) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if err := budget.addBytes(len(trimmed)); err != nil {
		return err
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return ErrStageSettingsInvalid
	}
	if err := budget.addToken(); err != nil {
		return err
	}
	if tok == nil {
		if _, err := dec.Token(); err != io.EOF {
			return ErrStageSettingsInvalid
		}
		return nil
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return ErrStageSettingsInvalid
	}
	if err := skipStageJSONObjectRest(dec, 1, budget); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return ErrStageSettingsInvalid
	}
	return nil
}

func countStageVLESSClients(dec *json.Decoder, maxItems, maxClientTokens, depth int) (int, error) {
	tok, err := dec.Token()
	if err != nil {
		return 0, ErrStageSettingsInvalid
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '[' {
		return 0, ErrStageSettingsInvalid
	}
	count := 0
	for dec.More() {
		count++
		if maxItems >= 0 && count > maxItems {
			return 0, ErrStageMembershipLimit
		}
		if err := validateStageVLESSClientObject(dec, depth+1, maxClientTokens); err != nil {
			return 0, err
		}
	}
	if _, err := dec.Token(); err != nil {
		return 0, ErrStageSettingsInvalid
	}
	return count, nil
}

const (
	clientKeyID uint8 = 1 << iota
	clientKeyEmail
	clientKeyEnable
	clientKeyFlow
	clientKeyTestseed
	clientKeyLevel
)

// validateStageVLESSClientObject enforces object shape, canonical reserved keys, and per-client token bounds.
func validateStageVLESSClientObject(dec *json.Decoder, depth, maxClientTokens int) error {
	if depth > maxStageJSONDepth {
		return ErrStageSettingsInvalid
	}
	tok, err := dec.Token()
	if err != nil {
		return ErrStageSettingsInvalid
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return ErrStageSettingsInvalid
	}
	budget := stageJSONBudget{maxBytes: -1, maxTokens: maxClientTokens}
	if err := budget.addToken(); err != nil {
		return err
	}
	var seen uint8
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return ErrStageSettingsInvalid
		}
		key, ok := keyTok.(string)
		if !ok {
			return ErrStageSettingsInvalid
		}
		if err := budget.addToken(); err != nil {
			return err
		}
		switch {
		case strings.EqualFold(key, "id"):
			if key != "id" || seen&clientKeyID != 0 {
				return ErrStageSettingsInvalid
			}
			seen |= clientKeyID
			if err := expectStageStringToken(dec, &budget); err != nil {
				return err
			}
		case strings.EqualFold(key, "email"):
			if key != "email" || seen&clientKeyEmail != 0 {
				return ErrStageSettingsInvalid
			}
			seen |= clientKeyEmail
			if err := expectStageStringToken(dec, &budget); err != nil {
				return err
			}
		case strings.EqualFold(key, "enable"):
			if key != "enable" || seen&clientKeyEnable != 0 {
				return ErrStageSettingsInvalid
			}
			seen |= clientKeyEnable
			if err := expectStageBoolToken(dec, &budget); err != nil {
				return err
			}
		case strings.EqualFold(key, "flow"):
			if key != "flow" || seen&clientKeyFlow != 0 {
				return ErrStageSettingsInvalid
			}
			seen |= clientKeyFlow
			if err := expectStageStringToken(dec, &budget); err != nil {
				return err
			}
		case strings.EqualFold(key, "testseed"):
			if key != "testseed" || seen&clientKeyTestseed != 0 {
				return ErrStageSettingsInvalid
			}
			seen |= clientKeyTestseed
			if err := skipStageJSONValue(dec, depth+1, &budget); err != nil {
				return err
			}
		case strings.EqualFold(key, "level"):
			if key != "level" || seen&clientKeyLevel != 0 {
				return ErrStageSettingsInvalid
			}
			seen |= clientKeyLevel
			if err := skipStageJSONValue(dec, depth+1, &budget); err != nil {
				return err
			}
		default:
			if err := skipStageJSONValue(dec, depth+1, &budget); err != nil {
				return err
			}
		}
	}
	if _, err := dec.Token(); err != nil {
		return ErrStageSettingsInvalid
	}
	return nil
}

func expectStageStringToken(dec *json.Decoder, budget *stageJSONBudget) error {
	tok, err := dec.Token()
	if err != nil {
		return ErrStageSettingsInvalid
	}
	if _, ok := tok.(string); !ok {
		return ErrStageSettingsInvalid
	}
	return budget.addToken()
}

func expectStageBoolToken(dec *json.Decoder, budget *stageJSONBudget) error {
	tok, err := dec.Token()
	if err != nil {
		return ErrStageSettingsInvalid
	}
	if _, ok := tok.(bool); !ok {
		return ErrStageSettingsInvalid
	}
	return budget.addToken()
}

func skipStageJSONValue(dec *json.Decoder, depth int, budget *stageJSONBudget) error {
	if depth > maxStageJSONDepth {
		return ErrStageSettingsInvalid
	}
	tok, err := dec.Token()
	if err != nil {
		return ErrStageSettingsInvalid
	}
	if err := budget.addToken(); err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		return skipStageJSONObjectRest(dec, depth, budget)
	case '[':
		for dec.More() {
			if err := skipStageJSONValue(dec, depth+1, budget); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil {
			return ErrStageSettingsInvalid
		}
		return nil
	default:
		return ErrStageSettingsInvalid
	}
}

func skipStageJSONObjectRest(dec *json.Decoder, depth int, budget *stageJSONBudget) error {
	for dec.More() {
		if _, err := dec.Token(); err != nil {
			return ErrStageSettingsInvalid
		}
		if err := budget.addToken(); err != nil {
			return err
		}
		if err := skipStageJSONValue(dec, depth+1, budget); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil {
		return ErrStageSettingsInvalid
	}
	return nil
}
