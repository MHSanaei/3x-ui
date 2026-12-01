package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

func newInboundInfoTestRouter(t *testing.T) *gin.Engine {
	t.Helper()
	cleanup, err := testpg.IsolatePackage("inbound_info")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	router := gin.New()
	router.Use(sessions.Sessions("3x-ui", cookie.NewStore([]byte("inbound-info-test-secret"))))
	router.Use(func(c *gin.Context) {
		if c.Query("anonymous") != "true" {
			session.SetAPIAuthUser(c, &model.User{Id: 1})
		}
	})
	NewInboundController(router.Group("/panel/api/inbounds"))
	return router
}

func getInboundInfoTestResponse(router *gin.Engine, tail string) *httptest.ResponseRecorder {
	out := httptest.NewRecorder()
	router.ServeHTTP(out, httptest.NewRequest(http.MethodGet, "/panel/api/inbounds/"+tail, nil))
	return out
}

func decodeInboundInfoPage(t *testing.T, out *httptest.ResponseRecorder) service.InboundInfoPage {
	t.Helper()
	var resp struct {
		Success bool
		Obj     service.InboundInfoPage
	}
	if err := json.Unmarshal(out.Body.Bytes(), &resp); err != nil || !resp.Success || resp.Obj.Inbound == nil {
		t.Fatalf("inbound info returned HTTP %d: %s (%v)", out.Code, out.Body, err)
	}
	return resp.Obj
}

func TestInboundInfoReturnsOnlyTheDisplayedClient(t *testing.T) {
	router := newInboundInfoTestRouter(t)
	inbound := model.Inbound{
		UserId: 1, Protocol: model.VLESS, Tag: "info-standard", Port: 50133,
		Settings: `{"decryption":"none","clients":[{"email":"selected@test","id":"selected-id"},{"email":"other@test","password":"other-secret"}]}`,
	}
	if err := database.GetDB().Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	id := strconv.Itoa(inbound.Id)
	for _, route := range []string{"/info", "/peerExport"} {
		out := getInboundInfoTestResponse(router, id+route+"?anonymous=true")
		if out.Code != http.StatusUnauthorized || out.Body.Len() != 0 {
			t.Fatalf("unauthenticated %s returned HTTP %d: %s", route, out.Code, out.Body)
		}
	}
	if out := getInboundInfoTestResponse(router, id+"/peerExport"); out.Code == http.StatusOK {
		t.Fatalf("regular inbound returned a peer export: %s", out.Body)
	}
	full := getInboundInfoTestResponse(router, "get/"+id)
	if !strings.Contains(full.Body.String(), "other-secret") {
		t.Fatalf("full inbound fixture did not expose the unselected field: %s", full.Body)
	}
	info := getInboundInfoTestResponse(router, id+"/info")
	if info.Code != http.StatusOK || !strings.Contains(info.Body.String(), "selected-id") ||
		strings.Contains(info.Body.String(), "other-secret") || strings.Contains(info.Body.String(), "other@test") {
		t.Fatalf("info HTTP %d returned %s", info.Code, info.Body)
	}
}

func TestInboundInfoPagesAndExportPreserveTunnelPeerOrder(t *testing.T) {
	router := newInboundInfoTestRouter(t)
	sizes := []int{103}
	if os.Getenv("XUI_SCALE_TEST") != "" {
		sizes = append(sizes, 1000, 10000, 50000)
	}
	for _, protocol := range []model.Protocol{model.WireGuard, model.AmneziaWG} {
		for _, size := range sizes {
			t.Run(fmt.Sprintf("%s/%d", protocol, size), func(t *testing.T) {
				var payload strings.Builder
				payload.WriteString(`{"secretKey":"server-key","clients":[`)
				for i := range size {
					if i > 0 {
						payload.WriteByte(',')
					}
					fmt.Fprintf(&payload, `{"email":"client-%05d","privateKey":"secret-%05d"}`, i, i)
				}
				payload.WriteString(`],"peers":[{"privateKey":"legacy-secret"}]}`)
				inbound := model.Inbound{UserId: 1, Protocol: protocol, Tag: fmt.Sprintf("%s-%d", protocol, size), Port: 50134, Settings: payload.String()}
				if err := database.GetDB().Create(&inbound).Error; err != nil {
					t.Fatal(err)
				}
				id := strconv.Itoa(inbound.Id)
				out := getInboundInfoTestResponse(router, id+"/info?page=2")
				page := decodeInboundInfoPage(t, out)
				if page.PeerOffset != 50 || page.TotalPeers != size || strings.Contains(out.Body.String(), "legacy-secret") {
					t.Fatalf("unexpected page metadata: offset=%d count=%d", page.PeerOffset, page.TotalPeers)
				}
				if n := checkInboundPeerPage(t, page, 50); n != 50 {
					t.Fatalf("second page returned %d peers", n)
				}
				if os.Getenv("XUI_SCALE_TEST") != "" {
					full := getInboundInfoTestResponse(router, "get/"+id)
					t.Logf("raw HTTP bodies with %d peers: info page %d bytes, full inbound %d bytes", size, out.Body.Len(), full.Body.Len())
				}
				export := getInboundInfoTestResponse(router, id+"/peerExport")
				if export.Code != http.StatusOK || export.Header().Get("Content-Type") != "application/x-ndjson" {
					t.Fatalf("peer export response=%d type=%q", export.Code, export.Header().Get("Content-Type"))
				}
				d := json.NewDecoder(export.Body)
				received := 0
				for {
					var exported service.InboundInfoPage
					err := d.Decode(&exported)
					if errors.Is(err, io.EOF) {
						break
					}
					if err != nil || exported.TotalPeers != size || exported.PeerOffset != received {
						t.Fatalf("peer export lost its position at %d: %v", received, err)
					}
					received += checkInboundPeerPage(t, exported, received)
				}
				if received != size {
					t.Fatalf("export returned %d peers, want %d", received, size)
				}
			})
		}
	}
}

func checkInboundPeerPage(t *testing.T, page service.InboundInfoPage, start int) int {
	t.Helper()
	var fields struct {
		Clients []struct {
			Email      string
			PrivateKey string
		}
		SecretKey string
	}
	if err := json.Unmarshal([]byte(page.Inbound.Settings), &fields); err != nil || fields.SecretKey != "server-key" ||
		len(fields.Clients) == 0 || len(fields.Clients) > 50 {
		t.Fatalf("bad tunnel page: %d peers, key %q (%v)", len(fields.Clients), fields.SecretKey, err)
	}
	for i, c := range fields.Clients {
		if c.Email != fmt.Sprintf("client-%05d", start+i) || c.PrivateKey != fmt.Sprintf("secret-%05d", start+i) {
			t.Fatalf("wrong peer at position %d: %+v", start+i, c)
		}
	}
	return len(fields.Clients)
}

func TestInboundInfoLegacyMalformedAndOwnerScope(t *testing.T) {
	router := newInboundInfoTestRouter(t)
	for _, tc := range []struct {
		name     string
		owner    int
		settings string
		total    int
	}{
		{name: "legacy peers", owner: 1, settings: `{"clients":[],"peers":[null,{"publicKey":"legacy-public","privateKey":"legacy-private"}]}`, total: 1},
		{name: "empty", owner: 1, settings: `{"clients":[],"peers":[]}`, total: 0},
		{name: "malformed", owner: 1, settings: `{"clients":[{"password":"broken-secret"}]`, total: 0},
		{name: "foreign owner", owner: 2, settings: `{"peers":[{"privateKey":"foreign-secret"}]}`, total: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inbound := model.Inbound{UserId: tc.owner, Protocol: model.WireGuard, Tag: tc.name, Port: 50135, Settings: tc.settings}
			if err := database.GetDB().Create(&inbound).Error; err != nil {
				t.Fatal(err)
			}
			id := strconv.Itoa(inbound.Id)
			response := getInboundInfoTestResponse(router, id+"/info")
			exported := getInboundInfoTestResponse(router, id+"/peerExport")
			if tc.owner != 1 {
				if strings.Contains(response.Body.String(), "foreign-secret") || strings.Contains(response.Body.String(), `"success":true`) ||
					exported.Code == http.StatusOK || strings.Contains(exported.Body.String(), "foreign-secret") {
					t.Fatalf("foreign inbound exposed by info or export: %s / %s", response.Body, exported.Body)
				}
				return
			}
			page := decodeInboundInfoPage(t, response)
			if page.TotalPeers != tc.total {
				t.Fatalf("total=%d, want %d", page.TotalPeers, tc.total)
			}
			if tc.total == 1 {
				if !strings.Contains(page.Inbound.Settings, "legacy-private") || exported.Code != http.StatusOK ||
					!strings.Contains(exported.Body.String(), "legacy-private") {
					t.Fatalf("legacy peer lost: %s / %s", page.Inbound.Settings, exported.Body)
				}
			} else if strings.Contains(response.Body.String(), "broken-secret") || exported.Code == http.StatusOK {
				t.Fatalf("malformed settings exposed: %s / %s", response.Body, exported.Body)
			}
		})
	}
}
