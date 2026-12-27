package middleware

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// The operation log keeps request and response bodies. A route under
// /user/two-factor that carries a code or a secret must be on the list of
// those it does not keep - and the names on it must be routes that exist, or
// the list protects nothing.
func TestTwoFactorBodiesStayOutOfTheOperationLog(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "app", "admin", "router", "sys_user.go"))
	if err != nil {
		t.Fatal(err)
	}
	mounted := map[string]bool{}
	for _, m := range regexp.MustCompile(`user\.POST\("(/two-factor[^"]*)"`).FindAllStringSubmatch(string(src), -1) {
		mounted["/api/v1/user"+m[1]] = true
	}
	if len(mounted) == 0 {
		t.Fatal("found no two-factor routes; the scan is broken, not the code")
	}
	for route := range mounted {
		if !unloggedBodies[route] {
			t.Errorf("%s is written to the operation log with its body", route)
		}
	}
	for route := range unloggedBodies {
		if !mounted[route] {
			t.Errorf("%s is not a route", route)
		}
	}
}
