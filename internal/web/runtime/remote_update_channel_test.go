package runtime

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"

	"google.golang.org/protobuf/proto"
)

func TestRemoteUpdatePanelWithChannelWireContracts(t *testing.T) {
	for _, protoMode := range []bool{false, true} {
		modeName := "form"
		if protoMode {
			modeName = "protobuf"
		}
		for _, tc := range []struct {
			name    string
			call    func(r *Remote) error
			wantDev *bool
		}{
			{
				name:    "legacy_omission_nil",
				call:    func(r *Remote) error { return r.UpdatePanelWithChannel(t.Context(), nil) },
				wantDev: nil,
			},
			{
				name:    "legacy_UpdatePanel_false",
				call:    func(r *Remote) error { return r.UpdatePanel(t.Context(), false) },
				wantDev: nil,
			},
			{
				name:    "explicit_false",
				call:    func(r *Remote) error { return r.UpdatePanelWithChannel(t.Context(), ptrBool(false)) },
				wantDev: ptrBool(false),
			},
			{
				name:    "explicit_true",
				call:    func(r *Remote) error { return r.UpdatePanelWithChannel(t.Context(), ptrBool(true)) },
				wantDev: ptrBool(true),
			},
			{
				name:    "legacy_UpdatePanel_true",
				call:    func(r *Remote) error { return r.UpdatePanel(t.Context(), true) },
				wantDev: ptrBool(true),
			},
		} {
			t.Run(modeName+"/"+tc.name, func(t *testing.T) {
				var gotCT, gotAccept string
				var gotBody []byte
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					gotCT = r.Header.Get("Content-Type")
					gotAccept = r.Header.Get("Accept")
					gotBody, _ = io.ReadAll(r.Body)
					if protoMode {
						w.Header().Set(wirecodec.CapsHeader, wirecodec.CapProtobuf)
					}
					if wirecodec.AcceptsProtobuf(gotAccept) {
						w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
						wire, _ := proto.Marshal(&nodepb.Envelope{Success: true})
						_, _ = w.Write(wire)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"success":true}`))
				}))
				t.Cleanup(srv.Close)

				peer := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
				if protoMode {
					caps := http.Header{}
					caps.Set(wirecodec.CapsHeader, wirecodec.CapProtobuf)
					peer.recordCaps(caps)
				}
				if err := tc.call(peer); err != nil {
					t.Fatalf("call failed: %v", err)
				}

				if tc.wantDev == nil {
					if len(gotBody) != 0 {
						t.Fatalf("legacy omission sent body %q, want empty", string(gotBody))
					}
					if wirecodec.AcceptsProtobuf(gotAccept) != protoMode {
						t.Fatalf("Accept = %q, want protoMode=%v", gotAccept, protoMode)
					}
					return
				}

				if protoMode {
					if !wirecodec.IsProtobufMediaType(gotCT) || !wirecodec.AcceptsProtobuf(gotAccept) {
						t.Fatalf("headers CT=%q Accept=%q, want protobuf", gotCT, gotAccept)
					}
					var pbReq nodepb.UpdatePanelRequest
					if err := proto.Unmarshal(gotBody, &pbReq); err != nil {
						t.Fatalf("unmarshal protobuf request: %v", err)
					}
					if pbReq.Dev == nil || *pbReq.Dev != *tc.wantDev {
						t.Fatalf("protobuf Dev = %v, want %v", pbReq.Dev, *tc.wantDev)
					}
					return
				}

				if wirecodec.IsProtobufMediaType(gotCT) || wirecodec.AcceptsProtobuf(gotAccept) {
					t.Fatalf("form mode used protobuf headers: CT=%q Accept=%q", gotCT, gotAccept)
				}
				vals, err := url.ParseQuery(string(gotBody))
				if err != nil {
					t.Fatalf("parse form body %q: %v", string(gotBody), err)
				}
				wantStr := "false"
				if *tc.wantDev {
					wantStr = "true"
				}
				if got := vals.Get("dev"); got != wantStr {
					t.Fatalf("form dev = %q, want %q (body=%q)", got, wantStr, string(gotBody))
				}
			})
		}
	}
}
