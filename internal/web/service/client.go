// Package service implements the panel's business-logic layer. ClientService lives here, split over
// client_*.go, because it and InboundService depend on each other.
package service

import (
	"encoding/json"
	"errors"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type ClientWithAttachments struct {
	model.ClientRecord
	InboundIds []int               `json:"inboundIds"`
	Traffic    *xray.ClientTraffic `json:"traffic,omitempty"`
}

// MarshalJSON avoids promoting model.ClientRecord.MarshalJSON, which would
// drop InboundIds and Traffic, while encoding everything in a single pass.
func (c ClientWithAttachments) MarshalJSON() ([]byte, error) {
	type recordAlias model.ClientRecord
	return json.Marshal(struct {
		recordAlias
		Reverse    json.RawMessage     `json:"reverse"`
		InboundIds []int               `json:"inboundIds"`
		Traffic    *xray.ClientTraffic `json:"traffic,omitempty"`
	}{
		recordAlias: recordAlias(c.ClientRecord),
		Reverse:     c.ReverseJSON(),
		InboundIds:  c.InboundIds,
		Traffic:     c.Traffic,
	})
}

type ClientService struct {
	nodeApplies *clientNodeApplyReport
	// FromNodeSync marks a master push: the names were judged where the operator
	// acted, and a node that refuses a stored one only falls out of sync.
	FromNodeSync bool
	// MasterGuid identifies the pushing master panel when FromNodeSync is true.
	MasterGuid string
	// SwitchesKnown stamps the switches by this panel's own admin that a push knows of. Nil is one that does not
	// say, from an older build, which may undo them.
	SwitchesKnown map[string]int64
	// retainedEmails are clients a push kept for another owner; syncing them claims nothing.
	retainedEmails map[string]struct{}
	// pushedOver are the entries a master's push replaces: what one had and the new one lacks was cleared.
	pushedOver []model.Client
	// WriteOrigin specifies who initiated a client mutation for provenance transitions.
	WriteOrigin ClientWriteOrigin
}

// ErrClientNotInInbound means an inbound's settings do not hold the client. Deletion treats it as
// non-fatal, so it tolerates drift from the clients table.
var ErrClientNotInInbound = errors.New("client not found in inbound")

// ClientCreatePayload is one client to create. Traffic and ExternalLinks are part of
// the export format, and only an import restores them.
type ClientCreatePayload struct {
	Client        model.Client           `json:"client"`
	InboundIds    []int                  `json:"inboundIds"`
	LimitHwid     int                    `json:"-"`
	Traffic       *ClientPortableTraffic `json:"traffic,omitempty"`
	ExternalLinks []ExternalLinkInput    `json:"externalLinks,omitempty"`
	SubIDPrefix   string                 `json:"subIdPrefix,omitempty"`
	// PerInbound is read by an import only; an add gives every inbound the values of client.
	PerInbound map[int]PortableInboundValues `json:"perInbound,omitempty"`
	// sent names the client fields of the JSON body; nil means the caller set every field on purpose.
	sent *payloadKeys
}

const sqlInChunk = 400

type clientPayloadWithHwid struct {
	model.Client
	LimitHwid int `json:"limitHwid"`
}

// UnmarshalJSON ignores a numeric id: a client's own id is a UUID string, while the
// client lists give the row number under that name, and callers send edited rows back.
func (p *clientPayloadWithHwid) UnmarshalJSON(data []byte) error {
	type fields clientPayloadWithHwid
	raw := struct {
		*fields
		ID json.RawMessage `json:"id"`
	}{fields: (*fields)(p)}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var rowNumber float64
	if len(raw.ID) == 0 || json.Unmarshal(raw.ID, &rowNumber) == nil {
		return nil
	}
	return json.Unmarshal(raw.ID, &p.ID)
}

func (p *ClientCreatePayload) UnmarshalJSON(data []byte) error {
	var raw struct {
		Client        json.RawMessage               `json:"client"`
		InboundIds    []int                         `json:"inboundIds"`
		Traffic       *ClientPortableTraffic        `json:"traffic"`
		ExternalLinks []ExternalLinkInput           `json:"externalLinks"`
		SubIDPrefix   string                        `json:"subIdPrefix"`
		PerInbound    map[int]PortableInboundValues `json:"perInbound"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var withHwid clientPayloadWithHwid
	if len(raw.Client) > 0 {
		if err := json.Unmarshal(raw.Client, &withHwid); err != nil {
			return err
		}
	}
	p.Client = withHwid.Client
	p.InboundIds = raw.InboundIds
	p.LimitHwid = withHwid.LimitHwid
	p.Traffic = raw.Traffic
	p.ExternalLinks = raw.ExternalLinks
	p.SubIDPrefix = raw.SubIDPrefix
	p.PerInbound = raw.PerInbound
	// Omit enable → true (legacy API); explicit false is preserved (#6478).
	sent := clientPayloadKeys(raw.Client)
	p.sent = &sent
	if len(raw.Client) > 0 && !sent.has("enable") {
		p.Client.Enable = true
	}
	return nil
}

func (p ClientCreatePayload) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Client        clientPayloadWithHwid         `json:"client"`
		InboundIds    []int                         `json:"inboundIds"`
		Traffic       *ClientPortableTraffic        `json:"traffic,omitempty"`
		ExternalLinks []ExternalLinkInput           `json:"externalLinks,omitempty"`
		SubIDPrefix   string                        `json:"subIdPrefix,omitempty"`
		PerInbound    map[int]PortableInboundValues `json:"perInbound,omitempty"`
	}{
		Client:        clientPayloadWithHwid{Client: p.Client, LimitHwid: p.LimitHwid},
		InboundIds:    p.InboundIds,
		Traffic:       p.Traffic,
		ExternalLinks: p.ExternalLinks,
		SubIDPrefix:   p.SubIDPrefix,
		PerInbound:    p.PerInbound,
	})
}
