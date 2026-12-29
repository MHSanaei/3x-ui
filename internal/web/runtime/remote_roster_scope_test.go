package runtime

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
)

func TestUpdateInboundCarriesTheRosterScope(t *testing.T) {
	for _, protobuf := range []bool{false, true} {
		t.Run("protobuf="+strconv.FormatBool(protobuf), func(t *testing.T) {
			var body []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/inbounds/update/") || strings.HasSuffix(r.URL.Path, "/inbounds/add") {
					body, _ = io.ReadAll(r.Body)
				}
				w.Header().Set("Content-Type", "application/json")
				if protobuf {
					w.Header().Set(wirecodec.CapsHeader, wirecodec.CapProtobuf)
				}
				if strings.HasSuffix(r.URL.Path, "/inbounds/catalog") || strings.HasSuffix(r.URL.Path, "/inbounds/list") {
					_, _ = w.Write([]byte(`{"success":true,"obj":[{"id":5,"tag":"in-443"}]}`))
					return
				}
				_, _ = w.Write([]byte(`{"success":true}`))
			}))
			defer srv.Close()
			u, _ := url.Parse(srv.URL)
			port, _ := strconv.Atoi(u.Port())
			remote := NewRemote(&model.Node{
				Id: 1, Scheme: "http", Address: u.Hostname(), Port: port, BasePath: "/", ApiToken: "tok",
				AllowPrivateAddress: true, TlsVerifyMode: "verify",
			}, nil)
			if protobuf {
				remote.recordCaps(http.Header{wirecodec.CapsHeader: []string{wirecodec.CapProtobuf}})
			}
			ib := &model.Inbound{Tag: "in-443", Protocol: model.VLESS, Port: 443, Settings: `{"clients":[]}`}
			base, err := NewInboundBase(ib, 1, nil)
			if err != nil {
				t.Fatal(err)
			}
			ib.Remark, ib.Settings = "edited", `{"clients":[{"email":"new@x"}]}`
			plain := InboundWireFingerprint(ib, 1)
			ib.NodeBase, ib.RosterScoped, ib.RemovedClients = base, true, []string{"a@x", "b@x"}
			ib.JoinedClients = []string{"new@x"}
			ib.RemovedStamps, ib.RemovedAt = []int64{1750000000123, 0}, []int64{time.Now().Add(-time.Hour).UnixMilli(), 0}
			if got := InboundWireFingerprint(ib, 1); got != plain {
				t.Fatal("the scope of the push changed the wire fingerprint")
			}

			if err := remote.UpdateInbound(context.Background(), ib, ib); err != nil {
				t.Fatalf("UpdateInbound: %v", err)
			}

			decode := func() (got model.Inbound) {
				t.Helper()
				if protobuf {
					var req nodepb.InboundConfigPushRequest
					if err := proto.Unmarshal(body, &req); err != nil {
						t.Fatalf("decode protobuf push: %v", err)
					}
					InboundConfigPushFromProto(&req, &got)
				} else {
					form, err := url.ParseQuery(string(body))
					if err != nil {
						t.Fatalf("decode form push: %v", err)
					}
					got.RosterScoped = form.Get("rosterScoped") == "true"
					got.RemovedClients = form["removedClients"]
					got.RemovedStamps, got.RemovedAgo = integers(t, form["removedStamps"]), integers(t, form["removedAgo"])
					got.NamesChanges = form.Get("namesChanges") == "true"
					got.ChangedFields, got.ChangedClients, got.JoinedClients = form["changedFields"], form["changedClients"], form["joinedClients"]
				}
				return got
			}
			got := decode()
			if !got.RosterScoped || !reflect.DeepEqual(got.RemovedClients, []string{"a@x", "b@x"}) {
				t.Fatalf("pushed scope = %v %q", got.RosterScoped, got.RemovedClients)
			}
			if !reflect.DeepEqual(got.RemovedStamps, []int64{1750000000123, 0}) || len(got.RemovedAgo) != 2 ||
				got.RemovedAgo[0] < time.Hour.Milliseconds() || got.RemovedAgo[0] > 2*time.Hour.Milliseconds() || got.RemovedAgo[1] < 1750000000123 {
				t.Fatalf("removed clients were made at %d and removed %d ms ago", got.RemovedStamps, got.RemovedAgo)
			}
			if !got.NamesChanges || !reflect.DeepEqual(got.ChangedFields, []string{InboundPartRemark}) || !reflect.DeepEqual(got.ChangedClients, []string{"new@x"}) {
				t.Fatalf("named changes = %v %q %q", got.NamesChanges, got.ChangedFields, got.ChangedClients)
			}
			if !reflect.DeepEqual(got.JoinedClients, []string{"new@x"}) {
				t.Fatalf("joined clients = %q", got.JoinedClients)
			}
			if err := remote.AddInbound(context.Background(), ib); err != nil {
				t.Fatalf("AddInbound: %v", err)
			}
			if got := decode(); !reflect.DeepEqual(got.JoinedClients, []string{"new@x"}) {
				t.Fatalf("joined clients of a new inbound = %q", got.JoinedClients)
			}
		})
	}
}

// A node can hold a client this panel has too under another time, set by another panel or by its own clock.
func TestATimeTheNodeReportsIsNoChangeOfThisPanel(t *testing.T) {
	ib := &model.Inbound{Tag: "in-443", Protocol: model.VLESS, Port: 443, RosterScoped: true, Settings: `{"clients":[{"email":"a@x","updated_at":1000}]}`}
	base, err := NewInboundBase(ib, 1, []model.Client{{Email: "a@x", UpdatedAt: 9000}})
	if err != nil {
		t.Fatal(err)
	}
	ib.NodeBase = base
	if _, clients, named := InboundChanges(ib, 1); !named || len(clients) != 0 {
		t.Errorf("changed clients = %q, named = %v, want none", clients, named)
	}
	ib.Settings = `{"clients":[{"email":"a@x","updated_at":1001}]}`
	if _, clients, _ := InboundChanges(ib, 1); !reflect.DeepEqual(clients, []string{"a@x"}) {
		t.Errorf("changed clients = %q after an edit that was undone, want a@x", clients)
	}
}

func integers(t *testing.T, values []string) []int64 {
	t.Helper()
	out := make([]int64, len(values))
	for i, value := range values {
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		out[i] = n
	}
	return out
}
