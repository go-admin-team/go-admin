// Package tenant centralizes the tenant identity selected by the server.
package tenant

import (
	"github.com/gin-gonic/gin"
	"github.com/go-admin-team/go-admin-core/v2/sdk"
	"gorm.io/gorm"
)

const contextKey = "go-admin.resolvedTenant"

// Resolve preserves the runtime's wildcard-first selection and rejects an
// unavailable database instead of routing to another tenant.
func Resolve(host string) (string, *gorm.DB, bool) {
	dbs := sdk.Runtime.GetAllDb()
	if db, exists := dbs["*"]; exists {
		return "*", db, db != nil
	}
	db, exists := dbs[host]
	return host, db, host != "" && exists && db != nil
}

// Set records the server-resolved identity.
func Set(c *gin.Context, key string) { c.Set(contextKey, key) }

func Get(c *gin.Context) (string, bool) {
	value, ok := c.Get(contextKey)
	key, valid := value.(string)
	return key, ok && valid && key != ""
}
