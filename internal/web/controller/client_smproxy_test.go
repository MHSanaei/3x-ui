package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

type fakeSMProxyGenerator struct {
	result service.SMProxyLinkResult
	err    error
}

func (f *fakeSMProxyGenerator) Generate(_ context.Context, _ int, _ string) (service.SMProxyLinkResult, error) {
	return f.result, f.err
}

func TestSMProxyControllerResponse(t *testing.T) {
	for _, tc := range []struct {
		name, id string
		fail     bool
		success  bool
	}{
		{"valid", "42", false, true},
		{"invalid", "-1", false, false},
		{"missing", "abc", false, false},
		{"failure", "42", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeSMProxyGenerator{result: service.SMProxyLinkResult{EncryptedLink: "smproxy://crypt2/synthetic"}}
			if tc.fail {
				fake.err = errors.New("private-subscription-token")
			}
			router := gin.New()
			(&ClientController{smproxyGenerator: fake}).initRouter(router.Group("/clients"))
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/clients/smproxyLink/"+tc.id, nil))
			var result struct {
				Success bool `json:"success"`
				Obj     any  `json:"obj"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if result.Success != tc.success || strings.Contains(w.Body.String(), "private-subscription-token") {
				t.Fatal("wrong or unsafe response")
			}
			if w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("encrypted response cached")
			}
		})
	}
}
