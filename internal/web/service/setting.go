package service

import (
	"context"
	"crypto/tls"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/pgmaintenance"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/netproxy"
	"github.com/mhsanaei/3x-ui/v3/internal/util/random"
	"github.com/mhsanaei/3x-ui/v3/internal/util/reflect_util"
	"github.com/mhsanaei/3x-ui/v3/internal/util/totp"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
	"github.com/mhsanaei/3x-ui/v3/internal/xray/dnsconf"
)

//go:embed config.json
var xrayTemplateConfig string

const (
	DefaultSubClashUserAgentRegex     = `(?i)(clash|mihomo|rabbit-hole)`
	DefaultExternalSubUserAgent       = "v2rayNG/1.8.5"
	DefaultSubJsonUserAgentRegex      = ``
	DefaultSubRiftUserAgentRegex      = `(?i)^rift(/|\s|$)`
	DefaultRemarkTemplate             = "{{INBOUND}}-{{EMAIL}}|📊{{TRAFFIC_LEFT}}|⏳{{DAYS_LEFT}}D"
	DefaultSubExpiredTemplate         = "⛔ {{EMAIL}} | Expired: {{EXPIRE_DATE}}"
	DefaultSubTrafficDepletedTemplate = "🚫 {{EMAIL}} | Traffic Depleted | {{TRAFFIC_USED}}/{{TRAFFIC_TOTAL}}"
	DefaultTrustedProxyCIDRs          = "127.0.0.1/32,::1/128"
	maxRegexLength                    = 2048
	subPageEnableKey                  = "subPageEnable"
	subJsonDomainStrategyKey          = "subJsonDomainStrategy"
)

// Built-in profile links expose the subscription URL and require an explicit opt-in.
const (
	SubProfileModeNone    = "none"
	SubProfileModeBuiltin = "builtin"
	SubProfileModeCustom  = "custom"
)

var defaultValueMap = map[string]string{
	"networkTrafficMode":      "legacy",
	"networkTrafficInterface": "",
	"xrayTemplateConfig":      xrayTemplateConfig,
	"webListen":               "",
	"webDomain":               "",
	"webPort":                 "2053",
	"webCertFile":             "",
	"webKeyFile":              "",
	"secret":                  random.Seq(32),
	"panelGuid":               uuid.NewString(),
	"apiToken":                "",
	// Node mTLS material (opt-in). All default empty: the CA + master client
	// cert are minted lazily on first use, and the node-side trust CA is pasted
	// in by the operator. Kept out of entity.AllSetting so private keys never
	// reach the settings UI/export.
	"nodeMtlsCaCertPem":           "",
	"nodeMtlsCaKeyPem":            "",
	"nodeMtlsClientCertPem":       "",
	"nodeMtlsClientKeyPem":        "",
	"nodeMtlsClientCertSha256":    "",
	"nodeMtlsClientCAPem":         "",
	"webBasePath":                 normalizeBasePath(getEnv("XUI_INIT_WEB_BASE_PATH", "/")),
	"sessionMaxAge":               "360",
	"publicIpRefreshMinutes":      "5",
	"publicIpv6Detect":            "true",
	"publicIpv4Override":          "",
	"publicIpv6Override":          "",
	"trustedProxyCIDRs":           DefaultTrustedProxyCIDRs,
	"realityScanCandidates":       DefaultRealityScanCandidatesCSV,
	"realityWatch":                "{}",
	"ipLimitAllowlist":            "",
	"pageSize":                    "25",
	"expireDiff":                  "0",
	"trafficDiff":                 "0",
	"remarkTemplate":              DefaultRemarkTemplate,
	"subShowIdentityOnAllLinks":   "false",
	"subInfoNodeEnable":           "false",
	"subHwidRejectWithConfig":     "false",
	"subHwidManualImportOnPage":   "false",
	"mcpEnable":                   "false",
	"subHostSortMode":             "inbound-first",
	"inboundListOrder":            "id",
	"subCalendarExpireInclusive":  "false",
	"subExpiredTemplate":          DefaultSubExpiredTemplate,
	"subTrafficDepletedTemplate":  DefaultSubTrafficDepletedTemplate,
	"timeLocation":                "Local",
	"tgBotEnable":                 "false",
	"tgBotToken":                  "",
	"tgBotProxy":                  "",
	"tgBotAPIServer":              "",
	"tgBotChatId":                 "",
	"tgRunTime":                   "@daily",
	"tgBotBackup":                 "false",
	"tgCpu":                       "80",
	"tgMemory":                    "80",
	"tgLang":                      "en-US",
	"wechatEnable":                "false",
	"wechatMode":                  "wecom",
	"wechatWebhookURL":            "",
	"wechatToken":                 "",
	"wechatLang":                  "en-US",
	"wechatReportEnable":          "false",
	"wechatRunTime":               "@daily",
	"wechatEnabledEvents":         "login.attempt,cpu.high",
	"wechatCpu":                   "80",
	"wechatMemory":                "80",
	"twoFactorEnable":             "false",
	"twoFactorToken":              "",
	"happLinkEnable":              "false",
	"subEnable":                   "true",
	"subJsonEnable":               "false",
	"subJsonAutoDetect":           "false",
	"subJsonAlwaysArray":          "false",
	"subJsonUserAgentRegex":       "",
	"subClashAutoDetect":          "false",
	"subClashUserAgentRegex":      "",
	"subTitle":                    "",
	"subSupportUrl":               "",
	"subProfileMode":              SubProfileModeNone,
	"subProfileUrl":               "",
	"subAnnounce":                 "",
	"subEnableRouting":            "false",
	"subRoutingRules":             "",
	"subHideSettings":             "false",
	"subHappAutoDetect":           "false",
	"subHappProviderId":           "",
	"subHappNewUrl":               "",
	"subHappFallbackUrl":          "",
	"subHappSubInfoColor":         "blue",
	"subHappSubInfoText":          "",
	"subHappSubInfoButtonText":    "",
	"subHappSubInfoButtonLink":    "",
	"subHappSubExpire":            "false",
	"subHappSubExpireButtonLink":  "",
	"subHappNotificationExpire":   "false",
	"subHappNoLimit":              "false",
	"subHappAlwaysHwid":           "false",
	"subHappTunMode":              "",
	"subHappTunType":              "",
	"subHappExcludeRoutes":        "",
	"subHappExcludeApns":          "false",
	"subHappColorProfile":         "",
	"subHappPingType":             "",
	"subHappProxyPingMode":        "",
	"subHappAutoConnect":          "false",
	"subHappAutoConnectType":      "lowestdelay",
	"subHappPerAppMode":           "off",
	"subHappPerAppList":           "",
	"subHappLocalProxyAuth":       "auto",
	"subIncyEnableRouting":        "false",
	"subIncyRoutingRules":         "",
	"subIncyAppAutoDetect":        "false",
	"subIncyProfileDescription":   "",
	"subIncySortOrder":            "",
	"subIncySupportEmail":         "",
	"subIncyAnnounceUrl":          "",
	"subIncyPremiumUrl":           "",
	"subIncyBannerText":           "",
	"subIncyBannerButtonText":     "",
	"subIncyBannerButtonUrl":      "",
	"subIncyBannerBgColor":        "",
	"subIncyBannerButtonColor":    "",
	"subIncyHideUrl":              "",
	"subIncyHideCheck":            "",
	"subIncyNoLimitEnabled":       "",
	"subIncyPerAppEnable":         "",
	"subIncyPerAppMode":           "",
	"subIncyPerAppList":           "",
	"subIncyFragmentationEnable":  "",
	"subIncyFragmentLength":       "",
	"subIncyFragmentInterval":     "",
	"subIncyFragmentPackets":      "",
	"subIncyNoisesEnable":         "",
	"subIncyNoisesType":           "",
	"subIncyNoisesPacket":         "",
	"subIncyNoisesDelay":          "",
	"subIncyResolveEnable":        "",
	"subIncyResolveDnsDomain":     "",
	"subIncyResolveDnsIp":         "",
	"subRiftAutoDetect":           "false",
	"subRiftUserAgentRegex":       "",
	"subRiftResponseFormat":       "auto",
	"subRiftConfigDelivery":       "auto",
	"subRiftConfigExternalUrl":    "",
	"subRiftHideConfig":           "false",
	"subRiftPingConcurrency":      "0",
	"subRiftPingConcurrencyScope": "always",
	"subRiftAnnounce":             "",
	"subRiftAnnounceUrl":          "",
	"subRiftSupportUrl":           "",
	"subRiftWebPageUrl":           "",
	"subRiftUpdateInterval":       "",
	"subRiftDefaultMode":          "",
	"subRiftRoutingEnable":        "",
	"subRiftConfigJson":           "",
	"subRiftEmojiTriggers":        "",
	"subRiftSealedEnable":         "false",
	"subRiftSealedRequire":        "false",
	"subRiftSealedTTL":            "3600",
	"subRiftEd25519PrivateKey":    "",
	"subRiftEd25519PublicKey":     "",
	"subRiftAuthSecret":           "",
	"subRiftRskEnable":            "false",
	"subRiftRskMirrors":           "",
	"subRiftRskHideOrigin":        "false",
	"subRiftRskPinPubKey":         "true",
	"subRiftRskHint":              "",
	"subListen":                   "",
	"subPort":                     "2096",
	"subPath":                     "/sub/",
	"subDomain":                   "",
	"subCertFile":                 "",
	"subKeyFile":                  "",
	"externalSubUserAgent":        DefaultExternalSubUserAgent,
	"subUpdates":                  "12",
	"subRateLimitEnable":          "false",
	"subRateLimit":                "60",
	"subLeakAlertEnable":          "false",
	"subLeakAlertMaxIPs":          "5",
	"subLeakAlertWindowHours":     "24",
	"subEncrypt":                  "true",
	"subURI":                      "",
	"subJsonPath":                 "/json/",
	"subJsonURI":                  "",
	"subClashEnable":              "false",
	subPageEnableKey:              "true",
	"subClashPath":                "/clash/",
	"subClashURI":                 "",
	"subClashEnableRouting":       "false",
	"subClashRules":               "",
	"subClashRemoteDNS":           "false",
	"subJsonMux":                  "",
	"subJsonRules":                "",
	subJsonDomainStrategyKey:      "AsIs",
	"subJsonRoutingRules":         "",
	"subJsonDns":                  "",
	"subJsonFinalMask":            "",
	"subJsonObservatory":          "",
	"subThemeDir":                 "",
	"datepicker":                  "gregorian",
	"warp":                        "",
	"warpUpdateInterval":          "0",
	"nord":                        "",
	"pia":                         "",
	"externalTrafficInformEnable": "false",
	"externalTrafficInformURI":    "",

	externalTrafficInformIntervalKey: "5",

	"restartXrayOnClientDisable": "true",

	pgmaintenance.EnabledSettingKey: "false",
	pgmaintenance.TimeSettingKey:    pgmaintenance.DefaultTime,

	restartOnDepletedKey:    "",
	nodeFetchTimeoutKey:     "4",
	sharedRoutingSettingKey: "[]",

	"xrayOutboundTestUrl": "https://www.google.com/generate_204",
	"panelOutbound":       "",
	"devChannelEnable":    "false",

	// LDAP defaults
	"ldapEnable":             "false",
	"ldapHost":               "",
	"ldapPort":               "389",
	"ldapUseTLS":             "false",
	"ldapInsecureSkipVerify": "false",
	"ldapBindDN":             "",
	"ldapPassword":           "",
	"ldapBaseDN":             "",
	"ldapUserFilter":         "(objectClass=person)",
	"ldapUserAttr":           "mail",
	"ldapVlessField":         "vless_enabled",
	"ldapSyncCron":           "@every 1m",
	"ldapFlagField":          "",
	"ldapTruthyValues":       "true,1,yes,on",
	"ldapInvertFlag":         "false",
	"ldapInboundTags":        "",
	"ldapAutoCreate":         "false",
	"ldapAutoDelete":         "false",
	"ldapDefaultTotalGB":     "0",
	"ldapDefaultExpiryDays":  "0",
	"ldapDefaultLimitIP":     "0",

	// Event bus — per-subscriber event filtering (empty = all disabled)
	"tgEnabledEvents":   "login.attempt,cpu.high",
	"smtpEnabledEvents": "login.attempt,cpu.high",
	"smtpCpu":           "80",
	"smtpMemory":        "80",

	// Consecutive failed observatory probes before an outbound.down event fires
	"outboundDownThreshold": "3",

	"nodeDownThreshold": "1",

	"clientTrafficAlertMB":      "5000",
	"clientTrafficAlertMinutes": "30",

	// Email (SMTP) notifications
	"smtpEnable":         "false",
	"smtpHost":           "",
	"smtpPort":           "587",
	"smtpUsername":       "",
	"smtpPassword":       "",
	"smtpFrom":           "",
	"smtpFromName":       "",
	"smtpTo":             "",
	"smtpEncryptionType": "starttls", // no, starttls, tls

	// Discord bot notifications
	"discordBotEnable":     "false",
	"discordBotToken":      "",
	"discordChannelId":     "",
	"discordAdminIds":      "",
	"discordRunTime":       "@daily",
	"discordBotBackup":     "false",
	"discordCpu":           "80",
	"discordMemory":        "80",
	"discordLang":          "en-US",
	"discordEnabledEvents": "login.attempt,cpu.high",
}

// SettingService provides business logic for application settings management.
// It handles configuration storage, retrieval, and validation for all system settings.
type SettingService struct{}

func (s *SettingService) GetAllSetting() (*entity.AllSetting, error) {
	db := database.GetDB()
	settings := make([]*model.Setting, 0)
	err := db.Model(model.Setting{}).Not("key = ?", "xrayTemplateConfig").Find(&settings).Error
	if err != nil {
		return nil, err
	}
	allSetting := &entity.AllSetting{}
	t := reflect.TypeFor[entity.AllSetting]()
	v := reflect.ValueOf(allSetting).Elem()
	fields := reflect_util.GetFields(t)

	setSetting := func(key, value string) (err error) {
		defer func() {
			panicErr := recover()
			if panicErr != nil {
				err = errors.New(fmt.Sprint(panicErr))
			}
		}()

		var found bool
		var field reflect.StructField
		for _, f := range fields {
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == key {
				field = f
				found = true
				break
			}
		}

		if !found {
			// Some settings are automatically generated, no need to return to the front end to modify the user
			return nil
		}

		fieldV := v.FieldByName(field.Name)
		switch t := fieldV.Interface().(type) {
		case int:
			n, err := strconv.ParseInt(effectiveSettingValue(key, value), 10, 64)
			if err != nil {
				return err
			}
			fieldV.SetInt(n)
		case string:
			fieldV.SetString(value)
		case bool:
			fieldV.SetBool(effectiveSettingValue(key, value) == "true")
		case *bool:
			if value != "" {
				flag, err := strconv.ParseBool(value)
				if err != nil {
					return err
				}
				fieldV.Set(reflect.ValueOf(&flag))
			}
		case *string:
			if value != "" {
				text := value
				fieldV.Set(reflect.ValueOf(&text))
			}
		default:
			return common.NewErrorf("unknown field %v type %v", key, t)
		}
		return
	}

	keyMap := map[string]bool{}
	for _, setting := range settings {
		err := setSetting(setting.Key, setting.Value)
		if err != nil {
			return nil, err
		}
		keyMap[setting.Key] = true
	}

	for key, value := range defaultValueMap {
		if keyMap[key] {
			continue
		}
		err := setSetting(key, value)
		if err != nil {
			return nil, err
		}
	}

	// A missing mode must still preserve URLs configured before modes existed.
	if !keyMap["subProfileMode"] {
		allSetting.SubProfileMode = ""
	}
	allSetting.SubProfileMode = effectiveSubProfileMode(allSetting.SubProfileMode, allSetting.SubProfileUrl)
	if allSetting.RestartOnClientDepleted == nil {
		allSetting.RestartOnClientDepleted = new(allSetting.RestartXrayOnClientDisable)
	}
	if allSetting.SubPageEnable == nil {
		allSetting.SubPageEnable = new(true)
	}
	if allSetting.PostgresAutoMaintenanceEnabled == nil {
		allSetting.PostgresAutoMaintenanceEnabled = new(false)
	}
	if allSetting.PostgresAutoMaintenanceTime == nil {
		defaultTime := pgmaintenance.DefaultTime
		allSetting.PostgresAutoMaintenanceTime = &defaultTime
	}
	return allSetting, nil
}

func (s *SettingService) GetAllSettingView() (*entity.AllSettingView, error) {
	allSetting, err := s.GetAllSetting()
	if err != nil {
		return nil, err
	}
	view := &entity.AllSettingView{AllSetting: *allSetting}
	view.PostgresAutoMaintenanceStatus = pgmaintenance.PanelStatus(
		allSetting.PostgresAutoMaintenanceEnabled != nil && *allSetting.PostgresAutoMaintenanceEnabled,
		database.IsPostgres(), config.GetDBDSN(),
	)
	view.HasTgBotToken = secretConfigured(allSetting.TgBotToken)
	view.HasTwoFactorToken = secretConfigured(allSetting.TwoFactorToken)
	view.HasLdapPassword = secretConfigured(allSetting.LdapPassword)
	view.HasWarpSecret = secretConfigured(mustString(s.GetWarp()))
	view.HasNordSecret = secretConfigured(mustString(s.GetNord()))
	view.HasSmtpPassword = secretConfigured(allSetting.SmtpPassword)
	view.HasDiscordBotToken = secretConfigured(allSetting.DiscordBotToken)
	view.HasWechatWebhookURL = secretConfigured(allSetting.WechatWebhookURL)
	view.HasWechatToken = secretConfigured(allSetting.WechatToken)
	view.HasSubRiftEd25519PrivateKey = secretConfigured(allSetting.SubRiftEd25519PrivateKey)
	view.HasSubRiftAuthSecret = secretConfigured(allSetting.SubRiftAuthSecret)
	var apiTokenCount int64
	if err := database.GetDB().Model(model.ApiToken{}).Where("enabled = ?", true).Count(&apiTokenCount).Error; err == nil {
		view.HasApiToken = apiTokenCount > 0
	}
	view.TgBotToken = ""
	view.TwoFactorToken = ""
	view.LdapPassword = ""
	view.SmtpPassword = ""
	view.DiscordBotToken = ""
	view.WechatWebhookURL = ""
	view.WechatToken = ""
	view.SubRiftEd25519PrivateKey = ""
	view.SubRiftAuthSecret = ""
	return view, nil
}

func secretConfigured(value string) bool {
	return strings.TrimSpace(value) != ""
}

func mustString(value string, _ error) string {
	return value
}

func getEnv(key, fallback string) string {
	val, ok := os.LookupEnv(key)
	if !ok {
		return fallback
	}
	val = strings.TrimSpace(val)
	if val == "" {
		return fallback
	}
	return val
}

// settingsNobodyChose are kept by a reset: what nodes and masters know this panel by, and how far its own
// bookkeeping has come. None has a default to go back to.
var settingsNobodyChose = []string{
	"panelGuid",
	settingNodeMtlsCaCert, settingNodeMtlsCaKey, settingNodeMtlsClientCert, settingNodeMtlsClientKey,
	settingNodeMtlsClientPin, settingNodeMtlsClientCA,
	database.ConfigDataSetting, resetZoneSetting, resetsRunSetting, resetsOwedSetting,
}

func (s *SettingService) ResetSettings() error {
	db := database.GetDB()
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("key NOT IN ?", settingsNobodyChose).Delete(model.Setting{}).Error; err != nil {
			return err
		}
		paths := []model.Setting{
			{Key: "subPath", Value: "/" + random.NumLower(16) + "/"},
			{Key: "subJsonPath", Value: "/" + random.NumLower(16) + "/"},
			{Key: "subClashPath", Value: "/" + random.NumLower(16) + "/"},
		}
		return tx.Create(&paths).Error
	}); err != nil {
		return err
	}
	InvalidateSettingsCache()
	return nil
}

func (s *SettingService) getSetting(key string) (*model.Setting, error) {
	db := database.GetDB()
	setting := &model.Setting{}
	err := db.Model(model.Setting{}).Where("key = ?", key).First(setting).Error
	if err != nil {
		return nil, err
	}
	return setting, nil
}

func (s *SettingService) saveSetting(key string, value string) error {
	return saveSettingOn(database.GetDB(), key, value)
}

// DisablePostgresAutoMaintenanceOn forces the activation switch off after a restore or migration.
func DisablePostgresAutoMaintenanceOn(db *gorm.DB) error {
	return saveSettingOn(db, pgmaintenance.EnabledSettingKey, "false")
}

// SetPostgresAutoMaintenanceEnabled updates only the maintenance enable switch,
// preserving the configured schedule and all unrelated settings.
func (s *SettingService) SetPostgresAutoMaintenanceEnabled(enabled bool) error {
	return s.saveSetting(pgmaintenance.EnabledSettingKey, strconv.FormatBool(enabled))
}

// EnableVerifiedPostgresAutoMaintenance checks the switch before changing the single setting.
func (s *SettingService) EnableVerifiedPostgresAutoMaintenance(ctx context.Context, expected *bool) error {
	db := database.GetDB().WithContext(ctx)
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL lock_timeout = '1s'").Error; err != nil {
			return err
		}
		if err := tx.Exec("LOCK TABLE public.settings IN SHARE ROW EXCLUSIVE MODE").Error; err != nil {
			return err
		}
		const key = pgmaintenance.EnabledSettingKey
		var rows []model.Setting
		if err := tx.Table("public.settings").Where("key = ?", key).Limit(2).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) > 1 {
			return errors.New("duplicate PostgreSQL maintenance settings")
		}
		enabled := len(rows) == 1 && rows[0].Value == "true"
		if expected != nil && enabled != *expected {
			return errors.New("PostgreSQL maintenance setting changed during setup")
		}
		if enabled {
			return nil
		}
		if len(rows) == 0 {
			return tx.Table("public.settings").Create(&model.Setting{Key: key, Value: "true"}).Error
		}
		return tx.Table("public.settings").Where("id = ?", rows[0].Id).UpdateColumn("value", "true").Error
	})
	if err == nil {
		InvalidateSettingKey(pgmaintenance.EnabledSettingKey)
	}
	return err
}

func saveSettingOn(db *gorm.DB, key string, value string) error {
	var setting model.Setting
	err := db.Where("key = ?", key).First(&setting).Error
	if database.IsNotFound(err) {
		if err := db.Create(&model.Setting{
			Key:   key,
			Value: value,
		}).Error; err != nil {
			return err
		}
		InvalidateSettingKey(key)
		noteXraySettingChange(key)
		return nil
	} else if err != nil {
		return err
	}
	changed := setting.Value != value
	setting.Key = key
	setting.Value = value
	if err := db.Save(&setting).Error; err != nil {
		return err
	}
	InvalidateSettingKey(key)
	if changed {
		noteXraySettingChange(key)
	}
	return nil
}

func noteXraySettingChange(key string) {
	if key == "xrayTemplateConfig" || key == "panelOutbound" || key == "warp" {
		xrayState.noteConfigChange()
	}
}

func (s *SettingService) getString(key string) (string, error) {
	return getStringSetting(database.GetDB(), key)
}

func getStringSetting(db *gorm.DB, key string) (string, error) {
	val, found, err := settingsCache.get(db, key)
	if err != nil {
		return "", err
	}
	if !found {
		return defaultStringSetting(key)
	}
	return val, nil
}

func defaultStringSetting(key string) (string, error) {
	value, ok := defaultValueMap[key]
	if !ok {
		return "", common.NewErrorf("key <%v> not in defaultValueMap", key)
	}
	return value, nil
}

// getStringWithContext reads one setting on a request-local DB handle so a canceled
// request cannot stay blocked on connection acquisition or a slow settings query.
func (s *SettingService) getStringWithContext(ctx context.Context, key string) (string, error) {
	if ctx == nil {
		return s.getString(key)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	db := database.GetDB()
	if db == nil {
		return "", gorm.ErrInvalidDB
	}
	var row model.Setting
	err := db.WithContext(ctx).Where("key = ?", key).First(&row).Error
	if err == nil {
		return row.Value, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if database.IsNotFound(err) {
		return defaultStringSetting(key)
	}
	return "", err
}

func (s *SettingService) getBoolWithContext(ctx context.Context, key string) (bool, error) {
	value, err := s.getStringWithContext(ctx, key)
	if err != nil {
		return false, err
	}
	return strconv.ParseBool(effectiveSettingValue(key, value))
}

func (s *SettingService) setString(key string, value string) error {
	return s.saveSetting(key, value)
}

func effectiveSettingValue(key, stored string) string {
	if stored == "" {
		if def, ok := defaultValueMap[key]; ok {
			return def
		}
	}
	return stored
}

func (s *SettingService) getBool(key string) (bool, error) {
	str, err := s.getString(key)
	if err != nil {
		return false, err
	}
	return strconv.ParseBool(effectiveSettingValue(key, str))
}

func (s *SettingService) setBool(key string, value bool) error {
	return s.setString(key, strconv.FormatBool(value))
}

func (s *SettingService) getInt(key string) (int, error) {
	str, err := s.getString(key)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(effectiveSettingValue(key, str))
}

func (s *SettingService) setInt(key string, value int) error {
	return s.setString(key, strconv.Itoa(value))
}

func (s *SettingService) GetWarpLastUpdate() (int64, error) {
	setting, err := s.getSetting("warpLastUpdate")
	if database.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if setting.Value == "" {
		return 0, nil
	}
	return strconv.ParseInt(setting.Value, 10, 64)
}

func (s *SettingService) SetWarpLastUpdate(val int64) error {
	return s.saveSetting("warpLastUpdate", strconv.FormatInt(val, 10))
}

func (s *SettingService) SetWarpUpdateInterval(val int) error {
	return s.setInt("warpUpdateInterval", val)
}

func (s *SettingService) GetXrayConfigTemplate() (string, error) {
	return s.getString("xrayTemplateConfig")
}

func (s *SettingService) GetXrayOutboundTestUrl() (string, error) {
	return s.getString("xrayOutboundTestUrl")
}

func (s *SettingService) SetXrayOutboundTestUrl(url string) error {
	clean, err := SanitizeHTTPURL(url)
	if err != nil {
		return err
	}
	return s.setString("xrayOutboundTestUrl", clean)
}

func (s *SettingService) GetListen() (string, error) {
	return s.getString("webListen")
}

func (s *SettingService) SetListen(ip string) error {
	if err := checkListenAddressLocal(webListenerName, ip); err != nil {
		return err
	}
	if err := s.checkListenerSetting("webListen", ip); err != nil {
		return err
	}
	return s.setString("webListen", ip)
}

func (s *SettingService) GetWebDomain() (string, error) {
	return s.getString("webDomain")
}

func (s *SettingService) GetTgBotToken() (string, error) {
	return s.getString("tgBotToken")
}

func (s *SettingService) SetTgBotToken(token string) error {
	return s.setString("tgBotToken", token)
}

func (s *SettingService) GetTgBotProxy() (string, error) {
	return s.getString("tgBotProxy")
}

func (s *SettingService) SetTgBotProxy(token string) error {
	return s.setString("tgBotProxy", token)
}

// GetPanelOutbound returns the Xray outbound tag the panel's own outbound
// requests (version checks, Telegram, subscription fetches) are routed through.
func (s *SettingService) GetPanelOutbound() (string, error) {
	return s.getString("panelOutbound")
}

func (s *SettingService) SetPanelOutbound(tag string) error {
	return s.setString("panelOutbound", tag)
}

// PanelEgressProxyURL resolves the panel's loopback SOCKS bridge (see injectPanelEgress). "" means a
// direct connection: no pin, or no bridge yet. A pin to a disabled outbound is an error instead.
func (s *SettingService) PanelEgressProxyURL() (string, error) {
	tag, err := s.GetPanelOutbound()
	if err != nil {
		return "", fmt.Errorf("cannot tell whether the panel is pinned to an outbound: %w", err)
	}
	if tag == "" {
		return "", nil
	}
	proxyURL, err := egressBridgeURL(PanelEgressInboundTag, tag)
	if err == nil && proxyURL == "" {
		logger.Warning("panel outbound [", tag, "] is set but the running Xray does not lead there, using a direct connection")
	}
	return proxyURL, err
}

// ErrNodeEgressDown means that this panel has no way to a node pinned to an outbound now. It is no word on the node.
var ErrNodeEgressDown = errors.New("Xray on this panel is not running or has no such outbound")

func refuseWithoutBridge(tag string) error {
	return fmt.Errorf("the connection pinned to outbound %q is refused: %w", tag, ErrNodeEgressDown)
}

// NodeEgressProxyURL resolves the bridge to a node pinned to an outbound. Unlike the panel's own requests, it is
// never dialed directly: that would show this server's address, and only the core here can be down.
func (s *SettingService) NodeEgressProxyURL(nodeID int, outboundTag string) (string, error) {
	proxyURL, err := egressBridgeURL(NodeEgressInboundTag(nodeID), outboundTag)
	if err == nil && proxyURL == "" {
		err = refuseWithoutBridge(outboundTag)
	}
	return proxyURL, err
}

// egressBridgeURL is empty while the running core does not have the bridge.
func egressBridgeURL(bridge, tag string) (string, error) {
	if err := refuseLostEgress(tag); err != nil {
		return "", err
	}
	if address := egressBridgeAddress(bridge); address != "" {
		return "socks5://" + address, nil
	}
	return "", nil
}

func egressBridgeAddress(bridge string) string {
	proc := XrayProcess()
	if proc == nil || !proc.IsRunning() {
		return ""
	}
	cfg := proc.GetConfig()
	if cfg == nil {
		return ""
	}
	for i := range cfg.InboundConfigs {
		if cfg.InboundConfigs[i].Tag == bridge {
			return fmt.Sprintf("127.0.0.1:%d", cfg.InboundConfigs[i].Port)
		}
	}
	return ""
}

type refusedTransport struct{ err error }

func (r refusedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return nil, r.err
}

// NewProxiedHTTPClient returns an HTTP client that routes the panel's own
// outbound requests through the configured panel outbound (via the loopback
// SOCKS bridge in the running Xray). When the feature is off or the bridge
// is unavailable it falls back to a direct client.
func (s *SettingService) NewProxiedHTTPClient(timeout time.Duration) *http.Client {
	proxyUrl, err := s.PanelEgressProxyURL()
	if err != nil {
		// The pinned outbound is disabled: fail every request rather than dial directly.
		return &http.Client{Timeout: timeout, Transport: refusedTransport{err}}
	}
	client, err := netproxy.NewHTTPClient(proxyUrl, timeout)
	if err != nil {
		logger.Warningf("Invalid panel egress proxy %q, using direct connection: %v", proxyUrl, err)
		return &http.Client{Timeout: timeout}
	}
	return client
}

func (s *SettingService) GetTgBotAPIServer() (string, error) {
	return s.getString("tgBotAPIServer")
}

func (s *SettingService) SetTgBotAPIServer(token string) error {
	return s.setString("tgBotAPIServer", token)
}

func (s *SettingService) GetTgBotChatId() (string, error) {
	return s.getString("tgBotChatId")
}

func (s *SettingService) SetTgBotChatId(chatIds string) error {
	return s.setString("tgBotChatId", chatIds)
}

func (s *SettingService) GetTgbotEnabled() (bool, error) {
	return s.getBool("tgBotEnable")
}

func (s *SettingService) SetTgbotEnabled(value bool) error {
	return s.setBool("tgBotEnable", value)
}

func (s *SettingService) GetTgbotRuntime() (string, error) {
	return s.getString("tgRunTime")
}

func (s *SettingService) SetTgbotRuntime(time string) error {
	return s.setString("tgRunTime", time)
}

func (s *SettingService) GetTgBotBackup() (bool, error) {
	return s.getBool("tgBotBackup")
}

func (s *SettingService) GetTgCpu() (int, error) {
	return s.getInt("tgCpu")
}

func (s *SettingService) GetTgMemory() (int, error) {
	return s.getInt("tgMemory")
}

func (s *SettingService) SetTgMemory(value int) error {
	return s.setInt("tgMemory", value)
}

func (s *SettingService) GetTgLang() (string, error) {
	return s.getString("tgLang")
}

func (s *SettingService) GetTwoFactorEnable() (bool, error) {
	return s.getBool("twoFactorEnable")
}

func (s *SettingService) SetTwoFactorEnable(value bool) error {
	return s.setBool("twoFactorEnable", value)
}

func (s *SettingService) GetTwoFactorToken() (string, error) {
	return s.getString("twoFactorToken")
}

func (s *SettingService) SetTwoFactorToken(value string) error {
	return s.setString("twoFactorToken", value)
}

// ResetTwoFactorOnCredentialUpdate applies the existing credential-change
// 2FA policy within the same transaction as the authenticated user update.
func (s *SettingService) ResetTwoFactorOnCredentialUpdate(tx *gorm.DB) error {
	raw, err := getStringSetting(tx, "twoFactorEnable")
	if err != nil {
		return err
	}
	enabled, err := strconv.ParseBool(effectiveSettingValue("twoFactorEnable", raw))
	if err != nil || !enabled {
		return err
	}
	if err := saveSettingOn(tx, "twoFactorEnable", "false"); err != nil {
		return err
	}
	return saveSettingOn(tx, "twoFactorToken", "")
}

func (s *SettingService) VerifyTwoFactorCode(code string) error {
	enabled, err := s.GetTwoFactorEnable()
	if err != nil {
		return err
	}
	if !enabled {
		return nil
	}
	token, err := s.GetTwoFactorToken()
	if err != nil {
		return err
	}
	if strings.TrimSpace(token) == "" || !totp.VerifyWithSkew(token, strings.TrimSpace(code), time.Now()) {
		return common.NewError("invalid two factor code")
	}
	return nil
}

func (s *SettingService) GetPort() (int, error) {
	return s.getInt("webPort")
}

// GetListenPort returns the port the panel actually listens on: a valid
// XUI_PORT overrides the stored webPort.
func (s *SettingService) GetListenPort() (int, error) {
	if port, configured, err := config.GetPortOverride(); configured && err == nil {
		return port, nil
	}
	return s.GetPort()
}

func (s *SettingService) SetPort(port int) error {
	// The settings page enforces this range; the CLI reaches here without it.
	if port < 1 || port > math.MaxUint16 {
		return common.NewErrorf("web port %d is not a valid port: use 1-65535", port)
	}
	if err := s.checkListenerSetting("webPort", strconv.Itoa(port)); err != nil {
		return err
	}
	return s.setInt("webPort", port)
}

func (s *SettingService) SetCertFile(webCertFile string) error {
	return s.setString("webCertFile", webCertFile)
}

func (s *SettingService) GetCertFile() (string, error) {
	return s.getString("webCertFile")
}

// DirectHTTPSConfigured reports whether the next panel start serves TLS itself:
// the stored certificate and key must both be set and load as a pair.
func (s *SettingService) DirectHTTPSConfigured() bool {
	certFile, certErr := s.GetCertFile()
	keyFile, keyErr := s.GetKeyFile()
	if certErr != nil || keyErr != nil || certFile == "" || keyFile == "" {
		return false
	}
	_, err := tls.LoadX509KeyPair(certFile, keyFile)
	return err == nil
}

func (s *SettingService) SetKeyFile(webKeyFile string) error {
	return s.setString("webKeyFile", webKeyFile)
}

func (s *SettingService) GetKeyFile() (string, error) {
	return s.getString("webKeyFile")
}

func (s *SettingService) GetExpireDiff() (int, error) {
	return s.getInt("expireDiff")
}

func (s *SettingService) GetTrafficDiff() (int, error) {
	return s.getInt("trafficDiff")
}

func (s *SettingService) GetPublicIpRefreshMinutes() (int, error) {
	return s.getInt("publicIpRefreshMinutes")
}

func (s *SettingService) GetPublicIpv6Detect() (bool, error) {
	return s.getBool("publicIpv6Detect")
}

func (s *SettingService) GetPublicIpv4Override() (string, error) {
	return s.getString("publicIpv4Override")
}

func (s *SettingService) GetPublicIpv6Override() (string, error) {
	return s.getString("publicIpv6Override")
}

func (s *SettingService) GetSessionMaxAge() (int, error) {
	return s.getInt("sessionMaxAge")
}

// GetIpLimitAllowlist returns the operator's trusted addresses and networks,
// which the IP limit neither counts nor bans.
func (s *SettingService) GetIpLimitAllowlist() (string, error) {
	return s.getString("ipLimitAllowlist")
}

func (s *SettingService) GetTrustedProxyCIDRs() (string, error) {
	return s.getString("trustedProxyCIDRs")
}

func (s *SettingService) GetTrustedProxyCIDRsWithContext(ctx context.Context) (string, error) {
	return s.getStringWithContext(ctx, "trustedProxyCIDRs")
}

func (s *SettingService) GetRealityScanCandidates() (string, error) {
	return s.getString("realityScanCandidates")
}

func (s *SettingService) GetRemarkTemplate() (string, error) {
	return s.getString("remarkTemplate")
}

func (s *SettingService) GetSubShowIdentityOnAllLinks() (bool, error) {
	return s.getBool("subShowIdentityOnAllLinks")
}

func (s *SettingService) GetSubInfoNodeEnable() (bool, error) {
	return s.getBool("subInfoNodeEnable")
}

func (s *SettingService) GetSubHwidRejectWithConfig() (bool, error) {
	return s.getBool("subHwidRejectWithConfig")
}

func (s *SettingService) GetSubHwidManualImportOnPage() (bool, error) {
	return s.getBool("subHwidManualImportOnPage")
}

func (s *SettingService) GetMcpEnable() (bool, error) {
	return s.getBool("mcpEnable")
}

func (s *SettingService) GetSubHostSortMode() (string, error) {
	return s.getString("subHostSortMode")
}

// GetInboundListOrder reads the panel's default inbound order, falling back
// to id for unknown values so a stale setting cannot break the list.
func (s *SettingService) GetInboundListOrder() (string, error) {
	mode, err := s.getString("inboundListOrder")
	if err != nil {
		return "id", err
	}
	switch mode {
	case "id", "remark", "port", "protocol", "subSortIndex":
		return mode, nil
	default:
		return "id", nil
	}
}

func (s *SettingService) GetSubCalendarExpireInclusive() (bool, error) {
	return s.getBool("subCalendarExpireInclusive")
}

func (s *SettingService) GetSubExpiredTemplate() (string, error) {
	return s.getString("subExpiredTemplate")
}

func (s *SettingService) GetSubTrafficDepletedTemplate() (string, error) {
	return s.getString("subTrafficDepletedTemplate")
}

func (s *SettingService) GetSecret() ([]byte, error) {
	secret, err := s.getString("secret")
	if secret == "" || secret == defaultValueMap["secret"] {
		if secret == "" {
			secret = defaultValueMap["secret"]
		}
		saveErr := s.saveSetting("secret", secret)
		if saveErr != nil {
			logger.Warning("save secret failed:", saveErr)
		}
	}
	return []byte(secret), err
}

func init() {
	runtime.SetMasterGuidProvider(func() string {
		guid, err := (&SettingService{}).GetPanelGuid()
		if err != nil {
			return ""
		}
		return guid
	})
}

// GetPanelGuid returns this panel's stable self-identifier, persisting a
// freshly generated UUID on first read. It is the globally stable node
// identity used to attribute online clients and inbounds to the physical
// node that hosts them across a chain of nodes (#4983), where per-panel
// autoincrement node ids are meaningless one hop away.
func (s *SettingService) GetPanelGuid() (string, error) {
	db := database.GetDB()
	val, found, err := settingsCache.get(db, "panelGuid")
	if err != nil {
		return "", err
	}
	if found && strings.TrimSpace(val) != "" {
		return strings.TrimSpace(val), nil
	}
	guid := defaultValueMap["panelGuid"]
	if guid == "" {
		guid = uuid.NewString()
	}
	if saveErr := s.saveSetting("panelGuid", guid); saveErr != nil {
		logger.Warning("save panelGuid failed:", saveErr)
	}
	return guid, nil
}

// GetPanelGuidInTx reads or initializes panelGuid inside tx without caching
// uncommitted state so a rolled-back transaction never poisons settingsCache.
func (s *SettingService) GetPanelGuidInTx(tx *gorm.DB) (string, error) {
	if db := database.GetDB(); db != nil {
		if entry, _, ok := settingsCache.lookup(db, "panelGuid", time.Now()); ok && entry.found && strings.TrimSpace(entry.value) != "" {
			return strings.TrimSpace(entry.value), nil
		}
	}
	var setting model.Setting
	err := tx.Select("id", "value").Where("key = ?", "panelGuid").Take(&setting).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", err
	}
	if val := strings.TrimSpace(setting.Value); val != "" {
		return val, nil
	}
	val := defaultValueMap["panelGuid"]
	if val == "" {
		val = uuid.NewString()
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if err := tx.Create(&model.Setting{Key: "panelGuid", Value: val}).Error; err != nil {
			return "", err
		}
	} else {
		if err := tx.Model(&model.Setting{}).Where("id = ?", setting.Id).Update("value", val).Error; err != nil {
			return "", err
		}
	}
	return val, nil
}

func (s *SettingService) SetBasePath(basePath string) error {
	if !strings.HasPrefix(basePath, "/") {
		basePath = "/" + basePath
	}
	if !strings.HasSuffix(basePath, "/") {
		basePath += "/"
	}
	return s.setString("webBasePath", basePath)
}

func (s *SettingService) GetBasePath() (string, error) {
	basePath, err := s.getString("webBasePath")
	if err != nil {
		return "", err
	}
	return normalizeBasePath(basePath), nil
}

func (s *SettingService) GetTimeLocation() (*time.Location, error) {
	l, err := s.getString("timeLocation")
	if err != nil {
		return nil, err
	}
	return loadSettingTimeLocation(l), nil
}

func loadSettingTimeLocation(l string) *time.Location {
	location, err := time.LoadLocation(l)
	if err != nil {
		defaultLocation := defaultValueMap["timeLocation"]
		logger.Errorf("location <%v> not exist, using default location: %v", l, defaultLocation)
		location, err = time.LoadLocation(defaultLocation)
		if err != nil {
			logger.Errorf("failed to load default location, using UTC: %v", err)
			return time.UTC
		}
	}
	return location
}

func (s *SettingService) GetSubEnable() (bool, error) {
	return s.getBool("subEnable")
}

func (s *SettingService) GetSubEnableWithContext(ctx context.Context) (bool, error) {
	return s.getBoolWithContext(ctx, "subEnable")
}

func (s *SettingService) GetHappLinkEnable() (bool, error) {
	return s.getBool("happLinkEnable")
}

func (s *SettingService) GetSubJsonEnable() (bool, error) {
	return s.getBool("subJsonEnable")
}

func (s *SettingService) GetSubJsonAutoDetect() (bool, error) {
	return s.getBool("subJsonAutoDetect")
}

func (s *SettingService) GetSubJsonAlwaysArray() (bool, error) {
	return s.getBool("subJsonAlwaysArray")
}

func (s *SettingService) GetSubJsonUserAgentRegex() (string, error) {
	return s.getString("subJsonUserAgentRegex")
}

func (s *SettingService) GetSubClashAutoDetect() (bool, error) {
	return s.getBool("subClashAutoDetect")
}

func (s *SettingService) GetSubClashUserAgentRegex() (string, error) {
	return s.getString("subClashUserAgentRegex")
}

func (s *SettingService) GetSubTitle() (string, error) {
	return s.getString("subTitle")
}

func (s *SettingService) GetSubSupportUrl() (string, error) {
	value, err := s.getString("subSupportUrl")
	return common.EnsureURLScheme(value), err
}

func (s *SettingService) GetSubProfileUrl() (string, error) {
	value, err := s.getString("subProfileUrl")
	return common.EnsureURLScheme(value), err
}

func (s *SettingService) GetSubProfileMode() (string, error) {
	setting, err := s.getSetting("subProfileMode")
	if err != nil && !database.IsNotFound(err) {
		return SubProfileModeNone, err
	}
	if err == nil && setting.Value != "" {
		return effectiveSubProfileMode(setting.Value, ""), nil
	}
	profileURL, err := s.getString("subProfileUrl")
	if err != nil {
		return SubProfileModeNone, err
	}
	return effectiveSubProfileMode("", profileURL), nil
}

func effectiveSubProfileMode(mode, profileURL string) string {
	switch mode {
	case SubProfileModeNone, SubProfileModeBuiltin, SubProfileModeCustom:
		return mode
	case "":
		// Older settings have no mode; only an existing custom URL opts them in.
		if strings.TrimSpace(profileURL) != "" {
			return SubProfileModeCustom
		}
	}
	return SubProfileModeNone
}

func (s *SettingService) GetSubAnnounce() (string, error) {
	return s.getString("subAnnounce")
}

func (s *SettingService) GetSubEnableRouting() (bool, error) {
	return s.getBool("subEnableRouting")
}

func (s *SettingService) GetSubRoutingRules() (string, error) {
	return s.getString("subRoutingRules")
}

func (s *SettingService) GetSubHideSettings() (bool, error) {
	return s.getBool("subHideSettings")
}

func (s *SettingService) GetSubHappAutoDetect() (bool, error) {
	return s.getBool("subHappAutoDetect")
}

func (s *SettingService) GetSubHappProviderId() (string, error) {
	return s.getString("subHappProviderId")
}

func (s *SettingService) GetSubHappNewUrl() (string, error) {
	return s.getString("subHappNewUrl")
}

func (s *SettingService) GetSubHappFallbackUrl() (string, error) {
	return s.getString("subHappFallbackUrl")
}

func (s *SettingService) GetSubHappSubInfoColor() (string, error) {
	return s.getString("subHappSubInfoColor")
}

func (s *SettingService) GetSubHappSubInfoText() (string, error) {
	return s.getString("subHappSubInfoText")
}

func (s *SettingService) GetSubHappSubInfoButtonText() (string, error) {
	return s.getString("subHappSubInfoButtonText")
}

func (s *SettingService) GetSubHappSubInfoButtonLink() (string, error) {
	return s.getString("subHappSubInfoButtonLink")
}

func (s *SettingService) GetSubHappSubExpire() (bool, error) {
	return s.getBool("subHappSubExpire")
}

func (s *SettingService) GetSubHappSubExpireButtonLink() (string, error) {
	return s.getString("subHappSubExpireButtonLink")
}

func (s *SettingService) GetSubHappNotificationExpire() (bool, error) {
	return s.getBool("subHappNotificationExpire")
}

func (s *SettingService) GetSubHappNoLimit() (bool, error) {
	return s.getBool("subHappNoLimit")
}

func (s *SettingService) GetSubHappAlwaysHwid() (bool, error) {
	return s.getBool("subHappAlwaysHwid")
}

func (s *SettingService) GetSubHappTunMode() (string, error) {
	return s.getString("subHappTunMode")
}

func (s *SettingService) GetSubHappTunType() (string, error) {
	return s.getString("subHappTunType")
}

func (s *SettingService) GetSubHappExcludeRoutes() (string, error) {
	return s.getString("subHappExcludeRoutes")
}

func (s *SettingService) GetSubHappExcludeApns() (bool, error) {
	return s.getBool("subHappExcludeApns")
}

func (s *SettingService) GetSubHappColorProfile() (string, error) {
	return s.getString("subHappColorProfile")
}

func (s *SettingService) GetSubHappPingType() (string, error) {
	return s.getString("subHappPingType")
}

func (s *SettingService) GetSubHappProxyPingMode() (string, error) {
	return s.getString("subHappProxyPingMode")
}

func (s *SettingService) GetSubHappAutoConnect() (bool, error) {
	return s.getBool("subHappAutoConnect")
}

func (s *SettingService) GetSubHappAutoConnectType() (string, error) {
	return s.getString("subHappAutoConnectType")
}

func (s *SettingService) GetSubHappPerAppMode() (string, error) {
	return s.getString("subHappPerAppMode")
}

func (s *SettingService) GetSubHappPerAppList() (string, error) {
	return s.getString("subHappPerAppList")
}

func (s *SettingService) GetSubHappLocalProxyAuth() (string, error) {
	return s.getString("subHappLocalProxyAuth")
}

func (s *SettingService) GetSubIncyEnableRouting() (bool, error) {
	return s.getBool("subIncyEnableRouting")
}

func (s *SettingService) GetSubIncyRoutingRules() (string, error) {
	return s.getString("subIncyRoutingRules")
}

func (s *SettingService) GetSubIncyAppAutoDetect() (bool, error) {
	return s.getBool("subIncyAppAutoDetect")
}

func (s *SettingService) GetSubIncyProfileDescription() (string, error) {
	return s.getString("subIncyProfileDescription")
}

func (s *SettingService) GetSubIncySortOrder() (string, error) {
	return s.getString("subIncySortOrder")
}

func (s *SettingService) GetSubIncySupportEmail() (string, error) {
	return s.getString("subIncySupportEmail")
}

func (s *SettingService) GetSubIncyAnnounceUrl() (string, error) {
	return s.getString("subIncyAnnounceUrl")
}

func (s *SettingService) GetSubIncyPremiumUrl() (string, error) {
	return s.getString("subIncyPremiumUrl")
}

func (s *SettingService) GetSubIncyBannerText() (string, error) {
	return s.getString("subIncyBannerText")
}

func (s *SettingService) GetSubIncyBannerButtonText() (string, error) {
	return s.getString("subIncyBannerButtonText")
}

func (s *SettingService) GetSubIncyBannerButtonUrl() (string, error) {
	return s.getString("subIncyBannerButtonUrl")
}

func (s *SettingService) GetSubIncyBannerBgColor() (string, error) {
	return s.getString("subIncyBannerBgColor")
}

func (s *SettingService) GetSubIncyBannerButtonColor() (string, error) {
	return s.getString("subIncyBannerButtonColor")
}

func (s *SettingService) GetSubIncyHideUrl() (string, error) {
	return s.getString("subIncyHideUrl")
}

func (s *SettingService) GetSubIncyHideCheck() (string, error) {
	return s.getString("subIncyHideCheck")
}

func (s *SettingService) GetSubIncyNoLimitEnabled() (string, error) {
	return s.getString("subIncyNoLimitEnabled")
}

func (s *SettingService) GetSubIncyPerAppEnable() (string, error) {
	return s.getString("subIncyPerAppEnable")
}

func (s *SettingService) GetSubIncyPerAppMode() (string, error) {
	return s.getString("subIncyPerAppMode")
}

func (s *SettingService) GetSubIncyPerAppList() (string, error) {
	return s.getString("subIncyPerAppList")
}

func (s *SettingService) GetSubIncyFragmentationEnable() (string, error) {
	return s.getString("subIncyFragmentationEnable")
}

func (s *SettingService) GetSubIncyFragmentLength() (string, error) {
	return s.getString("subIncyFragmentLength")
}

func (s *SettingService) GetSubIncyFragmentInterval() (string, error) {
	return s.getString("subIncyFragmentInterval")
}

func (s *SettingService) GetSubIncyFragmentPackets() (string, error) {
	return s.getString("subIncyFragmentPackets")
}

func (s *SettingService) GetSubIncyNoisesEnable() (string, error) {
	return s.getString("subIncyNoisesEnable")
}

func (s *SettingService) GetSubIncyNoisesType() (string, error) {
	return s.getString("subIncyNoisesType")
}

func (s *SettingService) GetSubIncyNoisesPacket() (string, error) {
	return s.getString("subIncyNoisesPacket")
}

func (s *SettingService) GetSubIncyNoisesDelay() (string, error) {
	return s.getString("subIncyNoisesDelay")
}

func (s *SettingService) GetSubIncyResolveEnable() (string, error) {
	return s.getString("subIncyResolveEnable")
}

func (s *SettingService) GetSubIncyResolveDnsDomain() (string, error) {
	return s.getString("subIncyResolveDnsDomain")
}

func (s *SettingService) GetSubIncyResolveDnsIp() (string, error) {
	return s.getString("subIncyResolveDnsIp")
}

func (s *SettingService) GetSubListen() (string, error) {
	return s.getString("subListen")
}

func (s *SettingService) GetSubPort() (int, error) {
	return s.getInt("subPort")
}

func (s *SettingService) GetSubPath() (string, error) {
	return s.getString("subPath")
}

func (s *SettingService) GetSubJsonPath() (string, error) {
	return s.getString("subJsonPath")
}

func (s *SettingService) GetSubDomain() (string, error) {
	return s.getString("subDomain")
}

func (s *SettingService) SetSubCertFile(subCertFile string) error {
	return s.setString("subCertFile", subCertFile)
}

func (s *SettingService) GetSubCertFile() (string, error) {
	return s.getString("subCertFile")
}

func (s *SettingService) SetSubKeyFile(subKeyFile string) error {
	return s.setString("subKeyFile", subKeyFile)
}

func (s *SettingService) GetSubKeyFile() (string, error) {
	return s.getString("subKeyFile")
}

func (s *SettingService) GetSubUpdates() (string, error) {
	return s.getString("subUpdates")
}

func (s *SettingService) GetSubRateLimitEnable() (bool, error) {
	return s.getBool("subRateLimitEnable")
}

func (s *SettingService) GetSubRateLimit() (int, error) {
	return s.getInt("subRateLimit")
}

func (s *SettingService) GetSubLeakAlertEnable() (bool, error) {
	return s.getBool("subLeakAlertEnable")
}

func (s *SettingService) GetSubLeakAlertMaxIPs() (int, error) {
	return s.getInt("subLeakAlertMaxIPs")
}

func (s *SettingService) GetSubLeakAlertWindowHours() (int, error) {
	return s.getInt("subLeakAlertWindowHours")
}

func (s *SettingService) GetExternalSubUserAgent() (string, error) {
	value, err := s.getString("externalSubUserAgent")
	if err != nil {
		return DefaultExternalSubUserAgent, err
	}
	if value = strings.TrimSpace(value); value == "" {
		return DefaultExternalSubUserAgent, nil
	}
	return value, nil
}

func (s *SettingService) GetExternalSubUserAgentWithContext(ctx context.Context) (string, error) {
	value, err := s.getStringWithContext(ctx, "externalSubUserAgent")
	if err != nil {
		return DefaultExternalSubUserAgent, err
	}
	if value = strings.TrimSpace(value); value == "" {
		return DefaultExternalSubUserAgent, nil
	}
	return value, nil
}

func (s *SettingService) GetSubEncrypt() (bool, error) {
	return s.getBool("subEncrypt")
}

func (s *SettingService) GetPageSize() (int, error) {
	return s.getInt("pageSize")
}

func (s *SettingService) GetSubURI() (string, error) {
	return s.getString("subURI")
}

func (s *SettingService) GetSubURIWithContext(ctx context.Context) (string, error) {
	return s.getStringWithContext(ctx, "subURI")
}

func (s *SettingService) GetSubJsonURI() (string, error) {
	return s.getString("subJsonURI")
}

func (s *SettingService) GetSubJsonURIWithContext(ctx context.Context) (string, error) {
	return s.getStringWithContext(ctx, "subJsonURI")
}

func (s *SettingService) GetSubClashEnable() (bool, error) {
	return s.getBool("subClashEnable")
}

func (s *SettingService) GetSubPageEnable() (bool, error) {
	return s.getBool(subPageEnableKey)
}

func (s *SettingService) GetSubClashPath() (string, error) {
	return s.getString("subClashPath")
}

func (s *SettingService) GetSubClashURI() (string, error) {
	return s.getString("subClashURI")
}

func (s *SettingService) GetSubClashURIWithContext(ctx context.Context) (string, error) {
	return s.getStringWithContext(ctx, "subClashURI")
}

func (s *SettingService) GetSubClashEnableRouting() (bool, error) {
	return s.getBool("subClashEnableRouting")
}

func (s *SettingService) GetSubClashRules() (string, error) {
	return s.getString("subClashRules")
}

func (s *SettingService) GetSubClashRemoteDNS() (bool, error) {
	return s.getBool("subClashRemoteDNS")
}

func (s *SettingService) GetSubJsonMux() (string, error) {
	return s.getString("subJsonMux")
}

func (s *SettingService) GetSubJsonRules() (string, error) {
	return s.getString("subJsonRules")
}

func (s *SettingService) GetSubJsonDomainStrategy() (string, error) {
	return s.getString(subJsonDomainStrategyKey)
}

func (s *SettingService) GetSubJsonRoutingRules() (string, error) {
	return s.getString("subJsonRoutingRules")
}

func (s *SettingService) GetSubJsonDns() (string, error) {
	return s.getString("subJsonDns")
}

func (s *SettingService) GetSubJsonFinalMask() (string, error) {
	return s.getString("subJsonFinalMask")
}

func (s *SettingService) GetSubJsonObservatory() (string, error) {
	return s.getString("subJsonObservatory")
}

func (s *SettingService) GetSubThemeDir() (string, error) {
	return s.getString("subThemeDir")
}

func (s *SettingService) GetDatepicker() (string, error) {
	return s.getString("datepicker")
}

func (s *SettingService) GetWarp() (string, error) {
	return s.getString("warp")
}

func (s *SettingService) SetWarp(data string) error {
	return s.setString("warp", data)
}

func (s *SettingService) GetNord() (string, error) {
	return s.getString("nord")
}

func (s *SettingService) SetNord(data string) error {
	return s.setString("nord", data)
}

func (s *SettingService) GetPia() (string, error) {
	return s.getString("pia")
}

func (s *SettingService) SetPia(data string) error {
	return s.setString("pia", data)
}

func (s *SettingService) GetExternalTrafficInformEnable() (bool, error) {
	return s.getBool("externalTrafficInformEnable")
}

func (s *SettingService) SetExternalTrafficInformEnable(value bool) error {
	return s.setBool("externalTrafficInformEnable", value)
}

func (s *SettingService) GetExternalTrafficInformURI() (string, error) {
	return s.getString("externalTrafficInformURI")
}

func (s *SettingService) SetExternalTrafficInformURI(InformURI string) error {
	return s.setString("externalTrafficInformURI", InformURI)
}

func (s *SettingService) GetRestartXrayOnClientDisable() (bool, error) {
	return s.getBool("restartXrayOnClientDisable")
}

func (s *SettingService) SetRestartXrayOnClientDisable(value bool) error {
	return s.setBool("restartXrayOnClientDisable", value)
}

// GetDevChannelEnable reports whether the panel self-update tracks the rolling
// per-commit dev release instead of the latest stable tag.
func (s *SettingService) GetDevChannelEnable() (bool, error) {
	return s.getBool("devChannelEnable")
}

func (s *SettingService) SetDevChannelEnable(value bool) error {
	return s.setBool("devChannelEnable", value)
}

// GetIpLimitEnable reports whether the IP-limit feature is available. Always
// true since the panel enforces limits via the core's online-stats API; on an
// older core the job falls back to access-log parsing and warns there when the
// log is missing, so the UI no longer hides the field behind that condition.
func (s *SettingService) GetIpLimitEnable() (bool, error) {
	return true, nil
}

// GetAccessLogEnable reports whether an Xray access log is configured. Used by
// the UI for features that genuinely read the log file (the xray log viewer) —
// distinct from IP limiting, which works without it.
func (s *SettingService) GetAccessLogEnable() (bool, error) {
	accessLogPath, err := xray.GetAccessLogPath()
	if err != nil {
		return false, err
	}
	return (accessLogPath != "none" && accessLogPath != ""), nil
}

// GetLdapEnable returns whether LDAP is enabled.
func (s *SettingService) GetLdapEnable() (bool, error) {
	return s.getBool("ldapEnable")
}

func (s *SettingService) GetLdapHost() (string, error) {
	return s.getString("ldapHost")
}

func (s *SettingService) GetLdapPort() (int, error) {
	return s.getInt("ldapPort")
}

func (s *SettingService) GetLdapUseTLS() (bool, error) {
	return s.getBool("ldapUseTLS")
}

func (s *SettingService) GetLdapInsecureSkipVerify() (bool, error) {
	return s.getBool("ldapInsecureSkipVerify")
}

func (s *SettingService) GetLdapBindDN() (string, error) {
	return s.getString("ldapBindDN")
}

func (s *SettingService) GetLdapPassword() (string, error) {
	return s.getString("ldapPassword")
}

func (s *SettingService) GetLdapBaseDN() (string, error) {
	return s.getString("ldapBaseDN")
}

func (s *SettingService) GetLdapUserFilter() (string, error) {
	return s.getString("ldapUserFilter")
}

func (s *SettingService) GetLdapUserAttr() (string, error) {
	return s.getString("ldapUserAttr")
}

func (s *SettingService) GetLdapVlessField() (string, error) {
	return s.getString("ldapVlessField")
}

func (s *SettingService) GetLdapSyncCron() (string, error) {
	return s.getString("ldapSyncCron")
}

func (s *SettingService) GetLdapFlagField() (string, error) {
	return s.getString("ldapFlagField")
}

func (s *SettingService) GetLdapTruthyValues() (string, error) {
	return s.getString("ldapTruthyValues")
}

func (s *SettingService) GetLdapInvertFlag() (bool, error) {
	return s.getBool("ldapInvertFlag")
}

func (s *SettingService) GetLdapInboundTags() (string, error) {
	return s.getString("ldapInboundTags")
}

func (s *SettingService) GetLdapAutoCreate() (bool, error) {
	return s.getBool("ldapAutoCreate")
}

func (s *SettingService) GetLdapAutoDelete() (bool, error) {
	return s.getBool("ldapAutoDelete")
}

func (s *SettingService) GetLdapDefaultTotalGB() (int, error) {
	return s.getInt("ldapDefaultTotalGB")
}

func (s *SettingService) GetLdapDefaultExpiryDays() (int, error) {
	return s.getInt("ldapDefaultExpiryDays")
}

func (s *SettingService) GetLdapDefaultLimitIP() (int, error) {
	return s.getInt("ldapDefaultLimitIP")
}

// Event bus — per-subscriber event filtering

func (s *SettingService) GetTgEnabledEvents() (string, error) {
	return s.getString("tgEnabledEvents")
}

func (s *SettingService) SetTgEnabledEvents(events string) error {
	return s.setString("tgEnabledEvents", events)
}

func (s *SettingService) GetSmtpEnabledEvents() (string, error) {
	return s.getString("smtpEnabledEvents")
}

func (s *SettingService) SetSmtpEnabledEvents(events string) error {
	return s.setString("smtpEnabledEvents", events)
}

// Email (SMTP) settings

func (s *SettingService) GetSmtpEnable() (bool, error) {
	return s.getBool("smtpEnable")
}

func (s *SettingService) SetSmtpEnable(value bool) error {
	return s.setBool("smtpEnable", value)
}

func (s *SettingService) GetSmtpHost() (string, error) {
	return s.getString("smtpHost")
}

func (s *SettingService) SetSmtpHost(value string) error {
	return s.setString("smtpHost", value)
}

func (s *SettingService) GetSmtpPort() (int, error) {
	return s.getInt("smtpPort")
}

func (s *SettingService) SetSmtpPort(value int) error {
	return s.setInt("smtpPort", value)
}

func (s *SettingService) GetSmtpUsername() (string, error) {
	return s.getString("smtpUsername")
}

func (s *SettingService) SetSmtpUsername(value string) error {
	return s.setString("smtpUsername", value)
}

func (s *SettingService) GetSmtpFrom() (string, error) {
	return s.getString("smtpFrom")
}

func (s *SettingService) SetSmtpFrom(value string) error {
	return s.setString("smtpFrom", value)
}

func (s *SettingService) GetSmtpFromName() (string, error) {
	return s.getString("smtpFromName")
}

func (s *SettingService) SetSmtpFromName(value string) error {
	return s.setString("smtpFromName", value)
}

func (s *SettingService) GetSmtpPassword() (string, error) {
	return s.getString("smtpPassword")
}

func (s *SettingService) SetSmtpPassword(value string) error {
	return s.setString("smtpPassword", value)
}

func (s *SettingService) GetSmtpTo() (string, error) {
	return s.getString("smtpTo")
}

func (s *SettingService) SetSmtpTo(value string) error {
	return s.setString("smtpTo", value)
}

func (s *SettingService) GetSmtpEncryptionType() (string, error) {
	return s.getString("smtpEncryptionType")
}

func (s *SettingService) SetSmtpEncryptionType(value string) error {
	return s.setString("smtpEncryptionType", value)
}

func (s *SettingService) GetSmtpCpu() (int, error) {
	return s.getInt("smtpCpu")
}

func (s *SettingService) SetSmtpCpu(value int) error {
	return s.setInt("smtpCpu", value)
}

func (s *SettingService) GetSmtpMemory() (int, error) {
	return s.getInt("smtpMemory")
}

func (s *SettingService) SetSmtpMemory(value int) error {
	return s.setInt("smtpMemory", value)
}

// Discord bot settings

func (s *SettingService) GetDiscordBotEnable() (bool, error) {
	return s.getBool("discordBotEnable")
}

func (s *SettingService) SetDiscordBotEnable(value bool) error {
	return s.setBool("discordBotEnable", value)
}

func (s *SettingService) GetDiscordBotToken() (string, error) {
	return s.getString("discordBotToken")
}

func (s *SettingService) SetDiscordBotToken(value string) error {
	return s.setString("discordBotToken", value)
}

func (s *SettingService) GetDiscordChannelId() (string, error) {
	return s.getString("discordChannelId")
}

func (s *SettingService) SetDiscordChannelId(value string) error {
	return s.setString("discordChannelId", value)
}

func (s *SettingService) GetDiscordAdminIds() (string, error) {
	return s.getString("discordAdminIds")
}

func (s *SettingService) SetDiscordAdminIds(value string) error {
	return s.setString("discordAdminIds", value)
}

func (s *SettingService) GetDiscordEnabledEvents() (string, error) {
	return s.getString("discordEnabledEvents")
}

func (s *SettingService) SetDiscordEnabledEvents(events string) error {
	return s.setString("discordEnabledEvents", events)
}

func (s *SettingService) GetDiscordCpu() (int, error) {
	return s.getInt("discordCpu")
}

func (s *SettingService) SetDiscordCpu(value int) error {
	return s.setInt("discordCpu", value)
}

func (s *SettingService) GetDiscordMemory() (int, error) {
	return s.getInt("discordMemory")
}

func (s *SettingService) SetDiscordMemory(value int) error {
	return s.setInt("discordMemory", value)
}

func (s *SettingService) GetDiscordRunTime() (string, error) {
	return s.getString("discordRunTime")
}

func (s *SettingService) SetDiscordRunTime(value string) error {
	return s.setString("discordRunTime", value)
}

func (s *SettingService) GetDiscordBotBackup() (bool, error) {
	return s.getBool("discordBotBackup")
}

func (s *SettingService) SetDiscordBotBackup(value bool) error {
	return s.setBool("discordBotBackup", value)
}

func (s *SettingService) GetDiscordLang() (string, error) {
	return s.getString("discordLang")
}

func (s *SettingService) SetDiscordLang(value string) error {
	return s.setString("discordLang", value)
}

// GetOutboundDownThreshold returns how many consecutive failed observatory
// probes an outbound must accumulate before an outbound.down notification is
// emitted. 1 preserves the legacy "notify on the first failed probe" behaviour.
func (s *SettingService) GetOutboundDownThreshold() (int, error) {
	return s.getInt("outboundDownThreshold")
}

func (s *SettingService) SetOutboundDownThreshold(value int) error {
	return s.setInt("outboundDownThreshold", value)
}

func (s *SettingService) GetNodeDownThreshold() (int, error) {
	return s.getInt("nodeDownThreshold")
}

func (s *SettingService) SetNodeDownThreshold(value int) error {
	return s.setInt("nodeDownThreshold", value)
}

// SecretClears marks redacted secrets the user explicitly emptied. Without a
// flag, a blank submitted secret means "unchanged" (the field is always served
// blank to the browser) and the stored value is preserved.
type SecretClears struct {
	TgBotToken        bool
	LdapPassword      bool
	SmtpPassword      bool
	DiscordBotToken   bool
	WechatWebhookURL  bool
	WechatToken       bool
	SubRiftAuthSecret bool
}

func (s *SettingService) UpdateAllSetting(allSetting *entity.AllSetting, clears SecretClears) error {
	preserveTrafficSelection := allSetting.NetworkTrafficMode == ""
	if allSetting.PostgresAutoMaintenanceTime != nil {
		if err := pgmaintenance.ValidateTime(*allSetting.PostgresAutoMaintenanceTime); err != nil {
			return err
		}
	}
	if seconds := allSetting.TrafficInformInterval; seconds != 0 && !validExternalTrafficInformInterval(seconds) {
		return errors.New("external traffic inform interval must be between 5 and 3600 seconds")
	}
	if seconds := allSetting.NodeTrafficFetchTimeout; seconds != 0 && (seconds < 1 || seconds > 30) {
		return errors.New("node traffic fetch timeout must be between 1 and 30 seconds")
	}
	if err := validateNetworkTrafficSettings(allSetting); err != nil {
		return err
	}
	switch allSetting.SubHostSortMode {
	case "":
		allSetting.SubHostSortMode = "inbound-first"
	case "inbound-first", "hosts-first":
	default:
		return errors.New("subscription host sort mode must be inbound-first or hosts-first")
	}
	switch allSetting.InboundListOrder {
	case "":
		allSetting.InboundListOrder = "id"
	case "id", "remark", "port", "protocol", "subSortIndex":
	default:
		return errors.New("inbound list order must be id, remark, port, protocol, or subSortIndex")
	}
	switch allSetting.SubProfileMode {
	case "", SubProfileModeNone, SubProfileModeBuiltin, SubProfileModeCustom:
		allSetting.SubProfileMode = effectiveSubProfileMode(allSetting.SubProfileMode, allSetting.SubProfileUrl)
	default:
		return errors.New("subscription profile mode must be none, builtin, or custom")
	}
	// Preserve rotated Rift secrets against concurrent normal Settings saves.
	riftPrivSubmitted := strings.TrimSpace(allSetting.SubRiftEd25519PrivateKey) != ""
	riftAuthSubmitted := strings.TrimSpace(allSetting.SubRiftAuthSecret) != "" || clears.SubRiftAuthSecret
	if err := s.preserveRedactedSecrets(allSetting, clears); err != nil {
		return err
	}
	riftHadStoredPriv := strings.TrimSpace(allSetting.SubRiftEd25519PrivateKey) != ""
	skipRiftKeypairWrite := !riftPrivSubmitted && riftHadStoredPriv
	skipRiftAuthWrite := !riftAuthSubmitted
	if allSetting.TwoFactorEnable {
		if !totp.ValidSecret(allSetting.TwoFactorToken) {
			return errors.New("two-factor secret must be a non-empty base32 key")
		}
		allSetting.TwoFactorToken = totp.NormalizeSecret(allSetting.TwoFactorToken)
	}
	if err := validateWechatSettings(allSetting); err != nil {
		return err
	}
	if err := validateSettingsURLs(allSetting); err != nil {
		return err
	}
	if err := validateSubUserAgentRegexes(allSetting); err != nil {
		return err
	}
	if err := validateSubJsonDnsSetting(allSetting); err != nil {
		return err
	}
	if err := validateFinalMaskJSONSalamander(allSetting.SubJsonFinalMask); err != nil {
		return err
	}
	if err := validateRiftSettings(allSetting); err != nil {
		return err
	}
	if err := allSetting.CheckValid(); err != nil {
		return err
	}
	listeners, err := allSettingListeners(allSetting)
	if err != nil {
		return err
	}
	current, err := livePanelListeners()
	if err != nil {
		return err
	}
	if err := checkChangedListenAddresses(current, listeners); err != nil {
		return err
	}
	if err := checkPanelListenersFreeFrom(database.GetDB(), current, listeners); err != nil {
		return err
	}

	v := reflect.ValueOf(allSetting).Elem()
	t := reflect.TypeFor[entity.AllSetting]()
	fields := reflect_util.GetFields(t)

	db := database.GetDB()
	if err := db.Transaction(func(tx *gorm.DB) error {
		var existing []*model.Setting
		if err := tx.Find(&existing).Error; err != nil {
			return err
		}
		byKey := make(map[string]*model.Setting, len(existing))
		currentTraffic := networkTrafficConfig{}
		for _, st := range existing {
			byKey[st.Key] = st
			switch st.Key {
			case "networkTrafficMode":
				currentTraffic.mode = st.Value
			case "networkTrafficInterface":
				currentTraffic.iface = st.Value
			}
		}
		if err := validateNetworkTrafficInterfaceChange(allSetting, currentTraffic); err != nil {
			return err
		}
		for _, field := range fields {
			key, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			// Older clients omit this pair; skipping its writes also preserves
			// explicit selections committed concurrently with an unrelated save.
			if preserveTrafficSelection && (key == "networkTrafficMode" || key == "networkTrafficInterface") {
				continue
			}
			if !riftPrivSubmitted {
				if existingPriv := byKey["subRiftEd25519PrivateKey"]; existingPriv != nil && strings.TrimSpace(existingPriv.Value) != "" {
					skipRiftKeypairWrite = true
				}
			}
			if skipRiftKeypairWrite && (key == "subRiftEd25519PrivateKey" || key == "subRiftEd25519PublicKey") {
				continue
			}
			if skipRiftAuthWrite && key == "subRiftAuthSecret" {
				continue
			}
			if (key == externalTrafficInformIntervalKey && allSetting.TrafficInformInterval == 0) ||
				(key == restartOnDepletedKey && allSetting.RestartOnClientDepleted == nil) ||
				(key == subPageEnableKey && allSetting.SubPageEnable == nil) ||
				(key == "subLeakAlertEnable" && allSetting.SubLeakAlertEnable == nil) ||
				(key == subJsonDomainStrategyKey && allSetting.SubJsonDomainStrategy == "") ||
				(key == "subLeakAlertMaxIPs" && allSetting.SubLeakAlertMaxIPs == 0) ||
				(key == "subLeakAlertWindowHours" && allSetting.SubLeakAlertWindowHours == 0) ||
				(key == nodeFetchTimeoutKey && allSetting.NodeTrafficFetchTimeout == 0) {
				continue
			}
			fieldV := v.FieldByName(field.Name)
			if key == pgmaintenance.EnabledSettingKey || key == pgmaintenance.TimeSettingKey {
				if fieldV.IsNil() {
					continue
				}
				fieldV = fieldV.Elem()
			}
			if key == restartOnDepletedKey || key == subPageEnableKey || key == "subLeakAlertEnable" {
				fieldV = fieldV.Elem()
			}
			value := fmt.Sprint(fieldV.Interface())
			if st, ok := byKey[key]; ok {
				if st.Value == value {
					continue
				}
				st.Value = value
				if err := tx.Save(st).Error; err != nil {
					return err
				}
				continue
			}
			if err := tx.Create(&model.Setting{Key: key, Value: value}).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	InvalidateSettingsCache()
	return nil
}

func validateSubUserAgentRegexes(allSetting *entity.AllSetting) error {
	jsonPattern, err := validateSubUserAgentRegex("Xray JSON", allSetting.SubJsonUserAgentRegex, DefaultSubJsonUserAgentRegex)
	if err != nil {
		return err
	}
	clashPattern, err := validateSubUserAgentRegex("Clash/Mihomo", allSetting.SubClashUserAgentRegex, DefaultSubClashUserAgentRegex)
	if err != nil {
		return err
	}
	riftPattern, err := validateSubUserAgentRegex("Rift", allSetting.SubRiftUserAgentRegex, DefaultSubRiftUserAgentRegex)
	if err != nil {
		return err
	}
	allSetting.SubJsonUserAgentRegex = jsonPattern
	allSetting.SubClashUserAgentRegex = clashPattern
	allSetting.SubRiftUserAgentRegex = riftPattern
	return nil
}

func validateSubUserAgentRegex(name, pattern, defaultPattern string) (string, error) {
	pattern = strings.TrimSpace(pattern)
	effectivePattern := pattern
	if effectivePattern == "" {
		effectivePattern = defaultPattern
	}
	if len(effectivePattern) > maxRegexLength {
		return "", common.NewErrorf("%s User-Agent regex must not exceed %d characters", name, maxRegexLength)
	}
	if _, err := regexp.Compile(effectivePattern); err != nil {
		return "", common.NewErrorf("%s User-Agent regex is invalid: %v", name, err)
	}
	// Return the original pattern (empty string if cleared) so the caller
	// can distinguish "user explicitly set empty" from "user set a value".
	// The empty value is stored in the DB and inherited as runtime default.
	return pattern, nil
}

func ValidateRegex(pattern string) error {
	if len(pattern) > maxRegexLength {
		return common.NewErrorf("Regular expression must not exceed %d characters", maxRegexLength)
	}
	if _, err := regexp.Compile(pattern); err != nil {
		return common.NewError("Regular expression is invalid:", err)
	}
	return nil
}

func (s *SettingService) preserveRedactedSecrets(allSetting *entity.AllSetting, clears SecretClears) error {
	if !clears.TgBotToken && strings.TrimSpace(allSetting.TgBotToken) == "" {
		value, err := s.GetTgBotToken()
		if err != nil {
			return err
		}
		allSetting.TgBotToken = value
	}
	if !clears.LdapPassword && strings.TrimSpace(allSetting.LdapPassword) == "" {
		value, err := s.GetLdapPassword()
		if err != nil {
			return err
		}
		allSetting.LdapPassword = value
	}
	if allSetting.TwoFactorEnable && strings.TrimSpace(allSetting.TwoFactorToken) == "" {
		value, err := s.GetTwoFactorToken()
		if err != nil {
			return err
		}
		allSetting.TwoFactorToken = value
	}
	if !clears.SmtpPassword && strings.TrimSpace(allSetting.SmtpPassword) == "" {
		value, err := s.GetSmtpPassword()
		if err != nil {
			return err
		}
		allSetting.SmtpPassword = value
	}
	if !clears.DiscordBotToken && strings.TrimSpace(allSetting.DiscordBotToken) == "" {
		value, err := s.GetDiscordBotToken()
		if err != nil {
			return err
		}
		allSetting.DiscordBotToken = value
	}
	if !clears.WechatWebhookURL && strings.TrimSpace(allSetting.WechatWebhookURL) == "" {
		value, err := s.GetWechatWebhookURL()
		if err != nil {
			return err
		}
		allSetting.WechatWebhookURL = value
	}
	if !clears.WechatToken && strings.TrimSpace(allSetting.WechatToken) == "" {
		value, err := s.GetWechatToken()
		if err != nil {
			return err
		}
		allSetting.WechatToken = value
	}
	if strings.TrimSpace(allSetting.SubRiftEd25519PrivateKey) == "" {
		value, err := s.GetSubRiftEd25519PrivateKey()
		if err != nil {
			return err
		}
		allSetting.SubRiftEd25519PrivateKey = value
	}
	if !clears.SubRiftAuthSecret && strings.TrimSpace(allSetting.SubRiftAuthSecret) == "" {
		value, err := s.GetSubRiftAuthSecret()
		if err != nil {
			return err
		}
		allSetting.SubRiftAuthSecret = value
	}
	return nil
}

func validateSettingsURLs(allSetting *entity.AllSetting) error {
	informURI, err := SanitizeHTTPURL(allSetting.ExternalTrafficInformURI)
	if err != nil {
		return common.NewError("external traffic inform URI is invalid:", err)
	}
	if allSetting.ExternalTrafficInformEnable && informURI == "" {
		return errors.New("external traffic inform URI is required when enabled")
	}
	allSetting.ExternalTrafficInformURI = informURI
	if allSetting.TgBotAPIServer != "" {
		u, err := SanitizeHTTPURL(allSetting.TgBotAPIServer)
		if err != nil {
			return common.NewError("telegram API server URL is invalid:", err)
		}
		allSetting.TgBotAPIServer = u
	}
	// Support/profile links land in subscription headers and page data, where
	// client apps resolve a scheme-less value against the panel's own domain.
	// Non-http schemes (tg://, mailto:) are legitimate here, so only default
	// the scheme instead of forcing SanitizeHTTPURL's http(s)-only rule.
	allSetting.SubSupportUrl = common.EnsureURLScheme(allSetting.SubSupportUrl)
	allSetting.SubProfileUrl = common.EnsureURLScheme(allSetting.SubProfileUrl)
	for _, ptr := range []*string{
		&allSetting.SubHappNewUrl,
		&allSetting.SubHappFallbackUrl,
		&allSetting.SubHappSubInfoButtonLink,
		&allSetting.SubHappSubExpireButtonLink,
		&allSetting.SubIncyAnnounceUrl,
		&allSetting.SubIncyPremiumUrl,
		&allSetting.SubIncyBannerButtonUrl,
		&allSetting.SubIncyResolveDnsDomain,
	} {
		if strings.TrimSpace(*ptr) != "" {
			*ptr = common.EnsureURLScheme(strings.TrimSpace(*ptr))
		}
	}
	for name, value := range map[string]*string{
		"Happ routing source":              &allSetting.SubRoutingRules,
		"Clash/Mihomo routing source":      &allSetting.SubClashRules,
		"Incy routing source":              &allSetting.SubIncyRoutingRules,
		"JSON subscription routing source": &allSetting.SubJsonRoutingRules,
	} {
		if err := validateRemoteRoutingURLSetting(name, value); err != nil {
			return err
		}
	}
	return nil
}

func validateRemoteRoutingURLSetting(name string, value *string) error {
	canonical, remote, err := common.ParseRemoteRoutingURL(*value)
	if err != nil {
		return common.NewError(name, err.Error())
	}
	if remote {
		*value = canonical
	}
	return nil
}

// The same parser the sub server uses, so a value can never be saved as valid
// and then silently ignored at request time.
func validateSubJsonDnsSetting(allSetting *entity.AllSetting) error {
	value := strings.TrimSpace(allSetting.SubJsonDns)
	if value != "" {
		if _, err := dnsconf.Parse(value); err != nil {
			return common.NewError("JSON subscription DNS is invalid:", err.Error())
		}
	}
	allSetting.SubJsonDns = value
	return nil
}

func (s *SettingService) UpdateSecret(key string, value string) error {
	switch key {
	case "tgBotToken", "ldapPassword", "twoFactorToken":
		return s.saveSetting(key, strings.TrimSpace(value))
	default:
		return common.NewError("secret key is not replaceable:", key)
	}
}

func (s *SettingService) GetDefaultXrayConfig() (any, error) {
	var jsonData any
	err := json.Unmarshal([]byte(xrayTemplateConfig), &jsonData)
	if err != nil {
		return nil, err
	}
	return jsonData, nil
}

func extractHostname(host string) string {
	h, _, err := net.SplitHostPort(host)
	// Err is not nil means host does not contain port
	if err != nil {
		h = host
	}

	ip := net.ParseIP(h)
	// If it's not an IP, return as is
	if ip == nil {
		return h
	}

	// If it's an IPv4, return as is
	if ip.To4() != nil {
		return h
	}

	// IPv6 needs bracketing
	return "[" + h + "]"
}

// BuildSubURIBase is shared by GetDefaultSettings (the panel's Client
// Information page) and the subscription page so both render subscription
// URLs identically.
func (s *SettingService) BuildSubURIBase(host string) string {
	subPort, _ := s.GetSubPort()
	subDomain, _ := s.GetSubDomain()
	subKeyFile, _ := s.GetSubKeyFile()
	subCertFile, _ := s.GetSubCertFile()
	subTLS := subKeyFile != "" && subCertFile != ""
	if subDomain == "" {
		subDomain = extractHostname(host)
	}
	scheme := "http"
	if subTLS {
		scheme = "https"
	}
	omitPort := (subPort == 443 && subTLS) || (subPort == 80 && !subTLS)
	return scheme + "://" + common.FormatAuthority(subDomain, subPort, !omitPort)
}

type PanelSubscriptionLinks struct {
	Enable     bool
	JSONEnable bool
	URI        string
	JSONURI    string
}

func (s *SettingService) GetPanelSubscriptionLinks(host string) (PanelSubscriptionLinks, error) {
	var links PanelSubscriptionLinks
	var err error
	if links.Enable, err = s.GetSubEnable(); err != nil {
		return links, err
	}
	if links.JSONEnable, err = s.GetSubJsonEnable(); err != nil {
		return links, err
	}
	if links.URI, err = s.GetSubURI(); err != nil {
		return links, err
	}
	if links.JSONURI, err = s.GetSubJsonURI(); err != nil {
		return links, err
	}
	if (links.Enable && links.URI == "") || (links.JSONEnable && links.JSONURI == "") {
		base := s.BuildSubURIBase(host)
		if links.Enable && links.URI == "" {
			path, _ := s.GetSubPath()
			links.URI = base + path
		}
		if links.JSONEnable && links.JSONURI == "" {
			path, _ := s.GetSubJsonPath()
			links.JSONURI = base + path
		}
	}
	return links, nil
}

func (s *SettingService) GetDefaultSettings(host string) (any, error) {
	type settingFunc func() (any, error)
	settings := map[string]settingFunc{
		"expireDiff":        func() (any, error) { return s.GetExpireDiff() },
		"trafficDiff":       func() (any, error) { return s.GetTrafficDiff() },
		"pageSize":          func() (any, error) { return s.GetPageSize() },
		"defaultCert":       func() (any, error) { return s.GetCertFile() },
		"defaultKey":        func() (any, error) { return s.GetKeyFile() },
		"tgBotEnable":       func() (any, error) { return s.GetTgbotEnabled() },
		"subThemeDir":       func() (any, error) { return s.GetSubThemeDir() },
		"happLinkEnable":    func() (any, error) { return s.GetHappLinkEnable() },
		"subRiftAutoDetect": func() (any, error) { return s.GetSubRiftAutoDetect() },
		"subRiftRskEnable":  func() (any, error) { return s.GetSubRiftRskEnable() },
		"subClashEnable":    func() (any, error) { return s.GetSubClashEnable() },
		"subTitle":          func() (any, error) { return s.GetSubTitle() },
		"subClashURI":       func() (any, error) { return s.GetSubClashURI() },
		"datepicker":        func() (any, error) { return s.GetDatepicker() },
		"ipLimitEnable":     func() (any, error) { return s.GetIpLimitEnable() },
		"accessLogEnable":   func() (any, error) { return s.GetAccessLogEnable() },
		"webDomain":         func() (any, error) { return s.GetWebDomain() },
		"subDomain":         func() (any, error) { return s.GetSubDomain() },
		"devChannelEnable":  func() (any, error) { return s.GetDevChannelEnable() },
		"isDevBuild":        func() (any, error) { return config.IsDevBuild(), nil },
	}

	result := make(map[string]any)

	for key, fn := range settings {
		value, err := fn()
		if err != nil {
			return "", err
		}
		result[key] = value
	}

	links, err := s.GetPanelSubscriptionLinks(host)
	if err != nil {
		return "", err
	}
	result["subEnable"] = links.Enable
	result["subJsonEnable"] = links.JSONEnable
	result["subURI"] = links.URI
	result["subJsonURI"] = links.JSONURI
	if result["subClashEnable"].(bool) && result["subClashURI"].(string) == "" {
		path, _ := s.GetSubClashPath()
		result["subClashURI"] = s.BuildSubURIBase(host) + path
	}
	return result, nil
}

var factoryDefaultSecretKeys = map[string]bool{
	"tgBotToken":       true,
	"twoFactorToken":   true,
	"ldapPassword":     true,
	"smtpPassword":     true,
	"discordBotToken":  true,
	"wechatWebhookURL": true,
	"wechatToken":      true,
}

/*
GetFactoryDefaults returns the shipped default value per setting, keyed by
the AllSetting json field name. Unlike GetDefaultSettings (which reports
current effective values), this is defaultValueMap projected through the
AllSetting field set: only keys that exist as an AllSetting json tag are
returned, minus the credential fields in factoryDefaultSecretKeys. Keys
with no AllSetting field (secret, panelGuid, the node mTLS material,
xrayTemplateConfig) are excluded structurally rather than by deny-list.
*/
func (s *SettingService) GetFactoryDefaults() map[string]string {
	result := make(map[string]string)
	for _, field := range reflect_util.GetFields(reflect.TypeFor[entity.AllSetting]()) {
		key, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if key == "" || factoryDefaultSecretKeys[key] {
			continue
		}
		if key == restartOnDepletedKey {
			result[key] = defaultValueMap["restartXrayOnClientDisable"]
			continue
		}
		if value, ok := defaultValueMap[key]; ok {
			result[key] = value
		}
	}
	return result
}
