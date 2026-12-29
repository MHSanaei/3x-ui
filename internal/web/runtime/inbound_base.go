package runtime

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// The parts of an inbound a push names. The last ones are single fields under their wire name.
const (
	InboundPartProtocol = "protocol"
	InboundPartAddress  = "address"
	InboundPartShare    = "share"
	InboundPartReset    = "reset"

	InboundPartRemark      = "remark"
	InboundPartEnable      = "enable"
	InboundPartTotal       = "total"
	InboundPartExpiry      = "expiryTime"
	InboundPartSubSort     = "subSortIndex"
	InboundPartSubExclude  = "excludeFromSub"
	InboundPartDisableFlow = "disableFlow"
)

// Fields that are only valid together are named together: a listener's protocol, settings and transport,
// or a port and the tag made from it.
var inboundPartOf = map[string]string{
	"protocol": InboundPartProtocol, "settings": InboundPartProtocol, "streamSettings": InboundPartProtocol,
	"sniffing": InboundPartProtocol,
	"listen":   InboundPartAddress, "port": InboundPartAddress, "tag": InboundPartAddress,
	"shareAddrStrategy": InboundPartShare, "shareAddr": InboundPartShare,
	"trafficReset": InboundPartReset, "trafficResetDay": InboundPartReset, "trafficResetZone": InboundPartReset,
	"preserveClientTraffic": InboundPartReset,
}

// NewInboundBase digests what ib, as it is pushed, puts on its node. clients is ib's own list unless given.
func NewInboundBase(ib *model.Inbound, nodeID int, clients []model.Client) (*model.NodeInboundBase, error) {
	settings, own, err := splitInboundSettings(ib.Settings)
	if err != nil {
		return nil, err
	}
	if clients == nil {
		clients = own
	}
	base, err := digestInbound(ib, settings, nodeID, clients, own)
	if err != nil {
		return nil, err
	}
	base.OwnParts, err = digestOwnInbound(ib, settings, nodeID, own)
	return base, err
}

// digestOwnInbound leaves out what changes without an edit: quotas and deadlines switch an inbound and its
// clients off and on, renewals move deadlines, and schedules follow the time zone of the panel.
func digestOwnInbound(ib *model.Inbound, settings string, nodeID int, own []model.Client) (map[string]string, error) {
	bare := *ib
	bare.Settings = settings
	wire := wireInbound(&bare, nodeID)
	wire.Del("enable")
	wire.Del("trafficResetZone")
	for _, key := range []string{"streamSettings", "sniffing"} {
		wire.Set(key, canonicalJSON(wire.Get(key)))
	}
	parts := make(map[string]string, len(own)+1)
	for _, client := range own {
		client.Enable, client.ExpiryTime, client.CreatedAt, client.UpdatedAt = false, 0, 0, 0
		raw, err := json.Marshal(&client)
		if err != nil {
			return nil, err
		}
		parts[strings.TrimSpace(client.Email)] = shortDigest(raw)
	}
	parts[""] = shortDigest([]byte(wire.Encode()))
	return parts, nil
}

// digestInbound marks each client with the time of its entry here. Every edit gives it another one, so an edit
// undone since still shows; it is never compared with a clock, as another panel may have set it.
func digestInbound(ib *model.Inbound, settings string, nodeID int, clients, own []model.Client) (*model.NodeInboundBase, error) {
	bare := *ib
	bare.Settings = settings
	parts := make(map[string]url.Values)
	for key, value := range wireInbound(&bare, nodeID) {
		if key == "streamSettings" || key == "sniffing" {
			value = []string{canonicalJSON(value[0])}
		}
		part := inboundPartOf[key]
		if part == "" {
			part = key
		}
		if parts[part] == nil {
			parts[part] = url.Values{}
		}
		parts[part][key] = value
	}
	base := &model.NodeInboundBase{
		InboundId: ib.Id, NodeId: nodeID, Fields: make(map[string]string, len(parts)), Clients: make(map[string]string, len(clients)),
	}
	for part, values := range parts {
		base.Fields[part] = shortDigest([]byte(values.Encode()))
	}
	if ib.LacksFlags {
		delete(base.Fields, InboundPartSubExclude)
		delete(base.Fields, InboundPartDisableFlow)
	}
	stamps := make(map[string]int64, len(own))
	for i := range own {
		stamps[strings.TrimSpace(own[i].Email)] = own[i].UpdatedAt
	}
	for i := range clients {
		digest, err := digestClient(ib.Protocol, clients[i])
		if err != nil {
			return nil, err
		}
		email := strings.TrimSpace(clients[i].Email)
		base.Clients[email] = digest + "@" + strconv.FormatInt(stamps[email], 36)
	}
	return base, nil
}

// digestClient leaves out a password the protocol does not use: it is whatever the client's other inbounds have.
func digestClient(protocol model.Protocol, client model.Client) (string, error) {
	client.CreatedAt, client.UpdatedAt = 0, 0
	if !protocol.HasClientPassword() {
		client.Password = ""
	}
	raw, err := json.Marshal(&client)
	return shortDigest(raw), err
}

// ClientDiffersFromBase reports whether the node lists client otherwise than ib's base says it had it. A client
// the base does not know cannot be told.
func ClientDiffersFromBase(ib *model.Inbound, client model.Client) bool {
	if ib.NodeBase == nil {
		return false
	}
	had, known := ib.NodeBase.Clients[strings.TrimSpace(client.Email)]
	digest, err := digestClient(ib.Protocol, client)
	before, _, _ := strings.Cut(had, "@")
	return known && err == nil && before != digest
}

// InboundChanges says what of ib this panel changed since its base. Without a base the push claims all of it.
func InboundChanges(ib *model.Inbound, nodeID int) (fields, clients []string, named bool) {
	if ib.NodeBase == nil || !ib.RosterScoped {
		return nil, nil, false
	}
	settings, own, err := splitInboundSettings(ib.Settings)
	if err != nil {
		return nil, nil, false
	}
	now, err := digestInbound(ib, settings, nodeID, own, own)
	if err != nil {
		return nil, nil, false
	}
	before := maps.Clone(ib.NodeBase.Clients)
	// The node can only keep a client it finds by its email.
	delete(before, "")
	return changedDigests(ib.NodeBase.Fields, now.Fields), changedDigests(before, now.Clients), true
}

// ClientsSinceBase picks the clients of ib that its node was last known to have on it as they are here, and those
// it is not known to have on it at all.
func ClientsSinceBase(ib *model.Inbound, nodeID int) (kept, added []model.Client, err error) {
	settings, own, err := splitInboundSettings(ib.Settings)
	if err != nil || ib.NodeBase == nil {
		return nil, own, err
	}
	now, err := digestInbound(ib, settings, nodeID, own, own)
	if err != nil {
		return nil, nil, err
	}
	for _, client := range own {
		email := strings.TrimSpace(client.Email)
		switch before, known := ib.NodeBase.Clients[email]; {
		case !known:
			added = append(added, client)
		case before == now.Clients[email]:
			kept = append(kept, client)
		}
	}
	return kept, added, nil
}

// InboundPartHeld reports whether the node was last known to hold this part of ib as it is here.
func InboundPartHeld(ib *model.Inbound, part string, nodeID int) bool {
	if ib.NodeBase == nil {
		return false
	}
	now, err := digestInbound(ib, "", nodeID, nil, nil)
	return err == nil && now.Fields[part] == ib.NodeBase.Fields[part]
}

// InboundMovedSinceBase reports whether this panel gave ib another tag, port or address than the node knows of.
func InboundMovedSinceBase(ib *model.Inbound, nodeID int) bool {
	if ib.NodeBase == nil || !ib.RosterScoped {
		return true
	}
	now, err := digestInbound(ib, "", nodeID, nil, nil)
	return err != nil || now.Fields[InboundPartAddress] != ib.NodeBase.Fields[InboundPartAddress]
}

// InboundChangedSinceBase reports whether a push of ib would bring the node anything of this panel's own.
func InboundChangedSinceBase(ib *model.Inbound, nodeID int) bool {
	fields, clients, named := InboundChanges(ib, nodeID)
	return !named || len(fields)+len(clients) > 0
}

// InboundEditedSinceBase reports whether ib was edited here since its base, other than by taking clients off it.
// Nor does it count what this panel changed without an edit, or only keeps in another version than the node.
func InboundEditedSinceBase(ib *model.Inbound, nodeID int) bool {
	if ib.NodeBase == nil || len(ib.NodeBase.OwnParts) == 0 || !ib.RosterScoped {
		return true
	}
	settings, own, err := splitInboundSettings(ib.Settings)
	if err != nil {
		return true
	}
	now, err := digestOwnInbound(ib, settings, nodeID, own)
	return err != nil || len(changedDigests(ib.NodeBase.OwnParts, now)) > 0
}

func changedDigests(before, now map[string]string) []string {
	changed := []string{}
	for _, key := range slices.Sorted(maps.Keys(now)) {
		if was, known := before[key]; !known || was != now[key] {
			changed = append(changed, key)
		}
	}
	return changed
}

func splitInboundSettings(settings string) (string, []model.Client, error) {
	if strings.TrimSpace(settings) == "" {
		return settings, nil, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(settings), &fields); err != nil {
		return "", nil, err
	}
	var clients []model.Client
	if raw := fields["clients"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &clients); err != nil {
			return "", nil, err
		}
	}
	delete(fields, "clients")
	bare, err := json.Marshal(fields)
	return canonicalJSON(string(bare)), clients, err
}

// canonicalJSON sorts the keys: a client edit writes the whole settings again, in another order.
func canonicalJSON(raw string) string {
	decoder := json.NewDecoder(bytes.NewReader([]byte(raw)))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return raw
	}
	sorted, err := json.Marshal(value)
	if err != nil {
		return raw
	}
	return string(sorted)
}

func shortDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return base64.RawStdEncoding.EncodeToString(sum[:12])
}
