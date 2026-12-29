package controller

import (
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/web/middleware"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/panel"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

var passkeyBeginLimiter = newLoginLimiter(20, time.Minute, time.Minute)

func (a *IndexController) passkeyRoutes(g *gin.RouterGroup) {
	p := g.Group("/passkeys", middleware.MaxBodyBytes(64<<10), middleware.CSRFMiddleware(getRemoteIp))
	p.POST("/login", a.beginPasskeyLogin)
	p.POST("/verify", a.verifyPasskey)
	p.POST("/list", a.listPasskeys)
	p.POST("/register", a.registerPasskey)
	p.POST("/save", a.savePasskey)
	p.POST("/revoke", a.revokePasskey)
}

func passkeyFailure(c *gin.Context) {
	pureJsonMsg(c, http.StatusOK, false, I18nWeb(c, "passkeys.failed"))
}

func relyingParty(c *gin.Context) (*webauthn.WebAuthn, string) {
	// no-referrer can make the browser send Origin: null. Verify the signed
	// client data against the panel authority, never a caller-selected origin.
	u, err := url.Parse("https://" + c.Request.Host)
	if err != nil || u.Hostname() == "" || u.Host != c.Request.Host {
		return nil, ""
	}
	if u.Hostname() == "localhost" && c.Request.TLS == nil && c.GetHeader("Origin") != "https://"+u.Host {
		u.Scheme = "http"
	}
	origin := u.String()
	if header := c.GetHeader("Origin"); header != "" && header != "null" && header != origin {
		return nil, ""
	}
	w, err := webauthn.New(&webauthn.Config{RPID: u.Hostname(), RPDisplayName: "3X-UI", RPOrigins: []string{origin}, AuthenticatorSelection: protocol.AuthenticatorSelection{UserVerification: protocol.VerificationRequired}})
	if err != nil {
		return nil, ""
	}
	return w, origin
}

type passkeyForm struct {
	Name     string `json:"name" form:"name"`
	ID       int    `json:"id" form:"id"`
	Password string `json:"password" form:"password"`
	Code     string `json:"twoFactorCode" form:"twoFactorCode"`
}

func (a *IndexController) confirmPasskey(c *gin.Context) (*model.User, passkeyForm) {
	var form passkeyForm
	u := session.GetLoginUser(c)
	if u == nil || c.ShouldBind(&form) != nil {
		passkeyFailure(c)
		return nil, form
	}
	ip := getRemoteIp(c)
	if _, ok := defaultLoginLimiter.allow(ip, u.Username); !ok {
		passkeyFailure(c)
		return nil, form
	}
	if !crypto.CheckPasswordHash(u.Password, form.Password) || a.settingService.VerifyTwoFactorCode(form.Code) != nil {
		defaultLoginLimiter.registerFailure(ip, u.Username)
		pureJsonMsg(c, http.StatusOK, false, I18nWeb(c, "pages.login.toasts.wrongUsernameOrPassword"))
		return nil, form
	}
	defaultLoginLimiter.registerSuccess(ip, u.Username)
	return u, form
}

func (a *IndexController) listPasskeys(c *gin.Context) {
	u := session.GetLoginUser(c)
	if u == nil {
		passkeyFailure(c)
		return
	}
	keys, err := a.userService.Passkeys(u.Id)
	if err != nil {
		passkeyFailure(c)
		return
	}
	jsonObj(c, keys, nil)
}

func (a *IndexController) revokePasskey(c *gin.Context) {
	u, form := a.confirmPasskey(c)
	if u == nil {
		return
	}
	if a.userService.RevokePasskey(u.Id, form.ID) != nil {
		passkeyFailure(c)
		return
	}
	jsonObj(c, nil, nil)
}

func (a *IndexController) registerPasskey(c *gin.Context) {
	u, form := a.confirmPasskey(c)
	if u == nil {
		return
	}
	name := strings.TrimSpace(form.Name)
	w, origin := relyingParty(c)
	if w == nil || name == "" || len([]rune(name)) > 64 {
		passkeyFailure(c)
		return
	}
	options, flow, err := a.userService.BeginPasskey(w, u, origin, name)
	if err != nil || !a.challenges.Put(c.GetHeader(session.CSRFHeaderName), flow) {
		passkeyFailure(c)
		return
	}
	jsonObj(c, options, nil)
}

func (a *IndexController) savePasskey(c *gin.Context) {
	u := session.GetLoginUser(c)
	w, origin := relyingParty(c)
	if u == nil || w == nil {
		passkeyFailure(c)
		return
	}
	flow, ok := a.challenges.Take(c.GetHeader(session.CSRFHeaderName), origin, u.Id)
	if !ok {
		passkeyFailure(c)
		return
	}
	response, err := protocol.ParseCredentialCreationResponse(c.Request)
	if err != nil || a.userService.CreatePasskey(w, u, flow, response) != nil {
		passkeyFailure(c)
		return
	}
	jsonObj(c, nil, nil)
}

func (a *IndexController) beginPasskeyLogin(c *gin.Context) {
	ip := getRemoteIp(c)
	if _, ok := passkeyBeginLimiter.allow(ip, "begin"); !ok {
		passkeyFailure(c)
		return
	}
	passkeyBeginLimiter.registerFailure(ip, "begin")
	w, origin := relyingParty(c)
	if w == nil {
		passkeyFailure(c)
		return
	}
	options, data, err := w.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil || !a.challenges.Put(c.GetHeader(session.CSRFHeaderName), panel.PasskeyFlow{Origin: origin, Data: *data}) {
		passkeyFailure(c)
		return
	}
	jsonObj(c, options.Response, nil)
}

func (a *IndexController) verifyPasskey(c *gin.Context) {
	w, origin := relyingParty(c)
	flow, ok := a.challenges.Take(c.GetHeader(session.CSRFHeaderName), origin, 0)
	if w == nil || !ok {
		passkeyFailure(c)
		return
	}
	response, err := protocol.ParseCredentialRequestResponse(c.Request)
	if err != nil {
		passkeyFailure(c)
		return
	}
	user, err := a.userService.PasskeyLogin(w, flow, response)
	if err != nil {
		logger.Warning("failed passkey login")
		passkeyFailure(c)
		return
	}
	a.completeLogin(c, user)
}
