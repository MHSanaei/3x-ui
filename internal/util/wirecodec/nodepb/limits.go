package nodepb

import (
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// ErrListTooLong reports a Protobuf wire payload whose repeated or map item
// count exceeds its endpoint cap before allocation.
var ErrListTooLong = errors.New("nodepb: list exceeds limit")

// EnvelopeLimits caps item counts scanned directly from wire bytes before
// proto.Unmarshal allocates slices or maps.
type EnvelopeLimits struct {
	MaxInbounds            int
	MaxSnapshotInboundRefs int
	MaxSnapshotClients     int
	MaxMapValues           int
	MaxClientIPs           int
	MaxDescendants         int
	MaxHostGroups          int
}

// DefaultEnvelopeLimits matches the existing JSON decode caps in internal/web/runtime.
var DefaultEnvelopeLimits = EnvelopeLimits{
	MaxInbounds:            65536,
	MaxSnapshotInboundRefs: 256,
	MaxSnapshotClients:     1 << 20,
	MaxMapValues:           1 << 20,
	MaxClientIPs:           1 << 20,
	MaxDescendants:         1024,
	MaxHostGroups:          65536,
}

// UnmarshalEnvelopeBounded validates wire-level item caps before allocating an Envelope.
func UnmarshalEnvelopeBounded(raw []byte, limits EnvelopeLimits) (*Envelope, error) {
	var snapshotStats, singularStats int
	if err := validateEnvelopeBounds(raw, limits, &snapshotStats, &singularStats); err != nil {
		return nil, err
	}
	// The snapshot uses separate counters. AddInbound only reads the ID and tag
	// from the singular inbound reply. Count legacy stats but skip their decode.
	if singularStats != 0 {
		raw = projectMessage(raw, 13, withoutInboundStats)
	}
	if snapshotStats != 0 {
		raw = projectMessage(raw, 10, func(snapshot []byte) []byte {
			return projectMessage(snapshot, 4, func(structure []byte) []byte {
				return projectMessage(structure, 1, withoutInboundStats)
			})
		})
	}
	var env Envelope
	if err := (proto.UnmarshalOptions{RecursionLimit: 32}).Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	return &env, nil
}

// HasSingularInboundStats reports whether an Envelope's singular inbound field carries client_stats.
func HasSingularInboundStats(raw []byte) bool {
	found := false
	_ = visitWireFields(raw, func(num protowire.Number, typ protowire.Type, val []byte) error {
		if num != 13 || typ != protowire.BytesType {
			return nil
		}
		return visitWireFields(val, func(inNum protowire.Number, _ protowire.Type, _ []byte) error {
			if inNum == 13 {
				found = true
			}
			return nil
		})
	})
	return found
}

func withoutInboundStats(raw []byte) []byte {
	raw = projectMessage(raw, 13, nil)
	return projectMessage(raw, 14, nil)
}

// projectMessage is used only on validated wire. An unchanged message retains
// its original slice. A changed one copies only the fields kept for decoding.
func projectMessage(raw []byte, field protowire.Number, project func([]byte) []byte) []byte {
	var result []byte
	start := 0
	for b := raw; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		size := n + protowire.ConsumeFieldValue(num, typ, b[n:])
		if num == field && (typ == protowire.BytesType || project == nil) {
			var value []byte
			if project != nil {
				value, _ = protowire.ConsumeBytes(b[n:])
				newValue := project(value)
				if len(value) == len(newValue) {
					b = b[size:]
					continue
				}
				value = newValue
			}
			at := len(raw) - len(b)
			result = append(result, raw[start:at]...)
			if project != nil {
				result = protowire.AppendTag(result, field, protowire.BytesType)
				result = protowire.AppendBytes(result, value)
			}
			start = at + size
		}
		b = b[size:]
	}
	if start == 0 {
		return raw
	}
	return append(result, raw[start:]...)
}

// ValidateRepeatedCount counts occurrences of fieldNum in a raw protobuf message
// without allocating, rejecting payloads that exceed limit.
func ValidateRepeatedCount(raw []byte, fieldNum protowire.Number, limit int) error {
	if limit <= 0 {
		return nil
	}
	var count int
	return countWireRepeated(raw, fieldNum, &count, limit)
}

// ValidatePackedInt64Count bounds a repeated int64 field in either packed or unpacked wire form.
func ValidatePackedInt64Count(raw []byte, fieldNum protowire.Number, limit int) error {
	if limit <= 0 {
		return nil
	}
	var count int
	return visitWireFields(raw, func(num protowire.Number, typ protowire.Type, val []byte) error {
		if num == fieldNum {
			return countWireInt64(typ, val, &count, limit)
		}
		return nil
	})
}

// A node serializer emits a single envelope object and singular containers
// once. Reject duplicate containers which could otherwise merge their lists
// after passing independent per-container checks.
var errDuplicateContainer = errors.New("nodepb: duplicate object or container")

func validateEnvelopeBounds(raw []byte, limits EnvelopeLimits, snapshotStats, singularStats *int) error {
	hasObject := false
	return visitWireFields(raw, func(num protowire.Number, typ protowire.Type, val []byte) error {
		if num < 10 || num > 34 || (num == 14 && typ != protowire.VarintType) || (num != 14 && typ != protowire.BytesType) {
			return nil
		}
		if hasObject {
			return errDuplicateContainer
		}
		hasObject = true
		return validateEnvelopeField(num, val, limits, snapshotStats, singularStats)
	})
}

func visitWireFields(raw []byte, visit func(protowire.Number, protowire.Type, []byte) error) error {
	for len(raw) > 0 {
		num, typ, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return protowire.ParseError(n)
		}
		raw = raw[n:]
		var value []byte
		var size int
		if typ == protowire.BytesType {
			value, size = protowire.ConsumeBytes(raw)
		} else {
			size = protowire.ConsumeFieldValue(num, typ, raw)
			if size >= 0 {
				value = raw[:size]
			}
		}
		if size < 0 {
			return protowire.ParseError(size)
		}
		if err := visit(num, typ, value); err != nil {
			return err
		}
		raw = raw[size:]
	}
	return nil
}

func addWireItems(count *int, n, limit int) error {
	*count += n
	if limit > 0 && *count > limit {
		return fmt.Errorf("%w (%d items)", ErrListTooLong, limit)
	}
	return nil
}

func countWireRepeated(raw []byte, field protowire.Number, count *int, limit int) error {
	return visitWireFields(raw, func(num protowire.Number, _ protowire.Type, _ []byte) error {
		if num == field {
			return addWireItems(count, 1, limit)
		}
		return nil
	})
}

func validateEnvelopeField(num protowire.Number, val []byte, limits EnvelopeLimits, snapshotStats, singularStats *int) error {
	switch num {
	case 10: // traffic_snapshot
		return validateTrafficSnapshotBounds(val, limits, snapshotStats)
	case 11: // inbounds
		return validateInboundListBounds(val, limits.MaxInbounds, limits.MaxSnapshotClients)
	case 12: // inbound_catalog
		return ValidateRepeatedCount(val, 1, limits.MaxInbounds)
	case 13: // inbound
		return countWireRepeated(val, 13, singularStats, limits.MaxSnapshotClients)
	case 16: // client_apply
		return ValidateRepeatedCount(val, 4, limits.MaxMapValues)
	case 20: // string_list
		return ValidateRepeatedCount(val, 1, limits.MaxMapValues)
	case 21: // string_list_map
		return validateStringListMapBounds(val, limits.MaxMapValues)
	case 22: // last_online_map
		return ValidateRepeatedCount(val, 1, limits.MaxMapValues)
	case 23: // client_ips_by_guid
		return validateClientIPsByGuidBounds(val, limits.MaxMapValues)
	case 24: // inbound_client_ips
		return ValidateRepeatedCount(val, 1, limits.MaxClientIPs)
	case 26: // descendants
		return ValidateRepeatedCount(val, 1, limits.MaxDescendants)
	case 27: // host_groups
		return validateHostGroupBounds(val, limits)
	case 28: // server_status
		return validateServerStatusResponseBounds(val, limits.MaxMapValues)
	default:
		return nil
	}
}

func validateTrafficSnapshotBounds(raw []byte, limits EnvelopeLimits, stats *int) error {
	var inboundTrafficCount, clientCount int
	var seen uint16
	b := raw
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		if typ != protowire.BytesType {
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			b = b[m:]
			continue
		}
		val, m := protowire.ConsumeBytes(b)
		if m < 0 {
			return protowire.ParseError(m)
		}
		b = b[m:]
		switch num {
		case 4, 9, 10, 11, 12:
			if seen&(1<<num) != 0 {
				return errDuplicateContainer
			}
			seen |= 1 << num
		}
		switch num {
		case 4: // structure
			if err := validateSnapshotStructureBounds(val, limits, stats); err != nil {
				return fmt.Errorf("structure: %w", err)
			}
		case 5: // inbound_traffic
			inboundTrafficCount++
			if limits.MaxInbounds > 0 && inboundTrafficCount > limits.MaxInbounds {
				return fmt.Errorf("inboundTraffic: %w (%d items)", ErrListTooLong, limits.MaxInbounds)
			}
		case 7: // clients
			clientCount++
			if limits.MaxSnapshotClients > 0 && clientCount > limits.MaxSnapshotClients {
				return fmt.Errorf("clients: %w (%d items)", ErrListTooLong, limits.MaxSnapshotClients)
			}
		case 9: // online_emails
			if err := ValidateRepeatedCount(val, 1, limits.MaxMapValues); err != nil {
				return fmt.Errorf("onlineEmails: %w", err)
			}
		case 10: // online_tree
			if err := validateStringListMapBounds(val, limits.MaxMapValues); err != nil {
				return fmt.Errorf("onlineTree: %w", err)
			}
		case 11: // active_inbound_tree
			if err := validateStringListMapBounds(val, limits.MaxMapValues); err != nil {
				return fmt.Errorf("activeInboundTree: %w", err)
			}
		case 12: // last_online_map
			if err := ValidateRepeatedCount(val, 1, limits.MaxMapValues); err != nil {
				return fmt.Errorf("lastOnlineMap: %w", err)
			}
		}
	}
	return nil
}

func validateSnapshotStructureBounds(raw []byte, limits EnvelopeLimits, stats *int) error {
	var inboundsCount, attachmentsCount, inboundRefsCount int
	b := raw
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		if typ != protowire.BytesType {
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			b = b[m:]
			continue
		}
		val, m := protowire.ConsumeBytes(b)
		if m < 0 {
			return protowire.ParseError(m)
		}
		b = b[m:]
		switch num {
		case 1: // inbounds
			inboundsCount++
			if limits.MaxInbounds > 0 && inboundsCount > limits.MaxInbounds {
				return fmt.Errorf("inbounds: %w (%d items)", ErrListTooLong, limits.MaxInbounds)
			}
			if err := countWireRepeated(val, 13, stats, limits.MaxSnapshotClients); err != nil {
				return fmt.Errorf("inbounds.clientStats: %w", err)
			}
		case 3: // attachments
			attachmentsCount++
			if limits.MaxSnapshotClients > 0 && attachmentsCount > limits.MaxSnapshotClients {
				return fmt.Errorf("attachments: %w (%d items)", ErrListTooLong, limits.MaxSnapshotClients)
			}
		case 5: // inbound_refs
			inboundRefsCount++
			if limits.MaxSnapshotInboundRefs > 0 && inboundRefsCount > limits.MaxSnapshotInboundRefs {
				return fmt.Errorf("inboundRefs: %w (%d items)", ErrListTooLong, limits.MaxSnapshotInboundRefs)
			}
		}
	}
	return nil
}

func validateInboundListBounds(raw []byte, maxInbounds, maxStats int) error {
	var count, stats int
	b := raw
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		if num == 1 && typ == protowire.BytesType {
			val, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			b = b[m:]
			count++
			if maxInbounds > 0 && count > maxInbounds {
				return fmt.Errorf("%w (%d items)", ErrListTooLong, maxInbounds)
			}
			if err := countWireRepeated(val, 13, &stats, maxStats); err != nil {
				return err
			}
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			return protowire.ParseError(m)
		}
		b = b[m:]
	}
	return nil
}

func validateStringListMapBounds(raw []byte, limit int) error {
	if limit <= 0 {
		return nil
	}
	var keys, values int
	b := raw
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		if num == 1 && typ == protowire.BytesType {
			entry, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			b = b[m:]
			keys++
			if keys > limit {
				return fmt.Errorf("%w (%d keys)", ErrListTooLong, limit)
			}
			if err := countMapEntryValues(entry, 2, 1, &values, limit); err != nil {
				return err
			}
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			return protowire.ParseError(m)
		}
		b = b[m:]
	}
	return nil
}

func countMapEntryValues(entry []byte, valField, elemField protowire.Number, total *int, limit int) error {
	b := entry
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		if num == valField && typ == protowire.BytesType {
			listBytes, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			b = b[m:]
			for len(listBytes) > 0 {
				ln, lt, lk := protowire.ConsumeTag(listBytes)
				if lk < 0 {
					return protowire.ParseError(lk)
				}
				listBytes = listBytes[lk:]
				lm := protowire.ConsumeFieldValue(ln, lt, listBytes)
				if lm < 0 {
					return protowire.ParseError(lm)
				}
				listBytes = listBytes[lm:]
				if ln == elemField {
					*total++
					if limit > 0 && *total > limit {
						return fmt.Errorf("%w (%d values)", ErrListTooLong, limit)
					}
				}
			}
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			return protowire.ParseError(m)
		}
		b = b[m:]
	}
	return nil
}

func validateClientIPsByGuidBounds(raw []byte, limit int) error {
	if limit <= 0 {
		return nil
	}
	var guidKeys, emailKeys, values int
	b := raw
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		if num == 1 && typ == protowire.BytesType {
			guidEntry, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			b = b[m:]
			guidKeys++
			if guidKeys > limit {
				return fmt.Errorf("%w (%d guids)", ErrListTooLong, limit)
			}
			if err := validateEmailClientIPsMapEntry(guidEntry, &emailKeys, &values, limit); err != nil {
				return err
			}
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			return protowire.ParseError(m)
		}
		b = b[m:]
	}
	return nil
}

func validateEmailClientIPsMapEntry(guidEntry []byte, emailKeys, values *int, limit int) error {
	b := guidEntry
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		if num == 2 && typ == protowire.BytesType {
			emailMapBytes, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			b = b[m:]
			for len(emailMapBytes) > 0 {
				en, et, ek := protowire.ConsumeTag(emailMapBytes)
				if ek < 0 {
					return protowire.ParseError(ek)
				}
				emailMapBytes = emailMapBytes[ek:]
				if en == 1 && et == protowire.BytesType {
					emailEntry, em := protowire.ConsumeBytes(emailMapBytes)
					if em < 0 {
						return protowire.ParseError(em)
					}
					emailMapBytes = emailMapBytes[em:]
					*emailKeys++
					if *emailKeys > limit {
						return fmt.Errorf("%w (%d emails)", ErrListTooLong, limit)
					}
					if err := countMapEntryValues(emailEntry, 2, 1, values, limit); err != nil {
						return err
					}
					continue
				}
				em := protowire.ConsumeFieldValue(en, et, emailMapBytes)
				if em < 0 {
					return protowire.ParseError(em)
				}
				emailMapBytes = emailMapBytes[em:]
			}
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			return protowire.ParseError(m)
		}
		b = b[m:]
	}
	return nil
}

func validateServerStatusResponseBounds(raw []byte, limit int) error {
	var hosts, values, metrics int
	return visitWireFields(raw, func(num protowire.Number, typ protowire.Type, value []byte) error {
		if typ != protowire.BytesType {
			return nil
		}
		switch num {
		case 1: // status
			return visitWireFields(value, func(field protowire.Number, typ protowire.Type, value []byte) error {
				switch {
				case field == 3 && typ == protowire.BytesType: // unavailable_metrics
					return addWireItems(&metrics, 1, limit)
				case field == 28 && typ == protowire.Fixed64Type: // loads
					return addWireItems(&metrics, 1, limit)
				case field == 28 && typ == protowire.BytesType:
					return addWireItems(&metrics, len(value)/8, limit)
				}
				return nil
			})
		case 2: // node_online
			return visitWireFields(value, func(field protowire.Number, typ protowire.Type, entry []byte) error {
				if field != 1 || typ != protowire.BytesType {
					return nil
				}
				if err := addWireItems(&hosts, 1, limit); err != nil {
					return err
				}
				return countOnlineHostValues(entry, &values, limit)
			})
		}
		return nil
	})
}

func validateHostGroupBounds(raw []byte, limits EnvelopeLimits) error {
	var groups, values int
	return visitWireFields(raw, func(num protowire.Number, typ protowire.Type, group []byte) error {
		if num != 1 || typ != protowire.BytesType {
			return nil
		}
		if err := addWireItems(&groups, 1, limits.MaxHostGroups); err != nil {
			return err
		}
		return visitWireFields(group, func(field protowire.Number, typ protowire.Type, val []byte) error {
			if field == 2 { // inbound_ids, possibly packed
				return countWireInt64(typ, val, &values, limits.MaxMapValues)
			}
			switch field {
			case 3, 9, 13, 17, 22, 30, 31:
				if typ == protowire.BytesType {
					return addWireItems(&values, 1, limits.MaxMapValues)
				}
			}
			return nil
		})
	})
}

func countWireInt64(typ protowire.Type, val []byte, count *int, limit int) error {
	switch typ {
	case protowire.VarintType:
		return addWireItems(count, 1, limit)
	case protowire.BytesType:
		for len(val) > 0 {
			_, n := protowire.ConsumeVarint(val)
			if n < 0 {
				return protowire.ParseError(n)
			}
			if err := addWireItems(count, 1, limit); err != nil {
				return err
			}
			val = val[n:]
		}
	}
	return nil
}

func countOnlineHostValues(hostEntry []byte, total *int, limit int) error {
	b := hostEntry
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		if num == 2 && typ == protowire.BytesType {
			hostBytes, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			b = b[m:]
			for len(hostBytes) > 0 {
				hn, ht, hk := protowire.ConsumeTag(hostBytes)
				if hk < 0 {
					return protowire.ParseError(hk)
				}
				hostBytes = hostBytes[hk:]
				hm := protowire.ConsumeFieldValue(hn, ht, hostBytes)
				if hm < 0 {
					return protowire.ParseError(hm)
				}
				hostBytes = hostBytes[hm:]
				if hn == 2 || hn == 4 {
					*total++
					if limit > 0 && *total > limit {
						return fmt.Errorf("%w (%d values)", ErrListTooLong, limit)
					}
				}
			}
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			return protowire.ParseError(m)
		}
		b = b[m:]
	}
	return nil
}

// ValidateClientRequestBounds counts nested devices, host rules and allowed
// IP collections shared by both ClientCreateRequest and ClientUpdateRequest.
func ValidateClientRequestBounds(raw []byte, limit int) error {
	var count int
	return visitWireFields(raw, func(num protowire.Number, typ protowire.Type, client []byte) error {
		if num != 1 || typ != protowire.BytesType {
			return nil
		}
		return visitWireFields(client, func(field protowire.Number, typ protowire.Type, val []byte) error {
			if typ != protowire.BytesType {
				return nil
			}
			switch field {
			case 8: // wireguard_devices
				return visitWireFields(val, func(num protowire.Number, typ protowire.Type, device []byte) error {
					if num != 1 || typ != protowire.BytesType {
						return nil
					}
					if err := addWireItems(&count, 1, limit); err != nil {
						return err
					}
					return countWireRepeated(device, 7, &count, limit)
				})
			case 12: // allowed_ips
				return countWireRepeated(val, 1, &count, limit)
			case 13: // client_host_rule_ids
				return visitWireFields(val, func(num protowire.Number, typ protowire.Type, ids []byte) error {
					if num == 1 {
						return countWireInt64(typ, ids, &count, limit)
					}
					return nil
				})
			case 14: // allowed_ips_by_inbound
				return visitWireFields(val, func(num protowire.Number, typ protowire.Type, entry []byte) error {
					if num != 1 || typ != protowire.BytesType {
						return nil
					}
					if err := addWireItems(&count, 1, limit); err != nil {
						return err
					}
					return countMapEntryValues(entry, 2, 1, &count, limit)
				})
			}
			return nil
		})
	})
}

// ValidateMoveRebindBounds counts recovery steps without reading the opaque
// stage payload. The limit applies across all occurrences of the proof.
func ValidateMoveRebindBounds(raw []byte, limit int) error {
	var steps int
	return visitWireFields(raw, func(num protowire.Number, typ protowire.Type, proof []byte) error {
		if num == 17 && typ == protowire.BytesType {
			return countWireRepeated(proof, 4, &steps, limit)
		}
		return nil
	})
}
