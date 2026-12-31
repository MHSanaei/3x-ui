package controller

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// The editor unlocks its form on a successful status, so an unreadable config must not look empty.
func TestRealityWatchStatusReportsAnUnreadableConfig(t *testing.T) {
	for _, tc := range []struct {
		name        string
		prepare     func() error
		wantSuccess bool
	}{
		{"no setting stored", func() error { return nil }, true},
		{"broken JSON", func() error {
			return database.GetDB().Create(&model.Setting{Key: "realityWatch", Value: `{"3":`}).Error
		}, false},
		{"failed read", func() error { return database.GetDB().Migrator().DropTable(&model.Setting{}) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newHostTestDB(t)
			engine := gin.New()
			NewRealityWatchController(engine.Group("/panel/api/realityWatch"))
			if err := tc.prepare(); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{"status/3", "list"} {
				env := doHostReq(t, engine, http.MethodGet, "/panel/api/realityWatch/"+path, nil)
				if env.Success != tc.wantSuccess {
					t.Errorf("%s: success = %v, want %v (msg %q)", path, env.Success, tc.wantSuccess, env.Msg)
				}
			}
		})
	}
}

// The reply used to read the setting back, so a save that was stored could be answered as failed.
func TestRealityWatchSaveAnswersFromWhatItStored(t *testing.T) {
	newHostTestDB(t)
	engine := gin.New()
	NewRealityWatchController(engine.Group("/panel/api/realityWatch"))
	db := database.GetDB()
	ib := &model.Inbound{
		Tag: "watched", Enable: true, Port: 5444, Protocol: model.VLESS, Settings: `{"clients":[]}`,
		StreamSettings: `{"security":"reality","realitySettings":{"target":"a.example:443","serverNames":["a.example"]}}`,
	}
	if err := db.Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Setting{Key: "realityWatch", Value: "{}"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`CREATE TRIGGER break_reread AFTER UPDATE ON settings WHEN NEW.key = 'realityWatch'
		BEGIN UPDATE settings SET value = '{' WHERE key = 'realityWatch'; END`).Error; err != nil {
		t.Fatal(err)
	}

	env := doHostReq(t, engine, http.MethodPost, "/panel/api/realityWatch/save/"+strconv.Itoa(ib.Id),
		map[string]any{"auto": true, "spares": []string{"b.example"}})
	if !env.Success {
		t.Fatalf("a stored save answered as failed: %s", env.Msg)
	}
	var st service.RealityWatchStatus
	if err := json.Unmarshal(env.Obj, &st); err != nil {
		t.Fatal(err)
	}
	if !st.Auto || !slices.Equal(st.Spares, []string{"b.example:443"}) || st.Target != "a.example:443" {
		t.Errorf("reply = %+v, want the saved auto switch, spare and current target", st)
	}
}
