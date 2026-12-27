package xray

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/op/go-logging"
	corelog "github.com/xtls/xray-core/common/log"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
)

type discardCoreLogHandler struct{}

func (discardCoreLogHandler) Handle(corelog.Message) {}

type customCoreMessage string

func (m customCoreMessage) String() string { return string(m) }

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type recordedLog struct {
	level string
	msg   string
}

func newRecordingHandler(t *testing.T, clock *testClock) (*LibraryLogHandler, *[]recordedLog, *sync.Mutex) {
	t.Helper()
	var mu sync.Mutex
	var logs []recordedLog
	record := func(level string) func(...any) {
		return func(args ...any) {
			mu.Lock()
			logs = append(logs, recordedLog{level: level, msg: fmt.Sprint(args...)})
			mu.Unlock()
		}
	}
	coalescer := logger.NewWarningCoalescer(logger.WarningCoalescerConfig{
		Interval: 10 * time.Minute,
		MaxKeys:  16,
		IdleTTL:  time.Hour,
		Now:      clock.Now,
	})
	h := NewLibraryLogHandler(coalescer)
	h.sink = libraryLogSink{
		debug:   record("DEBUG"),
		info:    record("INFO"),
		warning: record("WARNING"),
		error:   record("ERROR"),
	}
	return h, &logs, &mu
}

func syntheticShadowsocksWSInbound(t *testing.T) []byte {
	t.Helper()
	key := base64.StdEncoding.EncodeToString(make([]byte, 16))
	payload := map[string]any{
		"listen":   "127.0.0.1",
		"port":     10080,
		"protocol": "shadowsocks",
		"settings": map[string]any{
			"method":   "2022-blake3-aes-128-gcm",
			"password": key,
			"network":  "tcp,udp",
		},
		"streamSettings": map[string]any{
			"network": "ws",
			"wsSettings": map[string]any{
				"path": "/ws",
			},
		},
		"tag": "ss-ws-test",
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal synthetic inbound: %v", err)
	}
	return raw
}

type capturedCoreWriter struct {
	mu    sync.Mutex
	lines []string
	want  int
	done  chan struct{}
	once  sync.Once
}

func (w *capturedCoreWriter) Write(s string) error {
	w.mu.Lock()
	w.lines = append(w.lines, s)
	reached := w.want > 0 && len(w.lines) >= w.want
	w.mu.Unlock()
	if reached {
		w.once.Do(func() { close(w.done) })
	}
	return nil
}

func (w *capturedCoreWriter) Close() error { return nil }

func TestEmbeddedXrayWarningsBeforeHandlerRegistration(t *testing.T) {
	captured := &capturedCoreWriter{want: 6, done: make(chan struct{})}
	defaultHandler := corelog.NewLogger(func() corelog.Writer { return captured })
	t.Cleanup(func() {
		corelog.RegisterHandler(discardCoreLogHandler{})
		if closer, ok := defaultHandler.(io.Closer); ok {
			_ = closer.Close()
		}
	})
	corelog.RegisterHandler(defaultHandler)

	raw := syntheticShadowsocksWSInbound(t)
	before := len(logger.GetLogs(10240, "debug"))
	for range 3 {
		if err := ValidateInboundConfig(raw, true); err != nil {
			t.Fatalf("ValidateInboundConfig: %v", err)
		}
	}

	select {
	case <-captured.done:
	case <-time.After(2 * time.Second):
		captured.mu.Lock()
		got := len(captured.lines)
		captured.mu.Unlock()
		t.Fatalf("timed out waiting for 6 raw core warnings, got %d", got)
	}

	after := len(logger.GetLogs(10240, "debug"))
	if after != before {
		t.Fatalf("expected unregistered core log handler to bypass panel logger, got %d new log entries", after-before)
	}

	captured.mu.Lock()
	lines := slices.Clone(captured.lines)
	captured.mu.Unlock()
	var ssCount, wsCount int
	for _, line := range lines {
		if strings.Contains(line, "Shadowsocks (with no Forward Secrecy, etc.) is deprecated") {
			ssCount++
		}
		if strings.Contains(line, "WebSocket transport (with ALPN http/1.1, etc.) is deprecated") {
			wsCount++
		}
	}
	if ssCount != 3 || wsCount != 3 {
		t.Fatalf("expected 3 Shadowsocks and 3 WebSocket raw warnings, got ss=%d ws=%d; lines=%q", ssCount, wsCount, lines)
	}
}

func TestEmbeddedXrayWarningsCoalescedInPanelLogger(t *testing.T) {
	t.Cleanup(func() { corelog.RegisterHandler(discardCoreLogHandler{}) })
	clock := &testClock{now: time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)}
	handler := NewLibraryLogHandler(logger.NewWarningCoalescer(logger.WarningCoalescerConfig{
		Interval: 10 * time.Minute,
		MaxKeys:  64,
		IdleTTL:  time.Hour,
		Now:      clock.Now,
	}))
	corelog.RegisterHandler(handler)

	if got := corelog.GetSeverity(); got != corelog.Severity_Debug {
		t.Fatalf("corelog.GetSeverity() = %v, want Severity_Debug", got)
	}

	raw := syntheticShadowsocksWSInbound(t)
	before := logger.GetLogs(10240, "debug")
	for range 5 {
		if err := ValidateInboundConfig(raw, true); err != nil {
			t.Fatalf("ValidateInboundConfig: %v", err)
		}
	}
	afterFirst := logger.GetLogs(10240, "debug")
	addedFirst := afterFirst[:len(afterFirst)-len(before)]

	var ssCount, wsCount int
	for _, entry := range addedFirst {
		if !strings.Contains(entry, " WARNING - ") {
			t.Errorf("unexpected non-WARNING entry: %q", entry)
		}
		if strings.Contains(entry, "XRAY-LIB:") {
			t.Errorf("entry must not include artificial XRAY-LIB prefix: %q", entry)
		}
		if strings.Contains(entry, "Shadowsocks (with no Forward Secrecy, etc.) is deprecated") {
			ssCount++
		}
		if strings.Contains(entry, "WebSocket transport (with ALPN http/1.1, etc.) is deprecated") {
			wsCount++
		}
	}
	if ssCount != 1 || wsCount != 1 {
		t.Fatalf("first burst got ss=%d ws=%d, want 1 each; added=%q", ssCount, wsCount, addedFirst)
	}

	clock.Advance(10 * time.Minute)
	if err := ValidateInboundConfig(raw, true); err != nil {
		t.Fatalf("ValidateInboundConfig after interval: %v", err)
	}
	afterSecond := logger.GetLogs(10240, "debug")
	addedSecond := afterSecond[:len(afterSecond)-len(afterFirst)]

	var ssSummary, wsSummary int
	for _, entry := range addedSecond {
		if !strings.Contains(entry, "(suppressed 4 repeats)") {
			t.Errorf("expected repeat summary suffix, got %q", entry)
		}
		if strings.Contains(entry, "Shadowsocks (with no Forward Secrecy, etc.) is deprecated") {
			ssSummary++
		}
		if strings.Contains(entry, "WebSocket transport (with ALPN http/1.1, etc.) is deprecated") {
			wsSummary++
		}
	}
	if ssSummary != 1 || wsSummary != 1 {
		t.Fatalf("post-interval got ss=%d ws=%d, want 1 each; added=%q", ssSummary, wsSummary, addedSecond)
	}
}

func TestLibraryLogHandler_LevelsAndFiltering(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)}
	h, logs, mu := newRecordingHandler(t, clock)

	var nilGeneral *corelog.GeneralMessage
	h.Handle(nil)
	h.Handle(nilGeneral)
	h.Handle(&corelog.AccessMessage{From: "192.0.2.1:1234", To: "example.com:443", Status: corelog.AccessAccepted})
	h.Handle(&corelog.DNSLog{Server: "1.1.1.1", Domain: "example.com", Status: corelog.DNSQueried})
	h.Handle(&corelog.GeneralMessage{Severity: corelog.Severity_Warning, Content: "   \n\t  "})
	h.Handle(&corelog.GeneralMessage{Severity: corelog.Severity_Debug, Content: "dbg msg"})
	h.Handle(&corelog.GeneralMessage{Severity: corelog.Severity_Info, Content: "info msg"})
	h.Handle(&corelog.GeneralMessage{Severity: corelog.Severity_Unknown, Content: "unknown msg"})
	h.Handle(customCoreMessage("custom msg"))
	h.Handle(&corelog.GeneralMessage{Severity: corelog.Severity_Error, Content: "err msg"})
	h.Handle(&corelog.GeneralMessage{Severity: corelog.Severity_Error, Content: "err msg"})
	h.Handle(&corelog.GeneralMessage{Severity: corelog.Severity_Warning, Content: "warn msg"})
	h.Handle(&corelog.GeneralMessage{Severity: corelog.Severity_Warning, Content: "warn msg"})
	clock.Advance(10 * time.Minute)
	h.Handle(&corelog.GeneralMessage{Severity: corelog.Severity_Warning, Content: "warn msg"})

	want := []recordedLog{
		{level: "DEBUG", msg: "dbg msg"},
		{level: "INFO", msg: "info msg"},
		{level: "DEBUG", msg: "unknown msg"},
		{level: "DEBUG", msg: "custom msg"},
		{level: "ERROR", msg: "err msg"},
		{level: "ERROR", msg: "err msg"},
		{level: "WARNING", msg: "warn msg"},
		{level: "WARNING", msg: "warn msg (suppressed 1 repeat)"},
	}

	mu.Lock()
	got := slices.Clone(*logs)
	mu.Unlock()
	if !slices.Equal(got, want) {
		t.Fatalf("recorded logs =\n%#v\nwant\n%#v", got, want)
	}
}

func TestLibraryLogHandler_PreservesBackendLevels(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XUI_LOG_FOLDER", dir)
	t.Cleanup(logger.CloseLogger)
	t.Cleanup(func() { corelog.RegisterHandler(discardCoreLogHandler{}) })

	// Console level ERROR must not block lower levels from reaching 3xui.log or GetLogs.
	logger.InitLogger(logging.ERROR)
	RegisterLibraryLogHandler()

	corelog.Record(&corelog.GeneralMessage{Severity: corelog.Severity_Debug, Content: "lib-level-debug"})
	corelog.Record(&corelog.GeneralMessage{Severity: corelog.Severity_Info, Content: "lib-level-info"})
	corelog.Record(&corelog.GeneralMessage{Severity: corelog.Severity_Warning, Content: "lib-level-warning"})
	corelog.Record(&corelog.GeneralMessage{Severity: corelog.Severity_Error, Content: "lib-level-error"})

	content, err := os.ReadFile(filepath.Join(dir, "3xui.log"))
	if err != nil {
		t.Fatalf("read 3xui.log: %v", err)
	}
	fileText := string(content)
	for _, want := range []string{
		"DEBUG - lib-level-debug",
		"INFO - lib-level-info",
		"WARNING - lib-level-warning",
		"ERROR - lib-level-error",
	} {
		if !strings.Contains(fileText, want) {
			t.Errorf("3xui.log missing %q; got:\n%s", want, fileText)
		}
	}

	errOnly := strings.Join(logger.GetLogs(50, "error"), "\n")
	if !strings.Contains(errOnly, "lib-level-error") {
		t.Errorf("GetLogs(error) missing lib-level-error")
	}
	if strings.Contains(errOnly, "lib-level-warning") || strings.Contains(errOnly, "lib-level-debug") {
		t.Errorf("GetLogs(error) leaked lower-severity entries: %s", errOnly)
	}
}

func TestLibraryLogHandler_DoesNotAffectChildLogWriter(t *testing.T) {
	t.Cleanup(func() { corelog.RegisterHandler(discardCoreLogHandler{}) })
	RegisterLibraryLogHandler()

	lw := NewLogWriter()
	before := logger.GetLogs(10240, "debug")
	const line = "2026/12/27 12:00:00.000000 [Warning] child repeated warning\n"
	for range 3 {
		if _, err := lw.Write([]byte(line)); err != nil {
			t.Fatalf("LogWriter.Write: %v", err)
		}
	}
	after := logger.GetLogs(10240, "debug")
	added := after[:len(after)-len(before)]

	var count int
	for _, entry := range added {
		if strings.Contains(entry, "WARNING - XRAY: child repeated warning") {
			count++
		}
	}
	if count != 3 {
		t.Fatalf("child LogWriter emitted %d warnings, want 3; added=%q", count, added)
	}
}

func TestLibraryLogHandler_ConcurrentHandle(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)}
	h, _, _ := newRecordingHandler(t, clock)

	const workers, iterations = 8, 100
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func() {
			defer wg.Done()
			for i := range iterations {
				h.Handle(&corelog.GeneralMessage{
					Severity: corelog.Severity_Warning,
					Content:  fmt.Sprintf("concurrent-warn-%d", (w+i)%8),
				})
				h.Handle(&corelog.GeneralMessage{
					Severity: corelog.Severity_Error,
					Content:  "concurrent-err",
				})
			}
		}()
	}
	wg.Wait()
}
