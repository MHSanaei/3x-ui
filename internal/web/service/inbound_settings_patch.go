package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/random"
)

// rawClientHeader captures only hot-path fields when scanning bystander client
// entries inside inbounds.settings without materializing map[string]any.
type rawClientHeader struct {
	Email  string `json:"email"`
	Enable bool   `json:"enable"`
	Flow   string `json:"flow"`
}

// rawSettingsDoc holds an inbound settings JSON object with non-"clients" keys
// and bystander client entries preserved as raw json.RawMessage slices.
type rawSettingsDoc struct {
	top        map[string]json.RawMessage
	rawClients []json.RawMessage
	hasClients bool
}

func parseRawSettingsDoc(raw string) (*rawSettingsDoc, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("empty inbound settings")
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &top); err != nil {
		return nil, err
	}
	if top == nil {
		return nil, errors.New("invalid inbound settings object")
	}
	doc := &rawSettingsDoc{top: top}
	rawArr, ok := top["clients"]
	if !ok {
		return doc, nil
	}
	doc.hasClients = true
	trimmedArr := bytes.TrimSpace(rawArr)
	if len(trimmedArr) == 0 || bytes.Equal(trimmedArr, []byte("null")) {
		return doc, nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(trimmedArr, &entries); err != nil {
		return nil, err
	}
	doc.rawClients = entries
	return doc, nil
}

func (d *rawSettingsDoc) topString(key string) string {
	raw, ok := d.top[key]
	if !ok || len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

func (d *rawSettingsDoc) clientHeaderAt(idx int) rawClientHeader {
	var hdr rawClientHeader
	_ = json.Unmarshal(d.rawClients[idx], &hdr)
	return hdr
}

func (d *rawSettingsDoc) clientMapAt(idx int) (map[string]any, error) {
	var m map[string]any
	if err := json.Unmarshal(d.rawClients[idx], &m); err != nil {
		return nil, err
	}
	return m, nil
}

func (d *rawSettingsDoc) appendMaps(entries []map[string]any) error {
	d.hasClients = true
	for _, entry := range entries {
		b, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		d.rawClients = append(d.rawClients, json.RawMessage(b))
	}
	return nil
}

func (d *rawSettingsDoc) replaceAt(idx int, entry any) error {
	b, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	d.rawClients[idx] = json.RawMessage(b)
	return nil
}

func (d *rawSettingsDoc) encodeCompact() (string, error) {
	if d.hasClients || len(d.rawClients) > 0 {
		totalLen := 2
		for _, r := range d.rawClients {
			totalLen += len(r) + 1
		}
		var buf bytes.Buffer
		buf.Grow(totalLen)
		buf.WriteByte('[')
		for i, r := range d.rawClients {
			if i > 0 {
				buf.WriteByte(',')
			}
			trimmed := bytes.TrimSpace(r)
			if len(trimmed) == 0 {
				buf.WriteString("null")
			} else {
				buf.Write(trimmed)
			}
		}
		buf.WriteByte(']')
		d.top["clients"] = json.RawMessage(buf.Bytes())
	}
	out, err := json.Marshal(d.top)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// applyShadowsocksMethodToClientMaps sets or strips the legacy "method" field on
// raw client maps matching applyShadowsocksClientMethod semantics.
func applyShadowsocksMethodToClientMaps(clients []map[string]any, method string) {
	is2022 := strings.HasPrefix(method, "2022-blake3-")
	for _, cm := range clients {
		if cm == nil {
			continue
		}
		if is2022 {
			delete(cm, "method")
			continue
		}
		if method == "" {
			continue
		}
		if existing, _ := cm["method"].(string); existing != "" {
			continue
		}
		cm["method"] = method
	}
}

type clientSpan struct {
	start  int
	end    int
	email  string
	enable bool
	flow   string
}

type clientReplacement struct {
	pos     int
	encoded []byte
	span    clientSpan
}

// fastSettingsIndex stores byte offsets of client entries in inbounds.settings
// so add/edit/remove operations splice JSON bytes directly without full re-parse.
type fastSettingsIndex struct {
	raw           string
	spans         []clientSpan
	byEmail       map[string]int
	dupEmails     map[string][]int
	indexedCount  int
	arrStart      int
	arrEnd        int
	clientsFound  bool
	clientsIsNull bool
	topMethod     string
	hasVlessEnc   bool
	hasTestseed   bool
	visionCnt     int
}

func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

func skipJSONSpaces(b []byte, i int) int {
	for i < len(b) && isJSONSpace(b[i]) {
		i++
	}
	return i
}

func isJSONHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isJSONValueDelim(b []byte, i int) bool {
	if i >= len(b) {
		return true
	}
	c := b[i]
	return isJSONSpace(c) || c == ',' || c == '}' || c == ']'
}

func skipJSONString(b []byte, start int) (int, bool) {
	n := len(b)
	if start >= n || b[start] != '"' {
		return 0, false
	}
	for i := start + 1; i < n; {
		c := b[i]
		if c == '"' {
			return i + 1, true
		}
		if c < 0x20 {
			return 0, false
		}
		if c == '\\' {
			i++
			if i >= n {
				return 0, false
			}
			switch b[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i++
			case 'u':
				if i+4 >= n ||
					!isJSONHexDigit(b[i+1]) ||
					!isJSONHexDigit(b[i+2]) ||
					!isJSONHexDigit(b[i+3]) ||
					!isJSONHexDigit(b[i+4]) {
					return 0, false
				}
				i += 5
			default:
				return 0, false
			}
			continue
		}
		i++
	}
	return 0, false
}

func scanJSONString(b []byte, start int) (string, int, bool) {
	end, ok := skipJSONString(b, start)
	if !ok {
		return "", 0, false
	}
	if bytes.IndexByte(b[start+1:end-1], '\\') < 0 {
		return string(b[start+1 : end-1]), end, true
	}
	var s string
	if err := json.Unmarshal(b[start:end], &s); err != nil {
		return "", 0, false
	}
	return s, end, true
}

func skipJSONNumber(b []byte, i int) (int, bool) {
	n := len(b)
	if i >= n {
		return 0, false
	}
	if b[i] == '-' {
		i++
		if i >= n {
			return 0, false
		}
	}
	switch {
	case b[i] == '0':
		i++
		if i < n && b[i] >= '0' && b[i] <= '9' {
			return 0, false
		}
	case b[i] >= '1' && b[i] <= '9':
		i++
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	default:
		return 0, false
	}
	if i < n && b[i] == '.' {
		i++
		if i >= n || b[i] < '0' || b[i] > '9' {
			return 0, false
		}
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	if i < n && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < n && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if i >= n || b[i] < '0' || b[i] > '9' {
			return 0, false
		}
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	if !isJSONValueDelim(b, i) {
		return 0, false
	}
	return i, true
}

const maxFastJSONDepth = 10000

func skipJSONValue(b []byte, i int) (int, bool) {
	return skipJSONValueDepth(b, i, 0)
}

func skipJSONValueDepth(b []byte, i int, depth int) (int, bool) {
	n := len(b)
	if i >= n || depth > maxFastJSONDepth {
		return 0, false
	}
	switch b[i] {
	case '"':
		return skipJSONString(b, i)
	case '{':
		i = skipJSONSpaces(b, i+1)
		if i < n && b[i] == '}' {
			return i + 1, true
		}
		for {
			i = skipJSONSpaces(b, i)
			if i >= n || b[i] != '"' {
				return 0, false
			}
			var ok bool
			i, ok = skipJSONString(b, i)
			if !ok {
				return 0, false
			}
			i = skipJSONSpaces(b, i)
			if i >= n || b[i] != ':' {
				return 0, false
			}
			i = skipJSONSpaces(b, i+1)
			i, ok = skipJSONValueDepth(b, i, depth+1)
			if !ok {
				return 0, false
			}
			i = skipJSONSpaces(b, i)
			if i < n && b[i] == ',' {
				i++
				continue
			}
			if i < n && b[i] == '}' {
				return i + 1, true
			}
			return 0, false
		}
	case '[':
		i = skipJSONSpaces(b, i+1)
		if i < n && b[i] == ']' {
			return i + 1, true
		}
		for {
			i = skipJSONSpaces(b, i)
			var ok bool
			i, ok = skipJSONValueDepth(b, i, depth+1)
			if !ok {
				return 0, false
			}
			i = skipJSONSpaces(b, i)
			if i < n && b[i] == ',' {
				i++
				continue
			}
			if i < n && b[i] == ']' {
				return i + 1, true
			}
			return 0, false
		}
	case 't':
		if bytes.HasPrefix(b[i:], []byte("true")) && isJSONValueDelim(b, i+4) {
			return i + 4, true
		}
		return 0, false
	case 'f':
		if bytes.HasPrefix(b[i:], []byte("false")) && isJSONValueDelim(b, i+5) {
			return i + 5, true
		}
		return 0, false
	case 'n':
		if bytes.HasPrefix(b[i:], []byte("null")) && isJSONValueDelim(b, i+4) {
			return i + 4, true
		}
		return 0, false
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return skipJSONNumber(b, i)
	default:
		return 0, false
	}
}

func scanClientObject(b []byte, start int) (clientSpan, int, bool) {
	var sp clientSpan
	n := len(b)
	if start >= n || b[start] != '{' {
		return sp, 0, false
	}
	i := skipJSONSpaces(b, start+1)
	if i < n && b[i] == '}' {
		sp.start = start
		sp.end = i + 1
		return sp, i + 1, true
	}
	const (
		clientKeyEmail uint8 = 1 << iota
		clientKeyEnable
		clientKeyFlow
	)
	var seenFields uint8
	for {
		i = skipJSONSpaces(b, i)
		if i >= n || b[i] != '"' {
			return sp, 0, false
		}
		kEnd, ok := skipJSONString(b, i)
		if !ok {
			return sp, 0, false
		}
		var keyEscaped string
		hasBackslash := bytes.IndexByte(b[i+1:kEnd-1], '\\') >= 0
		if hasBackslash {
			if err := json.Unmarshal(b[i:kEnd], &keyEscaped); err != nil {
				return sp, 0, false
			}
		}
		keyBytes := b[i+1 : kEnd-1]
		i = skipJSONSpaces(b, kEnd)
		if i >= n || b[i] != ':' {
			return sp, 0, false
		}
		i = skipJSONSpaces(b, i+1)
		if i >= n {
			return sp, 0, false
		}

		var keyName string
		if hasBackslash {
			keyName = keyEscaped
		} else {
			keyName = string(keyBytes)
		}

		switch keyName {
		case "email":
			if seenFields&clientKeyEmail != 0 {
				return sp, 0, false
			}
			seenFields |= clientKeyEmail
			if b[i] == '"' {
				val, nextI, ok := scanJSONString(b, i)
				if !ok {
					return sp, 0, false
				}
				sp.email = val
				i = nextI
			} else {
				nextI, ok := skipJSONValue(b, i)
				if !ok {
					return sp, 0, false
				}
				sp.email = ""
				i = nextI
			}
		case "enable":
			if seenFields&clientKeyEnable != 0 {
				return sp, 0, false
			}
			seenFields |= clientKeyEnable
			if bytes.HasPrefix(b[i:], []byte("true")) && (i+4 == n || isJSONSpace(b[i+4]) || b[i+4] == ',' || b[i+4] == '}') {
				sp.enable = true
				i += 4
			} else if bytes.HasPrefix(b[i:], []byte("false")) && (i+5 == n || isJSONSpace(b[i+5]) || b[i+5] == ',' || b[i+5] == '}') {
				sp.enable = false
				i += 5
			} else {
				nextI, ok := skipJSONValue(b, i)
				if !ok {
					return sp, 0, false
				}
				sp.enable = false
				i = nextI
			}
		case "flow":
			if seenFields&clientKeyFlow != 0 {
				return sp, 0, false
			}
			seenFields |= clientKeyFlow
			if b[i] == '"' {
				val, nextI, ok := scanJSONString(b, i)
				if !ok {
					return sp, 0, false
				}
				sp.flow = val
				i = nextI
			} else {
				nextI, ok := skipJSONValue(b, i)
				if !ok {
					return sp, 0, false
				}
				sp.flow = ""
				i = nextI
			}
		default:
			if strings.EqualFold(keyName, "email") || strings.EqualFold(keyName, "enable") || strings.EqualFold(keyName, "flow") {
				return sp, 0, false
			}
			nextI, ok := skipJSONValue(b, i)
			if !ok {
				return sp, 0, false
			}
			i = nextI
		}

		i = skipJSONSpaces(b, i)
		if i < n && b[i] == ',' {
			i++
			continue
		}
		if i < n && b[i] == '}' {
			sp.start = start
			sp.end = i + 1
			return sp, i + 1, true
		}
		return sp, 0, false
	}
}

func parseFastSettingsIndex(raw string) (*fastSettingsIndex, bool) {
	b := []byte(raw)
	if !json.Valid(b) {
		return nil, false
	}
	n := len(b)
	i := skipJSONSpaces(b, 0)
	if i >= n || b[i] != '{' {
		return nil, false
	}
	i = skipJSONSpaces(b, i+1)

	idx := &fastSettingsIndex{
		raw:      raw,
		arrStart: -1,
		arrEnd:   -1,
	}
	if i < n && b[i] == '}' {
		i = skipJSONSpaces(b, i+1)
		if i != n {
			return nil, false
		}
		return idx, true
	}

	const (
		topKeyClients uint8 = 1 << iota
		topKeyMethod
		topKeyEncryption
		topKeyDecryption
		topKeyTestseed
	)
	var seenTop uint8

	for {
		i = skipJSONSpaces(b, i)
		if i >= n || b[i] != '"' {
			return nil, false
		}
		key, kEnd, ok := scanJSONString(b, i)
		if !ok {
			return nil, false
		}
		i = skipJSONSpaces(b, kEnd)
		if i >= n || b[i] != ':' {
			return nil, false
		}
		i = skipJSONSpaces(b, i+1)
		if i >= n {
			return nil, false
		}

		switch key {
		case "clients":
			if seenTop&topKeyClients != 0 {
				return nil, false
			}
			seenTop |= topKeyClients
			idx.clientsFound = true
			if bytes.HasPrefix(b[i:], []byte("null")) && (i+4 == n || isJSONSpace(b[i+4]) || b[i+4] == ',' || b[i+4] == '}') {
				idx.clientsIsNull = true
				i += 4
			} else if b[i] == '[' {
				idx.arrStart = i
				i = skipJSONSpaces(b, i+1)
				if i < n && b[i] == ']' {
					idx.arrEnd = i + 1
					i++
				} else {
					for {
						i = skipJSONSpaces(b, i)
						if i >= n || b[i] != '{' {
							return nil, false
						}
						sp, nextI, ok := scanClientObject(b, i)
						if !ok {
							return nil, false
						}
						pos := len(idx.spans)
						idx.spans = append(idx.spans, sp)
						if sp.flow == "xtls-rprx-vision" {
							idx.visionCnt++
						}
						if sp.email != "" {
							if idx.byEmail == nil {
								idx.byEmail = make(map[string]int, 16)
							}
							recordSpanEmail(idx.byEmail, &idx.dupEmails, sp.email, pos)
						}
						i = skipJSONSpaces(b, nextI)
						if i < n && b[i] == ',' {
							i++
							continue
						}
						if i < n && b[i] == ']' {
							idx.arrEnd = i + 1
							i++
							break
						}
						return nil, false
					}
				}
			} else {
				return nil, false
			}
		case "method":
			if seenTop&topKeyMethod != 0 {
				return nil, false
			}
			seenTop |= topKeyMethod
			if b[i] == '"' {
				val, nextI, ok := scanJSONString(b, i)
				if !ok {
					return nil, false
				}
				idx.topMethod = val
				i = nextI
			} else {
				nextI, ok := skipJSONValue(b, i)
				if !ok {
					return nil, false
				}
				i = nextI
			}
		case "encryption", "decryption":
			bit := topKeyEncryption
			if key == "decryption" {
				bit = topKeyDecryption
			}
			if seenTop&bit != 0 {
				return nil, false
			}
			seenTop |= bit
			if b[i] == '"' {
				val, nextI, ok := scanJSONString(b, i)
				if !ok {
					return nil, false
				}
				if vlessEncValueSet(val) {
					idx.hasVlessEnc = true
				}
				i = nextI
			} else {
				nextI, ok := skipJSONValue(b, i)
				if !ok {
					return nil, false
				}
				i = nextI
			}
		case "testseed":
			if seenTop&topKeyTestseed != 0 {
				return nil, false
			}
			seenTop |= topKeyTestseed
			idx.hasTestseed = true
			nextI, ok := skipJSONValue(b, i)
			if !ok {
				return nil, false
			}
			i = nextI
		default:
			nextI, ok := skipJSONValue(b, i)
			if !ok {
				return nil, false
			}
			i = nextI
		}

		i = skipJSONSpaces(b, i)
		if i < n && b[i] == ',' {
			i++
			continue
		}
		if i < n && b[i] == '}' {
			i = skipJSONSpaces(b, i+1)
			if i != n {
				return nil, false
			}
			idx.indexedCount = len(idx.spans)
			return idx, true
		}
		return nil, false
	}
}

// scanTopLevelStringFields extracts up to two top-level string values without
// materializing the clients array. Returns ok=false if input is malformed JSON.
func scanTopLevelStringFields(raw string, want1, want2 string) (val1, val2 string, ok bool) {
	b := []byte(raw)
	n := len(b)
	i := skipJSONSpaces(b, 0)
	if i >= n || b[i] != '{' {
		return "", "", false
	}
	i = skipJSONSpaces(b, i+1)
	if i < n && b[i] == '}' {
		return "", "", skipJSONSpaces(b, i+1) == n
	}
	var seen1, seen2 bool
	for {
		i = skipJSONSpaces(b, i)
		if i >= n || b[i] != '"' {
			return "", "", false
		}
		key, kEnd, kOK := scanJSONString(b, i)
		if !kOK {
			return "", "", false
		}
		i = skipJSONSpaces(b, kEnd)
		if i >= n || b[i] != ':' {
			return "", "", false
		}
		i = skipJSONSpaces(b, i+1)
		if i >= n {
			return "", "", false
		}
		if key == want1 || (want2 != "" && key == want2) {
			if key == want1 {
				if seen1 {
					return "", "", false
				}
				seen1 = true
			} else {
				if seen2 {
					return "", "", false
				}
				seen2 = true
			}
			if b[i] != '"' {
				return "", "", false
			}
			v, vEnd, vOK := scanJSONString(b, i)
			if !vOK {
				return "", "", false
			}
			if key == want1 {
				val1 = v
			} else {
				val2 = v
			}
			i = vEnd
		} else {
			vEnd, vOK := skipJSONValue(b, i)
			if !vOK {
				return "", "", false
			}
			i = vEnd
		}
		i = skipJSONSpaces(b, i)
		if i < n && b[i] == ',' {
			i++
			continue
		}
		if i < n && b[i] == '}' {
			return val1, val2, skipJSONSpaces(b, i+1) == n
		}
		return "", "", false
	}
}

func (idx *fastSettingsIndex) canSplice() bool {
	return idx != nil && idx.clientsFound && !idx.clientsIsNull && idx.arrStart >= 0 && idx.arrEnd > idx.arrStart
}

func (idx *fastSettingsIndex) findFoldIndex(email string) (int, bool) {
	if idx == nil || email == "" {
		return -1, false
	}
	if idx.byEmail != nil {
		if pos, ok := idx.byEmail[strings.ToLower(email)]; ok {
			return pos, true
		}
	}
	for p := idx.indexedCount; p < len(idx.spans); p++ {
		if strings.EqualFold(idx.spans[p].email, email) {
			return p, true
		}
	}
	return -1, false
}

func (idx *fastSettingsIndex) hasFoldEmail(email string) bool {
	_, ok := idx.findFoldIndex(email)
	return ok
}

func (idx *fastSettingsIndex) findExactPositions(email string) []int {
	if idx == nil || email == "" {
		return nil
	}
	var out []int
	if idx.byEmail != nil {
		lower := strings.ToLower(email)
		if first, ok := idx.byEmail[lower]; ok {
			if idx.dupEmails != nil {
				if positions, hasDups := idx.dupEmails[lower]; hasDups {
					for _, p := range positions {
						if idx.spans[p].email == email {
							out = append(out, p)
						}
					}
				} else if idx.spans[first].email == email {
					out = append(out, first)
				}
			} else if idx.spans[first].email == email {
				out = append(out, first)
			}
		}
	}
	for p := idx.indexedCount; p < len(idx.spans); p++ {
		if idx.spans[p].email == email {
			out = append(out, p)
		}
	}
	return out
}

func recordSpanEmail(byEmail map[string]int, dupEmails *map[string][]int, email string, pos int) {
	if email == "" {
		return
	}
	lower := strings.ToLower(email)
	if prev, exists := byEmail[lower]; exists {
		if *dupEmails == nil {
			*dupEmails = make(map[string][]int)
		}
		if _, has := (*dupEmails)[lower]; !has {
			(*dupEmails)[lower] = []int{prev}
		}
		(*dupEmails)[lower] = append((*dupEmails)[lower], pos)
	} else {
		byEmail[lower] = pos
	}
}

func rebuildEmailIndex(spans []clientSpan) (map[string]int, map[string][]int) {
	var by map[string]int
	var dup map[string][]int
	if len(spans) > 0 {
		by = make(map[string]int, len(spans))
	}
	for i := range spans {
		if spans[i].email != "" {
			recordSpanEmail(by, &dup, spans[i].email, i)
		}
	}
	return by, dup
}

func (idx *fastSettingsIndex) spliceAppend(encodedClients [][]byte, addedSpans []clientSpan) (string, *fastSettingsIndex) {
	if len(encodedClients) == 0 {
		return idx.raw, idx
	}
	extraBytes := len(encodedClients)
	for _, b := range encodedClients {
		extraBytes += len(b)
	}
	var sb strings.Builder
	sb.Grow(len(idx.raw) + extraBytes)

	var tailStart int
	if len(idx.spans) == 0 {
		sb.WriteString(idx.raw[:idx.arrStart+1])
		tailStart = idx.arrEnd - 1
	} else {
		lastEnd := idx.spans[len(idx.spans)-1].end
		sb.WriteString(idx.raw[:lastEnd])
		tailStart = lastEnd
	}

	newSpans := make([]clientSpan, len(idx.spans), len(idx.spans)+len(addedSpans))
	copy(newSpans, idx.spans)
	newVision := idx.visionCnt

	for i, enc := range encodedClients {
		if len(idx.spans) > 0 || i > 0 {
			sb.WriteByte(',')
		}
		sp := addedSpans[i]
		sp.start = sb.Len()
		sb.Write(enc)
		sp.end = sb.Len()
		newSpans = append(newSpans, sp)
		if sp.flow == "xtls-rprx-vision" {
			newVision++
		}
	}
	sb.WriteString(idx.raw[tailStart:])
	newRaw := sb.String()

	const maxUnindexedTail = 32
	newBy := idx.byEmail
	newDup := idx.dupEmails
	newIndexed := idx.indexedCount
	if len(newSpans)-newIndexed >= maxUnindexedTail {
		newBy, newDup = rebuildEmailIndex(newSpans)
		newIndexed = len(newSpans)
	}

	newIdx := &fastSettingsIndex{
		raw:           newRaw,
		spans:         newSpans,
		byEmail:       newBy,
		dupEmails:     newDup,
		indexedCount:  newIndexed,
		arrStart:      idx.arrStart,
		arrEnd:        idx.arrEnd + (len(newRaw) - len(idx.raw)),
		clientsFound:  true,
		clientsIsNull: false,
		topMethod:     idx.topMethod,
		hasVlessEnc:   idx.hasVlessEnc,
		hasTestseed:   idx.hasTestseed,
		visionCnt:     newVision,
	}
	return newRaw, newIdx
}

func (idx *fastSettingsIndex) spliceReplaceOne(pos int, encodedClient []byte, newSpan clientSpan, dropTestseedIfNoVision bool) (string, *fastSettingsIndex, bool) {
	oldSp := idx.spans[pos]
	newVision := idx.visionCnt
	if oldSp.flow == "xtls-rprx-vision" {
		newVision--
	}
	if newSpan.flow == "xtls-rprx-vision" {
		newVision++
	}
	if dropTestseedIfNoVision && idx.hasTestseed && newVision == 0 {
		return "", nil, false
	}

	delta := len(encodedClient) - (oldSp.end - oldSp.start)
	var sb strings.Builder
	sb.Grow(len(idx.raw) + delta)
	sb.WriteString(idx.raw[:oldSp.start])
	sb.Write(encodedClient)
	sb.WriteString(idx.raw[oldSp.end:])
	newRaw := sb.String()

	newSpans := make([]clientSpan, len(idx.spans))
	copy(newSpans, idx.spans)
	newSpan.start = oldSp.start
	newSpan.end = oldSp.start + len(encodedClient)
	newSpans[pos] = newSpan
	if delta != 0 {
		for k := pos + 1; k < len(newSpans); k++ {
			newSpans[k].start += delta
			newSpans[k].end += delta
		}
	}

	newBy := idx.byEmail
	newDup := idx.dupEmails
	newIndexed := idx.indexedCount
	if pos < newIndexed && !strings.EqualFold(oldSp.email, newSpan.email) {
		newBy, newDup = rebuildEmailIndex(newSpans)
		newIndexed = len(newSpans)
	}

	newIdx := &fastSettingsIndex{
		raw:           newRaw,
		spans:         newSpans,
		byEmail:       newBy,
		dupEmails:     newDup,
		indexedCount:  newIndexed,
		arrStart:      idx.arrStart,
		arrEnd:        idx.arrEnd + delta,
		clientsFound:  true,
		clientsIsNull: false,
		topMethod:     idx.topMethod,
		hasVlessEnc:   idx.hasVlessEnc,
		hasTestseed:   idx.hasTestseed,
		visionCnt:     newVision,
	}
	return newRaw, newIdx, true
}

func (idx *fastSettingsIndex) spliceReplaceMany(replacements []clientReplacement, dropTestseedIfNoVision bool) (string, *fastSettingsIndex, bool) {
	if len(replacements) == 0 {
		return idx.raw, idx, true
	}
	if len(replacements) == 1 {
		r := replacements[0]
		return idx.spliceReplaceOne(r.pos, r.encoded, r.span, dropTestseedIfNoVision)
	}
	sorted := make([]clientReplacement, len(replacements))
	copy(sorted, replacements)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].pos < sorted[j].pos })

	newVision := idx.visionCnt
	emailChanged := false
	estDelta := 0
	for _, r := range sorted {
		oldSp := idx.spans[r.pos]
		if oldSp.flow == "xtls-rprx-vision" {
			newVision--
		}
		if r.span.flow == "xtls-rprx-vision" {
			newVision++
		}
		if r.pos < idx.indexedCount && !strings.EqualFold(oldSp.email, r.span.email) {
			emailChanged = true
		}
		estDelta += len(r.encoded) - (oldSp.end - oldSp.start)
	}
	if dropTestseedIfNoVision && idx.hasTestseed && newVision == 0 {
		return "", nil, false
	}

	var sb strings.Builder
	sb.Grow(len(idx.raw) + estDelta)
	newSpans := make([]clientSpan, len(idx.spans))
	copy(newSpans, idx.spans)

	cursor := 0
	totalDelta := 0
	nextSpanIdx := 0
	for _, r := range sorted {
		for k := nextSpanIdx; k < r.pos; k++ {
			newSpans[k].start += totalDelta
			newSpans[k].end += totalDelta
		}
		oldSp := idx.spans[r.pos]
		sb.WriteString(idx.raw[cursor:oldSp.start])
		newStart := sb.Len()
		sb.Write(r.encoded)
		newEnd := sb.Len()
		sp := r.span
		sp.start = newStart
		sp.end = newEnd
		newSpans[r.pos] = sp
		totalDelta += len(r.encoded) - (oldSp.end - oldSp.start)
		cursor = oldSp.end
		nextSpanIdx = r.pos + 1
	}
	for k := nextSpanIdx; k < len(newSpans); k++ {
		newSpans[k].start += totalDelta
		newSpans[k].end += totalDelta
	}
	sb.WriteString(idx.raw[cursor:])
	newRaw := sb.String()

	newBy := idx.byEmail
	newDup := idx.dupEmails
	newIndexed := idx.indexedCount
	if emailChanged {
		newBy, newDup = rebuildEmailIndex(newSpans)
		newIndexed = len(newSpans)
	}

	newIdx := &fastSettingsIndex{
		raw:           newRaw,
		spans:         newSpans,
		byEmail:       newBy,
		dupEmails:     newDup,
		indexedCount:  newIndexed,
		arrStart:      idx.arrStart,
		arrEnd:        idx.arrEnd + totalDelta,
		clientsFound:  true,
		clientsIsNull: false,
		topMethod:     idx.topMethod,
		hasVlessEnc:   idx.hasVlessEnc,
		hasTestseed:   idx.hasTestseed,
		visionCnt:     newVision,
	}
	return newRaw, newIdx, true
}

func (idx *fastSettingsIndex) spliceRemove(removePositions map[int]struct{}) (string, *fastSettingsIndex) {
	if len(removePositions) == 0 {
		return idx.raw, idx
	}
	var sb strings.Builder
	sb.Grow(len(idx.raw))
	sb.WriteString(idx.raw[:idx.arrStart+1])

	surviving := make([]clientSpan, 0, len(idx.spans)-len(removePositions))
	var newBy map[string]int
	if len(idx.spans) > len(removePositions) {
		newBy = make(map[string]int, len(idx.spans)-len(removePositions))
	}
	var newDup map[string][]int
	newVision := 0

	for i, sp := range idx.spans {
		if _, drop := removePositions[i]; drop {
			continue
		}
		if len(surviving) > 0 {
			sb.WriteByte(',')
		}
		newStart := sb.Len()
		sb.WriteString(idx.raw[sp.start:sp.end])
		newEnd := sb.Len()
		newSp := clientSpan{
			start:  newStart,
			end:    newEnd,
			email:  sp.email,
			enable: sp.enable,
			flow:   sp.flow,
		}
		pos := len(surviving)
		surviving = append(surviving, newSp)
		if newSp.email != "" {
			recordSpanEmail(newBy, &newDup, newSp.email, pos)
		}
		if newSp.flow == "xtls-rprx-vision" {
			newVision++
		}
	}
	sb.WriteString(idx.raw[idx.arrEnd-1:])
	newRaw := sb.String()
	newIdx := &fastSettingsIndex{
		raw:           newRaw,
		spans:         surviving,
		byEmail:       newBy,
		dupEmails:     newDup,
		indexedCount:  len(surviving),
		arrStart:      idx.arrStart,
		arrEnd:        idx.arrEnd + (len(newRaw) - len(idx.raw)),
		clientsFound:  true,
		clientsIsNull: false,
		topMethod:     idx.topMethod,
		hasVlessEnc:   idx.hasVlessEnc,
		hasTestseed:   idx.hasTestseed,
		visionCnt:     newVision,
	}
	return newRaw, newIdx
}

type ssClientWire struct {
	model.Client
	Method string `json:"method,omitempty"`
}

func marshalClientWire(c model.Client, ssMethod string, defaultNowMs int64) ([]byte, clientSpan, error) {
	c.AllowedIPsByInbound = nil
	if c.ForwardedPortsSpec() == "" {
		c.ForwardedPorts = nil
	}
	if c.CreatedAt == 0 {
		c.CreatedAt = defaultNowMs
	}
	if c.UpdatedAt == 0 {
		c.UpdatedAt = defaultNowMs
	}
	if strings.TrimSpace(c.SubID) == "" {
		c.SubID = random.NumLower(16)
	}
	legacySSMethod := ""
	if ssMethod != "" && !strings.HasPrefix(ssMethod, "2022-blake3-") {
		legacySSMethod = ssMethod
	}
	b, err := json.Marshal(ssClientWire{Client: c, Method: legacySSMethod})
	if err != nil {
		return nil, clientSpan{}, err
	}
	sp := clientSpan{
		email:  c.Email,
		enable: c.Enable,
		flow:   c.Flow,
	}
	return b, sp, nil
}

// patchClientSlice unmarshals a single client JSON slice, runs mutate(entry),
// and only sets updated_at and re-marshals when mutate reports a change.
func patchClientSlice(rawSlice string, nowMs int64, mutate func(entry map[string]any) (changed bool, err error)) ([]byte, model.Client, model.Client, clientSpan, bool, error) {
	var oldClient model.Client
	if err := json.Unmarshal([]byte(rawSlice), &oldClient); err != nil {
		return nil, model.Client{}, model.Client{}, clientSpan{}, false, err
	}
	var entry map[string]any
	if err := json.Unmarshal([]byte(rawSlice), &entry); err != nil {
		return nil, model.Client{}, model.Client{}, clientSpan{}, false, err
	}
	changed, err := mutate(entry)
	if err != nil {
		return nil, model.Client{}, model.Client{}, clientSpan{}, false, err
	}
	if !changed {
		return nil, oldClient, oldClient, clientSpan{
			email:  oldClient.Email,
			enable: oldClient.Enable,
			flow:   oldClient.Flow,
		}, false, nil
	}
	entry["updated_at"] = nowMs
	encoded, err := json.Marshal(entry)
	if err != nil {
		return nil, model.Client{}, model.Client{}, clientSpan{}, false, err
	}
	var newClient model.Client
	if err := json.Unmarshal(encoded, &newClient); err != nil {
		return nil, model.Client{}, model.Client{}, clientSpan{}, false, err
	}
	return encoded, oldClient, newClient, clientSpan{
		email:  newClient.Email,
		enable: newClient.Enable,
		flow:   newClient.Flow,
	}, true, nil
}

func validateClientProtocolCredentials(protocol model.Protocol, client model.Client) error {
	switch protocol {
	case model.Trojan, model.MASQUE:
		if client.Password == "" {
			return common.NewError("empty client ID")
		}
	case model.Shadowsocks:
		if client.Email == "" {
			return common.NewError("empty client ID")
		}
	case model.Hysteria:
		if client.Auth == "" {
			return common.NewError("empty client ID")
		}
	case model.WireGuard, model.AmneziaWG:
		if client.PublicKey == "" {
			return common.NewError("wireguard client requires a key")
		}
	case model.MTProto:
		if client.Secret == "" {
			return common.NewError("mtproto client requires a secret")
		}
		if client.AdTag != "" && !model.ValidMtprotoAdTag(client.AdTag) {
			return common.NewError("mtproto client ad tag must be 32 hex characters")
		}
	case model.TUIC:
		if client.ID == "" {
			return common.NewError("empty client ID")
		}
		if client.Password == "" {
			return common.NewError("tuic client requires a password")
		}
		if client.Email == "" {
			return common.NewError("empty client email")
		}
	case model.OpenVPN:
		if client.Password == "" {
			return common.NewError("VPN client requires a password")
		}
		if client.Email == "" {
			return common.NewError("empty client email")
		}
		if strings.ContainsAny(client.Email+client.Password, "\r\n\t") {
			return common.NewError("VPN client email and password can not contain tabs or newlines")
		}
	default:
		if protocol != model.OpenVPN && client.ID == "" {
			return common.NewError("empty client ID")
		}
	}
	return nil
}

func validateClientRequiredCredentials(protocol model.Protocol, client model.Client) error {
	if strings.TrimSpace(client.Email) == "" {
		return common.NewError("client email is required")
	}
	return validateClientProtocolCredentials(protocol, client)
}

func clientWithInboundFlowIdx(c model.Client, ib *model.Inbound, idx *fastSettingsIndex) model.Client {
	if ib.DisableFlow || !inboundCanEnableTlsFlowIdx(string(ib.Protocol), ib.StreamSettings, ib.Settings, idx) {
		c.Flow = ""
	}
	return c
}

// parseJSONInt64 reads an exact integral int64 JSON number without float rounding or overflow.
func parseJSONInt64(raw json.RawMessage) (int64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, false
	}
	var n int64
	if json.Unmarshal(trimmed, &n) == nil {
		return n, true
	}
	if !json.Valid(trimmed) || (trimmed[0] != '-' && (trimmed[0] < '0' || trimmed[0] > '9')) {
		return 0, false
	}
	r, ok := new(big.Rat).SetString(string(trimmed))
	if !ok || !r.IsInt() || !r.Num().IsInt64() {
		return 0, false
	}
	return r.Num().Int64(), true
}

// errMalformedInboundSettings marks deterministic persisted JSON decode/shape errors
// so traffic accounting can degrade cleanly without rolling back healthy samples.
var errMalformedInboundSettings = errors.New("malformed inbound settings")

type settingsPatchResult struct {
	settings   string
	changed    bool
	hasClients bool
	matched    int
}

// patchSettingsClientsByEmail mutates only named entries once per match; fast-path
// splices preserve bystander bytes verbatim, while fallback compacts via joinSettingsClients.
func patchSettingsClientsByEmail(inboundID int, raw string, emails []string, mutate func(email string, fields map[string]json.RawMessage) (bool, error)) (settingsPatchResult, error) {
	if len(emails) == 0 || strings.TrimSpace(raw) == "" {
		return settingsPatchResult{settings: raw}, nil
	}
	var idx *fastSettingsIndex
	if root := database.GetDB(); root != nil {
		if cached := inboundSettingsIdxCache.getOne(root, inboundID); cached != nil && cached.raw == raw {
			idx = cached
		}
	}
	if idx == nil {
		idx, _ = parseFastSettingsIndex(raw)
	}
	if idx != nil && idx.canSplice() {
		var positions []int
		seenPos := make(map[int]struct{}, len(emails))
		for _, email := range emails {
			for _, pos := range idx.findExactPositions(email) {
				if _, dup := seenPos[pos]; dup {
					continue
				}
				seenPos[pos] = struct{}{}
				positions = append(positions, pos)
			}
		}
		if len(positions) == 0 {
			return settingsPatchResult{settings: raw, hasClients: true}, nil
		}
		slices.Sort(positions)
		var replacements []clientReplacement
		for _, pos := range positions {
			sp := idx.spans[pos]
			var fields map[string]json.RawMessage
			if err := json.Unmarshal([]byte(raw[sp.start:sp.end]), &fields); err != nil {
				return settingsPatchResult{}, fmt.Errorf("parse inbound %d client entry: %w: %w", inboundID, errMalformedInboundSettings, err)
			}
			changed, err := mutate(sp.email, fields)
			if err != nil {
				return settingsPatchResult{}, err
			}
			if !changed {
				continue
			}
			encoded, err := json.Marshal(fields)
			if err != nil {
				return settingsPatchResult{}, err
			}
			newSp := sp
			if rawEnable, ok := fields["enable"]; ok {
				var en bool
				if json.Unmarshal(rawEnable, &en) == nil {
					newSp.enable = en
				}
			}
			replacements = append(replacements, clientReplacement{pos: pos, encoded: encoded, span: newSp})
		}
		if len(replacements) == 0 {
			return settingsPatchResult{settings: raw, hasClients: true, matched: len(positions)}, nil
		}
		newRaw, _, ok := idx.spliceReplaceMany(replacements, false)
		if !ok {
			return settingsPatchResult{}, fmt.Errorf("splice inbound %d settings failed", inboundID)
		}
		return settingsPatchResult{settings: newRaw, changed: true, hasClients: true, matched: len(positions)}, nil
	}

	var members map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &members); err != nil {
		return settingsPatchResult{}, fmt.Errorf("parse inbound %d settings: %w: %w", inboundID, errMalformedInboundSettings, err)
	}
	if members == nil {
		return settingsPatchResult{}, fmt.Errorf("parse inbound %d settings: %w: null object", inboundID, errMalformedInboundSettings)
	}
	rawClients, hasClients := members["clients"]
	if !hasClients {
		return settingsPatchResult{settings: raw}, nil
	}
	trimmedClients := bytes.TrimSpace(rawClients)
	if len(trimmedClients) == 0 || bytes.Equal(trimmedClients, []byte("null")) {
		return settingsPatchResult{settings: raw}, nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(trimmedClients, &entries); err != nil {
		return settingsPatchResult{}, fmt.Errorf("parse inbound %d settings clients: %w: %w", inboundID, errMalformedInboundSettings, err)
	}
	if len(entries) == 0 {
		return settingsPatchResult{settings: raw, hasClients: true}, nil
	}
	wanted := make(map[string]struct{}, len(emails))
	for _, email := range emails {
		if email != "" {
			wanted[email] = struct{}{}
		}
	}
	changed := false
	matched := 0
	for i, entry := range entries {
		c, ok := readSettingsClient(entry)
		if !ok {
			continue
		}
		if _, hit := wanted[c.Email]; !hit {
			continue
		}
		matched++
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(entry, &fields); err != nil {
			return settingsPatchResult{}, fmt.Errorf("parse inbound %d client entry: %w: %w", inboundID, errMalformedInboundSettings, err)
		}
		entryChanged, err := mutate(c.Email, fields)
		if err != nil {
			return settingsPatchResult{}, err
		}
		if !entryChanged {
			continue
		}
		encoded, err := json.Marshal(fields)
		if err != nil {
			return settingsPatchResult{}, err
		}
		entries[i] = encoded
		changed = true
	}
	if !changed {
		return settingsPatchResult{settings: raw, hasClients: true, matched: matched}, nil
	}
	joined, ok := joinSettingsClients(raw, members, entries)
	if !ok {
		return settingsPatchResult{}, fmt.Errorf("encode inbound %d settings failed", inboundID)
	}
	return settingsPatchResult{settings: joined, changed: true, hasClients: true, matched: matched}, nil
}
