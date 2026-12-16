package sub

import (
	"errors"
	"net/url"
	"strings"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

type happURLRenderStatus uint8

const (
	happURLRenderEmpty happURLRenderStatus = iota
	happURLRenderOK
	happURLRenderUnresolvedToken
	happURLRenderInvalid
)

type subPlaceholderData struct {
	SubID   string
	Context remarkContext
	HasCtx  bool
	Escape  bool
}

type renderedSubMetadata struct {
	Title           string
	SupportURL      string
	ProfileURL      string
	Announce        string
	HappNewURL      string
	HappFallbackURL string
}

func placeholderRemarkContext(data subPlaceholderData) remarkContext {
	ctx := data.Context
	if !data.HasCtx {
		ctx = remarkContext{
			client: model.Client{
				SubID: data.SubID,
			},
		}
	}
	if ctx.client.SubID == "" {
		ctx.client.SubID = data.SubID
	}
	return ctx
}

func renderSubPlaceholders(value string, data subPlaceholderData) string {
	if value == "" || !strings.Contains(value, "{") {
		return value
	}
	ctx := placeholderRemarkContext(data)
	return strings.TrimSpace(expandSubMetadataVars(value, ctx, data.Escape))
}

func expandSubMetadataVars(template string, ctx remarkContext, escape bool) string {
	return remarkVarRe.ReplaceAllStringFunc(template, func(match string) string {
		token := match[2 : len(match)-2]
		if !common.IsSubMetadataPlaceholderToken(token) {
			return match
		}
		value := remarkVarValue(token, ctx)
		if escape {
			return url.QueryEscape(value)
		}
		return value
	})
}

// renderHappMigrationURL expands Happ New-Url / Fallback-Url templates with path- vs
// query-aware escaping and fails closed on unknown, empty or invalid rendered URLs.
func renderHappMigrationURL(template string, data subPlaceholderData) (string, happURLRenderStatus) {
	normalized, err := common.EnsureHappMigrationURLScheme(template)
	if err != nil {
		return "", happURLRenderInvalid
	}
	if normalized == "" {
		return "", happURLRenderEmpty
	}
	template = normalized
	if strings.ContainsAny(template, "{}") {
		if common.HasBracesInURLAuthority(template) {
			return "", happURLRenderInvalid
		}
		ctx := placeholderRemarkContext(data)
		tokens := remarkTokens(template)
		var out strings.Builder
		start := 0
		for _, tok := range tokens {
			if !common.IsSubMetadataPlaceholderToken(tok.name) {
				return "", happURLRenderInvalid
			}
			val := remarkVarValue(tok.name, ctx)
			if val == "" {
				return "", happURLRenderUnresolvedToken
			}
			out.WriteString(template[start:tok.start])
			out.WriteString(escapeMigrationURLToken(template[:tok.start], val))
			start = tok.end
		}
		out.WriteString(template[start:])
		template = out.String()
	}
	validated, err := common.ValidateHappMigrationURL(template)
	if err != nil || validated == "" {
		return "", happURLRenderInvalid
	}
	return validated, happURLRenderOK
}

func escapeMigrationURLToken(prefix, value string) string {
	if hash := strings.IndexByte(prefix, '#'); hash >= 0 {
		if strings.IndexByte(prefix[hash+1:], '?') >= 0 {
			return url.QueryEscape(value)
		}
		return url.PathEscape(value)
	}
	if strings.IndexByte(prefix, '?') >= 0 {
		return url.QueryEscape(value)
	}
	return url.PathEscape(value)
}

// subMetadataNeedsClientContext reports whether any configured template needs a
// DB client lookup beyond {{SUB_ID}}, which is already present on the request.
func subMetadataNeedsClientContext(values ...string) bool {
	for _, value := range values {
		if !strings.Contains(value, "{{") {
			continue
		}
		for _, tok := range remarkTokens(value) {
			if common.IsSubMetadataPlaceholderToken(tok.name) && tok.name != "SUB_ID" {
				return true
			}
		}
	}
	return false
}

func (a *SUBController) metadataForSubRequest(getSubReq func() *SubService, subID, builtinURL string) renderedSubMetadata {
	return a.metadataForSubRequestForClient(getSubReq, subID, builtinURL, a.happConfig.AutoDetect)
}

func (a *SUBController) metadataForSubRequestForClient(getSubReq func() *SubService, subID, builtinURL string, includeHapp bool) renderedSubMetadata {
	profileURL := ""
	switch a.subProfileMode {
	case service.SubProfileModeBuiltin:
		profileURL = builtinURL
	case service.SubProfileModeCustom:
		profileURL = strings.TrimSpace(a.subProfileUrl)
	}
	var happNewURL, happFallbackURL string
	if includeHapp && a.happConfig.AutoDetect {
		happNewURL = a.happConfig.NewUrl
		happFallbackURL = a.happConfig.FallbackUrl
	}
	var context remarkContext
	var hasContext bool
	if subMetadataNeedsClientContext(a.subTitle, a.subSupportUrl, profileURL, a.subAnnounce, happNewURL, happFallbackURL) {
		var err error
		subReq := getSubReq()
		context, hasContext, err = subReq.subscriptionTemplateContextBySubID(subID)
		if err != nil {
			logger.Warning("sub: load template contexts for subscription metadata:", err)
		}
	}
	escapedData := subPlaceholderData{SubID: subID, Context: context, HasCtx: hasContext, Escape: true}
	// Disabled modes ignore the retained custom URL and never fall back to the request URL.
	profileURL = renderSubPlaceholders(profileURL, escapedData)
	data := subPlaceholderData{SubID: subID, Context: context, HasCtx: hasContext}
	renderedNewURL, newStatus := renderHappMigrationURL(happNewURL, data)
	if newStatus == happURLRenderUnresolvedToken && a.warnedUnresolvedNewURL.CompareAndSwap(false, true) {
		logger.Warning("sub: omitted Happ New-Url header for a subscriber because a referenced template token resolved empty")
	}
	renderedFallbackURL, fallbackStatus := renderHappMigrationURL(happFallbackURL, data)
	if fallbackStatus == happURLRenderUnresolvedToken && a.warnedUnresolvedFallbackURL.CompareAndSwap(false, true) {
		logger.Warning("sub: omitted Happ Fallback-Url header for a subscriber because a referenced template token resolved empty")
	}
	return renderedSubMetadata{
		Title:           renderSubPlaceholders(a.subTitle, data),
		SupportURL:      renderSubPlaceholders(a.subSupportUrl, escapedData),
		ProfileURL:      profileURL,
		Announce:        renderSubPlaceholders(a.subAnnounce, data),
		HappNewURL:      renderedNewURL,
		HappFallbackURL: renderedFallbackURL,
	}
}

func (s *SubService) subscriptionTemplateContextBySubID(subID string) (remarkContext, bool, error) {
	if subID == "" {
		return remarkContext{}, false, nil
	}
	var rec model.ClientRecord
	err := database.GetDB().Where("sub_id = ?", subID).Order("id ASC").First(&rec).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return remarkContext{}, false, nil
	}
	if err != nil {
		return remarkContext{}, false, err
	}
	return remarkContext{client: *rec.ToClient()}, true, nil
}
