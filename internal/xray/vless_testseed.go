package xray

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/xtls/xray-core/common/buf"

	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
)

// vlessPaddingMaxContentLen matches Xray-core's ReshapeMultiBuffer ceiling
// (buf.Size - 21 = 8171) before VisionWriter invokes XtlsPadding.
const vlessPaddingMaxContentLen = int64(buf.Size - 21)

// validateVLESSTestseedValues enforces XtlsPadding arithmetic safety across both
// branches, conservatively requiring s0/s2 <= MaxInt32 so int32 casts never wrap.
func validateVLESSTestseedValues(seed []uint32) error {
	if len(seed) < 4 {
		return nil
	}
	s0, s1, s2, s3 := int64(seed[0]), int64(seed[1]), int64(seed[2]), int64(seed[3])
	if s1 == 0 || s3 == 0 {
		return common.NewError("VLESS testseed[1] and testseed[3] must be positive integers (0 panics Xray-core XtlsPadding)")
	}
	// crypto/rand.Int yields [0, bound-1]; int32(l.Int64()) wraps negative above MaxInt32.
	if s1-1 > math.MaxInt32 || s3-1 > math.MaxInt32 {
		return common.NewError("VLESS testseed[1] and testseed[3] exceed Xray-core int32 padding range")
	}
	if s0 > math.MaxInt32 || s2 > math.MaxInt32 {
		return common.NewError("VLESS testseed[0] and testseed[2] must fit in signed int32")
	}
	if s0 > 0 {
		// Long-padding runs for 0 <= contentLen <= min(s0-1, buf.Size-21) with (int32(l) + int32(s2)) - contentLen.
		if (s1-1)+s2 > math.MaxInt32 {
			return common.NewError("VLESS testseed[1]-1 + testseed[2] overflows Xray-core int32 padding arithmetic")
		}
		maxContent := min(s0-1, vlessPaddingMaxContentLen)
		if s2 < maxContent {
			return common.NewErrorf("VLESS testseed[2] (%d) must be at least %d so XtlsPadding cannot compute negative padding", s2, maxContent)
		}
	}
	return nil
}

// parseVLESSTestseedJSON decodes a raw JSON testseed field under one policy:
// whole-field null or [] is valid; non-empty seeds require >= 4 safe uint32 values.
func parseVLESSTestseedJSON(raw json.RawMessage) ([]uint32, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(trimmed, &elems); err != nil {
		return nil, common.NewError("VLESS testseed must be an array of at least 4 non-negative 32-bit integers")
	}
	if len(elems) == 0 {
		return nil, nil
	}
	if len(elems) < 4 {
		return nil, common.NewErrorf("VLESS testseed must have at least 4 elements, got %d", len(elems))
	}
	seed := make([]uint32, len(elems))
	for i, elem := range elems {
		u, err := strconv.ParseUint(string(bytes.TrimSpace(elem)), 10, 32)
		if err != nil {
			return nil, common.NewErrorf("VLESS testseed[%d] must be a non-negative 32-bit integer", i)
		}
		seed[i] = uint32(u)
	}
	if err := validateVLESSTestseedValues(seed); err != nil {
		return nil, err
	}
	return seed, nil
}

// ValidateVLESSTestseedJSON validates a raw JSON VLESS Vision testseed value.
func ValidateVLESSTestseedJSON(raw json.RawMessage) error {
	_, err := parseVLESSTestseedJSON(raw)
	return err
}

// lookupVLESSTestseedValue returns the unique case-folded testseed entry in a
// decoded map; multiple equivalent spellings are ambiguous and return nil.
func lookupVLESSTestseedValue(user map[string]any) any {
	var (
		found any
		count int
	)
	for k, v := range user {
		if strings.EqualFold(k, "testseed") {
			found = v
			count++
			if count > 1 {
				return nil
			}
		}
	}
	if count != 1 {
		return nil
	}
	return found
}

type jsonObjectMember struct {
	key string
	val json.RawMessage
}

// mayContainTestseedKey is a sound prefilter: any JSON key folding to "testseed"
// contains ASCII-folded "testseed", a JSON escape '\', or Unicode long s (U+017F).
func mayContainTestseedKey(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	if bytes.IndexByte(raw, '\\') >= 0 || bytes.Contains(raw, []byte("\u017f")) {
		return true
	}
	const target = "testseed"
	limit := len(raw) - len(target)
	for i := 0; i <= limit; i++ {
		if (raw[i] | 0x20) != 't' {
			continue
		}
		matched := true
		for j := 1; j < len(target); j++ {
			if (raw[i+j] | 0x20) != target[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func decodeJSONObject(raw []byte) ([]jsonObjectMember, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, false
	}
	var members []jsonObjectMember
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, false
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, false
		}
		members = append(members, jsonObjectMember{key: key, val: val})
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return members, true
}

func encodeJSONObject(members []jsonObjectMember) ([]byte, error) {
	var out bytes.Buffer
	out.WriteByte('{')
	for i, m := range members {
		if i > 0 {
			out.WriteByte(',')
		}
		kb, err := json.Marshal(m.key)
		if err != nil {
			return nil, err
		}
		out.Write(kb)
		out.WriteByte(':')
		out.Write(bytes.TrimSpace(m.val))
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

func encodeJSONArray(elems []json.RawMessage) []byte {
	var out bytes.Buffer
	out.WriteByte('[')
	for i, elem := range elems {
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(bytes.TrimSpace(elem))
	}
	out.WriteByte(']')
	return out.Bytes()
}

// processObjectTestseed applies the validate or heal policy to equivalent
// testseed keys on one decoded object in original document order.
func processObjectTestseed(members []jsonObjectMember, sanitize bool) ([]jsonObjectMember, bool, error) {
	lastIdx := -1
	count := 0
	for i, m := range members {
		if !strings.EqualFold(m.key, "testseed") {
			continue
		}
		lastIdx = i
		count++
		if !sanitize {
			if err := ValidateVLESSTestseedJSON(m.val); err != nil {
				return members, false, err
			}
		}
	}
	if !sanitize {
		if count > 1 {
			return members, false, common.NewError("VLESS settings contain duplicate testseed keys")
		}
		return members, false, nil
	}
	if count == 0 {
		return members, false, nil
	}
	effectiveValid := ValidateVLESSTestseedJSON(members[lastIdx].val) == nil
	if count == 1 && effectiveValid {
		return members, false, nil
	}
	out := make([]jsonObjectMember, 0, len(members))
	for i, m := range members {
		if strings.EqualFold(m.key, "testseed") && (!effectiveValid || i != lastIdx) {
			continue
		}
		out = append(out, m)
	}
	return out, true, nil
}

func processObjectArrayTestseed(raw []byte, sanitize bool) ([]byte, bool, error) {
	if !mayContainTestseedKey(raw) {
		return raw, false, nil
	}
	var elems []json.RawMessage
	if json.Unmarshal(raw, &elems) != nil {
		return raw, false, nil
	}
	changed := false
	for i, elem := range elems {
		if !mayContainTestseedKey(elem) {
			continue
		}
		members, ok := decodeJSONObject(elem)
		if !ok {
			continue
		}
		next, elemChanged, err := processObjectTestseed(members, sanitize)
		if err != nil {
			return raw, false, err
		}
		if !elemChanged {
			continue
		}
		encoded, err := encodeJSONObject(next)
		if err != nil {
			return raw, false, nil
		}
		elems[i] = encoded
		changed = true
	}
	if !changed {
		return raw, false, nil
	}
	return encodeJSONArray(elems), true, nil
}

func processVLESSInboundTestseed(settings []byte, sanitize bool) ([]byte, bool, error) {
	if !mayContainTestseedKey(settings) {
		return settings, false, nil
	}
	members, ok := decodeJSONObject(settings)
	if !ok {
		return settings, false, nil
	}
	members, changed, err := processObjectTestseed(members, sanitize)
	if err != nil {
		return settings, false, err
	}
	for i, m := range members {
		if !strings.EqualFold(m.key, "clients") && !strings.EqualFold(m.key, "users") {
			continue
		}
		next, listChanged, err := processObjectArrayTestseed(m.val, sanitize)
		if err != nil {
			return settings, false, err
		}
		if listChanged {
			members[i].val = next
			changed = true
		}
	}
	if !changed {
		return settings, false, nil
	}
	out, err := encodeJSONObject(members)
	if err != nil {
		return settings, false, nil
	}
	return out, true, nil
}

func processVLESSOutboundTestseed(settings []byte, sanitize bool) ([]byte, bool, error) {
	if !mayContainTestseedKey(settings) {
		return settings, false, nil
	}
	members, ok := decodeJSONObject(settings)
	if !ok {
		return settings, false, nil
	}
	members, changed, err := processObjectTestseed(members, sanitize)
	if err != nil {
		return settings, false, err
	}
	for i, m := range members {
		if !strings.EqualFold(m.key, "vnext") || !mayContainTestseedKey(m.val) {
			continue
		}
		var vnext []json.RawMessage
		if json.Unmarshal(m.val, &vnext) != nil {
			continue
		}
		vnextChanged := false
		for j, recRaw := range vnext {
			if !mayContainTestseedKey(recRaw) {
				continue
			}
			recMembers, ok := decodeJSONObject(recRaw)
			if !ok {
				continue
			}
			recChanged := false
			for k, rm := range recMembers {
				if !strings.EqualFold(rm.key, "users") {
					continue
				}
				next, usersChanged, err := processObjectArrayTestseed(rm.val, sanitize)
				if err != nil {
					return settings, false, err
				}
				if usersChanged {
					recMembers[k].val = next
					recChanged = true
				}
			}
			if recChanged {
				encoded, err := encodeJSONObject(recMembers)
				if err != nil {
					return settings, false, nil
				}
				vnext[j] = encoded
				vnextChanged = true
			}
		}
		if vnextChanged {
			members[i].val = encodeJSONArray(vnext)
			changed = true
		}
	}
	if !changed {
		return settings, false, nil
	}
	out, err := encodeJSONObject(members)
	if err != nil {
		return settings, false, nil
	}
	return out, true, nil
}

// ValidateVLESSInboundTestseed validates top-level and per-client VLESS testseed
// fields using decoded keys matching Xray-core's VLessInboundConfig decoder.
func ValidateVLESSInboundTestseed(settings []byte) error {
	_, _, err := processVLESSInboundTestseed(settings, false)
	return err
}

// SanitizeVLESSInboundTestseed strips invalid or shadowed duplicate VLESS
// testseed entries from inbound settings, returning original bytes when unchanged.
func SanitizeVLESSInboundTestseed(settings []byte) ([]byte, bool) {
	out, changed, _ := processVLESSInboundTestseed(settings, true)
	return out, changed
}

// ValidateVLESSOutboundTestseed validates simplified and vnext/users VLESS
// outbound testseed fields before typed []uint32 decoding can coerce elements.
func ValidateVLESSOutboundTestseed(settings []byte) error {
	_, _, err := processVLESSOutboundTestseed(settings, false)
	return err
}

// SanitizeVLESSOutboundTestseed strips invalid or shadowed duplicate testseed
// entries from a single VLESS outbound's settings, preserving other fields.
func SanitizeVLESSOutboundTestseed(settings []byte) ([]byte, bool) {
	out, changed, _ := processVLESSOutboundTestseed(settings, true)
	return out, changed
}

// ValidateVLESSOutboundRaw validates a single raw outbound JSON object before
// map[string]any decoding can rewrite numeric tokens or reorder duplicate keys.
func ValidateVLESSOutboundRaw(outbound []byte) error {
	if !mayContainTestseedKey(outbound) {
		return nil
	}
	members, ok := decodeJSONObject(outbound)
	if !ok {
		return nil
	}
	var protocol string
	settingsIdx := -1
	for i, m := range members {
		if strings.EqualFold(m.key, "protocol") {
			_ = json.Unmarshal(m.val, &protocol)
		} else if strings.EqualFold(m.key, "settings") {
			settingsIdx = i
		}
	}
	if !strings.EqualFold(protocol, "vless") || settingsIdx < 0 {
		return nil
	}
	return ValidateVLESSOutboundTestseed(members[settingsIdx].val)
}

// SanitizeVLESSOutboundsTestseed heals invalid VLESS testseed entries across an
// outbounds JSON array, returning original bytes when nothing changed.
func SanitizeVLESSOutboundsTestseed(raw []byte) ([]byte, []string) {
	if !mayContainTestseedKey(raw) {
		return raw, nil
	}
	var outbounds []json.RawMessage
	if json.Unmarshal(raw, &outbounds) != nil {
		return raw, nil
	}
	var sanitizedTags []string
	changed := false
	for i, obRaw := range outbounds {
		if !mayContainTestseedKey(obRaw) {
			continue
		}
		members, ok := decodeJSONObject(obRaw)
		if !ok {
			continue
		}
		var protocol, tag string
		for _, m := range members {
			if strings.EqualFold(m.key, "protocol") {
				_ = json.Unmarshal(m.val, &protocol)
			} else if strings.EqualFold(m.key, "tag") {
				_ = json.Unmarshal(m.val, &tag)
			}
		}
		if !strings.EqualFold(protocol, "vless") {
			continue
		}
		obChanged := false
		for j, m := range members {
			if !strings.EqualFold(m.key, "settings") {
				continue
			}
			if sanitized, ok := SanitizeVLESSOutboundTestseed(m.val); ok {
				members[j].val = sanitized
				obChanged = true
			}
		}
		if obChanged {
			encoded, err := encodeJSONObject(members)
			if err != nil {
				return raw, nil
			}
			outbounds[i] = encoded
			sanitizedTags = append(sanitizedTags, tag)
			changed = true
		}
	}
	if !changed {
		return raw, nil
	}
	return encodeJSONArray(outbounds), sanitizedTags
}
