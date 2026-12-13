package controller

import (
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/smproxy"
)

func (a *ClientController) generateSMProxyLink(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id < 1 || a.smproxyGenerator == nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), smproxy.ErrLink)
		return
	}
	link, err := a.smproxyGenerator.Generate(c.Request.Context(), id, c.Request.Host)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), smproxy.ErrLink)
		return
	}
	jsonObj(c, link, nil)
}
