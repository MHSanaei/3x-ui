package xray

import (
	"strings"
	"time"

	corelog "github.com/xtls/xray-core/common/log"
	"github.com/xtls/xray-core/common/serial"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
)

type libraryLogSink struct {
	debug   func(...any)
	info    func(...any)
	warning func(...any)
	error   func(...any)
}

func defaultLibraryLogSink() libraryLogSink {
	return libraryLogSink{
		debug:   logger.Debug,
		info:    logger.Info,
		warning: logger.Warning,
		error:   logger.Error,
	}
}

// LibraryLogHandler forwards embedded xray-core logs into internal/logger.
// It omits SeverityLogger so internal/logger enforces per-backend levels.
type LibraryLogHandler struct {
	coalescer *logger.WarningCoalescer
	now       func() time.Time
	sink      libraryLogSink
}

func NewLibraryLogHandler() *LibraryLogHandler {
	return &LibraryLogHandler{
		coalescer: logger.NewWarningCoalescer(),
		now:       time.Now,
		sink:      defaultLibraryLogSink(),
	}
}

func RegisterLibraryLogHandler() {
	corelog.RegisterHandler(NewLibraryLogHandler())
}

func (h *LibraryLogHandler) Handle(msg corelog.Message) {
	if h == nil || msg == nil {
		return
	}
	switch m := msg.(type) {
	case *corelog.AccessMessage, *corelog.DNSLog:
		// Keep user traffic and DNS logs out of the panel log stream.
		return
	case *corelog.GeneralMessage:
		if m == nil {
			return
		}
		text := strings.TrimSpace(serial.ToString(m.Content))
		if text == "" {
			return
		}
		switch m.Severity {
		case corelog.Severity_Error:
			h.sink.error(text)
		case corelog.Severity_Warning:
			emit, suppressed := h.coalescer.Allow(text, h.now())
			if !emit {
				return
			}
			h.sink.warning(logger.FormatCoalescedWarning(text, suppressed))
		case corelog.Severity_Info:
			h.sink.info(text)
		default:
			h.sink.debug(text)
		}
	default:
		text := strings.TrimSpace(msg.String())
		if text != "" {
			h.sink.debug(text)
		}
	}
}
