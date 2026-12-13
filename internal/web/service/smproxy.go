package service

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/smproxy"
)

type SMProxyLinkResult struct {
	EncryptedLink string `json:"encryptedLink" example:"smproxy://crypt2/example"`
}
type SMProxyLinkGenerator interface {
	Generate(context.Context, int, string) (SMProxyLinkResult, error)
}

type SMProxyService struct {
	client   *ClientService
	settings *SettingService
	encrypt  func(string) (string, error)
}

func NewSMProxyService(c *ClientService, s *SettingService) *SMProxyService {
	return &SMProxyService{client: c, settings: s, encrypt: smproxy.EncryptImportURL}
}

func (s *SMProxyService) gateFailureReason() string {
	if s == nil || s.settings == nil {
		return "service_unavailable"
	}
	enabled, err := s.settings.GetSubSMProxyLinkEnable()
	if err != nil {
		return "settings_unavailable"
	}
	if !enabled {
		return "integration_disabled"
	}
	return ""
}

func (s *SMProxyService) Generate(ctx context.Context, id int, host string) (SMProxyLinkResult, error) {
	started, correlationID := time.Now(), uuid.NewString()
	fail := func(reason, _, _, _ string) error {
		logger.Warningf("component=smproxy_link operation=generate outcome=failure reason=%s elapsed_ms=%d correlation_id=%s", reason, time.Since(started).Milliseconds(), correlationID)
		if reason == "request_cancelled" && ctx.Err() != nil {
			return ctx.Err()
		}
		return smproxy.ErrLink
	}
	if s == nil {
		return SMProxyLinkResult{}, fail("service_unavailable", "", "", "")
	}
	flow := encryptedImportFlow{clients: s.client, settings: s.settings, gate: s.gateFailureReason, encrypt: s.encrypt, fail: fail}
	link, err := flow.generate(ctx, id, host)
	if err != nil {
		return SMProxyLinkResult{}, err
	}
	return SMProxyLinkResult{EncryptedLink: link}, nil
}
