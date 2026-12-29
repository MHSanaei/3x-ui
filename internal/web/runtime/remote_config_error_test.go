package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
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
		err := inboundConfigHTTPError(http.MethodPost, "panel/api/inbounds/add", tc.status, "application/json", []byte(tc.body))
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
	try := func(row *model.Inbound) (bool, error) { return r.reconcileInboundAt(t.Context(), row, nil, now) }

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

// An inbound refused over a fallback is pushed without it meanwhile. Neither push may end the delay of the other.
func TestARefusedFallbackHasADelayOfItsOwn(t *testing.T) {
	answers := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case answer := <-answers:
			_, _ = io.WriteString(w, answer)
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	defer srv.Close()
	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	ts := time.Unix(123, 0)
	full, without := &model.Inbound{Id: 1, Tag: "one", Remark: "full"}, &model.Inbound{Id: 1, Tag: "one", Remark: "without"}
	const accepted, fallback, conflict = `{"success":true}`, `{"success":false,"code":"INBOUND_FALLBACK_INVALID","obj":["127.0.0.1:445"]}`, `{"success":false,"code":"INBOUND_PORT_CONFLICT"}`
	for i, step := range []struct {
		push   *model.Inbound
		answer string
		later  time.Duration
		want   error
		cooled bool
	}{
		{push: full, answer: fallback, want: wirecodec.InboundFallbackInvalid},
		{push: without, answer: accepted},
		{push: full, want: wirecodec.InboundFallbackInvalid, cooled: true},
		{push: full, later: 20 * time.Second, answer: fallback, want: wirecodec.InboundFallbackInvalid},
		{push: without, answer: conflict, want: wirecodec.InboundPortConflict},
		{push: full, want: wirecodec.InboundFallbackInvalid, cooled: true},
		{push: without, want: ErrInboundReconcileCoolingDown, cooled: true},
		{push: without, later: 20 * time.Second, answer: accepted},
		{push: full, later: 20 * time.Second, answer: conflict, want: wirecodec.InboundPortConflict},
		{push: full, want: ErrInboundReconcileCoolingDown, cooled: true},
		{push: full, later: 70 * time.Second, answer: accepted},
	} {
		ts = ts.Add(step.later)
		if step.answer != "" {
			answers <- step.answer
		}
		_, err := r.reconcileInboundAt(t.Context(), step.push, nil, func() time.Time { return ts })
		if !errors.Is(err, step.want) || errors.Is(err, ErrInboundReconcileCoolingDown) != step.cooled || len(answers) != 0 {
			t.Fatalf("step %d, %s: %v, want %v, only waiting: %t", i, step.push.Remark, err, step.want, step.cooled)
		}
		refused, _ := errors.AsType[wirecodec.RefusedFallbacks](err)
		if named := slices.Equal(refused, []string{"127.0.0.1:445"}); named != errors.Is(step.want, wirecodec.InboundFallbackInvalid) {
			t.Fatalf("step %d, %s: %v names %q", i, step.push.Remark, err, []string(refused))
		}
	}
	if len(r.inboundRetries) != 0 {
		t.Errorf("delays left after both were taken: %v", r.inboundRetries)
	}
}

func TestInboundConfigRPCClassifiesFailuresWithoutEchoingResponse(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		status           int
		reason           wirecodec.InboundConfigRejection
	}{
		{"port conflict", `{"success":false,"code":"INBOUND_PORT_CONFLICT","msg":"private-marker"}`, "port already occupied", 200, wirecodec.InboundPortConflict},
		{"legacy port conflict", `{"success":false,"msg":"Failed (port 443 (tcpudp) already used by inbound private-marker on *)"}`, "port already occupied", 200, wirecodec.InboundPortConflict},
		{"fallback of v3.12.0", `{"success":false,"msg":"Something went wrong (a pushed inbound may not set fallback dest to \"private-marker\" on this node)"}`, "VLESS fallback settings", 200, wirecodec.InboundFallbackInvalid},
		{"typed fallback", `{"success":false,"code":"INBOUND_FALLBACK_INVALID","msg":"private-marker","obj":["private-marker"]}`, "VLESS fallback settings", 200, wirecodec.InboundFallbackInvalid},
		{"typed TLS", `{"success":false,"code":"INBOUND_TLS_INVALID","msg":"private-marker"}`, "TLS settings", 200, wirecodec.InboundTLSInvalid},
		{"unknown code", `{"success":false,"code":"private-marker","msg":"port already occupied"}`, "could not apply", 200, wirecodec.InboundApplyFailed},
		{"malformed envelope", `{"msg":"private-marker"`, "malformed inbound config response", 200, ""},
		{"bare legacy 400", "", "HTTP 400", 400, ""},
		{"mismatched code", `{"code":"CONFIG_TOO_LARGE","msg":"private-marker"}`, "HTTP 400", 400, ""},
		{"legacy 413", "private-marker", "request limit", 413, ""},
		{"rate limit", "private-marker", "throttled", 429, ""},
		{"server failure", strings.Repeat("private-marker ", 128), "could not process", 503, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
			ib := &model.Inbound{Id: 5, Tag: "edge"}
			r.noteHeld(ib.Tag, 1)
			for _, err := range []error{r.AddInbound(t.Context(), ib), r.UpdateInbound(t.Context(), ib, ib)} {
				if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "private-marker") {
					t.Errorf("RPC failure = %v, want %q without peer-supplied text", err, tc.want)
				}
				if tc.reason != "" && !errors.Is(err, tc.reason) {
					t.Errorf("RPC failure = %v, want typed %s", err, string(tc.reason))
				}
				if tc.status != http.StatusOK {
					var status *remoteHTTPError
					if !errors.As(err, &status) || status.code != tc.status {
						t.Errorf("RPC failure = %v, lost HTTP status %d", err, tc.status)
					}
				}
			}
		})
	}
}

func TestInboundRetryRetainsEveryLiveRejectionAndPrunesNewIdentities(t *testing.T) {
	var requests atomic.Int32
	var accept atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		if !accept.Load() {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer srv.Close()
	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	var roster []*model.Inbound
	for i := range 130 {
		roster = append(roster, &model.Inbound{Id: i + 1, Tag: fmt.Sprintf("edge-%d", i)})
	}
	r.BeginInboundReconcile(roster)
	now := func() time.Time { return time.Unix(123, 0) }
	try := func(ib *model.Inbound) error {
		_, err := r.reconcileInboundAt(t.Context(), ib, nil, now)
		return err
	}
	for _, ib := range roster {
		if err := try(ib); err == nil || !strings.Contains(err.Error(), "next retry") {
			t.Fatalf("initial rejection for %d = %v", ib.Id, err)
		}
	}
	for _, ib := range roster {
		if err := try(ib); !errors.Is(err, ErrInboundReconcileCoolingDown) {
			t.Fatalf("rejection for %d escaped cooldown: %v", ib.Id, err)
		}
	}
	if got := requests.Load(); got != int32(len(roster)) {
		t.Fatalf("attempts=%d, want %d", got, len(roster))
	}

	// A tag reused by a new row does not inherit the old row's retry state.
	reused := *roster[0]
	reused.Id = 131
	live := append(roster[2:], &reused)
	r.BeginInboundReconcile(live)
	if _, ok := r.inboundRetries[roster[1].Tag]; ok {
		t.Fatal("removed identity retained its retry")
	}
	if err := try(&reused); err == nil || errors.Is(err, ErrInboundReconcileCoolingDown) {
		t.Fatalf("tag reuse did not get a new attempt: %v", err)
	}
	accept.Store(true)
	if err := r.AddInbound(t.Context(), &reused); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.inboundRetries[reused.Tag]; ok {
		t.Fatal("direct success failed to clear cooldown")
	}
	r.invalidateSnapshotIdentity()
	if len(r.inboundRetries) != 0 {
		t.Fatal("binding change retained retry state")
	}
	accept.Store(false)
	if err := try(roster[2]); err == nil {
		t.Fatal("fixture did not fail")
	}
	// Simulate an entry stamped before the active database connection generation.
	r.inboundRetryGeneration--
	r.BeginInboundReconcile(live)
	if len(r.inboundRetries) != 0 {
		t.Fatal("previous database generation retained retry state")
	}
}

func TestInboundRetryRecordsAttemptedParentDeadline(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer srv.Close()
	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	now := func() time.Time { return time.Unix(123, 0) }
	ib := &model.Inbound{Id: 1, Tag: "edge"}
	beforeSend, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.reconcileInboundAt(beforeSend, ib, nil, now); !errors.Is(err, context.Canceled) || len(r.inboundRetries) != 0 || requests.Load() != 0 {
		t.Fatalf("canceled before dispatch created a retry: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := r.reconcileInboundAt(ctx, ib, nil, now); !errors.Is(err, context.DeadlineExceeded) || requests.Load() != 1 || !strings.Contains(err.Error(), "next retry") {
		t.Fatalf("attempted deadline was not recorded: %v (requests %d)", err, requests.Load())
	}
	if _, err := r.reconcileInboundAt(t.Context(), ib, nil, now); !errors.Is(err, ErrInboundReconcileCoolingDown) {
		t.Fatalf("attempted deadline bypasses retry cooldown: %v", err)
	}
}

func TestInboundReconcileCursorCannotSurviveIdentityReset(t *testing.T) {
	r := NewRemote(&model.Node{}, nil)
	roster := []*model.Inbound{{Id: 1, Tag: "one"}, {Id: 2, Tag: "two"}}
	_, saveCursor := r.BeginInboundReconcile(roster)
	saveCursor(2)
	start, saveCursor := r.BeginInboundReconcile(roster)
	if start != 1 {
		t.Fatalf("start index = %d, want 1", start)
	}
	r.invalidateSnapshotIdentity()
	saveCursor(2)
	if start, _ := r.BeginInboundReconcile(roster); start != 0 {
		t.Fatalf("start index after reset = %d, want 0", start)
	}
}
