package service

import (
	"context"
	"errors"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// encryptedImportFlow keeps source resolution and stale-result checks identical for local import formats.
type encryptedImportFlow struct {
	clients       *ClientService
	settings      *SettingService
	gate          func() string
	encrypt       func(string) (string, error)
	fail          func(reason, detail, source, subID string) error
	sourceTooLong error
}

func (f encryptedImportFlow) source(clientID int, host string) (string, *model.ClientRecord, string) {
	if f.clients == nil || f.settings == nil {
		return "", nil, "service_unavailable"
	}
	client, err := f.clients.GetByID(clientID)
	if err != nil {
		return "", nil, "client_unavailable"
	}
	settings, err := f.settings.GetDefaultSettings(host)
	if err != nil {
		return "", client, "settings_unavailable"
	}
	values, ok := settings.(map[string]any)
	if !ok {
		return "", client, "settings_unavailable"
	}
	subEnable, enabled := values["subEnable"].(bool)
	subURI, hasURI := values["subURI"].(string)
	if !enabled || !subEnable || !hasURI || subURI == "" || client.SubID == "" {
		return "", client, "source_unavailable"
	}
	return subURI + client.SubID, client, ""
}

func (f encryptedImportFlow) generate(ctx context.Context, clientID int, host string) (string, error) {
	if reason := f.gate(); reason != "" {
		return "", f.fail(reason, "generation unavailable", "", "")
	}
	if ctx.Err() != nil {
		return "", f.fail("request_cancelled", "request cancelled", "", "")
	}
	source, client, reason := f.source(clientID, host)
	if reason != "" {
		return "", f.fail(reason, "source unavailable", "", "")
	}
	if f.encrypt == nil {
		return "", f.fail("service_unavailable", "encryption unavailable", "", "")
	}
	link, err := f.encrypt(source)
	if err != nil {
		if f.sourceTooLong != nil && errors.Is(err, f.sourceTooLong) {
			_ = f.fail("source_too_long", "source exceeds application byte limit", "", "")
			return "", f.sourceTooLong
		}
		return "", f.fail("encryption", err.Error(), source, client.SubID)
	}
	if ctx.Err() != nil {
		return "", f.fail("request_cancelled", "request cancelled", "", "")
	}
	current, _, reason := f.source(clientID, host)
	if reason != "" || current != source {
		return "", f.fail("source_changed", "source changed before response", "", "")
	}
	if reason := f.gate(); reason != "" {
		return "", f.fail(reason, "generation unavailable", "", "")
	}
	return link, nil
}
