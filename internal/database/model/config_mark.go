package model

import (
	"strconv"
	"strings"
)

// ConfigMark says where a server's configuration stands. Sequence counts its changes. Run names the data the
// server holds and the time since it opened it, with the count at that moment; it is empty on an older build.
type ConfigMark struct {
	Sequence int64
	Run      string
}

// NewConfigMark is the mark of a server that opened data at the count start.
func NewConfigMark(data, opened string, start, sequence int64) ConfigMark {
	return ConfigMark{Sequence: sequence, Run: strings.Join([]string{data, opened, strconv.FormatInt(start, 10)}, "/")}
}

// ConfigMark is where the node's configuration stood when this panel last looked.
func (n *Node) ConfigMark() ConfigMark {
	return ConfigMark{Sequence: n.ConfigSequence, Run: n.ConfigRun}
}

func (m ConfigMark) parts() (data, opened string, start int64, ok bool) {
	parts := strings.Split(m.Run, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" {
		return "", "", 0, false
	}
	start, err := strconv.ParseInt(parts[2], 10, 64)
	return parts[0], parts[1], start, err == nil
}

// VouchesForAnEmptyList reports that no inbounds means none. An older build can list none after a failed read,
// or after its data was replaced, and that must not delete here what it still has or should have.
func (m ConfigMark) VouchesForAnEmptyList() bool { return m.Run != "" }

// KeepsInboundPasswords reports that the server serves a client on each inbound with that inbound's password.
func (m ConfigMark) KeepsInboundPasswords() bool { return m.Run != "" }

// KeepsIDs reports that an id of the server stays with what has it until WentBackSince says otherwise.
func (m ConfigMark) KeepsIDs() bool { return m.Run != "" }

// WentBackSince reports a server whose data was replaced by older data after it stood at seen. The count alone
// does not tell: it goes on from the older one, and passes seen as soon as enough has changed.
func (m ConfigMark) WentBackSince(seen ConfigMark) bool {
	if m.Sequence <= 0 || seen.Sequence <= 0 {
		return false
	}
	data, opened, start, ok := m.parts()
	if !ok {
		return m.Sequence < seen.Sequence
	}
	if seenData, seenOpened, _, ok := seen.parts(); ok && data != seenData {
		return true
	} else if ok && opened == seenOpened {
		return false
	}
	return start < seen.Sequence
}
