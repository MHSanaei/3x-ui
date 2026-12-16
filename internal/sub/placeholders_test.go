package sub

import (
	"net/http"
	"net/http/httptest"
	"sync"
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

func TestMetadataForSubRequestSkipsUnnecessaryClientLookups(t *testing.T) {
	t.Run("skips DB when Happ AutoDetect is disabled", func(t *testing.T) {
		a := &SUBController{
			happConfig: HappConfig{
				AutoDetect:  false,
				NewUrl:      "https://new.example.com/sub/{{EMAIL}}",
				FallbackUrl: "https://backup.example.com/sub/{{EMAIL}}",
			},
		}
		metadata := a.metadataForSubRequest(func() *SubService {
			t.Fatal("metadataForSubRequest loaded client context even though Happ AutoDetect is disabled")
			return nil
		}, "sub-123", "")

		if metadata.HappNewURL != "" || metadata.HappFallbackURL != "" {
			t.Fatalf("got HappNewURL=%q HappFallbackURL=%q, want both empty", metadata.HappNewURL, metadata.HappFallbackURL)
		}
	})

	t.Run("skips DB for non-Happ client even when Happ templates use EMAIL", func(t *testing.T) {
		a := &SUBController{
			happConfig: HappConfig{
				AutoDetect:  true,
				NewUrl:      "https://new.example.com/sub/{{EMAIL}}",
				FallbackUrl: "https://backup.example.com/sub/{{TELEGRAM_ID}}",
			},
		}
		metadata := a.metadataForSubRequestForClient(func() *SubService {
			t.Fatal("metadataForSubRequestForClient loaded client context for non-Happ request")
			return nil
		}, "sub-123", "", false)

		if metadata.HappNewURL != "" || metadata.HappFallbackURL != "" {
			t.Fatalf("got HappNewURL=%q HappFallbackURL=%q, want both empty for non-Happ", metadata.HappNewURL, metadata.HappFallbackURL)
		}
	})

	t.Run("skips DB when templates only need request SUB_ID", func(t *testing.T) {
		a := &SUBController{
			subTitle: "Sub {{SUB_ID}}",
			happConfig: HappConfig{
				AutoDetect:  true,
				NewUrl:      "https://new.example.com/sub/{{SUB_ID}}",
				FallbackUrl: "https://backup.example.com/sub/{{SUB_ID}}?id={{SUB_ID}}",
			},
		}
		metadata := a.metadataForSubRequestForClient(func() *SubService {
			t.Fatal("metadataForSubRequestForClient hit DB even though only {{SUB_ID}} was referenced")
			return nil
		}, "sub 123/a", "", true)

		if metadata.Title != "Sub sub 123/a" {
			t.Fatalf("Title = %q", metadata.Title)
		}
		if metadata.HappNewURL != "https://new.example.com/sub/sub%20123%2Fa" {
			t.Fatalf("HappNewURL = %q, want path-escaped SUB_ID", metadata.HappNewURL)
		}
		if metadata.HappFallbackURL != "https://backup.example.com/sub/sub%20123%2Fa?id=sub+123%2Fa" {
			t.Fatalf("HappFallbackURL = %q, want path+query contextual escaping", metadata.HappFallbackURL)
		}
	})

	t.Run("skips DB for static legacy single-label and Unicode IDN URLs", func(t *testing.T) {
		a := &SUBController{
			happConfig: HappConfig{
				AutoDetect:  true,
				NewUrl:      "https://sub-internal:8443/sub/fixed",
				FallbackUrl: "https://пример.рф/sub/fixed",
			},
		}
		metadata := a.metadataForSubRequestForClient(func() *SubService {
			t.Fatal("metadataForSubRequestForClient hit DB for static legacy migration URLs")
			return nil
		}, "sub-123", "", true)

		if metadata.HappNewURL != "https://sub-internal:8443/sub/fixed" {
			t.Fatalf("HappNewURL = %q, want single-label internal URL", metadata.HappNewURL)
		}
		if metadata.HappFallbackURL != "https://xn--e1afmkfd.xn--p1ai/sub/fixed" {
			t.Fatalf("HappFallbackURL = %q, want Punycode-normalized IDN URL", metadata.HappFallbackURL)
		}
	})
}

func TestRenderHappMigrationURLContextualEscapingAndValidation(t *testing.T) {
	data := subPlaceholderData{
		SubID: "sub/1",
		Context: remarkContext{client: model.Client{
			Email: "john doe+vip/1@example.com",
			ID:    "abcdef12-3456-7890-abcd-ef1234567890",
			SubID: "sub/1",
			TgID:  0,
		}},
		HasCtx: true,
	}

	tests := []struct {
		name   string
		tmpl   string
		want   string
		wantOK bool
	}{
		{
			name:   "path uses PathEscape and query uses QueryEscape",
			tmpl:   "https://next.example.com/u/{{EMAIL}}/{{SUB_ID}}?email={{EMAIL}}&sub={{SUB_ID}}",
			want:   "https://next.example.com/u/john%20doe+vip%2F1@example.com/sub%2F1?email=john+doe%2Bvip%2F1%40example.com&sub=sub%2F1",
			wantOK: true,
		},
		{
			name:   "plain fragment uses PathEscape and query fragment uses QueryEscape",
			tmpl:   "https://next.example.com/sub/{{SUB_ID}}#Name?email={{EMAIL}}",
			want:   "https://next.example.com/sub/sub%2F1#Name?email=john+doe%2Bvip%2F1%40example.com",
			wantOK: true,
		},
		{
			name:   "empty resolved token fails closed",
			tmpl:   "https://next.example.com/sub/{{TELEGRAM_ID}}",
			wantOK: false,
		},
		{
			name:   "unknown token fails closed",
			tmpl:   "https://next.example.com/sub/{{INBOUND}}",
			wantOK: false,
		},
		{
			name:   "single-brace token fails closed",
			tmpl:   "https://next.example.com/sub/{subId}",
			wantOK: false,
		},
		{
			name:   "control character fails closed",
			tmpl:   "https://next.example.com/sub/{{SUB_ID}}\r\nX-Evil: 1",
			wantOK: false,
		},
		{
			name:   "bracketed IPv6 with port renders validly",
			tmpl:   "https://[2001:db8::1]:443/sub/{{SUB_ID}}",
			want:   "https://[2001:db8::1]:443/sub/sub%2F1",
			wantOK: true,
		},
		{
			name:   "unbracketed IPv6 with port fails closed",
			tmpl:   "https://2001:db8::1:443/sub/{{SUB_ID}}",
			wantOK: false,
		},
		{
			name:   "bracketed non-IPv6 host fails closed",
			tmpl:   "https://[next.example.com]/sub/{{SUB_ID}}",
			wantOK: false,
		},
		{
			name:   "malformed percent-encoding in query fails closed",
			tmpl:   "https://next.example.com/sub/{{SUB_ID}}?a=%ZZ",
			wantOK: false,
		},
		{
			name:   "single-label internal DNS with placeholder renders validly",
			tmpl:   "https://sub-internal:8443/sub/{{SUB_ID}}",
			want:   "https://sub-internal:8443/sub/sub%2F1",
			wantOK: true,
		},
		{
			name:   "unicode IDN with placeholder normalizes host to Punycode",
			tmpl:   "https://пример.рф/sub/{{SUB_ID}}?email={{EMAIL}}",
			want:   "https://xn--e1afmkfd.xn--p1ai/sub/sub%2F1?email=john+doe%2Bvip%2F1%40example.com",
			wantOK: true,
		},
		{
			name:   "legacy schemeless URL normalizes to https",
			tmpl:   "legacy.example.com/sub/{{SUB_ID}}",
			want:   "https://legacy.example.com/sub/sub%2F1",
			wantOK: true,
		},
		{
			name:   "placeholder in authority fails closed",
			tmpl:   "https://{{SUB_ID}}/sub",
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, status := renderHappMigrationURL(tc.tmpl, data)
			ok := status == happURLRenderOK
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("renderHappMigrationURL(%q) = (%q, %v), want (%q, %v)", tc.tmpl, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// Regression for #7416: New-Url and Fallback-Url must render per-subscriber
// placeholders across raw, JSON, and Clash responses while New-Domain stays global.
func TestHappMigrationHeadersAcrossFormats(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)
	seedInfoEndpointSub(t, "sub-alpha", "alpha user+1@example.com")
	seedInfoEndpointSub(t, "sub-beta", "beta@example.com")

	var alphaRec model.ClientRecord
	if err := database.GetDB().Where("sub_id = ?", "sub-alpha").First(&alphaRec).Error; err != nil {
		t.Fatalf("load alpha client: %v", err)
	}
	alphaRec.TgID = 777
	if err := database.GetDB().Save(&alphaRec).Error; err != nil {
		t.Fatalf("update alpha tg_id: %v", err)
	}

	t.Run("New-Domain emitted across raw, JSON, and Clash when New-Url is unset", func(t *testing.T) {
		domainRouter := gin.New()
		NewSUBController(domainRouter.Group("/"),
			WithSUBJsonEnabled(true),
			WithSUBClashEnabled(true),
			WithSUBHappConfig(HappConfig{
				AutoDetect:  true,
				ProviderId:  "pid-1",
				NewDomain:   "next.example.com",
				FallbackUrl: "https://fallback.example.com/sub/{{SUB_ID}}",
			}),
		)
		for _, path := range []string{"/sub/sub-alpha", "/json/sub-alpha", "/clash/sub-alpha"} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Host = "sub.example.com"
			req.Header.Set("User-Agent", "Happ/3.22.0 (Android)")
			resp := httptest.NewRecorder()
			domainRouter.ServeHTTP(resp, req)
			if resp.Code != http.StatusOK {
				t.Fatalf("%s status = %d, want 200", path, resp.Code)
			}
			if got := resp.Header().Get("New-Domain"); got != "next.example.com" {
				t.Fatalf("%s New-Domain = %q, want next.example.com", path, got)
			}
			if got := resp.Header().Get("Fallback-Url"); got != "https://fallback.example.com/sub/sub-alpha" {
				t.Fatalf("%s Fallback-Url = %q", path, got)
			}
		}
	})

	happCfg := HappConfig{
		AutoDetect:  true,
		ProviderId:  "pid-1",
		NewDomain:   "mirror.example.com",
		NewUrl:      "https://next.example.com/sub/{{SUB_ID}}?email={{EMAIL}}&id={{ID}}&short={{SHORT_ID}}&tg={{TELEGRAM_ID}}",
		FallbackUrl: "https://fallback.example.com/sub/{{SUB_ID}}",
	}
	router := gin.New()
	NewSUBController(router.Group("/"),
		WithSUBJsonEnabled(true),
		WithSUBClashEnabled(true),
		WithSUBHappConfig(happCfg),
	)

	wantAlphaNewURL := "https://next.example.com/sub/sub-alpha?email=alpha+user%2B1%40example.com&id=" + alphaRec.UUID + "&short=" + alphaRec.UUID[:8] + "&tg=777"

	for _, path := range []string{"/sub/sub-alpha", "/json/sub-alpha", "/clash/sub-alpha"} {
		t.Run("Happ receives rendered New-Url and omits New-Domain on "+path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Host = "sub.example.com"
			req.Header.Set("User-Agent", "Happ/3.22.0 (Android)")
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, req)
			if resp.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", resp.Code, resp.Body.String())
			}
			if _, present := resp.Header()["New-Domain"]; present {
				t.Fatalf("New-Domain must be omitted when New-Url is emitted, got %q", resp.Header().Get("New-Domain"))
			}
			if got := resp.Header().Get("New-Url"); got != wantAlphaNewURL {
				t.Fatalf("New-Url = %q, want %q", got, wantAlphaNewURL)
			}
			if got := resp.Header().Get("Fallback-Url"); got != "https://fallback.example.com/sub/sub-alpha" {
				t.Fatalf("Fallback-Url = %q, want %q", got, "https://fallback.example.com/sub/sub-alpha")
			}
		})
	}

	t.Run("subscriber with empty TELEGRAM_ID fails closed on New-Url while keeping Fallback-Url", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/sub/sub-beta", nil)
		req.Host = "sub.example.com"
		req.Header.Set("User-Agent", "Happ/3.22.0 (iOS)")
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.Code)
		}
		if _, present := resp.Header()["New-Url"]; present {
			t.Fatalf("New-Url must be omitted when TELEGRAM_ID is empty, got %q", resp.Header().Get("New-Url"))
		}
		if got := resp.Header().Get("New-Domain"); got != "mirror.example.com" {
			t.Fatalf("New-Domain = %q, want mirror.example.com when New-Url is omitted", got)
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

func TestHappMigrationHeadersConcurrentRequests(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)
	seedInfoEndpointSub(t, "conc-a", "alice one@example.com")
	seedInfoEndpointSub(t, "conc-b", "bob two@example.com")

	router := gin.New()
	NewSUBController(router.Group("/"),
		WithSUBJsonEnabled(true),
		WithSUBClashEnabled(true),
		WithSUBHappConfig(HappConfig{
			AutoDetect:  true,
			NewUrl:      "https://next.example.com/sub/{{SUB_ID}}?email={{EMAIL}}",
			FallbackUrl: "https://backup.example.com/sub/{{SUB_ID}}",
		}),
	)

	type probe struct {
		path         string
		ua           string
		wantNewURL   string
		wantFallback string
	}
	probes := []probe{
		{"/sub/conc-a", "Happ/3.22.0 (Android)", "https://next.example.com/sub/conc-a?email=alice+one%40example.com", "https://backup.example.com/sub/conc-a"},
		{"/json/conc-b", "Happ/3.22.0 (iOS)", "https://next.example.com/sub/conc-b?email=bob+two%40example.com", "https://backup.example.com/sub/conc-b"},
		{"/clash/conc-a", "Happ/3.22.0 (Android)", "https://next.example.com/sub/conc-a?email=alice+one%40example.com", "https://backup.example.com/sub/conc-a"},
		{"/sub/conc-b", "v2rayNG/1.8.5", "", ""},
	}

	const workers = 24
	errCh := make(chan string, workers*2)
	var wg sync.WaitGroup
	for i := range workers {
		p := probes[i%len(probes)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, p.path, nil)
			req.Host = "sub.example.com"
			req.Header.Set("User-Agent", p.ua)
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, req)
			if resp.Code != http.StatusOK {
				errCh <- p.path + ": non-200"
				return
			}
			if got := resp.Header().Get("New-Url"); got != p.wantNewURL {
				errCh <- p.path + " New-Url=" + got + " want=" + p.wantNewURL
			}
			if got := resp.Header().Get("Fallback-Url"); got != p.wantFallback {
				errCh <- p.path + " Fallback-Url=" + got + " want=" + p.wantFallback
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Error(msg)
	}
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
	all.SubHappNewDomain = "migrated.example.com"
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
	if got := resp.Header().Get("New-Domain"); got != "migrated.example.com" {
		t.Fatalf("New-Domain = %q, want %q", got, "migrated.example.com")
	}
	if got := resp.Header().Get("Fallback-Url"); got != "https://backup.example.com/sub/wired-sub" {
		t.Fatalf("Fallback-Url = %q, want %q", got, "https://backup.example.com/sub/wired-sub")
	}
}
