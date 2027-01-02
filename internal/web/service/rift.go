package service

import (
	"crypto/ed25519"
	"errors"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/util/rift"
)

var ErrRiftLinkUnavailable = errors.New("rift link unavailable")

// RiftLinkResult carries the Rift deep links and optional compact RSK1 key for a client.
type RiftLinkResult struct {
	AddLink     string `json:"addLink" example:"rift://add?url=https%3A%2F%2Fsub.example.com%2Fsub%2Fabc123&name=MyVPN"`
	RskEnabled  bool   `json:"rskEnabled" example:"true"`
	RskKey      string `json:"rskKey,omitempty" example:"RSK1-AQAA..."`
	RskDeepLink string `json:"rskDeepLink,omitempty" example:"rift://key/RSK1-AQAA..."`
	RskError    string `json:"rskError,omitempty" example:""`
}

// RiftRegenerateKeyResult is returned after rotating the panel's RIFT1 Ed25519 signing keypair.
type RiftRegenerateKeyResult struct {
	PublicKey string `json:"publicKey" example:"ebVWLr_mVPlAeLES6KmLp5AfhTrmlb7X4OORCa0ElmQ"`
}

// RiftRegenerateAuthSecretResult is returned after rotating the panel's X-Rift-Key-Auth HMAC secret.
type RiftRegenerateAuthSecretResult struct {
	HasAuthSecret bool `json:"hasAuthSecret" example:"true"`
}

// RiftPreviewResult reports validation results, exact HTTP headers, and config payload metrics.
type RiftPreviewResult struct {
	Valid            bool              `json:"valid" example:"true"`
	Error            string            `json:"error,omitempty" example:""`
	Headers          map[string]string `json:"headers"`
	ConfigBytes      int               `json:"configBytes" example:"128"`
	ConfigBase64Len  int               `json:"configBase64Len" example:"179"`
	DeliveryResolved string            `json:"deliveryResolved" example:"inline"`
	ConfigJSON       string            `json:"configJson,omitempty" example:"{\"version\":1}"`
}

// RiftLinkService builds rift://add and RSK1-... links for a panel client.
type RiftLinkService struct {
	clientService  *ClientService
	settingService *SettingService
}

func NewRiftLinkService(clientService *ClientService, settingService *SettingService) *RiftLinkService {
	return &RiftLinkService{
		clientService:  clientService,
		settingService: settingService,
	}
}

func (s *RiftLinkService) Generate(clientID int, host string) (RiftLinkResult, error) {
	if s.clientService == nil || s.settingService == nil {
		return RiftLinkResult{}, ErrRiftLinkUnavailable
	}
	client, err := s.clientService.GetByID(clientID)
	if err != nil || client == nil || strings.TrimSpace(client.SubID) == "" {
		return RiftLinkResult{}, ErrRiftLinkUnavailable
	}
	settings, err := s.settingService.GetDefaultSettings(host)
	if err != nil {
		return RiftLinkResult{}, ErrRiftLinkUnavailable
	}
	values, ok := settings.(map[string]any)
	if !ok {
		return RiftLinkResult{}, ErrRiftLinkUnavailable
	}
	subEnable, _ := values["subEnable"].(bool)
	subURI, _ := values["subURI"].(string)
	if !subEnable || strings.TrimSpace(subURI) == "" {
		return RiftLinkResult{}, ErrRiftLinkUnavailable
	}

	primaryURL := subURI + client.SubID
	subTitle, _ := s.settingService.GetSubTitle()
	res := RiftLinkResult{
		AddLink: rift.FormatRiftAddDeepLink(primaryURL, subTitle),
	}

	rskEnabled, _ := s.settingService.GetSubRiftRskEnable()
	res.RskEnabled = rskEnabled
	if !rskEnabled {
		return res, nil
	}

	if err := rift.ValidatePublicHTTPSURL(primaryURL); err != nil {
		res.RskError = "RSK1 requires a public https:// subscription URL (configure Subscription URI with https:// when terminating TLS behind a reverse proxy)"
		return res, nil
	}

	endpoints := []string{primaryURL}
	mirrorsRaw, _ := s.settingService.GetSubRiftRskMirrors()
	for _, line := range strings.Split(mirrorsRaw, "\n") {
		if len(endpoints) >= rift.MaxRSKEndpoints {
			break
		}
		m := strings.TrimSpace(line)
		if m == "" {
			continue
		}
		if !strings.HasSuffix(m, "/") {
			m += "/"
		}
		mirrorURL := m + client.SubID
		if err := rift.ValidatePublicHTTPSURL(mirrorURL); err != nil {
			res.RskError = "RSK1 mirror URL is not a valid public https:// URL"
			return res, nil
		}
		endpoints = append(endpoints, mirrorURL)
	}

	hideCfg, _ := s.settingService.GetSubRiftHideConfig()
	hideOrigin, _ := s.settingService.GetSubRiftRskHideOrigin()
	sealedEnabled, _ := s.settingService.GetSubRiftSealedEnable()
	requireSeal, _ := s.settingService.GetSubRiftSealedRequire()
	pinPub, _ := s.settingService.GetSubRiftRskPinPubKey()
	hint, _ := s.settingService.GetSubRiftRskHint()

	var authSecret []byte
	if secretB64, _ := s.settingService.GetSubRiftAuthSecret(); strings.TrimSpace(secretB64) != "" {
		b, derr := rift.DecodeBase64Flexible(secretB64)
		if derr != nil || len(b) != rift.RSKAuthSecretLen {
			res.RskError = "configured Rift auth secret is invalid; regenerate it in Rift Security settings"
			return res, nil
		}
		authSecret = b
	}

	var serverPub []byte
	if pinPub {
		if pubB64, _ := s.settingService.GetSubRiftEd25519PublicKey(); strings.TrimSpace(pubB64) != "" {
			b, derr := rift.DecodeBase64Flexible(pubB64)
			if derr != nil || len(b) != ed25519.PublicKeySize {
				res.RskError = "configured Rift Ed25519 public key is invalid; regenerate the keypair in Rift Security settings"
				return res, nil
			}
			serverPub = b
		}
	}

	rskKey, err := rift.EncodeRSK1(rift.RSKPayload{
		Endpoints:    endpoints,
		HideConfig:   hideCfg,
		HideOrigin:   hideOrigin,
		RequireSeal:  sealedEnabled && requireSeal,
		AuthSecret:   authSecret,
		ServerPubKey: serverPub,
		Hint:         hint,
	})
	if err != nil {
		res.RskError = err.Error()
		return res, nil
	}
	res.RskKey = rskKey
	res.RskDeepLink = rift.FormatRSK1DeepLink(rskKey)
	return res, nil
}
