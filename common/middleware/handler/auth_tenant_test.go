package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	jwt "github.com/go-admin-team/go-admin-core/v2/jwtauth"
	"go-admin/common/tenant"
)

func TestAuthorizatorTenantPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, resolved string
		claims         jwt.MapClaims
		want           bool
	}{
		{"valid binding", "fixture", jwt.MapClaims{tenantClaim: "fixture"}, true},
		{"no binding", "fixture", jwt.MapClaims{}, false},
		{"invalid binding type", "fixture", jwt.MapClaims{tenantClaim: 42}, false},
		{"different binding", "fixture", jwt.MapClaims{tenantClaim: "other-fixture"}, false},
		{"no resolved identity", "", jwt.MapClaims{tenantClaim: "fixture"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &gin.Context{}
			if tc.resolved != "" {
				tenant.Set(c, tc.resolved)
			}
			c.Set(jwt.JwtPayloadKey, tc.claims)
			if got := Authorizator(map[string]interface{}{}, c); got != tc.want {
				t.Errorf("decision = %v, want %v", got, tc.want)
			}
		})
	}
}

// Keep the released frontend's session-expiry envelope while preserving other
// authorization responses. These are synthetic response-policy unit cases.
func TestUnauthorizedSessionResponse(t *testing.T) {
	for _, tc := range []struct {
		name       string
		invalid    bool
		code, want int
	}{
		{"obsolete session", true, http.StatusForbidden, http.StatusUnauthorized},
		{"normal permission denial", false, http.StatusForbidden, http.StatusForbidden},
		{"other authentication failure", false, http.StatusUnauthorized, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			if tc.invalid {
				c.Set(invalidSessionKey, true)
			}
			Unauthorized(c, tc.code, "generic error")
			var body struct {
				Code int `json:"code"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusOK || body.Code != tc.want {
				t.Fatalf("HTTP %d, code %d; expected HTTP 200, code %d", w.Code, body.Code, tc.want)
			}
		})
	}
}
