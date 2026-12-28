package locale

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/gin-gonic/gin"
	"github.com/nicksnyder/go-i18n/v2/i18n"
	"golang.org/x/text/language"
)

type fixedLang string

func (l fixedLang) GetTgLang() (string, error) { return string(l), nil }

// The Telegram bot re-runs InitLocalizer while the panel serves requests; a request must
// never read the bundle while it is being filled (a concurrent map access kills the process).
func TestInitLocalizerWhileServingRequests(t *testing.T) {
	gin.SetMode(gin.TestMode)
	translations := fstest.MapFS{"translation/en_US.json": {Data: []byte(`{"hello": "Hello"}`)}}
	engine := gin.New()
	engine.Use(LocalizerMiddleware())
	engine.GET("/", func(c *gin.Context) { c.String(http.StatusOK, I18nForLang("en-US", "hello")) })

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 200 {
			if err := InitLocalizer(translations, fixedLang("en-US")); err != nil {
				t.Errorf("InitLocalizer: %v", err)
				return
			}
		}
	})
	for range 4 {
		wg.Go(func() {
			for range 200 {
				engine.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
			}
		})
	}
	wg.Wait()
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Body.String() != "Hello" {
		t.Fatalf("after re-initialisation the bundle answers %q, want Hello", rec.Body.String())
	}
}

// The Telegram bot speaks Russian regardless of the configured tgLang, while
// email keeps following that setting.
func TestTelegramBotLocalizerIsRussianOnly(t *testing.T) {
	translations := fstest.MapFS{
		"translation/en-US.json": {Data: []byte(`{"hello": "Hello"}`)},
		"translation/ru-RU.json": {Data: []byte(`{"hello": "Привет"}`)},
	}
	if err := InitLocalizer(translations, fixedLang("en-US")); err != nil {
		t.Fatalf("InitLocalizer: %v", err)
	}
	if got := I18n(TgBot, "hello"); got != "Привет" {
		t.Errorf("Telegram bot i18n = %q, want Russian", got)
	}
	if got := I18n(Bot, "hello"); got != "Hello" {
		t.Errorf("email bot i18n = %q, want the configured language", got)
	}
}

// Guards against reserved go-i18n metadata keys (such as "description") breaking server startup.
func TestParseAllTranslationFiles(t *testing.T) {
	translationRoot := os.DirFS("..")
	entries, err := fs.ReadDir(translationRoot, "translation")
	if err != nil {
		t.Fatalf("read translation dir: %v", err)
	}
	var jsonCount int
	for _, entry := range entries {
		if !entry.IsDir() {
			jsonCount++
		}
	}
	if jsonCount == 0 {
		t.Fatal("expected at least one translation file")
	}

	bundle := i18n.NewBundle(language.MustParse("en-US"))
	bundle.RegisterUnmarshalFunc("json", json.Unmarshal)
	if err := parseTranslationFiles(translationRoot, bundle); err != nil {
		t.Fatalf("parseTranslationFiles failed: %v", err)
	}

	tags := bundle.LanguageTags()
	if len(tags) < jsonCount {
		t.Fatalf("parsed %d language tags, want at least %d", len(tags), jsonCount)
	}
	for _, tag := range tags {
		msg, err := i18n.NewLocalizer(bundle, tag.String()).Localize(&i18n.LocalizeConfig{
			MessageID: "unsavedChanges.discardMessage",
		})
		if err != nil || msg == "" {
			t.Fatalf("localize unsavedChanges.discardMessage for %s: msg=%q err=%v", tag, msg, err)
		}
	}
}
