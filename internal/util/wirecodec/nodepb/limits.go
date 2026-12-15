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
	MaxInbounds        int
	MaxSnapshotClients int
	MaxMapValues       int
	MaxClientIPs       int
	MaxDescendants     int
	MaxHostGroups      int
}

// DefaultEnvelopeLimits matches the existing JSON decode caps in internal/web/runtime.
var DefaultEnvelopeLimits = EnvelopeLimits{
	MaxInbounds:        65536,
	MaxSnapshotClients: 1 << 20,
	MaxMapValues:       1 << 20,
	MaxClientIPs:       1 << 20,
	MaxDescendants:     1024,
	MaxHostGroups:      65536,
}

// UnmarshalEnvelopeBounded validates wire-level item caps before allocating an Envelope.
func UnmarshalEnvelopeBounded(raw []byte, limits EnvelopeLimits) (*Envelope, error) {
	if err := ValidateEnvelopeBounds(raw, limits); err != nil {
		return nil, err
	}
	var env Envelope
	if err := proto.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	return &env, nil
}

// ValidateRepeatedCount counts occurrences of fieldNum in a raw protobuf message
// without allocating, rejecting payloads that exceed limit.
func ValidateRepeatedCount(raw []byte, fieldNum protowire.Number, limit int) error {
	if limit <= 0 {
		return nil
	}
	count := 0
	b := raw
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		if num == fieldNum {
			if typ == protowire.BytesType {
				val, m := protowire.ConsumeBytes(b)
				if m < 0 {
					return protowire.ParseError(m)
				}
				// Packed repeated scalars would be inside BytesType; count per element if packed varint.
				b = b[m:]
				count++
				_ = val
			} else {
				m := protowire.ConsumeFieldValue(num, typ, b)
				if m < 0 {
					return protowire.ParseError(m)
				}
				b = b[m:]
				count++
			}
			if count > limit {
				return fmt.Errorf("%w (%d items)", ErrListTooLong, limit)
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

// ValidatePackedInt64Count bounds a repeated int64 field in either packed or unpacked wire form.
func ValidatePackedInt64Count(raw []byte, fieldNum protowire.Number, limit int) error {
	if limit <= 0 {
		return nil
	}
	count := 0
	b := raw
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		if num == fieldNum {
			switch typ {
			case protowire.BytesType:
				packed, m := protowire.ConsumeBytes(b)
				if m < 0 {
					return protowire.ParseError(m)
				}
				b = b[m:]
				for len(packed) > 0 {
					_, k := protowire.ConsumeVarint(packed)
					if k < 0 {
						return protowire.ParseError(k)
					}
					packed = packed[k:]
					count++
					if count > limit {
						return fmt.Errorf("%w (%d items)", ErrListTooLong, limit)
					}
				}
			case protowire.VarintType:
				_, m := protowire.ConsumeVarint(b)
				if m < 0 {
					return protowire.ParseError(m)
				}
				b = b[m:]
				count++
				if count > limit {
					return fmt.Errorf("%w (%d items)", ErrListTooLong, limit)
				}
			default:
				m := protowire.ConsumeFieldValue(num, typ, b)
				if m < 0 {
					return protowire.ParseError(m)
				}
				b = b[m:]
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

// ValidateEnvelopeBounds walks Envelope wire bytes to reject oversized nested
// repeated/map payloads before proto.Unmarshal allocates them.
func ValidateEnvelopeBounds(raw []byte, limits EnvelopeLimits) error {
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
		if err := validateEnvelopeField(num, val, limits); err != nil {
			return err
		}
	}
	return nil
}

func validateEnvelopeField(num protowire.Number, val []byte, limits EnvelopeLimits) error {
	switch num {
	case 10: // traffic_snapshot
		return validateTrafficSnapshotBounds(val, limits)
	case 11: // inbounds
		return validateInboundListBounds(val, limits.MaxInbounds, limits.MaxSnapshotClients)
	case 12: // inbound_catalog
		return ValidateRepeatedCount(val, 1, limits.MaxInbounds)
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
		return ValidateRepeatedCount(val, 1, limits.MaxHostGroups)
	case 28: // server_status
		return validateServerStatusResponseBounds(val, limits.MaxMapValues)
	default:
		return nil
	}
}

func validateTrafficSnapshotBounds(raw []byte, limits EnvelopeLimits) error {
	var inboundTrafficCount, clientCount int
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
		case 4: // structure
			if err := validateSnapshotStructureBounds(val, limits); err != nil {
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

func validateSnapshotStructureBounds(raw []byte, limits EnvelopeLimits) error {
	var inboundsCount, attachmentsCount int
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
			if err := ValidateRepeatedCount(val, 13, limits.MaxSnapshotClients); err != nil {
				return fmt.Errorf("inbounds.clientStats: %w", err)
			}
		case 3: // attachments
			attachmentsCount++
			if limits.MaxSnapshotClients > 0 && attachmentsCount > limits.MaxSnapshotClients {
				return fmt.Errorf("attachments: %w (%d items)", ErrListTooLong, limits.MaxSnapshotClients)
			}
		}
	}
	return nil
}

func validateInboundListBounds(raw []byte, maxInbounds, maxStats int) error {
	count := 0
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
			if err := ValidateRepeatedCount(val, 13, maxStats); err != nil {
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
					if *total > limit {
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
	if limit <= 0 {
		return nil
	}
	b := raw
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		if num == 2 && typ == protowire.BytesType {
			reportBytes, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			b = b[m:]
			var hosts, values int
			for len(reportBytes) > 0 {
				rn, rt, rk := protowire.ConsumeTag(reportBytes)
				if rk < 0 {
					return protowire.ParseError(rk)
				}
				reportBytes = reportBytes[rk:]
				if rn == 1 && rt == protowire.BytesType {
					hostEntry, rm := protowire.ConsumeBytes(reportBytes)
					if rm < 0 {
						return protowire.ParseError(rm)
					}
					reportBytes = reportBytes[rm:]
					hosts++
					if hosts > limit {
						return fmt.Errorf("%w (%d hosts)", ErrListTooLong, limit)
					}
					if err := countOnlineHostValues(hostEntry, &values, limit); err != nil {
						return err
					}
					continue
				}
				rm := protowire.ConsumeFieldValue(rn, rt, reportBytes)
				if rm < 0 {
					return protowire.ParseError(rm)
				}
				reportBytes = reportBytes[rm:]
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
					if *total > limit {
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
