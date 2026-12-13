package service

import (
	"context"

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

func (s *SMProxyService) source(id int, host string) (string, error) {
	if s == nil || s.client == nil || s.settings == nil || id < 1 {
		return "", smproxy.ErrLink
	}
	enabled, err := s.settings.GetSubSMProxyLinkEnable()
	if err != nil || !enabled {
		return "", smproxy.ErrLink
	}
	client, err := s.client.GetByID(id)
	if err != nil || client.SubID == "" {
		return "", smproxy.ErrLink
	}
	values, err := s.settings.GetDefaultSettings(host)
	if err != nil {
		return "", smproxy.ErrLink
	}
	settings, ok := values.(map[string]any)
	if !ok {
		return "", smproxy.ErrLink
	}
	on, _ := settings["subEnable"].(bool)
	base, _ := settings["subURI"].(string)
	if !on || base == "" {
		return "", smproxy.ErrLink
	}
	return base + client.SubID, nil
}

func (s *SMProxyService) Generate(ctx context.Context, id int, host string) (SMProxyLinkResult, error) {
	if err := ctx.Err(); err != nil {
		return SMProxyLinkResult{}, err
	}
	source, err := s.source(id, host)
	if err != nil || s.encrypt == nil {
		return SMProxyLinkResult{}, smproxy.ErrLink
	}
	link, err := s.encrypt(source)
	if err != nil {
		return SMProxyLinkResult{}, smproxy.ErrLink
	}
	if err := ctx.Err(); err != nil {
		return SMProxyLinkResult{}, err
	}
	current, err := s.source(id, host)
	if err != nil || current != source {
		return SMProxyLinkResult{}, smproxy.ErrLink
	}
	return SMProxyLinkResult{EncryptedLink: link}, nil
}
