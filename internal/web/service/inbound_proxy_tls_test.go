package service

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const proxyAccounts = `{"accounts":[{"user":"u","pass":"p"}],"auth":"password"}`

// The core serves HTTP and Mixed over TLS, but the panel emptied their stream, so an HTTPS proxy
// saved through the API came up in clear text.
func TestAddInbound_ProxyKeepsTLSAndSockopt(t *testing.T) {
	certFile, keyFile := writeTestCertificate(t)
	tls := fmt.Sprintf(`{"alpn":["http/1.1"],"certificates":[{"certificateFile":%q,"keyFile":%q}]}`,
		filepath.ToSlash(certFile), filepath.ToSlash(keyFile))

	for name, tc := range map[string]struct{ stream, want string }{
		"TLS": {
			`{"network":"raw","security":"tls","tlsSettings":` + tls + `,"rawSettings":{"header":{"type":"none"}}}`,
			`{"network":"tcp","security":"tls","tlsSettings":` + tls + `}`,
		},
		"TLS without a transport name": {
			`{"security":"tls","tlsSettings":` + tls + `}`,
			`{"network":"tcp","security":"tls","tlsSettings":` + tls + `}`,
		},
		"socket options": {
			`{"network":"tcp","security":"none","sockopt":{"tcpFastOpen":true}}`,
			`{"network":"tcp","security":"none","sockopt":{"tcpFastOpen":true}}`,
		},
		"a plain stream stays empty":                  {`{"network":"tcp","security":"none","tcpSettings":{}}`, ``},
		"a transport left over from another protocol": {`{"network":"ws","security":"none","wsSettings":{"path":"/"}}`, ``},
	} {
		for _, protocol := range []model.Protocol{model.HTTP, model.Mixed} {
			t.Run(name+"/"+string(protocol), func(t *testing.T) {
				setupConflictDB(t)
				useTestRuntimeManager(t).SetLocalRuntimeOverride(&fakeNodeRuntime{})
				added, _, err := (&InboundService{}).AddInbound(&model.Inbound{
					Tag: "proxy", Enable: true, Port: 31500, Protocol: protocol, Settings: proxyAccounts, StreamSettings: tc.stream,
				})
				if err != nil {
					t.Fatalf("AddInbound: %v", err)
				}
				cfg, err := (&XrayService{}).GetXrayConfig()
				if err != nil {
					t.Fatalf("GetXrayConfig: %v", err)
				}
				generated := ""
				for _, inbound := range cfg.InboundConfigs {
					if inbound.Tag == added.Tag {
						generated = string(inbound.StreamSettings)
					}
				}
				for where, got := range map[string]string{"stored": added.StreamSettings, "generated": generated} {
					if !sameJSON(t, got, tc.want) {
						t.Errorf("%s stream = %s, want %s", where, got, tc.want)
					}
				}
			})
		}
	}
}

func sameJSON(t *testing.T, got, want string) bool {
	t.Helper()
	if got == "" || want == "" {
		return got == want
	}
	var a, b any
	if err := json.Unmarshal([]byte(got), &a); err != nil {
		t.Fatalf("%s: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &b); err != nil {
		t.Fatalf("%s: %v", want, err)
	}
	return reflect.DeepEqual(a, b)
}

// Dropping what an HTTP proxy cannot offer would leave it in clear text without a word.
func TestAddInbound_ProxyRefusesOtherSecureStreams(t *testing.T) {
	setupConflictDB(t)
	useTestRuntimeManager(t).SetLocalRuntimeOverride(&fakeNodeRuntime{})
	for name, stream := range map[string]string{
		"TLS over WebSocket": `{"network":"ws","security":"tls","tlsSettings":{"certificates":[{"certificateFile":"/c","keyFile":"/k"}]}}`,
		"REALITY":            `{"network":"tcp","security":"reality","realitySettings":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := (&InboundService{}).AddInbound(&model.Inbound{
				Tag: "proxy", Port: 31501, Protocol: model.HTTP, Settings: proxyAccounts, StreamSettings: stream,
			})
			if err == nil || !strings.Contains(err.Error(), "TLS over plain TCP") {
				t.Fatalf("AddInbound = %v, want the stream refused", err)
			}
		})
	}
}

// A node up to v3.13.0 empties the stream it is sent and would serve the proxy in clear text.
func TestUpdateInbound_ProxyTLSNeedsANodeThatKeepsIt(t *testing.T) {
	const tls = `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":"/node/c.pem","keyFile":"/node/k.pem"}]}}`
	for _, tc := range []struct{ version, stream, wantErr string }{
		{"v3.13.0", tls, "newer than v3.13.0"},
		{"3.12.2", tls, "newer than v3.13.0"},
		{"", tls, "has not reported its panel version"},
		{"v3.13.1", tls, ""},
		{"dev+1d1128cf", tls, ""},
		{"v3.13.0", "", ""},
	} {
		t.Run(tc.version+"/"+tc.stream[:min(len(tc.stream), 1)], func(t *testing.T) {
			setupBulkDB(t)
			db := database.GetDB()
			node := &model.Node{Name: "edge", Address: "127.0.0.1", Port: 2096, ApiToken: "tok", Enable: true, Status: "online", PanelVersion: tc.version}
			if err := db.Create(node).Error; err != nil {
				t.Fatal(err)
			}
			pushed := &fakeNodeRuntime{}
			useTestRuntimeManager(t).SetRuntimeOverride(node.Id, pushed)
			row := mkInbound(t, 31502, model.HTTP, proxyAccounts)
			if err := db.Model(row).Update("node_id", node.Id).Error; err != nil {
				t.Fatal(err)
			}
			update := *row
			update.StreamSettings = tc.stream
			update.Remark = "edited"
			_, _, err := (&InboundService{}).UpdateInbound(&update)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("UpdateInbound: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("UpdateInbound = %v, want %q", err, tc.wantErr)
			}
			if pushed.updateInbound.Load() != 0 {
				t.Fatal("the refused inbound reached the node")
			}
		})
	}
}
