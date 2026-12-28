package tsubasa

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"unicode"
	"unicode/utf8"
)

// CarryOptions configures a separate authorized UDP relay listener.
// The carry password is only for the last relay hop, never a client link.
type CarryOptions struct {
	Enabled  bool   `json:"enabled"`
	Port     int    `json:"port"`
	PortEnd  *int   `json:"portEnd,omitempty"`
	Password string `json:"password"`
}

// UnmarshalJSON rejects ambiguous fields and requires enabled, port and password.
// An omitted object is off; explicit disabled settings still need validation.
func (o *CarryOptions) UnmarshalJSON(raw []byte) error {
	bad := errors.New("invalid Tsubasa carry settings")
	dec := json.NewDecoder(bytes.NewReader(raw))
	token, err := dec.Token()
	if err != nil || token != json.Delim('{') {
		return bad
	}
	seen := make(map[string]bool, 4)
	for dec.More() {
		token, err = dec.Token()
		key, ok := token.(string)
		if err != nil || !ok || seen[key] {
			return bad
		}
		switch key {
		case "enabled", "port", "portEnd", "password":
		default:
			return bad
		}
		seen[key] = true
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return bad
		}
	}
	token, err = dec.Token()
	if err != nil || token != json.Delim('}') || !seen["enabled"] || !seen["port"] || !seen["password"] {
		return bad
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return bad
	}
	type fields CarryOptions
	var value fields
	if err := json.Unmarshal(raw, &value); err != nil {
		return bad
	}
	*o = CarryOptions(value)
	return nil
}

// PortRange validates the inclusive carry span, including disabled saved
// profiles. Its caller reserves UDP ports for this span separately.
func (o *CarryOptions) PortRange() (first, last int, err error) {
	if o == nil {
		return 0, 0, errors.New("missing Tsubasa carry settings")
	}
	first, last, err = ListenPortRange(o.Port, &ServerOptions{PortEnd: o.PortEnd})
	if err != nil {
		return 0, 0, errors.New("Tsubasa carry range must contain 1 to 32 ports within 1..65535")
	}
	return first, last, nil
}

// ValidateCarryOptions checks every stored peer, including disabled peers.
// Primary/carry spans and credentials must be distinct, even with FakeTCP.
func ValidateCarryOptions(o *CarryOptions, mainPort int, server *ServerOptions, clients []Client) error {
	if o == nil {
		return nil
	}
	first, last, err := o.PortRange()
	if err != nil {
		return err
	}
	mainFirst, mainLast, err := ListenPortRange(mainPort, server)
	if err != nil {
		return err
	}
	if first <= mainLast && mainFirst <= last {
		return errors.New("Tsubasa carry ports must not overlap the primary listener")
	}
	secret := o.Password
	if len(secret) < 16 || len(secret) > 256 || !utf8.ValidString(secret) {
		return errors.New("Tsubasa carry password must contain 16 to 256 printable bytes")
	}
	for _, r := range secret {
		if !unicode.IsPrint(r) || unicode.IsControl(r) {
			return errors.New("Tsubasa carry password must contain 16 to 256 printable bytes")
		}
	}
	for _, cl := range clients {
		if cl.Password == secret {
			return errors.New("Tsubasa carry password must differ from client passwords")
		}
	}
	return nil
}

// RuntimeOptions removes disabled profiles and normalizes redundant single-port endpoints.
// Saved inbound settings remain untouched.
func (o *CarryOptions) RuntimeOptions() *CarryOptions {
	if o == nil || !o.Enabled {
		return nil
	}
	out := *o
	if o.PortEnd != nil {
		if *o.PortEnd == o.Port {
			out.PortEnd = nil
		} else {
			end := *o.PortEnd
			out.PortEnd = &end
		}
	}
	return &out
}

// ServerTOML emits validated typed settings using the primary bind address.
// The result contains secrets and must stay in the private config.
func (o *CarryOptions) ServerTOML(listenIP string, mainPort int, server *ServerOptions, clients []Client) (string, error) {
	if err := ValidateCarryOptions(o, mainPort, server, clients); err != nil {
		return "", err
	}
	if o == nil || !o.Enabled {
		return "", nil
	}
	if listenIP != "" {
		a, err := netip.ParseAddr(listenIP)
		if err != nil || a.Zone() != "" {
			return "", errors.New("Tsubasa carry bind must be a plain IP address")
		}
	}
	first, last, _ := o.PortRange()
	port := strconv.Itoa(first)
	if last != first {
		port += "-" + strconv.Itoa(last)
	}
	return fmt.Sprintf("carry-listen = %s\ncarry-password = %s\n", strconv.Quote(net.JoinHostPort(listenIP, port)), strconv.Quote(o.Password)), nil
}
