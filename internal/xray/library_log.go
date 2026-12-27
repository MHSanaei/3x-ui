package xray

import (
	"strings"

	corelog "github.com/xtls/xray-core/common/log"
	"github.com/xtls/xray-core/common/serial"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
)

const libraryLogSource = "xray-core"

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
	sink      libraryLogSink
}

func NewLibraryLogHandler(coalescer *logger.WarningCoalescer) *LibraryLogHandler {
	if coalescer == nil {
		coalescer = logger.NewWarningCoalescer(logger.WarningCoalescerConfig{})
	}
	return &LibraryLogHandler{
		coalescer: coalescer,
		sink:      defaultLibraryLogSink(),
	}
}

func RegisterLibraryLogHandler() {
	corelog.RegisterHandler(NewLibraryLogHandler(nil))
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
			emit, suppressed := h.coalescer.Allow(libraryLogSource, "WARNING", text)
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
