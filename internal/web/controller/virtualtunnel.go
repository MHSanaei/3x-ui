package controller

import (
	"errors"
	"strconv"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/externalapp"
	"github.com/mhsanaei/3x-ui/v3/internal/virtualtunnel"

	"github.com/gin-gonic/gin"
)

// VirtualTunnelController manages VPN daemons (OpenVPN, L2TP, PPTP, IKEv2, AnyConnect).
type VirtualTunnelController struct {
	BaseController
}

func NewVirtualTunnelController(g *gin.RouterGroup) *VirtualTunnelController {
	a := &VirtualTunnelController{}
	a.initRouter(g)
	return a
}

func (a *VirtualTunnelController) initRouter(g *gin.RouterGroup) {
	g.GET("/virtualTunnels", a.list)
	g.GET("/virtualTunnels/protocols", a.protocols)
	g.GET("/virtualTunnels/logs/:id", a.logs)
	g.POST("/virtualTunnels/add", a.add)
	g.POST("/virtualTunnels/update/:id", a.update)
	g.POST("/virtualTunnels/del/:id", a.del)
	g.POST("/virtualTunnels/start/:id", a.start)
	g.POST("/virtualTunnels/stop/:id", a.stop)
	g.POST("/virtualTunnels/restart/:id", a.restart)
}

type virtualTunnelForm struct {
	Name      string `json:"name" form:"name"`
	Protocol  string `json:"protocol" form:"protocol"`
	Config    string `json:"config" form:"config"`
	AutoStart bool   `json:"autoStart" form:"autoStart"`
}

func (f virtualTunnelForm) apply(t *model.VirtualTunnel) {
	t.Name = f.Name
	t.Protocol = f.Protocol
	t.Config = f.Config
	t.AutoStart = f.AutoStart
}

func virtualTunnelID(c *gin.Context) (int, error) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		return 0, errors.New("invalid tunnel id")
	}
	return id, nil
}

func (a *VirtualTunnelController) list(c *gin.Context) {
	tunnels, err := virtualtunnel.List()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	statuses := make([]externalapp.Status, 0, len(tunnels))
	for i := range tunnels {
		statuses = append(statuses, virtualtunnel.Status(tunnels[i].Id))
	}
	jsonObj(c, gin.H{"tunnels": tunnels, "statuses": statuses}, nil)
}

func (a *VirtualTunnelController) protocols(c *gin.Context) {
	jsonObj(c, virtualtunnel.Protocols, nil)
}

func (a *VirtualTunnelController) logs(c *gin.Context) {
	id, err := virtualTunnelID(c)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, gin.H{"log": virtualtunnel.Logs(id)}, nil)
}

func (a *VirtualTunnelController) add(c *gin.Context) {
	var form virtualTunnelForm
	if err := c.ShouldBind(&form); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	tunnel := &model.VirtualTunnel{}
	form.apply(tunnel)
	if err := virtualtunnel.Create(tunnel); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, tunnel, nil)
}

func (a *VirtualTunnelController) update(c *gin.Context) {
	id, err := virtualTunnelID(c)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	var form virtualTunnelForm
	if err := c.ShouldBind(&form); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	tunnel, err := virtualtunnel.Get(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	form.apply(tunnel)
	if err := virtualtunnel.Update(tunnel); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, tunnel, nil)
}

func (a *VirtualTunnelController) del(c *gin.Context) {
	id, err := virtualTunnelID(c)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := virtualtunnel.Delete(id); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, gin.H{"id": id}, nil)
}

func (a *VirtualTunnelController) start(c *gin.Context) {
	id, err := virtualTunnelID(c)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	tunnel, err := virtualtunnel.Get(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := virtualtunnel.Start(tunnel); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, virtualtunnel.Status(id), nil)
}

func (a *VirtualTunnelController) stop(c *gin.Context) {
	id, err := virtualTunnelID(c)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := virtualtunnel.Stop(id); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, virtualtunnel.Status(id), nil)
}

func (a *VirtualTunnelController) restart(c *gin.Context) {
	id, err := virtualTunnelID(c)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	tunnel, err := virtualtunnel.Get(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := virtualtunnel.Restart(tunnel); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, virtualtunnel.Status(id), nil)
}
