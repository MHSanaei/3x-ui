package service

import (
	"slices"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// The panel selects the tag of an inbound it adds to a node and drops that of one it moves away. An edit of the
// node that was begun before must not undo either.
func TestNodeEditKeepsWhatThePanelSelectedSince(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		current, known, sent, want []string
	}{
		{"selected since", []string{"a", "new"}, []string{"a"}, []string{"a"}, []string{"a", "new"}},
		{"dropped since", []string{"a"}, []string{"a", "gone"}, []string{"a", "gone"}, []string{"a"}},
		{"the edit selects and deselects", []string{"a", "b", "new"}, []string{"a", "b"}, []string{"b", "c"}, []string{"b", "new", "c"}},
		{"nothing was selected before", []string{"new"}, []string{}, []string{}, []string{"new"}},
		{"both selected it", []string{"a", "new"}, []string{"a"}, []string{"new", "a"}, []string{"a", "new"}},
		{"a caller that does not say", []string{"a", "new"}, nil, []string{"a"}, []string{"a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := initTrafficTestDB(t)
			seedNodeRow(t, db, &model.Node{
				Id: 1, Name: "n1", Scheme: "https", Address: "127.0.0.1", Port: 2096, BasePath: "/", ApiToken: "tok", Enable: true,
				TlsVerifyMode: "verify", InboundSyncMode: "selected", InboundTags: tc.current, InboundsAdoptedAt: 5,
			})
			if err := (&NodeService{}).UpdateFromRequest(1, &NodeMutationRequest{
				Name: "renamed", Scheme: "https", Address: "127.0.0.1", Port: 2096, TlsVerifyMode: "verify",
				InboundSyncMode: "selected", InboundTags: tc.sent, KnownInboundTags: tc.known,
			}); err != nil {
				t.Fatal(err)
			}
			var got model.Node
			if err := database.GetDB().Take(&got, 1).Error; err != nil {
				t.Fatal(err)
			}
			if got.Name != "renamed" || !slices.Equal(got.InboundTags, tc.want) {
				t.Errorf("%s has %q selected, want %q", got.Name, got.InboundTags, tc.want)
			}
			// The first sync adopts what is newly selected, and only then.
			grew := slices.ContainsFunc(tc.want, func(tag string) bool { return !slices.Contains(tc.current, tag) })
			if (got.InboundsAdoptedAt == 0) != grew {
				t.Errorf("inbounds adopted at %d with a selection that grew: %t", got.InboundsAdoptedAt, grew)
			}
		})
	}
}
