package controller

import (
	"html"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/web/middleware"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/email"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

func (a *IndexController) inviteRoutes(g *gin.RouterGroup) {
	p := g.Group("/invites", middleware.MaxBodyBytes(16<<10), middleware.CSRFMiddleware(getRemoteIp))
	p.POST("/list", a.listAdmins)
	p.POST("/create", a.createInvite)
	p.POST("/revoke", a.revokeAdmin)
	p.POST("/accept", a.acceptInvite)
}

func inviteFailure(c *gin.Context) {
	pureJsonMsg(c, http.StatusOK, false, I18nWeb(c, "adminInvites.failed"))
}

// Never derive a bearer link's destination from Host or a forwarded header.
func inviteOrigin() string {
	value := strings.TrimSuffix(os.Getenv("XUI_INVITE_ORIGIN"), "/")
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" || value != u.Scheme+"://"+u.Host {
		return ""
	}
	if u.Scheme != "https" && (u.Scheme != "http" || u.Hostname() != "localhost") {
		return ""
	}
	return value
}

type inviteForm struct {
	Email    string `form:"email"`
	Password string `form:"password"`
	Code     string `form:"twoFactorCode"`
	Pending  bool   `form:"pending"`
}

func (a *IndexController) confirmOwner(c *gin.Context) (*model.User, inviteForm) {
	var form inviteForm
	owner := session.GetLoginUser(c)
	if owner == nil || owner.OwnerID != 0 || c.ShouldBind(&form) != nil {
		inviteFailure(c)
		return nil, form
	}
	ip := getRemoteIp(c)
	if _, ok := defaultLoginLimiter.allow(ip, owner.Username); !ok {
		inviteFailure(c)
		return nil, form
	}
	if !crypto.CheckPasswordHash(owner.Password, form.Password) || a.settingService.VerifyTwoFactorCode(form.Code) != nil {
		defaultLoginLimiter.registerFailure(ip, owner.Username)
		pureJsonMsg(c, http.StatusOK, false, I18nWeb(c, "pages.login.toasts.wrongUsernameOrPassword"))
		return nil, form
	}
	defaultLoginLimiter.registerSuccess(ip, owner.Username)
	form.Email = strings.ToLower(strings.TrimSpace(form.Email))
	return owner, form
}

func (a *IndexController) listAdmins(c *gin.Context) {
	owner := session.GetLoginUser(c)
	if owner == nil {
		inviteFailure(c)
		return
	}
	if owner.OwnerID != 0 {
		jsonObj(c, nil, nil)
		return
	}
	rows, err := a.userService.Admins(owner)
	if err != nil {
		inviteFailure(c)
		return
	}
	enabled, _ := a.settingService.GetSmtpEnable()
	host, _ := a.settingService.GetSmtpHost()
	jsonObj(c, gin.H{"ready": enabled && host != "" && inviteOrigin() != "", "admins": rows}, nil)
}

func (a *IndexController) createInvite(c *gin.Context) {
	owner, form := a.confirmOwner(c)
	if owner == nil {
		return
	}
	origin := inviteOrigin()
	enabled, err := a.settingService.GetSmtpEnable()
	if err != nil || !enabled || origin == "" {
		inviteFailure(c)
		return
	}
	token, err := a.userService.NewInvite(owner, form.Email, time.Now())
	if err != nil {
		inviteFailure(c)
		return
	}
	link := origin + c.GetString("base_path") + "#invite=" + token
	title := I18nWeb(c, "adminInvites.subject")
	body := "<p>" + html.EscapeString(I18nWeb(c, "adminInvites.mail")) + "</p><p><a href=\"" + html.EscapeString(link) + "\">" + html.EscapeString(I18nWeb(c, "adminInvites.accept")) + "</a></p>"
	if err = email.NewEmailService(a.settingService).SendInvitation(form.Email, title, body); err != nil {
		_ = a.userService.CancelDelivery(token)
		inviteFailure(c)
		return
	}
	jsonObj(c, nil, nil)
}

func (a *IndexController) revokeAdmin(c *gin.Context) {
	owner, form := a.confirmOwner(c)
	if owner == nil {
		return
	}
	if err := a.userService.RevokeAdmin(owner, form.Email, form.Pending); err != nil {
		inviteFailure(c)
		return
	}
	jsonObj(c, nil, nil)
}

func (a *IndexController) acceptInvite(c *gin.Context) {
	var form struct {
		Token    string `form:"token"`
		Password string `form:"password"`
	}
	if c.ShouldBind(&form) != nil || a.userService.AcceptInvite(form.Token, form.Password, time.Now()) != nil {
		pureJsonMsg(c, http.StatusOK, false, I18nWeb(c, "adminInvites.invalid"))
		return
	}
	jsonMsg(c, I18nWeb(c, "adminInvites.done"), nil)
}
