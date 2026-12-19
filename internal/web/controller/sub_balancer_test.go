package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
)

func setupSubBalancerRouter(t *testing.T) *gin.Engine {
	t.Helper()
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	gin.SetMode(gin.TestMode)
	router := gin.New()
	NewSubBalancerController(router.Group("/panel/api"))
	return router
}

func subBalancerPost(t *testing.T, router *gin.Engine, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	return resp
}

func responseObj(t *testing.T, body string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("unmarshal response %q: %v", body, err)
	}
	return m
}

// enabled absent on create defaults to true; "false" disables; a non-boolean
// value is rejected so a malformed toggle can't silently flip the row.
func TestSubBalancerController_EnabledParsing(t *testing.T) {
	router := setupSubBalancerRouter(t)
	base := "remark=auto&strategy=random&sortOrder=1&inboundIds=1"

	resp := subBalancerPost(t, router, "/panel/api/sub-balancers", base)
	if !strings.Contains(resp.Body.String(), `"success":true`) {
		t.Fatalf("create no enabled: %s", resp.Body.String())
	}
	bal := responseObj(t, resp.Body.String())["obj"].(map[string]any)
	if bal["enabled"] != true {
		t.Fatalf("absent enabled = %v, want true", bal["enabled"])
	}

	resp = subBalancerPost(t, router, "/panel/api/sub-balancers", base+"&enabled=false")
	bal = responseObj(t, resp.Body.String())["obj"].(map[string]any)
	if bal["enabled"] != false {
		t.Fatalf("enabled=false -> %v, want false", bal["enabled"])
	}

	resp = subBalancerPost(t, router, "/panel/api/sub-balancers", base+"&enabled=bogus")
	if !strings.Contains(resp.Body.String(), `"success":false`) {
		t.Fatalf("enabled=bogus should be rejected: %s", resp.Body.String())
	}
}

// An update omitting enabled preserves the stored value instead of resetting it
// to the create default — a partial PATCH must not clobber the toggle.
func TestSubBalancerController_UpdatePreservesEnabledWhenAbsent(t *testing.T) {
	router := setupSubBalancerRouter(t)
	base := "remark=auto&strategy=random&sortOrder=1&inboundIds=1"

	resp := subBalancerPost(t, router, "/panel/api/sub-balancers", base+"&enabled=false")
	bal := responseObj(t, resp.Body.String())["obj"].(map[string]any)
	id := strconv.Itoa(int(bal["id"].(float64)))
	if bal["enabled"] != false {
		t.Fatalf("setup: enabled = %v, want false", bal["enabled"])
	}

	resp = subBalancerPost(t, router, "/panel/api/sub-balancers/"+id, "remark=renamed&strategy=random&sortOrder=1&inboundIds=1")
	if !strings.Contains(resp.Body.String(), `"success":true`) {
		t.Fatalf("update: %s", resp.Body.String())
	}
	bal = responseObj(t, resp.Body.String())["obj"].(map[string]any)
	if bal["enabled"] != false {
		t.Fatalf("update without enabled = %v, want preserved false", bal["enabled"])
	}
	if bal["remark"] != "renamed" {
		t.Fatalf("remark = %v, want renamed", bal["remark"])
	}

	resp = subBalancerPost(t, router, "/panel/api/sub-balancers/"+id, "remark=renamed&strategy=random&sortOrder=1&inboundIds=1&enabled=true")
	bal = responseObj(t, resp.Body.String())["obj"].(map[string]any)
	if bal["enabled"] != true {
		t.Fatalf("enabled=true -> %v, want true", bal["enabled"])
	}
}

// The override travels as one JSON form key, like memberWeights: it must reach
// the stored row, come back in the update response, and clear when absent.
func TestSubBalancerController_ObservatoryRoundTrip(t *testing.T) {
	router := setupSubBalancerRouter(t)
	resp := subBalancerPost(t, router, "/panel/api/sub-balancers",
		"remark=probe&strategy=leastPing&sortOrder=1&inboundIds=1&observatory=%7B%22destination%22%3A%22http%3A%2F%2Fown.example%2F204%22%2C%22interval%22%3A%222m%22%2C%22sampling%22%3A3%7D")
	if !strings.Contains(resp.Body.String(), `"success":true`) {
		t.Fatalf("create with observatory: %s", resp.Body.String())
	}
	bal := responseObj(t, resp.Body.String())["obj"].(map[string]any)
	id := strconv.Itoa(int(bal["id"].(float64)))
	want := map[string]any{"destination": "http://own.example/204", "interval": "2m", "sampling": float64(3)}
	if observed, _ := bal["observatory"].(map[string]any); len(observed) == 0 {
		t.Fatalf("create response observatory = %v, want %v", bal["observatory"], want)
	} else {
		for field, value := range want {
			if observed[field] != value {
				t.Fatalf("stored observatory.%s = %v, want %v", field, observed[field], value)
			}
		}
	}

	resp = subBalancerPost(t, router, "/panel/api/sub-balancers/"+id,
		"remark=probe&strategy=leastPing&sortOrder=1&inboundIds=1")
	if !strings.Contains(resp.Body.String(), `"success":true`) {
		t.Fatalf("update without observatory: %s", resp.Body.String())
	}
	bal = responseObj(t, resp.Body.String())["obj"].(map[string]any)
	if _, has := bal["observatory"]; has {
		t.Fatalf("update without observatory = %v, want it cleared", bal["observatory"])
	}

	resp = subBalancerPost(t, router, "/panel/api/sub-balancers",
		"remark=bad&strategy=leastPing&sortOrder=1&inboundIds=1&observatory=not-json")
	if !strings.Contains(resp.Body.String(), "invalid observatory") {
		t.Fatalf("malformed observatory should be rejected: %s", resp.Body.String())
	}

	// xray reads sampling into an int32: an out-of-range count is refused, the row is not written.
	for _, sampling := range []string{"1001", "-1"} {
		resp = subBalancerPost(t, router, "/panel/api/sub-balancers",
			"remark=cap"+sampling+"&strategy=leastPing&sortOrder=1&inboundIds=1&observatory=%7B%22sampling%22%3A"+sampling+"%7D")
		if !strings.Contains(resp.Body.String(), "between 1 and 1000") {
			t.Fatalf("sampling %s should be rejected: %s", sampling, resp.Body.String())
		}
	}
}
