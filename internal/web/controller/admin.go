package controller

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/mhsanaei/3x-ui/v3/internal/web/permission"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/panel"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"

	"github.com/gin-gonic/gin"
)

// AdminController exposes panel account management and the caller's own capabilities.
type AdminController struct {
	BaseController
	adminService panel.AdminService
}

func NewAdminController(g *gin.RouterGroup) *AdminController {
	a := &AdminController{}
	a.initRouter(g)
	return a
}

func (a *AdminController) initRouter(g *gin.RouterGroup) {
	g.GET("/admins", a.list)
	g.GET("/admins/me", a.me)
	g.POST("/admins/add", a.add)
	g.POST("/admins/update/:id", a.update)
	g.POST("/admins/del/:id", a.del)
}

type adminForm struct {
	Username    string   `json:"username" form:"username"`
	Password    string   `json:"password" form:"password"`
	Role        string   `json:"role" form:"role"`
	Permissions []string `json:"permissions" form:"permissions"`
}

func caller(c *gin.Context) *panel.AdminView {
	user := session.GetLoginUser(c)
	if user == nil {
		return nil
	}
	role := permission.NormalizeRole(user.Role)
	set := permission.Parse(user.Permissions)
	keys := make([]string, 0, len(set))
	for _, key := range permission.Keys {
		if set.Has(key) {
			keys = append(keys, key)
		}
	}
	return &panel.AdminView{Id: user.Id, Username: user.Username, Role: role, Permissions: keys}
}

// callerCanGrant stops an operator from minting an account stronger than itself.
func callerCanGrant(c *gin.Context, role string, perms []string) error {
	me := caller(c)
	if me == nil {
		return errors.New("not logged in")
	}
	if me.Role == permission.RoleFullAccess {
		return nil
	}
	normalized := permission.NormalizeRole(role)
	if normalized == permission.RoleFullAccess || normalized == permission.RoleSudo {
		return errors.New("only a full-access admin can create this role")
	}
	own := permission.Set{}
	for _, key := range me.Permissions {
		own[key] = true
	}
	for _, key := range perms {
		if !own.Has(key) {
			return errors.New("you can not grant a permission you do not hold")
		}
	}
	return nil
}

func (a *AdminController) list(c *gin.Context) {
	views, err := a.adminService.List()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, views, nil)
}

func (a *AdminController) me(c *gin.Context) {
	view := caller(c)
	if view == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"success": false, "msg": "not logged in"})
		return
	}
	jsonObj(c, view, nil)
}

func (a *AdminController) add(c *gin.Context) {
	var form adminForm
	if err := c.ShouldBind(&form); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := callerCanGrant(c, form.Role, form.Permissions); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	view, err := a.adminService.Create(form.Username, form.Password, form.Role, form.Permissions)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, view, nil)
}

func adminID(c *gin.Context) (int, error) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		return 0, errors.New("invalid admin id")
	}
	return id, nil
}

func (a *AdminController) update(c *gin.Context) {
	id, err := adminID(c)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	var form adminForm
	if err := c.ShouldBind(&form); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	me := caller(c)
	target, err := a.adminService.GetView(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if me != nil && me.Role != permission.RoleFullAccess && (target.Role == permission.RoleFullAccess || target.Role == permission.RoleSudo) {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), errors.New("only a full-access admin can edit this account"))
		return
	}
	if err := callerCanGrant(c, form.Role, form.Permissions); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	actorID := 0
	if me != nil {
		actorID = me.Id
	}
	if err := a.adminService.Update(id, form.Username, form.Password, form.Role, form.Permissions, actorID); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, gin.H{"id": id}, nil)
}

func (a *AdminController) del(c *gin.Context) {
	id, err := adminID(c)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	me := caller(c)
	actorID := 0
	if me != nil {
		actorID = me.Id
	}
	target, err := a.adminService.GetView(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if me != nil && me.Role != permission.RoleFullAccess && (target.Role == permission.RoleFullAccess || target.Role == permission.RoleSudo) {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), errors.New("only a full-access admin can delete this account"))
		return
	}
	if err := a.adminService.Delete(id, actorID); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, gin.H{"id": id}, nil)
}
