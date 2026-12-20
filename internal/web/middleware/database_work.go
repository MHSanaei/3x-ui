package middleware

import (
	"net/http"
	"sync"

	"github.com/gin-gonic/gin"
)

const databaseWorkKey = "database-work-release"

// DatabaseWork prevents requests from using a database while its pool is replaced.
func DatabaseWork(begin func() (func(), bool)) gin.HandlerFunc {
	return func(c *gin.Context) {
		end, ok := begin()
		if !ok {
			c.AbortWithStatus(http.StatusServiceUnavailable)
			return
		}
		release := sync.OnceFunc(end)
		c.Set(databaseWorkKey, release)
		defer release()
		c.Next()
	}
}

// ReleaseDatabaseWork lets the authenticated restore handler drain other requests
// without waiting for its own admission.
func ReleaseDatabaseWork(c *gin.Context) {
	if release, ok := c.Get(databaseWorkKey); ok {
		release.(func())()
	}
}
