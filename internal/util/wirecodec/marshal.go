package wirecodec

import (
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// MarshalProtobuf encodes msg as proto.Marshal does, but takes text that is not valid UTF-8 as encoding/json
// takes it: with a replacement sign for each bad byte.
func MarshalProtobuf(msg proto.Message) ([]byte, error) {
	wire, err := proto.Marshal(msg)
	if err == nil {
		return wire, nil
	}
	repaired := proto.Clone(msg)
	repairText(repaired.ProtoReflect())
	return proto.Marshal(repaired)
}

func validText(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return string([]rune(s))
}

func repairText(msg protoreflect.Message) {
	msg.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		switch {
		case field.IsMap():
			repairMap(field, value.Map())
		case field.IsList():
			for i, list := 0, value.List(); i < list.Len(); i++ {
				if repaired, changed := repairValue(field, list.Get(i)); changed {
					list.Set(i, repaired)
				}
			}
		default:
			if repaired, changed := repairValue(field, value); changed {
				msg.Set(field, repaired)
			}
		}
		return true
	})
}

func repairMap(field protoreflect.FieldDescriptor, entries protoreflect.Map) {
	type change struct {
		from, to protoreflect.MapKey
		value    protoreflect.Value
	}
	var changes []change
	entries.Range(func(key protoreflect.MapKey, value protoreflect.Value) bool {
		repaired, changed := repairValue(field.MapValue(), value)
		to := key
		if field.MapKey().Kind() == protoreflect.StringKind && !utf8.ValidString(key.String()) {
			to, changed = protoreflect.ValueOfString(validText(key.String())).MapKey(), true
		}
		if changed {
			changes = append(changes, change{key, to, repaired})
		}
		return true
	})
	for _, c := range changes {
		entries.Clear(c.from)
		entries.Set(c.to, c.value)
	}
}

// repairValue repairs a message in place; only a string has to be stored again.
func repairValue(field protoreflect.FieldDescriptor, value protoreflect.Value) (protoreflect.Value, bool) {
	switch field.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind:
		repairText(value.Message())
	case protoreflect.StringKind:
		if text := value.String(); !utf8.ValidString(text) {
			return protoreflect.ValueOfString(validText(text)), true
		}
	}
	return value, false
}
