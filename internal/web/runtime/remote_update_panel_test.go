package runtime

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
)

// An absent dev lets the node follow its own channel, so false must reach it as an explicit value.
func TestRemoteUpdatePanelSendsTheChosenChannel(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name string
		dev  *bool
		form string
	}{
		{"as configured on the node", nil, ""},
		{"stable", &no, "dev=false"},
		{"dev", &yes, "dev=true"},
	} {
		for _, protobuf := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: " form", true: " protobuf"}[protobuf], func(t *testing.T) {
				var body []byte
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, _ = io.ReadAll(r.Body)
					_, _ = w.Write([]byte(`{"success":true}`))
				}))
				defer srv.Close()
				remote := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
				if protobuf {
					remote.recordCaps(http.Header{wirecodec.CapsHeader: {wirecodec.CapProtobuf}})
				}
				if err := remote.UpdatePanel(t.Context(), tc.dev); err != nil {
					t.Fatal(err)
				}
				if !protobuf {
					if string(body) != tc.form {
						t.Fatalf("form = %q, want %q", body, tc.form)
					}
					return
				}
				var got nodepb.UpdatePanelRequest
				if err := proto.Unmarshal(body, &got); err != nil {
					t.Fatal(err)
				}
				if (got.Dev == nil) != (tc.dev == nil) || got.GetDev() != (tc.dev != nil && *tc.dev) {
					t.Fatalf("protobuf dev = %v, want %v", got.Dev, tc.dev)
				}
			})
		}
	}
}
