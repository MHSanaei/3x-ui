package service

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
)

var (
	// Failures deliberately carry no subscription details.
	ErrHappLinkUnavailable = errors.New("happ link unavailable")
	ErrHappSourceTooLong   = errors.New("happ subscription source exceeds 8192 bytes")
)

type HappLinkResult struct {
	EncryptedLink string `json:"encryptedLink" example:"happ://crypt5/example"`
}

type HappLinkGenerator interface {
	Generate(context.Context, int, string) (HappLinkResult, error)
}

// HappService generates one local encrypted link per action and does not retain results.
type HappService struct {
	clientService  *ClientService
	settingService *SettingService
	encrypt        func(string) (string, error)
}

func NewHappService(clientService *ClientService, settingService *SettingService) *HappService {
	return &HappService{
		clientService:  clientService,
		settingService: settingService,
		encrypt:        encryptHappLink,
	}
}

func (s *HappService) Generate(ctx context.Context, clientID int, host string) (HappLinkResult, error) {
	started := time.Now()
	correlationID := uuid.NewString()
	flow := encryptedImportFlow{
		clients: s.clientService, settings: s.settingService,
		gate: s.gateFailureReason, encrypt: s.encrypt, sourceTooLong: ErrHappSourceTooLong,
		fail: func(reason, detail, source, subID string) error {
			return s.fail(clientID, reason, started, correlationID, detail, source, subID)
		},
	}
	link, err := flow.generate(ctx, clientID, host)
	if err != nil {
		return HappLinkResult{}, err
	}
	return HappLinkResult{EncryptedLink: link}, nil
}

func (s *HappService) gateFailureReason() string {
	if s.settingService == nil {
		return "service_unavailable"
	}
	enabled, err := s.settingService.GetHappLinkEnable()
	if err != nil {
		return "settings_unavailable"
	}
	if !enabled {
		return "integration_disabled"
	}
	return ""
}

var happSensitiveDetailToken = regexp.MustCompile(`(?i)(?:[a-z][a-z0-9+.-]*://\S+|(?:token|secret|password|passwd|credential|authorization|bearer|api[_-]?key|cookie|session)\s*(?:=|:)\s*\S+)`)

func (s *HappService) fail(clientID int, reason string, started time.Time, correlationID, detail, source, subID string) error {
	logger.Warningf("component=happ_link operation=generate outcome=failure client_id=%d reason=%s elapsed_ms=%d correlation_id=%s detail=%s",
		clientID, reason, time.Since(started).Milliseconds(), correlationID, sanitizeHappDetail(detail, source, subID))
	return ErrHappLinkUnavailable
}

func sanitizeHappDetail(detail, source, subID string) string {
	if source != "" {
		detail = strings.ReplaceAll(detail, source, "[redacted]")
	}
	if subID != "" {
		detail = strings.ReplaceAll(detail, subID, "[redacted]")
	}
	detail = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, detail)
	detail = happSensitiveDetailToken.ReplaceAllString(detail, "[redacted]")
	runes := []rune(detail)
	if len(runes) > 160 {
		detail = string(runes[:160])
	}
	return detail
}
