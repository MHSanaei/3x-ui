package controller

import (
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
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
