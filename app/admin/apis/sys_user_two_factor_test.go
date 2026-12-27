package apis

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	jwt "github.com/go-admin-team/go-admin-core/v2/jwtauth"
	"github.com/go-admin-team/go-admin-core/v2/logger"
	"github.com/go-admin-team/go-admin-core/v2/sdk/config"
	"github.com/go-admin-team/go-admin-core/v2/sdk/pkg"
	"gorm.io/gorm"
	"gorm.io/plugin/dbresolver"

	"go-admin/app/admin/models"
	"go-admin/app/admin/service"
	"go-admin/app/admin/service/dto"
	"go-admin/common/actions"
	"go-admin/common/twofactor"
)

const twoFactorPassword = "right password"

// setupTwoFactorDB has alice, in a role that asks for nothing.
func setupTwoFactorDB(t *testing.T) (*gorm.DB, models.SysUser) {
	t.Helper()
	previous := config.JwtConfig.Secret
	config.JwtConfig.Secret = "test"
	t.Cleanup(func() { config.JwtConfig.Secret = previous })

	db, _ := setupPrivescDB(t)
	if err := db.AutoMigrate(&models.SysRole{}, &twofactor.BackupCode{}, &twofactor.Challenge{}); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"Secret", "LastStep", "Fails", "FailsUntil"} {
		if err := db.Migrator().AddColumn(&twofactor.Account{}, field); err != nil {
			t.Fatal(err)
		}
	}
	role := models.SysRole{RoleKey: "ordinary-role"}
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	alice := models.SysUser{Username: "alice", RoleId: role.RoleId, DeptId: 1, Status: "2", Password: twoFactorPassword}
	if err := db.Create(&alice).Error; err != nil {
		t.Fatal(err)
	}
	return db, alice
}

// withStaleReplica puts a read replica behind db, as settings.yml's registers do. It
// has what db has now and receives nothing after it.
func withStaleReplica(t *testing.T, db *gorm.DB) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "replica.db")
	if err := db.Exec("VACUUM INTO ?", file).Error; err != nil {
		t.Fatal(err)
	}
	resolver := dbresolver.Register(dbresolver.Config{Replicas: []gorm.Dialector{sqlite.Open(file)}})
	if err := db.Use(resolver); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = resolver.Call(func(pool gorm.ConnPool) error {
			if conn, ok := pool.(io.Closer); ok {
				_ = conn.Close()
			}
			return nil
		})
	})
}

type twoFactorAnswer struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data json.RawMessage
}

func callTwoFactor(t *testing.T, db *gorm.DB, callerId int, h gin.HandlerFunc, body map[string]interface{}) (a twoFactorAnswer) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(raw))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("db", db)
	c.Set(pkg.LoggerKey, logger.NewHelper(logger.DefaultLogger))
	c.Set(jwt.JwtPayloadKey, jwt.MapClaims{"identity": float64(callerId), "nice": "caller", "rolekey": "ordinary-role"})
	h(c)
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
		t.Fatalf("answered %q: %v", w.Body, err)
	}
	return a
}

// phoneCode stands in for the user's authenticator.
func phoneCode(t *testing.T, secret string, offset int64) string {
	t.Helper()
	key, err := base32.StdEncoding.DecodeString(secret)
	if err != nil {
		t.Fatal(err)
	}
	if left := 30 - time.Now().Unix()%30; left <= 2 {
		time.Sleep(time.Duration(left) * time.Second)
	}
	mac := hmac.New(sha1.New, key)
	_ = binary.Write(mac, binary.BigEndian, time.Now().Unix()/30+offset)
	sum := mac.Sum(nil)
	o := sum[19] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[o:])&0x7fffffff)%1_000_000)
}

func TestTwoFactorFromTheProfilePage(t *testing.T) {
	t.Run("one database", func(t *testing.T) { twoFactorFromTheProfilePage(t, false) })
	t.Run("stale replica", func(t *testing.T) { twoFactorFromTheProfilePage(t, true) })
}

func twoFactorFromTheProfilePage(t *testing.T, replica bool) {
	db, alice := setupTwoFactorDB(t)
	if replica {
		withStaleReplica(t, db)
	}
	api := SysUserTwoFactor{}
	status := func() (s struct {
		Enabled         bool
		Required        bool
		BackupCodesLeft int
	}) {
		t.Helper()
		a := callTwoFactor(t, db, alice.UserId, api.GetStatus, nil)
		if err := json.Unmarshal(a.Data, &s); err != nil || a.Code != 200 {
			t.Fatalf("status answered %+v: %v", a, err)
		}
		return s
	}

	if s := status(); s.Enabled || s.Required || s.BackupCodesLeft != 0 {
		t.Errorf("before: %+v", s)
	}
	if a := callTwoFactor(t, db, alice.UserId, api.Setup, map[string]interface{}{"password": "wrong"}); a.Code == 200 {
		t.Error("a secret was handed out without the password")
	}
	a := callTwoFactor(t, db, alice.UserId, api.Setup, map[string]interface{}{"password": twoFactorPassword})
	var setup struct {
		Secret, URI, Challenge string
		ExpiresIn              int
	}
	if err := json.Unmarshal(a.Data, &setup); err != nil || setup.Secret == "" || setup.Challenge == "" || setup.ExpiresIn != 300 {
		t.Fatalf("setup answered %+v: %v", a, err)
	}
	if s := status(); s.Enabled {
		t.Error("on before a code confirmed it")
	}
	confirm := map[string]interface{}{"challenge": setup.Challenge, "code": phoneCode(t, setup.Secret, -1)}
	if a := callTwoFactor(t, db, alice.UserId+1, api.Enable, confirm); a.Code != http.StatusGone {
		t.Errorf("another user's enrolment was answered %+v", a)
	}
	a = callTwoFactor(t, db, alice.UserId, api.Enable, map[string]interface{}{"code": confirm["code"]})
	if a.Code == 200 || status().Enabled {
		t.Errorf("a code was enough without the enrolment it belongs to: %+v", a)
	}
	a = callTwoFactor(t, db, alice.UserId, api.Enable, confirm)
	if a.Code != 200 {
		t.Fatalf("enable answered %+v", a)
	}
	if err := db.Model(&models.SysRole{}).Where("role_id = ?", alice.RoleId).Update("two_factor_required", true).Error; err != nil {
		t.Fatal(err)
	}
	if s := status(); !s.Enabled || !s.Required || s.BackupCodesLeft != 10 {
		t.Errorf("after: %+v", s)
	}

	if a = callTwoFactor(t, db, alice.UserId, api.Disable, map[string]interface{}{"code": "wrong"}); a.Code == 200 {
		t.Error("switched off with a wrong code")
	}
	if a = callTwoFactor(t, db, alice.UserId, api.Disable, map[string]interface{}{"code": phoneCode(t, setup.Secret, 0)}); a.Code != 200 {
		t.Errorf("disable answered %+v", a)
	}
	if s := status(); s.Enabled || s.BackupCodesLeft != 0 {
		t.Errorf("after disabling: %+v", s)
	}
}

func TestAnExpiredEnrolmentHasToStartAgain(t *testing.T) {
	db, alice := setupTwoFactorDB(t)
	a := callTwoFactor(t, db, alice.UserId, SysUserTwoFactor{}.Setup, map[string]interface{}{"password": twoFactorPassword})
	var setup struct{ Secret, Challenge string }
	if err := json.Unmarshal(a.Data, &setup); err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&twofactor.Challenge{}).Where("1 = 1").Update("expires_at", 1).Error; err != nil {
		t.Fatal(err)
	}
	a = callTwoFactor(t, db, alice.UserId, SysUserTwoFactor{}.Enable,
		map[string]interface{}{"challenge": setup.Challenge, "code": phoneCode(t, setup.Secret, 0)})
	if a.Code != http.StatusGone || a.Msg != service.ErrTwoFactorSetupExpired.Error() {
		t.Errorf("answered %+v", a)
	}
}

// Both ways to set a password end what was started with the old one, for good:
// the old hash is put back afterwards, as restoring the row would.
func TestSettingAPasswordEndsChallenges(t *testing.T) {
	for name, set := range map[string]func(users *service.SysUser, id int, old, new string) error{
		"by an administrator": func(users *service.SysUser, id int, _, new string) error {
			return users.ResetPwd(&dto.ResetSysUserPwdReq{UserId: id, Password: new}, &actions.DataPermission{})
		},
		"by the user": func(users *service.SysUser, id int, old, new string) error {
			return users.UpdatePwd(id, old, new, &actions.DataPermission{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			db, alice := setupTwoFactorDB(t)
			withStaleReplica(t, db)
			users := service.SysUser{}
			users.Orm = db
			users.Log = logger.NewHelper(logger.DefaultLogger)
			store, err := twofactor.NewStore(db)
			if err != nil {
				t.Fatal(err)
			}
			token, err := store.Issue(alice.UserId, alice.Password, twofactor.PurposeLogin)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Find(token, twofactor.PurposeLogin); err != nil {
				t.Fatal(err)
			}

			if err := set(&users, alice.UserId, twoFactorPassword, "second password"); err != nil {
				t.Fatal(err)
			}
			err = db.Model(&twofactor.Account{}).Where("user_id = ?", alice.UserId).Update("password", alice.Password).Error
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Find(token, twofactor.PurposeLogin); !errors.Is(err, twofactor.ErrChallenge) {
				t.Errorf("gave %v", err)
			}

			// The replica has only ever seen the first password.
			if err := set(&users, alice.UserId, twoFactorPassword, "third password"); err != nil {
				t.Fatal(err)
			}
			if err := users.UpdatePwd(alice.UserId, twoFactorPassword, "fourth password", &actions.DataPermission{}); err == nil {
				t.Error("the first password still changes it")
			}
			if err := users.UpdatePwd(alice.UserId, "third password", "fourth password", &actions.DataPermission{}); err != nil {
				t.Errorf("the current password does not: %v", err)
			}
		})
	}
}

func TestResetTwoFactor(t *testing.T) {
	db, alice := setupTwoFactorDB(t)
	store, err := twofactor.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	token, err := store.Issue(alice.UserId, alice.Password, twofactor.PurposeSetup)
	if err != nil {
		t.Fatal(err)
	}
	find := func() twofactor.Challenge {
		t.Helper()
		ch, err := store.Find(token, twofactor.PurposeSetup)
		if err != nil {
			t.Fatal(err)
		}
		return ch
	}
	secret, _, err := store.Enroll(find(), alice.Username)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Enable(find(), phoneCode(t, secret, 0)); err != nil {
		t.Fatal(err)
	}
	enabled := func() bool {
		t.Helper()
		account, err := store.Load(alice.UserId)
		if err != nil {
			t.Fatal(err)
		}
		return account.IsEnabled()
	}
	reset := SysUserTwoFactor{}.Reset
	body := map[string]interface{}{"userId": alice.UserId}

	if a := callTwoFactor(t, db, alice.UserId, reset, body); a.Code == 200 || !enabled() {
		t.Errorf("one's own was removed without a code: %+v", a)
	}

	// The caller is limited to records they created themselves.
	previous := config.ApplicationConfig.EnableDP
	config.ApplicationConfig.EnableDP = true
	a := callTwoFactor(t, db, alice.UserId+1, reset, body)
	config.ApplicationConfig.EnableDP = previous
	if a.Code == 200 || !enabled() {
		t.Errorf("removed outside the caller's data permission: %+v", a)
	}

	if a := callTwoFactor(t, db, alice.UserId+1, reset, body); a.Code != 200 || enabled() {
		t.Errorf("answered %+v, enabled=%v", a, enabled())
	}
	if a := callTwoFactor(t, db, alice.UserId+1, reset, body); a.Code == 200 {
		t.Errorf("reset what was not on: %+v", a)
	}
}

// The front end offers the settings only where getinfo names the feature.
func TestGetInfoNamesTwoFactor(t *testing.T) {
	db, alice := setupTwoFactorDB(t)
	a := callTwoFactor(t, db, alice.UserId, SysUser{}.GetInfo, nil)
	var info struct {
		Capabilities []string `json:"capabilities"`
	}
	if err := json.Unmarshal(a.Data, &info); err != nil {
		t.Fatal(err)
	}
	if a.Code != 200 || len(info.Capabilities) != 1 || info.Capabilities[0] != "twoFactor" {
		t.Fatalf("got %+v, capabilities %v", a.Code, info.Capabilities)
	}
}
