package wirecodec_test

import (
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
)

// The text of a node answer sits in lists, in map keys and values, and in messages below them.
func TestMarshalProtobufRepairsTextAtEveryDepth(t *testing.T) {
	const broken, clean = "a\xff\xfeb", "a\ufffd\ufffdb"
	message := func(text string) *nodepb.Envelope {
		return &nodepb.Envelope{Success: true, Msg: text, Obj: &nodepb.Envelope_ClientIpsByGuid{ClientIpsByGuid: &nodepb.ClientIpsByGuidMap{
			ByGuid: map[string]*nodepb.EmailClientIpsMap{
				text: {ByEmail: map[string]*nodepb.ClientIpEntryList{
					text:   {Entries: []*nodepb.ClientIpEntry{{Ip: text, Timestamp: 7}, {Ip: "10.0.0.1"}}},
					"same": {Entries: []*nodepb.ClientIpEntry{{Ip: "10.0.0.2"}}},
				}},
			},
		}}}
	}
	sent := message(broken)
	wire, err := wirecodec.MarshalProtobuf(sent)
	if err != nil {
		t.Fatal(err)
	}
	var got nodepb.Envelope
	if err := proto.Unmarshal(wire, &got); err != nil {
		t.Fatal(err)
	}
	if want := message(clean); !proto.Equal(&got, want) {
		t.Fatalf("got %v, want %v", &got, want)
	}
	if sent.Msg != broken {
		t.Fatalf("the caller's message was changed to %q", sent.Msg)
	}

	list := &nodepb.StringListMap{Entries: map[string]*nodepb.StringList{"guid": {Values: []string{"ok", broken}}}}
	if wire, err = wirecodec.MarshalProtobuf(list); err != nil {
		t.Fatal(err)
	}
	var lists nodepb.StringListMap
	if err := proto.Unmarshal(wire, &lists); err != nil {
		t.Fatal(err)
	}
	if values := lists.Entries["guid"].GetValues(); len(values) != 2 || values[0] != "ok" || values[1] != clean {
		t.Fatalf("list = %q, want the second one repaired", values)
	}
}
