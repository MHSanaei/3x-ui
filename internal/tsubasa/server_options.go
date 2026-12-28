package tsubasa

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ServerOptions exposes only direct, typed server-side options supported by
// tsubasa-tun's VPN mode. Nil fields retain the upstream program's defaults.
type ServerOptions struct {
	// Stream egress rate shared by all clients; not a quota or packet cap.
	MaxRateMbps *int `json:"maxRateMbps,omitempty"`
	// Receive memory per client's streams, not total process memory.
	ConnWindowMiB *int  `json:"connWindowMiB,omitempty"`
	TailRepair    *bool `json:"tailRepair,omitempty"`
	// Wire UDP payload ceiling, not the TUN interface's MTU.
	MTU            *int   `json:"mtu,omitempty"`
	IdleSeconds    *int   `json:"idleSeconds,omitempty"`
	Reorder        *bool  `json:"reorder,omitempty"`
	Transport      string `json:"transport,omitempty"`
	PortEnd        *int   `json:"portEnd,omitempty"`
	Gateway        *bool  `json:"gateway,omitempty"`
	Streams        *bool  `json:"streams,omitempty"`
	ClientToClient *bool  `json:"clientToClient,omitempty"`
	ReorderHoldMS  *int   `json:"reorderHoldMs,omitempty"`
	ReorderDepth   *int   `json:"reorderDepth,omitempty"`
	TunMTU         *int   `json:"tunMtu,omitempty"`
}

// UnmarshalJSON rejects unknown advanced settings instead of silently ignoring
// misspelled options. The object is not a passthrough for arbitrary flags.
func (o *ServerOptions) UnmarshalJSON(data []byte) error {
	type options ServerOptions
	var decoded options
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	for key := range raw {
		if strings.EqualFold(key, "transport") && (key != "transport" || decoded.Transport == "") {
			return errors.New("explicit Tsubasa transport must be udp, faketcp or auto")
		}
	}
	*o = ServerOptions(decoded)
	return nil
}

func (o *ServerOptions) empty() bool {
	return o == nil || (o.MaxRateMbps == nil && o.ConnWindowMiB == nil && o.TailRepair == nil &&
		o.MTU == nil && o.IdleSeconds == nil && o.Reorder == nil && o.PortEnd == nil && o.transport() == "udp" &&
		o.Gateway == nil && o.Streams == nil && o.ClientToClient == nil && o.ReorderHoldMS == nil && o.ReorderDepth == nil && o.TunMTU == nil)
}

// The panel's established defaults differ from the raw CLI's gateway and
// streams defaults. Canonicalize redundant explicit defaults for restarts.
func (o *ServerOptions) normalizeModes(gateway *bool) {
	if o == nil {
		return
	}
	if o.Gateway != nil {
		*gateway = *o.Gateway
		o.Gateway = nil // existing Config.Gateway is the canonical value
	}
	if o.Streams != nil && *o.Streams {
		o.Streams = nil
	}
	if o.ClientToClient != nil && !*o.ClientToClient {
		o.ClientToClient = nil
	}
}

func (o *ServerOptions) streamsEnabled() bool {
	return o == nil || o.Streams == nil || *o.Streams
}

func (o *ServerOptions) transport() string {
	if o == nil || o.Transport == "" {
		return "udp"
	}
	return o.Transport
}

func (o *ServerOptions) validate() error {
	if o == nil {
		return nil
	}
	switch o.transport() {
	case "udp", "faketcp", "auto":
	default:
		return errors.New("Tsubasa transport must be udp, faketcp or auto")
	}
	if !o.streamsEnabled() && (o.MaxRateMbps != nil || o.ConnWindowMiB != nil || o.TailRepair != nil) {
		return errors.New("Tsubasa stream tuning requires streams enabled")
	}
	if o.Reorder != nil && !*o.Reorder && (o.ReorderHoldMS != nil || o.ReorderDepth != nil) {
		return errors.New("Tsubasa reorder hold and depth require reordering enabled")
	}
	// Deliberately narrower than the external parser: these bounds avoid
	// accidentally requesting impractical rate, memory or packet sizes.
	for _, f := range []struct {
		name     string
		v        *int
		min, max int
	}{
		{"maxRateMbps", o.MaxRateMbps, 1, 100000},
		{"connWindowMiB", o.ConnWindowMiB, 1, 256},
		{"mtu", o.MTU, 1280, 1452},
		{"idleSeconds", o.IdleSeconds, 1, 86400},
		{"reorderHoldMs", o.ReorderHoldMS, 1, 1000},
		{"reorderDepth", o.ReorderDepth, 16, 4096},
		{"tunMtu", o.TunMTU, 1280, 1380},
	} {
		if f.v != nil && (*f.v < f.min || *f.v > f.max) {
			return fmt.Errorf("Tsubasa %s must be between %d and %d", f.name, f.min, f.max)
		}
	}
	if o.ReorderDepth != nil && *o.ReorderDepth&(*o.ReorderDepth-1) != 0 {
		return errors.New("Tsubasa reorderDepth must be a power of two")
	}
	return nil
}

// toml serializes only validated values, never administrator-supplied text.
// Omitted options produce no TOML, preserving the original config verbatim.
func (o *ServerOptions) toml() string {
	if o == nil {
		return ""
	}
	var b strings.Builder
	if o.MaxRateMbps != nil {
		fmt.Fprintf(&b, "max-rate = \"%dM\"\n", *o.MaxRateMbps)
	}
	if o.ConnWindowMiB != nil {
		fmt.Fprintf(&b, "conn-window = \"%dM\"\n", *o.ConnWindowMiB)
	}
	if o.TailRepair != nil {
		fmt.Fprintf(&b, "tail-repair = %t\n", *o.TailRepair)
	}
	if o.MTU != nil {
		fmt.Fprintf(&b, "mtu = %d\n", *o.MTU)
	}
	if o.IdleSeconds != nil {
		fmt.Fprintf(&b, "idle = \"%ds\"\n", *o.IdleSeconds)
	}
	if o.Reorder != nil {
		fmt.Fprintf(&b, "reorder = %t\n", *o.Reorder)
	}
	if o.ClientToClient != nil {
		fmt.Fprintf(&b, "client-to-client = %t\n", *o.ClientToClient)
	}
	if o.ReorderHoldMS != nil {
		fmt.Fprintf(&b, "reorder-hold = \"%dms\"\n", *o.ReorderHoldMS)
	}
	if o.ReorderDepth != nil {
		fmt.Fprintf(&b, "reorder-depth = %d\n", *o.ReorderDepth)
	}
	if o.TunMTU != nil {
		fmt.Fprintf(&b, "tun-mtu = %d\n", *o.TunMTU)
	}
	if o.transport() != "udp" {
		fmt.Fprintf(&b, "transport = %q\n", o.transport())
	}
	return b.String()
}

// ListenPortRange validates a reserved inclusive span, retaining the first port for share links.
// Treat the whole span as one resource to avoid silent overlaps.
func ListenPortRange(start int, server *ServerOptions) (first, last int, err error) {
	end := start
	if server != nil && server.PortEnd != nil {
		end = *server.PortEnd
	}
	if start < 1 || start > 65535 || end < start || end > 65535 || end-start+1 > 32 {
		return 0, 0, errors.New("Tsubasa listen range must contain 1 to 32 ports within 1..65535")
	}
	return start, end, nil
}
