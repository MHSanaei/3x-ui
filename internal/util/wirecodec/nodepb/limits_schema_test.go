package nodepb

import (
	"errors"
	"slices"
	"strconv"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// Payloads come from the descriptors, so a field that moves away from the number
// or type limits.go scans for is no longer counted, and its row fails.
func TestEveryRepeatedFieldHasItsWireCap(t *testing.T) {
	type check func(raw []byte) error
	// Only the named cap is set (zero means no cap), so no other cap can reject the payload.
	envelope := func(limits EnvelopeLimits) check {
		return func(raw []byte) error {
			_, err := UnmarshalEnvelopeBounded(raw, limits)
			return err
		}
	}
	inbounds := envelope(EnvelopeLimits{MaxInbounds: 2})
	inboundRefs := envelope(EnvelopeLimits{MaxSnapshotInboundRefs: 2})
	snapshotClients := envelope(EnvelopeLimits{MaxSnapshotClients: 2})
	mapValues := envelope(EnvelopeLimits{MaxMapValues: 2})
	clientIPs := envelope(EnvelopeLimits{MaxClientIPs: 2})
	descendants := envelope(EnvelopeLimits{MaxDescendants: 2})
	hostGroups := envelope(EnvelopeLimits{MaxHostGroups: 2})
	client := func(raw []byte) error { return ValidateClientRequestBounds(raw, 2) }
	rebind := func(raw []byte) error { return ValidateMoveRebindBounds(raw, 2) }
	// Handlers count these by number with their own cap, which this package cannot run.
	var inHandler check

	capsOf := map[protoreflect.Name]map[string]check{
		"Envelope": {
			"traffic_snapshot.structure.inbounds":                 inbounds,
			"traffic_snapshot.structure.inbounds.client_stats":    snapshotClients,
			"traffic_snapshot.structure.attachments":              snapshotClients,
			"traffic_snapshot.structure.inbound_refs":             inboundRefs,
			"traffic_snapshot.inbound_traffic":                    inbounds,
			"traffic_snapshot.clients":                            snapshotClients,
			"traffic_snapshot.online_emails.values":               mapValues,
			"traffic_snapshot.online_tree.entries":                mapValues,
			"traffic_snapshot.online_tree.entries.values":         mapValues,
			"traffic_snapshot.active_inbound_tree.entries":        mapValues,
			"traffic_snapshot.active_inbound_tree.entries.values": mapValues,
			"traffic_snapshot.last_online_map.entries":            mapValues,
			"inbounds.items":                              inbounds,
			"inbounds.items.client_stats":                 snapshotClients,
			"inbound_catalog.items":                       inbounds,
			"inbound.client_stats":                        snapshotClients,
			"client_apply.node_results":                   mapValues,
			"string_list.values":                          mapValues,
			"string_list_map.entries":                     mapValues,
			"string_list_map.entries.values":              mapValues,
			"last_online_map.entries":                     mapValues,
			"client_ips_by_guid.by_guid":                  mapValues,
			"client_ips_by_guid.by_guid.by_email":         mapValues,
			"client_ips_by_guid.by_guid.by_email.entries": mapValues,
			"inbound_client_ips.items":                    clientIPs,
			"descendants.items":                           descendants,
			"host_groups.items":                           hostGroups,
			"host_groups.items.inbound_ids":               mapValues,
			"host_groups.items.hosts":                     mapValues,
			"host_groups.items.tags":                      mapValues,
			"host_groups.items.snis":                      mapValues,
			"host_groups.items.alpn":                      mapValues,
			"host_groups.items.pinned_peer_cert_sha256":   mapValues,
			"host_groups.items.exclude_from_sub_types":    mapValues,
			"host_groups.items.node_guids":                mapValues,
			"server_status.status.unavailable_metrics":    mapValues,
			"server_status.status.loads":                  mapValues,
			"server_status.node_online.hosts":             mapValues,
			"server_status.node_online.hosts.emails":      mapValues,
			"server_status.node_online.hosts.active":      mapValues,
		},
		"ClientCreateRequest": {
			"client.wireguard_devices.items":               client,
			"client.wireguard_devices.items.allowed_ips":   client,
			"client.allowed_ips.values":                    client,
			"client.client_host_rule_ids.values":           client,
			"client.allowed_ips_by_inbound.entries":        client,
			"client.allowed_ips_by_inbound.entries.values": client,
			"inbound_ids": inHandler,
		},
		"ClientUpdateRequest": {
			"client.wireguard_devices.items":               client,
			"client.wireguard_devices.items.allowed_ips":   client,
			"client.allowed_ips.values":                    client,
			"client.client_host_rule_ids.values":           client,
			"client.allowed_ips_by_inbound.entries":        client,
			"client.allowed_ips_by_inbound.entries.values": client,
		},
		"InboundMovePeerRequest":      {"rebind.required": rebind},
		"ClientDetachRequest":         {"inbound_ids": inHandler},
		"BulkResetTrafficRequest":     {"emails": inHandler},
		"GuardedRemarkRequest":        {"delete_fence_emails": inHandler},
		"PushClientTrafficsRequest":   {"traffics": inHandler},
		"DropDepletedSessionsRequest": {"emails": inHandler},
		"DepletionEmailsRequest":      {"emails": inHandler},
		"InboundClientIpsList":        {"items": inHandler},
	}
	roots := decodedMessages(t)
	for name := range capsOf {
		if !slices.ContainsFunc(roots, func(root protoreflect.Message) bool { return root.Descriptor().Name() == name }) {
			t.Errorf("%s is not decoded on its own any more", name)
		}
	}
	for _, message := range roots {
		t.Run(string(message.Descriptor().Name()), func(t *testing.T) {
			caps := capsOf[message.Descriptor().Name()]
			found := map[string]bool{}
			walkRepeated(message.Descriptor(), nil, func(path []protoreflect.FieldDescriptor) {
				name, field := pathName(path), path[len(path)-1]
				found[name] = true
				bounded, listed := caps[name]
				if !listed {
					t.Errorf("%s (%s, field %d) is a new repeated field: count it before Unmarshal, then list its cap here",
						name, field.FullName(), field.Number())
				}
				if bounded == nil {
					return
				}
				if err := bounded(payload(t, message, path, 1)); err != nil {
					t.Errorf("%s: one item under a cap of 2 is rejected: %v", name, err)
				}
				if err := bounded(payload(t, message, path, 3)); !errors.Is(err, ErrListTooLong) {
					t.Errorf("%s (repeated %s %s, field %d): 3 items over a cap of 2 return %v, want ErrListTooLong",
						name, field.Kind(), field.FullName(), field.Number(), err)
				}
			})
			for name := range caps {
				if !found[name] {
					t.Errorf("%s is not a repeated field of the schema any more, but it is still counted", name)
				}
			}
		})
	}
}

func TestEveryEnvelopeContainerIsRejectedTwice(t *testing.T) {
	envelope := (&Envelope{}).ProtoReflect()
	members := envelope.Descriptor().Oneofs().ByName("obj").Fields()
	for i := range members.Len() {
		member := members.Get(i)
		t.Run(string(member.Name()), func(t *testing.T) {
			once := marshalWith(t, envelope, member)
			if _, err := UnmarshalEnvelopeBounded(once, DefaultEnvelopeLimits); err != nil {
				t.Fatalf("field %d once: %v", member.Number(), err)
			}
			if _, err := UnmarshalEnvelopeBounded(slices.Concat(once, once), DefaultEnvelopeLimits); !errors.Is(err, errDuplicateContainer) {
				t.Fatalf("field %d twice: %v, want errDuplicateContainer", member.Number(), err)
			}
		})
	}

	snapshot := (&NodeTrafficSnapshotV1{}).ProtoReflect()
	fields := snapshot.Descriptor().Fields()
	for i := range fields.Len() {
		field := fields.Get(i)
		if field.Message() == nil || field.IsList() {
			continue
		}
		t.Run("traffic_snapshot."+string(field.Name()), func(t *testing.T) {
			once := marshalWith(t, snapshot, field)
			raw := protowire.AppendTag(nil, members.ByName("traffic_snapshot").Number(), protowire.BytesType)
			raw = protowire.AppendBytes(raw, slices.Concat(once, once))
			if _, err := UnmarshalEnvelopeBounded(raw, DefaultEnvelopeLimits); !errors.Is(err, errDuplicateContainer) {
				t.Fatalf("field %d twice: %v, want errDuplicateContainer", field.Number(), err)
			}
		})
	}
}

// A renumbered Inbound field must not end up on the numbers projectMessage drops.
func TestProjectionDropsOnlyClientStats(t *testing.T) {
	inbound := &Inbound{}
	fillMessage(t, inbound.ProtoReflect())
	want := proto.CloneOf(inbound)
	want.ClientStats, want.ClientStatsPresent = nil, false

	for name, tc := range map[string]struct {
		env *Envelope
		got func(*Envelope) *Inbound
	}{
		"singular": {
			&Envelope{Obj: &Envelope_Inbound{Inbound: inbound}},
			func(env *Envelope) *Inbound { return env.GetInbound() },
		},
		"snapshot": {
			&Envelope{Obj: &Envelope_TrafficSnapshot{TrafficSnapshot: &NodeTrafficSnapshotV1{
				Structure: &NodeSnapshotStructure{Inbounds: []*Inbound{inbound}},
			}}},
			func(env *Envelope) *Inbound { return env.GetTrafficSnapshot().GetStructure().GetInbounds()[0] },
		},
	} {
		t.Run(name, func(t *testing.T) {
			raw, err := proto.Marshal(tc.env)
			if err != nil {
				t.Fatal(err)
			}
			env, err := UnmarshalEnvelopeBounded(raw, DefaultEnvelopeLimits)
			if err != nil {
				t.Fatal(err)
			}
			if got := tc.got(env); !proto.Equal(got, want) {
				t.Fatalf("projected inbound:\n got %v\nwant %v", got, want)
			}
		})
	}
}

// Every message no other message holds, so the reply envelope and all request bodies.
func decodedMessages(t *testing.T) []protoreflect.Message {
	t.Helper()
	messages := File_node_wire_proto.Messages()
	held := map[protoreflect.FullName]bool{}
	for i := range messages.Len() {
		for j := range messages.Get(i).Fields().Len() {
			if item := itemMessage(messages.Get(i).Fields().Get(j)); item != nil {
				held[item.FullName()] = true
			}
		}
	}
	// A request body too, although Envelope holds it.
	decoded := []protoreflect.Message{(&InboundClientIpsList{}).ProtoReflect()}
	for i := range messages.Len() {
		if held[messages.Get(i).FullName()] {
			continue
		}
		message, err := protoregistry.GlobalTypes.FindMessageByName(messages.Get(i).FullName())
		if err != nil {
			t.Fatal(err)
		}
		decoded = append(decoded, message.New())
	}
	return decoded
}

func walkRepeated(message protoreflect.MessageDescriptor, path []protoreflect.FieldDescriptor, visit func([]protoreflect.FieldDescriptor)) {
	for i := range message.Fields().Len() {
		field := message.Fields().Get(i)
		at := append(slices.Clone(path), field)
		if isRepeated(field) {
			visit(at)
		}
		if next := itemMessage(field); next != nil {
			walkRepeated(next, at, visit)
		}
	}
}

func isRepeated(field protoreflect.FieldDescriptor) bool { return field.IsList() || field.IsMap() }

func itemMessage(field protoreflect.FieldDescriptor) protoreflect.MessageDescriptor {
	if field.IsMap() {
		return field.MapValue().Message()
	}
	return field.Message()
}

func pathName(path []protoreflect.FieldDescriptor) string {
	name := string(path[0].Name())
	for _, field := range path[1:] {
		name += "." + string(field.Name())
	}
	return name
}

func payload(t *testing.T, root protoreflect.Message, path []protoreflect.FieldDescriptor, items int) []byte {
	t.Helper()
	message := root.New()
	addItems(message, path, items)
	raw, err := proto.Marshal(message.Interface())
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// Items of the last field are spread over two of its nearest repeated parents,
// because the caps apply to the total and not to each list.
func addItems(message protoreflect.Message, path []protoreflect.FieldDescriptor, items int) {
	field, rest := path[0], path[1:]
	switch {
	case len(rest) == 0:
		for i := range items {
			addItem(message, field, i)
		}
	case !isRepeated(field):
		addItems(message.Mutable(field).Message(), rest, items)
	case items > 1 && !slices.ContainsFunc(rest[:len(rest)-1], isRepeated):
		addItems(addItem(message, field, 0).Message(), rest, items-1)
		addItems(addItem(message, field, 1).Message(), rest, 1)
	default:
		addItems(addItem(message, field, 0).Message(), rest, items)
	}
}

func addItem(message protoreflect.Message, field protoreflect.FieldDescriptor, i int) protoreflect.Value {
	if field.IsList() {
		list := message.Mutable(field).List()
		item := list.NewElement()
		list.Append(item)
		return item
	}
	key := protoreflect.ValueOfString(strconv.Itoa(i))
	if field.MapKey().Kind() == protoreflect.Int64Kind {
		key = protoreflect.ValueOfInt64(int64(i))
	}
	entries := message.Mutable(field).Map()
	item := entries.NewValue()
	entries.Set(key.MapKey(), item)
	return item
}

func marshalWith(t *testing.T, root protoreflect.Message, field protoreflect.FieldDescriptor) []byte {
	t.Helper()
	message := root.New()
	message.Set(field, message.NewField(field))
	raw, err := proto.Marshal(message.Interface())
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func fillMessage(t *testing.T, message protoreflect.Message) {
	t.Helper()
	fields := message.Descriptor().Fields()
	for i := range fields.Len() {
		field := fields.Get(i)
		switch {
		case field.IsList():
			addItem(message, field, 0)
		case field.Message() != nil:
			fillMessage(t, message.Mutable(field).Message())
		case field.Kind() == protoreflect.StringKind:
			message.Set(field, protoreflect.ValueOfString(string(field.Name())))
		case field.Kind() == protoreflect.BoolKind:
			message.Set(field, protoreflect.ValueOfBool(true))
		case field.Kind() == protoreflect.Int32Kind:
			message.Set(field, protoreflect.ValueOfInt32(int32(field.Number())))
		case field.Kind() == protoreflect.Int64Kind:
			message.Set(field, protoreflect.ValueOfInt64(int64(field.Number())))
		default:
			t.Fatalf("fillMessage has no value for %s (%s)", field.FullName(), field.Kind())
		}
	}
}
