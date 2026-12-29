package runtime

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
)

// A build from before ExcludeFromSub and DisableFlow reports an inbound without them, which reads as off.
func TestSnapshotTellsABuildWithoutTheFlags(t *testing.T) {
	for _, tc := range []struct {
		release, caps string
		lacks         bool
	}{
		{"v3.9.0", wirecodec.CapZstd, true},
		{"v3.11.0", wirecodec.CapZstd + "," + wirecodec.CapAmneziaWGKernel, true},
		{"v3.12.0", wirecodec.CapZstd + "," + wirecodec.CapTrafficSnapshot, false},
	} {
		t.Run(tc.release, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(wirecodec.CapsHeader, tc.caps)
				if !strings.HasSuffix(r.URL.Path, "/inbounds/list") {
					http.NotFound(w, r)
					return
				}
				fmt.Fprint(w, `{"success":true,"obj":[{"id":1,"tag":"in-1","settings":"{}"}]}`)
			}))
			defer srv.Close()
			snap, err := NewRemote(nodeForPlainServer(t, srv, "verify", "token"), nil).FetchTrafficSnapshot(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if len(snap.Inbounds) != 1 || snap.Inbounds[0].LacksFlags != tc.lacks {
				t.Fatalf("report %+v, want one inbound with LacksFlags %v", snap.Inbounds, tc.lacks)
			}
		})
	}
}
