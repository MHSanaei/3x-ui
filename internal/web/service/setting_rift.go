package service

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/rift"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
)

// RiftSubSettings carries all Rift settings loaded atomically for a subscription request.
type RiftSubSettings struct {
	AutoDetect           bool
	UserAgentRegex       string
	ResponseFormat       string
	ConfigDelivery       string
	ConfigExternalURL    string
	HideConfig           bool
	PingConcurrency      int
	PingConcurrencyScope string
	Announce             string
	AnnounceURL          string
	SupportURL           string
	WebPageURL           string
	UpdateInterval       string
	DefaultMode          string
	RoutingEnable        string
	ConfigJSON           string
	EmojiTriggers        string
	SealedEnable         bool
	SealedRequire        bool
	SealedTTL            int
	Ed25519PrivKey       string
	AuthSecret           string
}

var riftSubSettingKeys = []string{
	"subRiftAutoDetect", "subRiftUserAgentRegex", "subRiftResponseFormat",
	"subRiftConfigDelivery", "subRiftConfigExternalUrl", "subRiftHideConfig",
	"subRiftPingConcurrency", "subRiftPingConcurrencyScope", "subRiftAnnounce",
	"subRiftAnnounceUrl", "subRiftSupportUrl", "subRiftWebPageUrl",
	"subRiftUpdateInterval", "subRiftDefaultMode", "subRiftRoutingEnable",
	"subRiftConfigJson", "subRiftEmojiTriggers", "subRiftSealedEnable",
	"subRiftSealedRequire", "subRiftSealedTTL", "subRiftEd25519PrivateKey",
	"subRiftAuthSecret",
}

// GetSubRiftSettingsWithContext loads Rift subscription settings honoring ctx cancellation.
// Uses the warm settingsCache fast-path when AutoDetect is cached false to avoid DB hits.
func (s *SettingService) GetSubRiftSettingsWithContext(ctx context.Context) (RiftSubSettings, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return RiftSubSettings{}, err
	}
	db := database.GetDB()
	if db == nil {
		return RiftSubSettings{}, gorm.ErrInvalidDB
	}
	if entry, _, ok := settingsCache.lookup(db, "subRiftAutoDetect", time.Now()); ok {
		raw := defaultValueMap["subRiftAutoDetect"]
		if entry.found && entry.value != "" {
			raw = entry.value
		}
		if enabled, err := strconv.ParseBool(raw); err == nil && !enabled {
			return RiftSubSettings{}, nil
		}
	}

	var rows []model.Setting
	if err := db.WithContext(ctx).Select("key", "value").Where("key IN ?", riftSubSettingKeys).Order("id").Find(&rows).Error; err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return RiftSubSettings{}, ctxErr
		}
		return RiftSubSettings{}, err
	}
	if err := ctx.Err(); err != nil {
		return RiftSubSettings{}, err
	}

	values := make(map[string]string, len(riftSubSettingKeys))
	for _, row := range rows {
		if _, exists := values[row.Key]; !exists {
			values[row.Key] = row.Value
		}
	}
	getStr := func(key string) string {
		if v, exists := values[key]; exists {
			return v
		}
		return defaultValueMap[key]
	}
	getBool := func(key string) (bool, error) {
		return strconv.ParseBool(effectiveSettingValue(key, getStr(key)))
	}
	getInt := func(key string) (int, error) {
		return strconv.Atoi(effectiveSettingValue(key, getStr(key)))
	}

	autoDetect, err := getBool("subRiftAutoDetect")
	if err != nil {
		return RiftSubSettings{}, err
	}
	if !autoDetect {
		return RiftSubSettings{}, nil
	}
	hideConfig, err := getBool("subRiftHideConfig")
	if err != nil {
		return RiftSubSettings{}, err
	}
	pingConcurrency, err := getInt("subRiftPingConcurrency")
	if err != nil {
		return RiftSubSettings{}, err
	}
	sealedEnable, err := getBool("subRiftSealedEnable")
	if err != nil {
		return RiftSubSettings{}, err
	}
	sealedRequire, err := getBool("subRiftSealedRequire")
	if err != nil {
		return RiftSubSettings{}, err
	}
	sealedTTL, err := getInt("subRiftSealedTTL")
	if err != nil {
		return RiftSubSettings{}, err
	}

	return RiftSubSettings{
		AutoDetect:           true,
		UserAgentRegex:       getStr("subRiftUserAgentRegex"),
		ResponseFormat:       getStr("subRiftResponseFormat"),
		ConfigDelivery:       getStr("subRiftConfigDelivery"),
		ConfigExternalURL:    getStr("subRiftConfigExternalUrl"),
		HideConfig:           hideConfig,
		PingConcurrency:      pingConcurrency,
		PingConcurrencyScope: getStr("subRiftPingConcurrencyScope"),
		Announce:             getStr("subRiftAnnounce"),
		AnnounceURL:          getStr("subRiftAnnounceUrl"),
		SupportURL:           getStr("subRiftSupportUrl"),
		WebPageURL:           getStr("subRiftWebPageUrl"),
		UpdateInterval:       getStr("subRiftUpdateInterval"),
		DefaultMode:          getStr("subRiftDefaultMode"),
		RoutingEnable:        getStr("subRiftRoutingEnable"),
		ConfigJSON:           getStr("subRiftConfigJson"),
		EmojiTriggers:        getStr("subRiftEmojiTriggers"),
		SealedEnable:         sealedEnable,
		SealedRequire:        sealedRequire,
		SealedTTL:            sealedTTL,
		Ed25519PrivKey:       getStr("subRiftEd25519PrivateKey"),
		AuthSecret:           getStr("subRiftAuthSecret"),
	}, nil
}

func (s *SettingService) GetSubRiftAutoDetect() (bool, error) {
	return s.getBool("subRiftAutoDetect")
}

func (s *SettingService) GetSubRiftUserAgentRegex() (string, error) {
	return s.getString("subRiftUserAgentRegex")
}

func (s *SettingService) GetSubRiftResponseFormat() (string, error) {
	return s.getString("subRiftResponseFormat")
}

func (s *SettingService) GetSubRiftConfigDelivery() (string, error) {
	return s.getString("subRiftConfigDelivery")
}

func (s *SettingService) GetSubRiftConfigExternalUrl() (string, error) {
	return s.getString("subRiftConfigExternalUrl")
}

func (s *SettingService) GetSubRiftHideConfig() (bool, error) {
	return s.getBool("subRiftHideConfig")
}

func (s *SettingService) GetSubRiftPingConcurrency() (int, error) {
	return s.getInt("subRiftPingConcurrency")
}

func (s *SettingService) GetSubRiftPingConcurrencyScope() (string, error) {
	return s.getString("subRiftPingConcurrencyScope")
}

func (s *SettingService) GetSubRiftAnnounce() (string, error) {
	return s.getString("subRiftAnnounce")
}

func (s *SettingService) GetSubRiftAnnounceUrl() (string, error) {
	return s.getString("subRiftAnnounceUrl")
}

func (s *SettingService) GetSubRiftSupportUrl() (string, error) {
	return s.getString("subRiftSupportUrl")
}

func (s *SettingService) GetSubRiftWebPageUrl() (string, error) {
	return s.getString("subRiftWebPageUrl")
}

func (s *SettingService) GetSubRiftUpdateInterval() (string, error) {
	return s.getString("subRiftUpdateInterval")
}

func (s *SettingService) GetSubRiftDefaultMode() (string, error) {
	return s.getString("subRiftDefaultMode")
}

func (s *SettingService) GetSubRiftRoutingEnable() (string, error) {
	return s.getString("subRiftRoutingEnable")
}

func (s *SettingService) GetSubRiftConfigJson() (string, error) {
	return s.getString("subRiftConfigJson")
}

func (s *SettingService) GetSubRiftEmojiTriggers() (string, error) {
	return s.getString("subRiftEmojiTriggers")
}

func (s *SettingService) GetSubRiftSealedEnable() (bool, error) {
	return s.getBool("subRiftSealedEnable")
}

func (s *SettingService) GetSubRiftSealedRequire() (bool, error) {
	return s.getBool("subRiftSealedRequire")
}

func (s *SettingService) GetSubRiftSealedTTL() (int, error) {
	return s.getInt("subRiftSealedTTL")
}

func (s *SettingService) GetSubRiftEd25519PrivateKey() (string, error) {
	return s.getString("subRiftEd25519PrivateKey")
}

func (s *SettingService) GetSubRiftEd25519PublicKey() (string, error) {
	return s.getString("subRiftEd25519PublicKey")
}

func (s *SettingService) GetSubRiftAuthSecret() (string, error) {
	return s.getString("subRiftAuthSecret")
}

func (s *SettingService) GetSubRiftRskEnable() (bool, error) {
	return s.getBool("subRiftRskEnable")
}

func (s *SettingService) GetSubRiftRskMirrors() (string, error) {
	return s.getString("subRiftRskMirrors")
}

func (s *SettingService) GetSubRiftRskHideOrigin() (bool, error) {
	return s.getBool("subRiftRskHideOrigin")
}

func (s *SettingService) GetSubRiftRskPinPubKey() (bool, error) {
	return s.getBool("subRiftRskPinPubKey")
}

func (s *SettingService) GetSubRiftRskHint() (string, error) {
	return s.getString("subRiftRskHint")
}

func saveSettingTx(tx *gorm.DB, key, value string) error {
	var row model.Setting
	err := tx.Where("key = ?", key).First(&row).Error
	if database.IsNotFound(err) {
		return tx.Create(&model.Setting{Key: key, Value: value}).Error
	}
	if err != nil {
		return err
	}
	row.Value = value
	return tx.Save(&row).Error
}

// RegenerateRiftEd25519Keypair creates and persists a fresh Ed25519 signing keypair atomically.
func (s *SettingService) RegenerateRiftEd25519Keypair() (string, error) {
	pub, priv, err := rift.GenerateEd25519Keypair()
	if err != nil {
		return "", err
	}
	db := database.GetDB()
	if db == nil {
		return "", errors.New("database is not initialized")
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := saveSettingTx(tx, "subRiftEd25519PrivateKey", priv); err != nil {
			return err
		}
		return saveSettingTx(tx, "subRiftEd25519PublicKey", pub)
	}); err != nil {
		return "", err
	}
	InvalidateSettingsCache()
	return pub, nil
}

// RegenerateRiftAuthSecret creates and persists a fresh 16-byte auth secret for X-Rift-Key-Auth.
func (s *SettingService) RegenerateRiftAuthSecret() (string, error) {
	secret, err := rift.GenerateAuthSecret()
	if err != nil {
		return "", err
	}
	if err := s.saveSetting("subRiftAuthSecret", secret); err != nil {
		return "", err
	}
	InvalidateSettingsCache()
	return secret, nil
}

// GetRiftNodeSuggestions returns enabled panel inbound remarks, externalProxy remarks, and visible host remarks.
func (s *SettingService) GetRiftNodeSuggestions() ([]string, error) {
	db := database.GetDB()
	if db == nil {
		return nil, errors.New("database is not initialized")
	}
	var inbounds []model.Inbound
	if err := db.Select("remark", "enable", "exclude_from_sub", "stream_settings").
		Where("enable = ? AND exclude_from_sub = ?", true, false).
		Order("sub_sort_index asc, id asc").
		Find(&inbounds).Error; err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(inbounds))
	out := make([]string, 0, len(inbounds))
	addName := func(raw string) {
		r := strings.TrimSpace(raw)
		if r == "" || seen[r] {
			return
		}
		seen[r] = true
		out = append(out, r)
	}
	for _, ib := range inbounds {
		addName(ib.Remark)
		if strings.TrimSpace(ib.StreamSettings) != "" {
			var ss struct {
				ExternalProxy []struct {
					Remark string `json:"remark"`
				} `json:"externalProxy"`
			}
			if json.Unmarshal([]byte(ib.StreamSettings), &ss) == nil {
				for _, ep := range ss.ExternalProxy {
					addName(ep.Remark)
				}
			}
		}
	}

	var hosts []model.Host
	if err := db.Select("remark").
		Where("is_disabled = ? AND is_hidden = ?", false, false).
		Order("sort_order asc, id asc").
		Find(&hosts).Error; err != nil {
		return nil, err
	}
	for _, h := range hosts {
		addName(h.Remark)
	}
	return out, nil
}

// ValidateRiftPreviewFields validates Rift settings without generating or mutating keys.
func ValidateRiftPreviewFields(allSetting *entity.AllSetting) error {
	if _, err := validateSubUserAgentRegex("Rift", allSetting.SubRiftUserAgentRegex, DefaultSubRiftUserAgentRegex); err != nil {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(allSetting.SubRiftResponseFormat)) {
	case "", "auto", "base64", "clash_yaml", "xray_json":
		if strings.TrimSpace(allSetting.SubRiftResponseFormat) == "" {
			allSetting.SubRiftResponseFormat = "auto"
		}
	default:
		return errors.New("subRiftResponseFormat must be auto, base64, clash_yaml, or xray_json")
	}

	delivery := strings.ToLower(strings.TrimSpace(allSetting.SubRiftConfigDelivery))
	switch delivery {
	case "", "auto", "inline", "url", "external":
		if delivery == "" {
			allSetting.SubRiftConfigDelivery = "auto"
			delivery = "auto"
		}
	default:
		return errors.New("subRiftConfigDelivery must be auto, inline, url, or external")
	}

	ext := strings.TrimSpace(allSetting.SubRiftConfigExternalUrl)
	if delivery == "external" && ext == "" {
		return errors.New("subRiftConfigExternalUrl is required when subRiftConfigDelivery is external")
	}
	if ext != "" {
		if err := rift.ValidatePublicHTTPSURL(ext); err != nil {
			return fmt.Errorf("subRiftConfigExternalUrl: %w", err)
		}
	}

	if allSetting.SubRiftPingConcurrency < 0 || allSetting.SubRiftPingConcurrency > rift.MaxPingConcurrency {
		return fmt.Errorf("subRiftPingConcurrency must be 0..%d", rift.MaxPingConcurrency)
	}
	switch strings.ToLower(strings.TrimSpace(allSetting.SubRiftPingConcurrencyScope)) {
	case "", "always", "mobile_only":
		if strings.TrimSpace(allSetting.SubRiftPingConcurrencyScope) == "" {
			allSetting.SubRiftPingConcurrencyScope = "always"
		}
	default:
		return errors.New("subRiftPingConcurrencyScope must be always or mobile_only")
	}

	if utf8.RuneCountInString(strings.TrimSpace(allSetting.SubRiftAnnounce)) > rift.MaxAnnounceRunes {
		return fmt.Errorf("subRiftAnnounce exceeds %d characters", rift.MaxAnnounceRunes)
	}

	if u := strings.TrimSpace(allSetting.SubRiftAnnounceUrl); u != "" {
		if err := rift.ValidateExternalLinkURL(u); err != nil {
			return fmt.Errorf("subRiftAnnounceUrl: %w", err)
		}
	}
	if u := strings.TrimSpace(allSetting.SubRiftSupportUrl); u != "" {
		if err := rift.ValidateExternalLinkURL(u); err != nil {
			return fmt.Errorf("subRiftSupportUrl: %w", err)
		}
	}
	if u := strings.TrimSpace(allSetting.SubRiftWebPageUrl); u != "" {
		if err := rift.ValidateExternalLinkURL(u); err != nil {
			return fmt.Errorf("subRiftWebPageUrl: %w", err)
		}
	}

	if iv := strings.TrimSpace(allSetting.SubRiftUpdateInterval); iv != "" {
		n, err := strconv.Atoi(iv)
		if err != nil || n < rift.MinUpdateHours || n > rift.MaxUpdateHours {
			return fmt.Errorf("subRiftUpdateInterval must be %d..%d hours", rift.MinUpdateHours, rift.MaxUpdateHours)
		}
	}

	switch strings.ToLower(strings.TrimSpace(allSetting.SubRiftDefaultMode)) {
	case "", "rule", "global", "direct":
	default:
		return errors.New("subRiftDefaultMode must be rule, global, or direct")
	}

	switch strings.ToLower(strings.TrimSpace(allSetting.SubRiftRoutingEnable)) {
	case "", "true", "false":
	default:
		return errors.New("subRiftRoutingEnable must be empty, true, or false")
	}

	if strings.TrimSpace(allSetting.SubRiftConfigJson) != "" {
		if _, err := rift.ValidateRemoteConfigJSON(allSetting.SubRiftConfigJson, rift.MaxRemoteConfigBytes); err != nil {
			return fmt.Errorf("subRiftConfigJson: %w", err)
		}
	}

	if allSetting.SubRiftSealedTTL == 0 {
		allSetting.SubRiftSealedTTL = 3600
	} else if allSetting.SubRiftSealedTTL < 60 || allSetting.SubRiftSealedTTL > 86400 {
		return errors.New("subRiftSealedTTL must be between 60 and 86400 seconds")
	}

	if len(strings.TrimSpace(allSetting.SubRiftRskHint)) > rift.MaxRSKHintBytes {
		return fmt.Errorf("subRiftRskHint exceeds %d bytes", rift.MaxRSKHintBytes)
	}

	if mirrors := strings.TrimSpace(allSetting.SubRiftRskMirrors); mirrors != "" {
		count := 0
		for _, line := range strings.Split(mirrors, "\n") {
			m := strings.TrimSpace(line)
			if m == "" {
				continue
			}
			count++
			if count > rift.MaxRSKEndpoints-1 {
				return fmt.Errorf("subRiftRskMirrors supports at most %d backup mirrors", rift.MaxRSKEndpoints-1)
			}
			if err := rift.ValidatePublicHTTPSURL(m); err != nil {
				return fmt.Errorf("subRiftRskMirrors entry %q: %w", m, err)
			}
		}
	}

	return nil
}

func validateRiftSettings(allSetting *entity.AllSetting) error {
	if err := ValidateRiftPreviewFields(allSetting); err != nil {
		return err
	}

	// Auto-generate Ed25519 keypair on first enable of RIFT1 sealed mode; always derive pubkey from privkey.
	if allSetting.SubRiftSealedEnable && strings.TrimSpace(allSetting.SubRiftEd25519PrivateKey) == "" {
		pub, priv, err := rift.GenerateEd25519Keypair()
		if err != nil {
			return err
		}
		allSetting.SubRiftEd25519PrivateKey = priv
		allSetting.SubRiftEd25519PublicKey = pub
	} else if privB64 := strings.TrimSpace(allSetting.SubRiftEd25519PrivateKey); privB64 != "" {
		rawPriv, err := rift.DecodeBase64Flexible(privB64)
		if err != nil || len(rawPriv) != ed25519.PrivateKeySize {
			return errors.New("subRiftEd25519PrivateKey must be a valid 64-byte base64url Ed25519 private key")
		}
		pub := ed25519.PrivateKey(rawPriv).Public().(ed25519.PublicKey)
		allSetting.SubRiftEd25519PublicKey = base64.RawURLEncoding.EncodeToString(pub)
	} else {
		allSetting.SubRiftEd25519PublicKey = ""
	}

	if secretB64 := strings.TrimSpace(allSetting.SubRiftAuthSecret); secretB64 != "" {
		rawSec, err := rift.DecodeBase64Flexible(secretB64)
		if err != nil || len(rawSec) != rift.RSKAuthSecretLen {
			return fmt.Errorf("subRiftAuthSecret must be a %d-byte base64url secret", rift.RSKAuthSecretLen)
		}
	}

	return nil
}
