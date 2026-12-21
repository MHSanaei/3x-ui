package middleware

import (
	"net/http"

	"github.com/mhsanaei/3x-ui/v3/internal/web/permission"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"

	"github.com/gin-gonic/gin"
)

// PermissionMiddleware limits a session login to its role's capabilities.
// API tokens and mTLS callers keep the existing scope allowlists instead.
func PermissionMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.GetBool("api_authed") {
			c.Next()
			return
		}
		user := session.GetLoginUser(c)
		if user == nil {
			c.Next()
			return
		}
		role := permission.NormalizeRole(user.Role)
		if role == permission.RoleFullAccess {
			c.Next()
			return
		}
		rel := permission.RelAPIPath(c.FullPath())
		if permission.AlwaysAllowed(rel, c.Request.Method) {
			c.Next()
			return
		}
		key, mapped := permission.RequiredFor(rel, c.Request.Method)
		if mapped && permission.Allows(role, permission.Parse(user.Permissions), key) {
			c.Next()
			return
		}
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
			"success": false,
			"msg":     "permission denied",
		})
	}
}
