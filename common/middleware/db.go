package middleware

import (
	"github.com/gin-gonic/gin"
	"net/http"

	"go-admin/common/tenant"
)

func WithContextDb(c *gin.Context) {
	key, db, ok := tenant.Resolve(c.Request.Host)
	if !ok {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"code": http.StatusBadRequest, "msg": "Tenant unavailable"})
		return
	}
	tenant.Set(c, key)
	c.Set("db", db.WithContext(c.Request.Context()))
	c.Next()
}
