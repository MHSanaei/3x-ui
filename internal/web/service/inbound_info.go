package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const inboundPeerPageSize = 50

type InboundInfoPage struct {
	Inbound    *model.Inbound `json:"inbound"`
	TotalPeers int            `json:"totalPeers" example:"120"`
	PeerOffset int            `json:"peerOffset" example:"50"`
	// The hosts that the rules of a tunnel peer choose, by email: none for a peer they close, no entry
	// for one that uses the hosts of the inbound.
	PeerEndpoints map[string][]TunnelEndpoint `json:"peerEndpoints,omitempty"`
}

type inboundInfoCollection struct {
	raw  string
	size int
}

type inboundInfoSnapshot struct {
	inbound    model.Inbound
	fields     map[string]json.RawMessage
	source     string
	collection inboundInfoCollection
	tunnel     bool
}

func readInboundInfoSnapshot(ctx context.Context, db *gorm.DB, userID, id int) (inboundInfoSnapshot, error) {
	var snap inboundInfoSnapshot
	if err := db.WithContext(ctx).Where("user_id = ?", userID).First(&snap.inbound, id).Error; err != nil {
		return snap, err
	}
	fields, collections, err := splitInboundInfoSettings(ctx, snap.inbound.Settings)
	if err != nil {
		if ctx.Err() != nil {
			return snap, ctx.Err()
		}
		fields = make(map[string]json.RawMessage)
	}
	snap.fields = fields
	snap.inbound.Settings = ""
	snap.source = "clients"
	snap.tunnel = snap.inbound.Protocol == model.WireGuard || snap.inbound.Protocol == model.AmneziaWG
	if snap.inbound.Protocol == model.WireGuard && collections["clients"].size == 0 {
		snap.source = "peers"
	}
	snap.collection = collections[snap.source]
	return snap, nil
}

func splitInboundInfoSettings(ctx context.Context, settings string) (map[string]json.RawMessage, map[string]inboundInfoCollection, error) {
	settings = strings.TrimSpace(settings)
	if strings.HasPrefix(settings, `"`) {
		var decoded string
		if err := json.Unmarshal([]byte(settings), &decoded); err != nil {
			return nil, nil, err
		}
		settings = decoded
	}
	metadata := make(map[string]json.RawMessage)
	collections := make(map[string]inboundInfoCollection)
	dec := json.NewDecoder(strings.NewReader(settings))
	opening, err := dec.Token()
	if err != nil || opening != json.Delim('{') {
		return nil, nil, fmt.Errorf("invalid inbound settings")
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, nil, err
		}
		name, ok := key.(string)
		if !ok {
			return nil, nil, fmt.Errorf("invalid inbound settings field")
		}
		if name == "clients" || name == "peers" {
			// Keep the stored array span and its count without decoding a full peer slice.
			value := strings.TrimLeft(settings[dec.InputOffset():], ": \t\r\n")
			if strings.HasPrefix(value, "[") {
				start := len(settings) - len(value)
				if _, err := dec.Token(); err != nil {
					return nil, nil, err
				}
				count := 0
				var row json.RawMessage
				for dec.More() {
					if err := ctx.Err(); err != nil {
						return nil, nil, err
					}
					if err := dec.Decode(&row); err != nil {
						return nil, nil, err
					}
					if len(row) > 0 && row[0] == '{' {
						count++
					}
				}
				if _, err := dec.Token(); err != nil {
					return nil, nil, err
				}
				collections[name] = inboundInfoCollection{raw: settings[start:dec.InputOffset()], size: count}
				continue
			}
			delete(collections, name)
			var discarded json.RawMessage
			if err := dec.Decode(&discarded); err != nil {
				return nil, nil, err
			}
			continue
		}
		var field json.RawMessage
		if err := dec.Decode(&field); err != nil {
			return nil, nil, err
		}
		metadata[name] = field
	}
	if _, err := dec.Token(); err != nil {
		return nil, nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, nil, fmt.Errorf("unexpected data after inbound settings")
	}
	return metadata, collections, nil
}

func (c inboundInfoCollection) walk(ctx context.Context, visit func(json.RawMessage) bool) error {
	if c.raw == "" {
		return nil
	}
	d := json.NewDecoder(strings.NewReader(c.raw))
	if _, err := d.Token(); err != nil {
		return err
	}
	var row json.RawMessage
	for d.More() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := d.Decode(&row); err != nil {
			return err
		}
		if len(row) > 0 && row[0] == '{' && !visit(row) {
			return nil
		}
	}
	return nil
}

func (s inboundInfoSnapshot) page(rows []json.RawMessage, offset int) (*InboundInfoPage, error) {
	// Only the chosen source array is added back, so generators see the proper representation.
	for _, name := range []string{"clients", "peers"} {
		delete(s.fields, name)
	}
	if rows != nil {
		selected, err := json.Marshal(rows)
		if err != nil {
			return nil, err
		}
		s.fields[s.source] = selected
	}
	raw, err := json.Marshal(s.fields)
	if err != nil {
		return nil, err
	}
	inbound := s.inbound
	inbound.Settings = string(raw)
	total := 0
	if s.tunnel {
		total = s.collection.size
	}
	return &InboundInfoPage{Inbound: &inbound, TotalPeers: total, PeerOffset: offset}, nil
}

// peerEndpointReader fills in the hosts each peer of a page has by its own rules or those of its group.
func (s inboundInfoSnapshot) peerEndpointReader(ctx context.Context, host string) func(*InboundInfoPage, []json.RawMessage) error {
	provider, ok := subLinkProvider().(PeerEndpointProvider)
	if !ok || !s.tunnel || s.source != "clients" {
		return func(*InboundInfoPage, []json.RawMessage) error { return nil }
	}
	inbound := s.inbound
	endpoints := provider.RuledPeerEndpoints(host, &inbound)
	return func(page *InboundInfoPage, rows []json.RawMessage) error {
		clients, err := ruledClients(database.GetDB().WithContext(ctx), rows)
		if err == nil {
			page.PeerEndpoints, err = endpoints(clients)
		}
		return err
	}
}

// ruledClients reads the peers with the group and host rules of their record: node sync leaves those out
// of the inbound settings.
func ruledClients(db *gorm.DB, rows []json.RawMessage) ([]model.Client, error) {
	clients := make([]model.Client, 0, len(rows))
	emails := make([]string, 0, len(rows))
	for _, row := range rows {
		var client model.Client
		if json.Unmarshal(row, &client) != nil || client.Email == "" {
			continue
		}
		clients = append(clients, client)
		emails = append(emails, client.Email)
	}
	records, err := clientRecordsByFoldedEmail(db, emails...)
	if err != nil {
		return nil, err
	}
	for i, client := range clients {
		if record := records[strings.ToLower(client.Email)]; record != nil {
			clients[i] = *record.ToClient()
			clients[i].Email = client.Email
		}
	}
	return clients, nil
}

func (s *InboundService) GetInboundInfo(ctx context.Context, host string, userID, id, page int) (*InboundInfoPage, error) {
	if id < 1 || page < 1 || page > 1_000_000 {
		return nil, fmt.Errorf("invalid inbound info page")
	}
	db := database.GetDB().WithContext(ctx)
	snap, err := readInboundInfoSnapshot(ctx, db, userID, id)
	if err != nil {
		return nil, err
	}
	start, limit := 0, 1
	if snap.tunnel {
		start, limit = (page-1)*inboundPeerPageSize, inboundPeerPageSize
	}
	rows := make([]json.RawMessage, 0, min(limit, max(0, snap.collection.size-start)))
	if start < snap.collection.size {
		index := 0
		err = snap.collection.walk(ctx, func(row json.RawMessage) bool {
			if index >= start {
				rows = append(rows, append(json.RawMessage(nil), row...))
			}
			index++
			return len(rows) < limit
		})
		if err != nil {
			return nil, err
		}
	}
	info, err := snap.page(rows, start)
	if err != nil {
		return nil, err
	}
	if err := snap.peerEndpointReader(ctx, host)(info, rows); err != nil {
		return nil, err
	}
	if snap.source == "clients" && len(rows) > 0 {
		var identity struct{ Email string }
		if json.Unmarshal(rows[0], &identity) == nil && identity.Email != "" {
			var stats xray.ClientTraffic
			err := db.Where("email = ?", identity.Email).Take(&stats).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, err
			}
			if err == nil {
				info.Inbound.ClientStats = []xray.ClientTraffic{stats}
				s.overlayInboundsClientStats(db, []*model.Inbound{info.Inbound})
			}
		}
	}
	return info, nil
}

func (s *InboundService) WalkInboundPeerPages(ctx context.Context, host string, userID, id int, visit func(*InboundInfoPage) error) error {
	if id < 1 {
		return fmt.Errorf("invalid inbound ID")
	}
	snap, err := readInboundInfoSnapshot(ctx, database.GetDB(), userID, id)
	if err != nil {
		return err
	}
	if !snap.tunnel || snap.collection.size == 0 {
		return fmt.Errorf("inbound has no tunnel peers to export")
	}
	offset := 0
	rows := make([]json.RawMessage, 0, inboundPeerPageSize)
	readEndpoints := snap.peerEndpointReader(ctx, host)
	emit := func() error {
		page, err := snap.page(rows, offset)
		if err != nil {
			return err
		}
		if err = readEndpoints(page, rows); err != nil {
			return err
		}
		if err = visit(page); err != nil {
			return err
		}
		offset += len(rows)
		rows = rows[:0]
		return nil
	}
	var writeErr error
	err = snap.collection.walk(ctx, func(row json.RawMessage) bool {
		rows = append(rows, append(json.RawMessage(nil), row...))
		if len(rows) == inboundPeerPageSize {
			writeErr = emit()
		}
		return writeErr == nil
	})
	if writeErr != nil {
		return writeErr
	}
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		return emit()
	}
	return nil
}
