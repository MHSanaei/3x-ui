package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestClientNodeLimitsEndpoint(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	client := model.ClientRecord{Email: "alice", Enable: true}
	if err := database.GetDB().Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.Node{Id: 7, Name: "cdn"}).Error; err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	NewClientController(router.Group("/panel/api/clients"))
	call := func(method, path, body string) (ok bool, obj json.RawMessage) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, "/panel/api/clients"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, r)
		var response struct {
			Success bool
			Obj     json.RawMessage
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatalf("%s: %v", w.Body.String(), err)
		}
		return response.Success, response.Obj
	}
	for _, step := range []struct {
		body  string
		ok    bool
		total []int64
	}{
		{`{"nodeLimits":[{"nodeId":7,"total":500}]}`, true, []int64{500}},
		{`{}`, false, []int64{500}},
		{`{"nodeLimits":[{"nodeId":8,"total":500}]}`, false, []int64{500}},
		{`{"nodeLimits":[]}`, true, nil},
	} {
		if ok, _ := call(http.MethodPost, "/alice/nodeLimits", step.body); ok != step.ok {
			t.Fatalf("%s: success %t, want %t", step.body, ok, step.ok)
		}
		_, obj := call(http.MethodGet, "/get/alice", "")
		var detail struct{ NodeLimits []model.ClientNodeLimit }
		if err := json.Unmarshal(obj, &detail); err != nil {
			t.Fatal(err)
		}
		var totals []int64
		for _, limit := range detail.NodeLimits {
			totals = append(totals, limit.Total)
		}
		if !slices.Equal(totals, step.total) {
			t.Fatalf("after %s the limits are %v, want %v", step.body, totals, step.total)
		}
	}
	if ok, _ := call(http.MethodPost, "/nobody/nodeLimits", `{"nodeLimits":[]}`); ok {
		t.Fatal("limits of a client that does not exist were accepted")
	}
}
