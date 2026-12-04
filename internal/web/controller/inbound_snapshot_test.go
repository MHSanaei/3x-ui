package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-contrib/gzip"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
)

type brokenSnapshotResponse struct{ http.ResponseWriter }

func (w brokenSnapshotResponse) Write(data []byte) (int, error) {
	n, _ := w.ResponseWriter.Write(data[:min(4, len(data))])
	return n, errors.New("private write failure text")
}

func TestSnapshotControllerCorrelatesResponseBuildAndWriteFailures(t *testing.T) {
	router := newInboundInfoTestRouter(t, gzip.Gzip(gzip.DefaultCompression))
	for i, tc := range []struct{ name, phase, outcome string }{
		{"gzip", "response", "success"}, {"canceled", "build", "canceled"}, {"broken_write", "response", "write_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if i != 0 {
				// Exercise the real process-wide admission window.
				time.Sleep(time.Second)
			}
			ctx, trace := snapshotdiag.New(t.Context())
			if tc.name == "canceled" {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/panel/api/inbounds/trafficSnapshot", nil)
			req.Header.Set(snapshotdiag.Header, trace.Traceparent())
			rec := httptest.NewRecorder()
			var response http.ResponseWriter = rec
			switch tc.name {
			case "gzip":
				req.Header.Set("Accept-Encoding", "gzip")
			case "broken_write":
				response = brokenSnapshotResponse{rec}
			}
			router.ServeHTTP(response, req)
			if rec.Header().Get(snapshotdiag.Header) != trace.Traceparent() {
				t.Fatal("admitted trace was not acknowledged in the response")
			}
			var log string
			for _, entry := range logger.GetLogs(30, "DEBUG") {
				if strings.Contains(entry, "serve node snapshot phases: trace="+trace.ID+" ") {
					log = entry
					break
				}
			}
			if !strings.Contains(log, "phase="+tc.phase+" result="+tc.outcome) || strings.Contains(log, "private write failure text") {
				t.Fatalf("unexpected correlated phase record: %q", log)
			}
			if tc.name == "canceled" {
				if !strings.Contains(log, "online_tree_ms=missing encode_ms=missing compress_write_ms=missing") {
					t.Fatalf("unreached phases appeared measured: %q", log)
				}
			} else if strings.Contains(log, "json_write_input_bytes=missing") || strings.Contains(log, "compress_write_ms=missing") {
				t.Fatalf("response discarded partial timing or input bytes: %q", log)
			}
			if tc.name == "gzip" && !strings.Contains(log, "gzip=true") {
				t.Fatalf("sample did not include the gzip writer: %q", log)
			}
		})
	}
}
