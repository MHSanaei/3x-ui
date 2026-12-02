package xray

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"sync"
)

// Panel client names cannot contain a slash. Keep generated traffic identities
// out of that namespace, including the shortened SOCKS relay identities.
const clientTrafficPrefix = "/3xui-"

var longRelayEmails sync.Map

func ScopedClientEmail(inboundID int, email string) string {
	if inboundID <= 0 || email == "" {
		return email
	}
	return clientTrafficPrefix + strconv.Itoa(inboundID) + ":" + email
}

func SplitScopedClientEmail(value string) (int, string) {
	if email, ok := longRelayEmails.Load(value); ok {
		value = email.(string)
	}
	encoded, ok := strings.CutPrefix(value, clientTrafficPrefix)
	if !ok {
		return 0, value
	}
	id, email, ok := strings.Cut(encoded, ":")
	inboundID, err := strconv.Atoi(id)
	if !ok || err != nil || inboundID <= 0 || email == "" || strconv.Itoa(inboundID) != id {
		return 0, value
	}
	return inboundID, email
}

func ScopedRelayEmail(inboundID int, email string) string {
	key := ScopedClientEmail(inboundID, email)
	if len(key) <= 255 || key == email {
		return key
	}
	// SOCKS5 encodes the username length in one byte.
	digest := sha256.Sum256([]byte(key))
	short := clientTrafficPrefix + hex.EncodeToString(digest[:])
	longRelayEmails.LoadOrStore(short, key)
	return short
}
