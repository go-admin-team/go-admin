package tenant

import (
	"github.com/gin-gonic/gin"
	"github.com/go-admin-team/go-admin-core/v2/sdk"
	"github.com/go-admin-team/go-admin-core/v2/sdk/runtime"
	"gorm.io/gorm"
	"testing"
)

func TestResolveConfiguredTenant(t *testing.T) {
	previous := sdk.Runtime
	sdk.Runtime = runtime.NewConfig()
	t.Cleanup(func() { sdk.Runtime = previous })
	db := &gorm.DB{}
	sdk.Runtime.SetDbByTenant("configured.invalid", db)
	key, got, ok := Resolve("configured.invalid")
	if !ok || key != "configured.invalid" || got != db {
		t.Fatal("configured database not resolved")
	}
	if _, _, ok := Resolve("unknown.invalid"); ok {
		t.Fatal("unconfigured database resolved")
	}
}

func TestResolveWildcard(t *testing.T) {
	previous := sdk.Runtime
	sdk.Runtime = runtime.NewConfig()
	t.Cleanup(func() { sdk.Runtime = previous })
	db := &gorm.DB{}
	sdk.Runtime.SetDbByTenant("*", db)
	sdk.Runtime.SetDbByTenant("configured.invalid", &gorm.DB{})
	for _, host := range []string{"configured.invalid", "alternate.invalid"} {
		key, got, ok := Resolve(host)
		if !ok || key != "*" || got != db {
			t.Fatal("default database selection changed")
		}
	}
}

func TestContextIdentity(t *testing.T) {
	c := &gin.Context{}
	if _, ok := Get(c); ok {
		t.Fatal("missing identity was accepted")
	}
	Set(c, "test-tenant")
	if key, ok := Get(c); !ok || key != "test-tenant" {
		t.Fatal("resolved identity not preserved")
	}
}
