package runtime

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
)

// The node has inbounds and host rules of its own under these ids: it gave a WireGuard peer the address the
// client has on another inbound, and closed the subscription of a client bound to a host it does not have.
func TestIdsOfThisPanelStayHere(t *testing.T) {
	client := model.Client{
		Email: "a@x", Enable: true, Comment: "kept", AllowedIPs: []string{"10.0.0.2/32"},
		ClientHostRuleIds: []int{7}, AllowedIPsByInbound: map[int][]string{1: {"10.9.0.2/32"}},
	}
	settings, err := json.Marshal(map[string]any{"clients": []model.Client{client}, "decryption": "none"})
	if err != nil {
		t.Fatal(err)
	}
	sent := &model.Inbound{Tag: "in-443", Protocol: model.VLESS, Port: 443, Settings: string(settings)}
	for _, protobuf := range []bool{false, true} {
		var body []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if protobuf {
				w.Header().Set(wirecodec.CapsHeader, wirecodec.CapProtobuf)
			}
			if strings.HasSuffix(r.URL.Path, "/inbounds/catalog") || strings.HasSuffix(r.URL.Path, "/inbounds/list") {
				_, _ = w.Write([]byte(`{"success":true,"obj":[{"id":5,"tag":"in-443"}]}`))
				return
			}
			body, _ = io.ReadAll(r.Body)
			_, _ = w.Write([]byte(`{"success":true}`))
		}))
		t.Cleanup(srv.Close)
		u, _ := url.Parse(srv.URL)
		port, _ := strconv.Atoi(u.Port())
		remote := NewRemote(&model.Node{
			Id: 1, Scheme: "http", Address: u.Hostname(), Port: port, BasePath: "/", ApiToken: "tok",
			AllowPrivateAddress: true, TlsVerifyMode: "verify",
		}, nil)
		if protobuf {
			remote.recordCaps(http.Header{wirecodec.CapsHeader: []string{wirecodec.CapProtobuf}})
		}
		for _, tc := range []struct {
			name string
			send func() error
			got  func(t *testing.T) model.Client
		}{
			{"client added", func() error {
				_, err := remote.AddClient(t.Context(), sent, client)
				return err
			}, func(t *testing.T) model.Client {
				if protobuf {
					var req nodepb.ClientCreateRequest
					decodeProto(t, body, &req)
					got, _, _ := ClientFromProto(req.GetClient())
					return got
				}
				var req struct{ Client model.Client }
				decodeJSON(t, body, &req)
				return req.Client
			}},
			{"client edited", func() error {
				_, err := remote.UpdateUser(t.Context(), sent, "", client)
				return err
			}, func(t *testing.T) model.Client {
				if protobuf {
					var req nodepb.ClientUpdateRequest
					decodeProto(t, body, &req)
					got, _, _ := ClientFromProto(req.GetClient())
					return got
				}
				var got model.Client
				decodeJSON(t, body, &got)
				return got
			}},
			{"inbound edited", func() error {
				return remote.UpdateInbound(t.Context(), sent, sent)
			}, func(t *testing.T) model.Client {
				var got model.Inbound
				if protobuf {
					var req nodepb.InboundConfigPushRequest
					decodeProto(t, body, &req)
					InboundConfigPushFromProto(&req, &got)
				} else {
					form, err := url.ParseQuery(string(body))
					if err != nil {
						t.Fatal(err)
					}
					got.Settings = form.Get("settings")
				}
				var settings struct {
					Decryption string
					Clients    []model.Client
				}
				decodeJSON(t, []byte(got.Settings), &settings)
				if settings.Decryption != "none" || len(settings.Clients) != 1 {
					t.Fatalf("settings = %s", got.Settings)
				}
				return settings.Clients[0]
			}},
		} {
			t.Run(tc.name+"/protobuf="+strconv.FormatBool(protobuf), func(t *testing.T) {
				body = nil
				if err := tc.send(); err != nil {
					t.Fatal(err)
				}
				got := tc.got(t)
				if got.Comment != "kept" || len(got.AllowedIPs) != 1 {
					t.Fatalf("client = %+v, want the rest of it untouched", got)
				}
				if got.ClientHostRuleIds != nil || got.AllowedIPsByInbound != nil {
					t.Fatalf("the node was sent host rules %v and addresses %v by ids of this panel", got.ClientHostRuleIds, got.AllowedIPsByInbound)
				}
			})
		}
	}
	if client.ClientHostRuleIds == nil || client.AllowedIPsByInbound == nil {
		t.Fatal("sending the client took its ids away here")
	}
}

func decodeProto(t *testing.T, body []byte, into proto.Message) {
	t.Helper()
	if err := proto.Unmarshal(body, into); err != nil {
		t.Fatalf("decode protobuf: %v", err)
	}
}

func decodeJSON(t *testing.T, body []byte, into any) {
	t.Helper()
	if err := json.Unmarshal(body, into); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
}
