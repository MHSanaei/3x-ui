package controller

import (
	"errors"
	"strconv"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/externalapp"

	"github.com/gin-gonic/gin"
)

// ExternalAppController manages panel-supervised processes.
type ExternalAppController struct {
	BaseController
}

func NewExternalAppController(g *gin.RouterGroup) *ExternalAppController {
	a := &ExternalAppController{}
	a.initRouter(g)
	return a
}

func (a *ExternalAppController) initRouter(g *gin.RouterGroup) {
	g.GET("/externalApps", a.list)
	g.GET("/externalApps/logs/:id", a.logs)
	g.POST("/externalApps/add", a.add)
	g.POST("/externalApps/update/:id", a.update)
	g.POST("/externalApps/del/:id", a.del)
	g.POST("/externalApps/start/:id", a.start)
	g.POST("/externalApps/stop/:id", a.stop)
	g.POST("/externalApps/restart/:id", a.restart)
}

type externalAppForm struct {
	Name      string `json:"name" form:"name"`
	Command   string `json:"command" form:"command"`
	Args      string `json:"args" form:"args"`
	WorkDir   string `json:"workDir" form:"workDir"`
	Env       string `json:"env" form:"env"`
	AutoStart bool   `json:"autoStart" form:"autoStart"`
}

func (f externalAppForm) apply(app *model.ExternalApp) {
	app.Name = f.Name
	app.Command = f.Command
	app.Args = f.Args
	app.WorkDir = f.WorkDir
	app.Env = f.Env
	app.AutoStart = f.AutoStart
}

func externalAppID(c *gin.Context) (int, error) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		return 0, errors.New("invalid external app id")
	}
	return id, nil
}

func (a *ExternalAppController) list(c *gin.Context) {
	apps, err := externalapp.List()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	statuses := make([]externalapp.Status, 0, len(apps))
	for i := range apps {
		statuses = append(statuses, externalapp.Default().Status(apps[i].Id))
	}
	jsonObj(c, gin.H{"apps": apps, "statuses": statuses}, nil)
}

func (a *ExternalAppController) logs(c *gin.Context) {
	id, err := externalAppID(c)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, gin.H{"log": externalapp.Default().Logs(id)}, nil)
}

func (a *ExternalAppController) add(c *gin.Context) {
	var form externalAppForm
	if err := c.ShouldBind(&form); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	app := &model.ExternalApp{}
	form.apply(app)
	if err := externalapp.Create(app); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, app, nil)
}

func (a *ExternalAppController) update(c *gin.Context) {
	id, err := externalAppID(c)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	var form externalAppForm
	if err := c.ShouldBind(&form); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	app, err := externalapp.Get(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	form.apply(app)
	if err := externalapp.Update(app); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, app, nil)
}

func (a *ExternalAppController) del(c *gin.Context) {
	id, err := externalAppID(c)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := externalapp.Delete(id); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, gin.H{"id": id}, nil)
}

func (a *ExternalAppController) start(c *gin.Context) {
	id, err := externalAppID(c)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	app, err := externalapp.Get(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := externalapp.Default().Start(app); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, externalapp.Default().Status(id), nil)
}

func (a *ExternalAppController) stop(c *gin.Context) {
	id, err := externalAppID(c)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := externalapp.Default().Stop(id); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, externalapp.Default().Status(id), nil)
}

func (a *ExternalAppController) restart(c *gin.Context) {
	id, err := externalAppID(c)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	app, err := externalapp.Get(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := externalapp.Default().Restart(app); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, externalapp.Default().Status(id), nil)
}
