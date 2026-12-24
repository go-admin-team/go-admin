package handler_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/go-admin-team/go-admin-core/v2/logger"
	"github.com/go-admin-team/go-admin-core/v2/sdk"
	"github.com/go-admin-team/go-admin-core/v2/sdk/config"
	"github.com/go-admin-team/go-admin-core/v2/sdk/pkg"
	"github.com/go-admin-team/go-admin-core/v2/storage/cache"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"go-admin/common/middleware"
	"go-admin/common/middleware/handler"
	"go-admin/common/twofactor"
)

const password = "right password"

// loginServer has the login routes as sys_router.go mounts them, with alice in
// a role that asks for nothing and bob in one that requires a second factor.
type loginServer struct {
	t      *testing.T
	db     *gorm.DB
	engine *gin.Engine
}

func newLoginServer(t *testing.T) *loginServer {
	t.Helper()
	gin.SetMode(gin.TestMode)

	mode, jwtConfig, enabledDB := config.ApplicationConfig.Mode, *config.JwtConfig, config.LoggerConfig.EnabledDB
	previousCache := sdk.Runtime.GetCacheAdapter()
	config.ApplicationConfig.Mode = "dev" // no captcha
	config.JwtConfig.Secret = "test"
	config.JwtConfig.Timeout = 3600
	config.LoggerConfig.EnabledDB = false
	sdk.Runtime.SetCacheAdapter(cache.NewMemory())
	t.Cleanup(func() {
		config.ApplicationConfig.Mode, *config.JwtConfig, config.LoggerConfig.EnabledDB = mode, jwtConfig, enabledDB
		sdk.Runtime.SetCacheAdapter(previousCache)
	})

	db, err := gorm.Open(sqlite.Open("file::memory:"), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&handler.SysUser{}, &handler.SysRole{}, &twofactor.BackupCode{}); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"Secret", "LastStep", "Fails", "FailsUntil"} {
		if err := db.Migrator().AddColumn(&twofactor.Account{}, field); err != nil {
			t.Fatal(err)
		}
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []interface{}{
		&handler.SysRole{RoleId: 1, RoleKey: "plain"},
		&handler.SysRole{RoleId: 2, RoleKey: "strict", TwoFactorRequired: true},
		&handler.SysUser{UserId: 1, Username: "alice", RoleId: 1, Status: "2", Password: string(hash)},
		&handler.SysUser{UserId: 2, Username: "bob", RoleId: 2, Status: "2", Password: string(hash)},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}

	mw, err := middleware.AuthInit()
	if err != nil {
		t.Fatal(err)
	}
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("db", db)
		c.Set(pkg.LoggerKey, logger.NewHelper(logger.DefaultLogger))
	})
	engine.POST("/login", handler.LoginHandler(mw))
	engine.POST("/login/enroll", handler.LoginEnroll)
	engine.POST("/login/verify", handler.LoginVerify(mw))
	// What a deployment that kept its old route would have.
	engine.POST("/old-login", mw.LoginHandler)
	engine.GET("/private", mw.MiddlewareFunc(), func(c *gin.Context) { c.String(http.StatusOK, "in") })
	return &loginServer{t: t, db: db, engine: engine}
}

type answer struct {
	Code        int      `json:"code"`
	Msg         string   `json:"msg"`
	Token       string   `json:"token"`
	BackupCodes []string `json:"backupCodes"`
	Data        struct {
		Challenge     string   `json:"challenge"`
		Methods       []string `json:"methods"`
		SetupRequired bool     `json:"setupRequired"`
		ExpiresIn     int      `json:"expiresIn"`
		Secret        string   `json:"secret"`
		URI           string   `json:"uri"`
	} `json:"data"`
}

func (s *loginServer) post(path string, body map[string]string) (a answer) {
	s.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		s.t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.engine.ServeHTTP(w, req)
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
		s.t.Fatalf("%s answered %q: %v", path, w.Body, err)
	}
	return a
}

func (s *loginServer) password(path, username, password string) answer {
	s.t.Helper()
	return s.post(path, map[string]string{"username": username, "password": password, "code": "0", "uuid": "0"})
}

func (s *loginServer) verify(challenge, code string) answer {
	s.t.Helper()
	return s.post("/login/verify", map[string]string{"challenge": challenge, "code": code})
}

// admits reports whether a token opens a protected route.
func (s *loginServer) admits(token string) bool {
	s.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/private", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.engine.ServeHTTP(w, req)
	return w.Body.String() == "in"
}

// enrolled gives the user a second factor and leaves the current code unspent.
func (s *loginServer) enrolled(userID int) (secret string, backupCodes []string) {
	s.t.Helper()
	store, err := twofactor.NewStore(s.db)
	if err != nil {
		s.t.Fatal(err)
	}
	secret, _, err = store.Setup(userID, "x")
	if err != nil {
		s.t.Fatal(err)
	}
	backupCodes, err = store.Enable(userID, totp(s.t, secret, -1))
	if err != nil {
		s.t.Fatal(err)
	}
	return secret, backupCodes
}

// totp stands in for the phone. It is written out here rather than borrowed
// from the package under test.
func totp(t *testing.T, secret string, offset int64) string {
	t.Helper()
	key, err := base32.StdEncoding.DecodeString(secret)
	if err != nil {
		t.Fatal(err)
	}
	// Do not start on a code that is about to change.
	if left := 30 - time.Now().Unix()%30; left <= 2 {
		time.Sleep(time.Duration(left) * time.Second)
	}
	mac := hmac.New(sha1.New, key)
	_ = binary.Write(mac, binary.BigEndian, time.Now().Unix()/30+offset)
	sum := mac.Sum(nil)
	o := sum[19] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[o:])&0x7fffffff)%1_000_000)
}

func TestLoginWithoutSecondFactorIsUnchanged(t *testing.T) {
	s := newLoginServer(t)
	a := s.password("/login", "alice", password)
	if a.Code != 200 || a.Data.Challenge != "" || !s.admits(a.Token) {
		t.Errorf("answered %+v", a)
	}
	if a := s.password("/login", "alice", "wrong"); a.Code == 200 || a.Token != "" {
		t.Errorf("a wrong password was answered %+v", a)
	}
}

func TestEnrolledAccountNeedsBothSteps(t *testing.T) {
	s := newLoginServer(t)
	secret, backup := s.enrolled(1)

	if a := s.password("/login", "alice", "wrong"); a.Data.Challenge != "" || a.Code == 200 {
		t.Fatalf("a wrong password got as far as %+v", a)
	}
	first := s.password("/login", "alice", password)
	if first.Token != "" || first.Data.Challenge == "" || first.Data.SetupRequired || first.Data.ExpiresIn != 300 {
		t.Fatalf("the right password was answered %+v", first)
	}
	if got := strings.Join(first.Data.Methods, ","); got != "totp,backup" {
		t.Errorf("methods are %s", got)
	}
	challenge := first.Data.Challenge
	if s.admits(challenge) {
		t.Fatal("the challenge works as a token")
	}
	if a := s.post("/login/enroll", map[string]string{"challenge": challenge}); a.Code == 200 || a.Data.Secret != "" {
		t.Errorf("an enrolled account was offered a new secret: %+v", a)
	}

	if a := s.verify(challenge, "not it"); a.Code != http.StatusBadRequest || a.Token != "" {
		t.Errorf("a wrong code was answered %+v", a)
	}
	code := totp(t, secret, 0)
	second := s.verify(challenge, code)
	if second.Code != 200 || !s.admits(second.Token) || second.BackupCodes != nil {
		t.Fatalf("the right code was answered %+v", second)
	}
	if a := s.verify(challenge, backup[0]); a.Code != http.StatusGone || a.Token != "" {
		t.Errorf("a challenge was exchanged twice: %+v", a)
	}

	challenge = s.password("/login", "alice", password).Data.Challenge
	if a := s.verify(challenge, code); a.Code != http.StatusBadRequest || a.Token != "" {
		t.Errorf("the same code logged in twice: %+v", a)
	}
	if a := s.verify(challenge, backup[0]); a.Code != 200 || !s.admits(a.Token) {
		t.Errorf("a backup code was answered %+v", a)
	}
}

// Production differs from dev in the captcha only. The second step must not
// depend on it.
func TestDevModeDoesNotSkipTheSecondStep(t *testing.T) {
	s := newLoginServer(t)
	s.enrolled(1)
	if config.ApplicationConfig.Mode != "dev" {
		t.Fatal("this test is about dev mode")
	}
	if a := s.password("/login", "alice", password); a.Token != "" {
		t.Error("dev mode handed out a token for the password alone")
	}
}

func TestOldRouteRefusesRatherThanSkips(t *testing.T) {
	s := newLoginServer(t)
	if a := s.password("/old-login", "alice", password); a.Token == "" {
		t.Errorf("an account without a second factor was answered %+v", a)
	}
	s.enrolled(1)
	for _, username := range []string{"alice", "bob"} {
		if a := s.password("/old-login", username, password); a.Token != "" || a.Code == 200 {
			t.Errorf("%s got past the second step: %+v", username, a)
		}
	}
}

func TestRoleThatRequiresItEnrolsDuringLogin(t *testing.T) {
	s := newLoginServer(t)
	first := s.password("/login", "bob", password)
	if first.Token != "" || !first.Data.SetupRequired {
		t.Fatalf("answered %+v", first)
	}
	challenge := first.Data.Challenge
	if a := s.verify(challenge, "123456"); a.Token != "" {
		t.Fatalf("got in without enrolling: %+v", a)
	}
	setup := s.post("/login/enroll", map[string]string{"challenge": challenge})
	if setup.Data.Secret == "" || !strings.Contains(setup.Data.URI, setup.Data.Secret) {
		t.Fatalf("enroll answered %+v", setup)
	}
	last := s.verify(challenge, totp(t, setup.Data.Secret, 0))
	if last.Code != 200 || !s.admits(last.Token) || len(last.BackupCodes) != 10 {
		t.Fatalf("answered %+v", last)
	}

	// From now on it is an ordinary second step.
	if again := s.password("/login", "bob", password); again.Token != "" || again.Data.SetupRequired {
		t.Errorf("the next login was answered %+v", again)
	}
}

func TestAccountDisabledBetweenTheStepsDoesNotGetIn(t *testing.T) {
	s := newLoginServer(t)
	secret, _ := s.enrolled(1)
	challenge := s.password("/login", "alice", password).Data.Challenge
	if err := s.db.Table("sys_user").Where("user_id = 1").Update("status", "1").Error; err != nil {
		t.Fatal(err)
	}
	if a := s.verify(challenge, totp(t, secret, 0)); a.Code != http.StatusGone || a.Token != "" {
		t.Errorf("answered %+v", a)
	}
}

func TestLockoutOutlivesTheChallenge(t *testing.T) {
	s := newLoginServer(t)
	secret, _ := s.enrolled(1)
	challenge := s.password("/login", "alice", password).Data.Challenge
	for range 5 {
		s.verify(challenge, "wrong")
	}
	// Entering the password again must not buy five more guesses.
	challenge = s.password("/login", "alice", password).Data.Challenge
	a := s.verify(challenge, totp(t, secret, 0))
	if a.Token != "" || a.Code != http.StatusBadRequest || a.Msg != twofactor.ErrLocked.Error() {
		t.Errorf("answered %+v", a)
	}
}

// Saving the user model whole is how the password reset writes. It must leave
// a second factor that was enabled in the meantime alone.
func TestSavingAUserLeavesTheSecondFactorAlone(t *testing.T) {
	s := newLoginServer(t)
	var stale handler.SysUser
	if err := s.db.First(&stale, 1).Error; err != nil {
		t.Fatal(err)
	}
	s.enrolled(1)
	stale.NickName = "changed"
	if err := s.db.Save(&stale).Error; err != nil {
		t.Fatal(err)
	}
	var now handler.SysUser
	if err := s.db.First(&now, 1).Error; err != nil {
		t.Fatal(err)
	}
	if now.NickName != "changed" || !now.TwoFactorEnabled {
		t.Errorf("after the save: nickName=%q twoFactorEnabled=%v", now.NickName, now.TwoFactorEnabled)
	}
}
