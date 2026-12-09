package sub

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func TestRenderSubPlaceholders(t *testing.T) {
	data := subPlaceholderData{
		SubID: "sub-123",
		Context: remarkContext{client: model.Client{
			Email:  "Ilnur",
			ID:     "abcdef12-3456-7890-abcd-ef1234567890",
			SubID:  "sub-123",
			TgID:   42,
			Enable: true,
		}},
		HasCtx: true,
	}

	tests := []struct {
		name string
		tmpl string
		data subPlaceholderData
		want string
	}{
		{
			name: "identity tokens",
			tmpl: "{{EMAIL}}/{{ID}}/{{SHORT_ID}}/{{SUB_ID}}/{{TELEGRAM_ID}}",
			data: data,
			want: "Ilnur/abcdef12-3456-7890-abcd-ef1234567890/abcdef12/sub-123/42",
		},
		{
			name: "no template",
			tmpl: "isVPN",
			data: subPlaceholderData{SubID: "sub-123"},
			want: "isVPN",
		},
		{
			name: "unsupported tokens stay literal",
			tmpl: "{{SUB_ID}}/{{INBOUND}}/{{TRAFFIC_LEFT}}/{{PROTOCOL}}/{EMAIL}",
			data: subPlaceholderData{SubID: "sub-123"},
			want: "sub-123/{{INBOUND}}/{{TRAFFIC_LEFT}}/{{PROTOCOL}}/{EMAIL}",
		},
		{
			name: "URL values are escaped",
			tmpl: "https://support.example/?email={{EMAIL}}&sub={{SUB_ID}}",
			data: subPlaceholderData{
				SubID: "sub id",
				Context: remarkContext{client: model.Client{
					Email: "john doe@example.com",
					SubID: "sub id",
				}},
				HasCtx: true,
				Escape: true,
			},
			want: "https://support.example/?email=john+doe%40example.com&sub=sub+id",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := renderSubPlaceholders(tt.tmpl, tt.data); got != tt.want {
				t.Fatalf("renderSubPlaceholders() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMetadataForSubRequestOmitsUnconfiguredProfileURL(t *testing.T) {
	a := &SUBController{
		subTitle:      "isVPN",
		subSupportUrl: "https://support.example/",
	}
	metadata := a.metadataForSubRequest(func() *SubService {
		t.Fatal("metadataForSubRequest loaded a subscription context without configured placeholders")
		return nil
	}, "sub-123", "https://sub.example/sub-123")

	if metadata.ProfileURL != "" {
		t.Fatalf("ProfileURL = %q, want no link when unconfigured", metadata.ProfileURL)
	}
}

func TestSubscriptionProfileURLRequiresExplicitConfiguration(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)
	seedInfoEndpointSub(t, "profile-sub", "profile@example.com")

	for _, config := range []struct {
		name, profileURL, want string
	}{
		{name: "empty"},
		{name: "whitespace", profileURL: "   "},
		{name: "explicit", profileURL: "https://portal.example.com/account", want: "https://portal.example.com/account"},
		{name: "template", profileURL: "https://portal.example.com/account?sub={{SUB_ID}}", want: "https://portal.example.com/account?sub=profile-sub"},
	} {
		t.Run(config.name, func(t *testing.T) {
			for _, client := range []struct {
				name, userAgent string
				happAutoDetect  bool
			}{
				{name: "Happ", userAgent: "Happ/3.22.0 (Android)", happAutoDetect: true},
				{name: "Happ without auto-detection", userAgent: "Happ/3.22.0 (Android)"},
				{name: "standard", userAgent: "v2rayNG/1.8.5", happAutoDetect: true},
			} {
				t.Run(client.name, func(t *testing.T) {
					// All formats must honor the opt-in, independently of Happ customization.
					router := gin.New()
					NewSUBController(router.Group("/"),
						WithSUBJsonEnabled(true), WithSUBClashEnabled(true),
						WithSUBProfileURL(config.profileURL),
						WithSUBProfileMode(service.SubProfileModeCustom),
						WithSUBHappConfig(HappConfig{AutoDetect: client.happAutoDetect}),
					)
					for _, path := range []string{"/sub/profile-sub", "/json/profile-sub", "/clash/profile-sub"} {
						t.Run(path, func(t *testing.T) {
							req := httptest.NewRequest(http.MethodGet, path, nil)
							req.Host = "sub.example.com"
							req.Header.Set("User-Agent", client.userAgent)
							resp := httptest.NewRecorder()
							router.ServeHTTP(resp, req)
							if resp.Code != http.StatusOK {
								t.Fatalf("status = %d, want 200; body=%s", resp.Code, resp.Body.String())
							}
							if got := resp.Header().Get("Profile-Web-Page-Url"); got != config.want {
								t.Fatalf("Profile-Web-Page-Url = %q, want %q", got, config.want)
							}
							if config.want == "" {
								if _, present := resp.Header()["Profile-Web-Page-Url"]; present {
									t.Fatal("unconfigured profile header must be omitted")
								}
							}
						})
					}
				})
			}
		})
	}
}

func TestMetadataForSubRequestUsesStableClientIdentity(t *testing.T) {
	initSubDB(t)
	db := database.GetDB()
	first := model.ClientRecord{
		Email:  "john doe@example.com",
		SubID:  "sub-123",
		UUID:   "abcdef12-3456-7890-abcd-ef1234567890",
		TgID:   42,
		Enable: true,
	}
	second := model.ClientRecord{
		Email:  "jane@example.com",
		SubID:  "sub-123",
		UUID:   "fedcba98-3456-7890-abcd-ef1234567890",
		TgID:   99,
		Enable: true,
	}
	if err := db.Create(&first).Error; err != nil {
		t.Fatalf("seed first client: %v", err)
	}
	if err := db.Create(&second).Error; err != nil {
		t.Fatalf("seed second client: %v", err)
	}

	a := &SUBController{
		subTitle:       "isVPN — {{EMAIL}}",
		subSupportUrl:  "https://support.example/?email={{EMAIL}}&tg={{TELEGRAM_ID}}",
		subProfileUrl:  "https://profile.example/account/{{ID}}",
		subProfileMode: service.SubProfileModeCustom,
		subAnnounce:    "Subscription {{SUB_ID}}",
	}
	metadata := a.metadataForSubRequest(func() *SubService { return &SubService{} }, "sub-123", "https://sub.example/sub-123")

	if metadata.Title != "isVPN — john doe@example.com" {
		t.Fatalf("Title = %q", metadata.Title)
	}
	if metadata.SupportURL != "https://support.example/?email=john+doe%40example.com&tg=42" {
		t.Fatalf("SupportURL = %q", metadata.SupportURL)
	}
	if metadata.ProfileURL != "https://profile.example/account/abcdef12-3456-7890-abcd-ef1234567890" {
		t.Fatalf("ProfileURL = %q", metadata.ProfileURL)
	}
	if metadata.Announce != "Subscription sub-123" {
		t.Fatalf("Announce = %q", metadata.Announce)
	}
}

func TestMetadataForSubRequestSkipsHappLookupWhenAutoDetectDisabled(t *testing.T) {
	a := &SUBController{
		happConfig: HappConfig{
			AutoDetect:  false,
			NewUrl:      "https://new.example.com/sub/{{SUB_ID}}",
			FallbackUrl: "https://backup.example.com/sub/{{EMAIL}}",
		},
	}
	metadata := a.metadataForSubRequest(func() *SubService {
		t.Fatal("metadataForSubRequest loaded client context even though Happ AutoDetect is disabled")
		return nil
	}, "sub-123", "")

	if metadata.HappNewURL != "" || metadata.HappFallbackURL != "" {
		t.Fatalf("got HappNewURL=%q HappFallbackURL=%q, want both empty when AutoDetect is false", metadata.HappNewURL, metadata.HappFallbackURL)
	}
}

// Regression for #7416: New-Url and Fallback-Url must render per-subscriber
// placeholders across raw, JSON, and Clash responses while New-Domain stays global.
func TestHappMigrationHeadersAcrossFormats(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)
	seedInfoEndpointSub(t, "sub-alpha", "alpha user@example.com")
	seedInfoEndpointSub(t, "sub-beta", "beta@example.com")

	var alphaRec model.ClientRecord
	if err := database.GetDB().Where("sub_id = ?", "sub-alpha").First(&alphaRec).Error; err != nil {
		t.Fatalf("load alpha client: %v", err)
	}
	alphaRec.TgID = 777
	if err := database.GetDB().Save(&alphaRec).Error; err != nil {
		t.Fatalf("update alpha tg_id: %v", err)
	}

	happCfg := HappConfig{
		AutoDetect:  true,
		ProviderId:  "pid-1",
		NewDomain:   "next.example.com:2096",
		NewUrl:      "https://next.example.com/sub/{{SUB_ID}}?email={{EMAIL}}&id={{ID}}&short={{SHORT_ID}}&tg={{TELEGRAM_ID}}",
		FallbackUrl: "https://fallback.example.com/sub/{{SUB_ID}}",
	}
	router := gin.New()
	NewSUBController(router.Group("/"),
		WithSUBJsonEnabled(true),
		WithSUBClashEnabled(true),
		WithSUBHappConfig(happCfg),
	)

	wantAlphaNewURL := "https://next.example.com/sub/sub-alpha?email=alpha+user%40example.com&id=" + alphaRec.UUID + "&short=" + alphaRec.UUID[:8] + "&tg=777"

	for _, path := range []string{"/sub/sub-alpha", "/json/sub-alpha", "/clash/sub-alpha"} {
		t.Run("Happ receives rendered headers on "+path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Host = "sub.example.com"
			req.Header.Set("User-Agent", "Happ/3.22.0 (Android)")
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, req)
			if resp.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", resp.Code, resp.Body.String())
			}
			if got := resp.Header().Get("New-Domain"); got != "next.example.com:2096" {
				t.Fatalf("New-Domain = %q, want %q", got, "next.example.com:2096")
			}
			if got := resp.Header().Get("New-Url"); got != wantAlphaNewURL {
				t.Fatalf("New-Url = %q, want %q", got, wantAlphaNewURL)
			}
			if got := resp.Header().Get("Fallback-Url"); got != "https://fallback.example.com/sub/sub-alpha" {
				t.Fatalf("Fallback-Url = %q, want %q", got, "https://fallback.example.com/sub/sub-alpha")
			}
		})
	}

	t.Run("second subscriber gets independent rendered URLs without leaking first subscriber", func(t *testing.T) {
		var betaRec model.ClientRecord
		if err := database.GetDB().Where("sub_id = ?", "sub-beta").First(&betaRec).Error; err != nil {
			t.Fatalf("load beta client: %v", err)
		}
		wantBetaNewURL := "https://next.example.com/sub/sub-beta?email=beta%40example.com&id=" + betaRec.UUID + "&short=" + betaRec.UUID[:8] + "&tg="

		req := httptest.NewRequest(http.MethodGet, "/sub/sub-beta", nil)
		req.Host = "sub.example.com"
		req.Header.Set("User-Agent", "Happ/3.22.0 (iOS)")
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.Code)
		}
		if got := resp.Header().Get("New-Url"); got != wantBetaNewURL {
			t.Fatalf("New-Url = %q, want %q", got, wantBetaNewURL)
		}
		if got := resp.Header().Get("Fallback-Url"); got != "https://fallback.example.com/sub/sub-beta" {
			t.Fatalf("Fallback-Url = %q, want %q", got, "https://fallback.example.com/sub/sub-beta")
		}
	})

	t.Run("non-Happ client receives none of the migration headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/sub/sub-alpha", nil)
		req.Host = "sub.example.com"
		req.Header.Set("User-Agent", "v2rayNG/1.8.5")
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.Code)
		}
		for _, hdr := range []string{"New-Domain", "New-Url", "Fallback-Url"} {
			if _, present := resp.Header()[hdr]; present {
				t.Fatalf("%s emitted to non-Happ client", hdr)
			}
		}
	})

	t.Run("static New-Url and Fallback-Url stay backward compatible", func(t *testing.T) {
		staticRouter := gin.New()
		NewSUBController(staticRouter.Group("/"), WithSUBHappConfig(HappConfig{
			AutoDetect:  true,
			NewUrl:      "https://static.example.com/sub/fixed",
			FallbackUrl: "https://backup.example.com/sub/fixed",
		}))
		req := httptest.NewRequest(http.MethodGet, "/sub/sub-alpha", nil)
		req.Host = "sub.example.com"
		req.Header.Set("User-Agent", "Happ/3.22.0 (Android)")
		resp := httptest.NewRecorder()
		staticRouter.ServeHTTP(resp, req)
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.Code)
		}
		if got := resp.Header().Get("New-Url"); got != "https://static.example.com/sub/fixed" {
			t.Fatalf("New-Url = %q", got)
		}
		if got := resp.Header().Get("Fallback-Url"); got != "https://backup.example.com/sub/fixed" {
			t.Fatalf("Fallback-Url = %q", got)
		}
	})
}

func TestServerInitRouterWiresHappMigrationSettings(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)
	seedInfoEndpointSub(t, "wired-sub", "wired@example.com")

	settingSvc := &service.SettingService{}
	all, err := settingSvc.GetAllSetting()
	if err != nil {
		t.Fatalf("GetAllSetting: %v", err)
	}
	all.SubHappAutoDetect = true
	all.SubHappNewDomain = "migrated.example.com:2096"
	all.SubHappNewUrl = "https://migrated.example.com/sub/{{SUB_ID}}"
	all.SubHappFallbackUrl = "https://backup.example.com/sub/{{SUB_ID}}"
	if err := settingSvc.UpdateAllSetting(all, service.SecretClears{}); err != nil {
		t.Fatalf("UpdateAllSetting: %v", err)
	}

	router, err := (&Server{}).initRouter()
	if err != nil {
		t.Fatalf("initRouter: %v", err)
	}
	subPath, err := settingSvc.GetSubPath()
	if err != nil {
		t.Fatalf("GetSubPath: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, subPath+"wired-sub", nil)
	req.Host = "sub.example.com"
	req.Header.Set("User-Agent", "Happ/3.22.0 (Android)")
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.Code, resp.Body.String())
	}
	if got := resp.Header().Get("New-Domain"); got != "migrated.example.com:2096" {
		t.Fatalf("New-Domain = %q, want %q", got, "migrated.example.com:2096")
	}
	if got := resp.Header().Get("New-Url"); got != "https://migrated.example.com/sub/wired-sub" {
		t.Fatalf("New-Url = %q, want %q", got, "https://migrated.example.com/sub/wired-sub")
	}
	if got := resp.Header().Get("Fallback-Url"); got != "https://backup.example.com/sub/wired-sub" {
		t.Fatalf("Fallback-Url = %q, want %q", got, "https://backup.example.com/sub/wired-sub")
	}
}
