package runtime

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestInboundConfigHTTPErrorUsesKnownCodesAndRedactsBodies(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   string
	}{
		{400, "", "HTTP 400"},
		{400, `{"code":"CONFIG_HASH_MISMATCH","msg":"private-marker"}`, "CONFIG_HASH_MISMATCH"},
		{400, `{"code":"CONFIG_TOO_LARGE","msg":"private-marker"}`, "rejected the inbound config"},
		{413, "private-marker", "request limit"},
		{502, "private-marker", "could not process"},
	} {
		err := inboundConfigHTTPError(http.MethodPost, "panel/api/inbounds/add", tc.status, []byte(tc.body))
		if !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "private-marker") {
			t.Errorf("status %d: got %v, want %q with no body text", tc.status, err, tc.want)
		}
	}
}

func TestInboundReconcileRetryFencesRevisionAndDoesNotBlockOtherInbounds(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		call := calls.Add(1)
		if call == 1 || call == 3 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer srv.Close()
	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	ts := time.Unix(123, 0)
	now := func() time.Time { return ts }
	ib := &model.Inbound{Id: 1, Tag: "one"}
	other := &model.Inbound{Id: 2, Tag: "two"}
	try := func(row *model.Inbound) (bool, error) { return r.reconcileInboundAt(t.Context(), row, false, now) }

	if _, err := try(ib); err == nil || !strings.Contains(err.Error(), "attempt 1") {
		t.Fatalf("first attempt: %v", err)
	}
	if _, err := try(ib); !errors.Is(err, ErrInboundReconcileCoolingDown) {
		t.Fatalf("same revision during cooldown: %v", err)
	}
	if pushed, err := try(other); err != nil || !pushed {
		t.Fatalf("unaffected inbound: pushed=%t, err=%v", pushed, err)
	}
	ts = ts.Add(time.Minute)
	if _, err := try(ib); err == nil || !strings.Contains(err.Error(), "attempt 2") {
		t.Fatalf("retry after cooldown: %v", err)
	}
	ib.Remark = "changed"
	if pushed, err := try(ib); err != nil || !pushed {
		t.Fatalf("new revision: pushed=%t, err=%v", pushed, err)
	}
	if calls.Load() != 4 {
		t.Fatalf("requests=%d, want 4", calls.Load())
	}
}
