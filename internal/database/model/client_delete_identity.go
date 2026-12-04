package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
)

// ClientDeleteIdentity is a portable precondition built from the replicated client identity.
func (c *ClientRecord) ClientDeleteIdentity() string {
	if c.CreatedAt <= 0 {
		return ""
	}
	return clientDeleteDigest([]string{c.Email, strconv.FormatInt(c.CreatedAt, 10), c.SubID})
}

// ClientDeleteVersion additionally binds the receiver's own protocol credentials.
func (c *ClientRecord) ClientDeleteVersion() string {
	fields := []string{c.ClientDeleteIdentity(), c.UUID, c.Password, c.Auth, c.Secret, c.PublicKey, c.PreSharedKey}
	var devices []string
	for _, device := range c.WireguardDevices {
		devices = append(devices, device.PublicKey)
	}
	slices.Sort(devices)
	return clientDeleteDigest(append(fields, devices...))
}

func clientDeleteDigest(fields []string) string {
	data, _ := json.Marshal(fields)
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}
