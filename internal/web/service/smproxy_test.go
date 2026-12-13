package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/smproxy"
)

func TestSMProxySourceAndEncryptionLifecycle(t *testing.T) {
	for _, mode := range []string{"ordinary", "disabled gate", "disabled subscription", "source changed", "gate changed", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			initHappTestDB(t)
			client := seedHappClient(t, "synthetic-token")
			configureHappSubscription(t, true, "https://example.com/sub/")
			settings := &SettingService{}
			if err := settings.saveSetting("subSMProxyLinkEnable", "true"); err != nil {
				t.Fatal(err)
			}
			s := NewSMProxyService(&ClientService{}, settings)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch mode {
			case "disabled gate":
				_ = settings.saveSetting("subSMProxyLinkEnable", "false")
			case "disabled subscription":
				configureHappSubscription(t, false, "https://example.com/sub/")
			case "source changed":
				s.encrypt = func(string) (string, error) {
					err := database.GetDB().Model(&model.ClientRecord{}).Where("id = ?", client.Id).Update("sub_id", "new-token").Error
					return "synthetic", err
				}
			case "gate changed":
				s.encrypt = func(string) (string, error) {
					err := settings.saveSetting("subSMProxyLinkEnable", "false")
					return "synthetic", err
				}
			case "cancelled":
				cancel()
			}
			got, err := s.Generate(ctx, client.Id, "example.com")
			if mode == "ordinary" {
				if err != nil || !strings.HasPrefix(got.EncryptedLink, "smproxy://crypt2/") || strings.Contains(got.EncryptedLink, client.SubID) {
					t.Fatalf("encrypted result: %v", err)
				}
			} else if err == nil || got.EncryptedLink != "" {
				t.Fatal("stale or disabled source accepted")
			}
		})
	}
}

func TestSMProxyPersistedSettings(t *testing.T) {
	initHappTestDB(t)
	s := &SettingService{}
	initial, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if initial.SubSMProxyAutoDetect || initial.SubSMProxyLinkEnable || initial.SubSMProxyHeaders != "[]" {
		t.Fatal("unsafe integration defaults")
	}
	initial.SubSMProxyAutoDetect = true
	initial.SubSMProxyLinkEnable = true
	initial.SubSMProxyHeaders = `[{"name":"s-dns","value":"off"}]`
	if err = s.UpdateAllSetting(initial, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetAllSetting()
	if err != nil || !got.SubSMProxyAutoDetect || !got.SubSMProxyLinkEnable || got.SubSMProxyHeaders != initial.SubSMProxyHeaders {
		t.Fatal("settings did not round-trip")
	}
	defaults, err := s.GetDefaultSettings("example.com")
	if err != nil || defaults.(map[string]any)["subSMProxyLinkEnable"] != true {
		t.Fatal("client modal gate not forwarded")
	}
}

func TestSMProxyEncryptionFailureLogsReasonWithoutSubscriptionDetails(t *testing.T) {
	initHappTestDB(t)
	client := seedHappClient(t, "synthetic-private-token")
	configureHappSubscription(t, true, "https://synthetic.example/private-source/")
	settings := &SettingService{}
	if err := settings.saveSetting("subSMProxyLinkEnable", "true"); err != nil {
		t.Fatal(err)
	}
	svc := NewSMProxyService(&ClientService{}, settings)
	svc.encrypt = func(source string) (string, error) {
		return "", errors.New(source + " password=synthetic-secret smproxy://crypt2/synthetic-payload")
	}
	result, err := svc.Generate(context.Background(), client.Id, "synthetic.example")
	if !errors.Is(err, smproxy.ErrLink) || result.EncryptedLink != "" {
		t.Fatalf("failure result=%v error=%v", result, err)
	}
	logs := logger.GetLogs(1, "WARNING")
	if len(logs) != 1 {
		t.Fatalf("missing failure diagnostic: %v", logs)
	}
	for _, want := range []string{"component=smproxy_link", "reason=encryption", "elapsed_ms=", "correlation_id="} {
		if !strings.Contains(logs[0], want) {
			t.Fatalf("diagnostic missing %q: %s", want, logs[0])
		}
	}
	for _, secret := range []string{"synthetic.example", "private-source", "synthetic-private-token", "synthetic-secret", "synthetic-payload"} {
		if strings.Contains(logs[0], secret) {
			t.Fatalf("diagnostic leaked %q", secret)
		}
	}
}
