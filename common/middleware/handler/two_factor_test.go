package handler_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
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
	"gorm.io/plugin/dbresolver"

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

	db := newLoginDB(t)
	mw, err := middleware.AuthInit()
	if err != nil {
		t.Fatal(err)
	}
	s := &loginServer{t: t, db: db}
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("db", s.db)
		c.Set(pkg.LoggerKey, logger.NewHelper(logger.DefaultLogger))
	})
	engine.POST("/login", handler.LoginHandler(mw))
	engine.POST("/login/enroll", handler.LoginEnroll)
	engine.POST("/login/verify", handler.LoginVerify(mw))
	// What a deployment that kept its old route would have.
	engine.POST("/old-login", mw.LoginHandler)
	engine.GET("/private", mw.MiddlewareFunc(), func(c *gin.Context) { c.String(http.StatusOK, "in") })
	s.engine = engine
	return s
}

// newLoginDB is one tenant's database. It is a file, so that concurrent
// requests get connections of their own.
func newLoginDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "test.db")+"?_pragma=busy_timeout(10000)"),
		&gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if conn, err := db.DB(); err == nil {
			_ = conn.Close()
		}
	})
	if err := db.AutoMigrate(&handler.SysUser{}, &handler.SysRole{}, &twofactor.BackupCode{}, &twofactor.Challenge{}); err != nil {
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

	return db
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

// bcryptHash is what the user's password is stored as.
func (s *loginServer) bcryptHash(userID int) (hash string) {
	s.t.Helper()
	err := twofactor.Primary(s.db).Table("sys_user").Where("user_id = ?", userID).Pluck("password", &hash).Error
	if err != nil {
		s.t.Fatal(err)
	}
	return hash
}

// enrolled gives the user a second factor and leaves the current code unspent.
func (s *loginServer) enrolled(userID int) (secret string, backupCodes []string) {
	s.t.Helper()
	store, err := twofactor.NewStore(s.db)
	if err != nil {
		s.t.Fatal(err)
	}
	token, err := store.Issue(userID, s.bcryptHash(userID), twofactor.PurposeSetup)
	if err != nil {
		s.t.Fatal(err)
	}
	find := func() twofactor.Challenge {
		ch, err := store.Find(token, twofactor.PurposeSetup)
		if err != nil {
			s.t.Fatal(err)
		}
		return ch
	}
	secret, _, err = store.Enroll(find(), "x")
	if err != nil {
		s.t.Fatal(err)
	}
	backupCodes, err = store.Enable(find(), totp(s.t, secret, -1))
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

func TestPasswordChangedBetweenTheStepsDoesNotGetIn(t *testing.T) {
	s := newLoginServer(t)
	secret, _ := s.enrolled(1)
	challenge := s.password("/login", "alice", password).Data.Challenge
	if err := s.db.Table("sys_user").Where("user_id = 1").Update("password", "another hash").Error; err != nil {
		t.Fatal(err)
	}
	if a := s.verify(challenge, totp(t, secret, 0)); a.Code != http.StatusGone || a.Token != "" {
		t.Errorf("answered %+v", a)
	}
}

// The replica still has the old password, the enabled account and no second
// factor for the whole of this.
func TestLoginDoesNotAskAReplica(t *testing.T) {
	s := newLoginServer(t)
	withStaleReplica(t, s.db)
	const changed = "changed password"
	hash, err := bcrypt.GenerateFromPassword([]byte(changed), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.Table("sys_user").Where("user_id in ?", []int{1, 2}).Update("password", string(hash)).Error; err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/login", "/old-login"} {
		if a := s.password(path, "alice", password); a.Code == 200 || a.Token != "" {
			t.Errorf("%s took the old password: %+v", path, a)
		}
		if a := s.password(path, "alice", changed); !s.admits(a.Token) {
			t.Errorf("%s refused the new password: %+v", path, a)
		}
	}

	// bob's role requires a second factor and bob has none yet.
	challenge := s.password("/login", "bob", changed).Data.Challenge
	secret := s.post("/login/enroll", map[string]string{"challenge": challenge}).Data.Secret
	if a := s.verify(challenge, totp(t, secret, -1)); len(a.BackupCodes) != 10 || !s.admits(a.Token) {
		t.Fatalf("enrolling answered %+v", a)
	}
	a := s.password("/login", "bob", changed)
	if a.Data.SetupRequired || a.Data.Challenge == "" {
		t.Fatalf("the next login answered %+v", a)
	}
	if a := s.verify(a.Data.Challenge, totp(t, secret, 0)); !s.admits(a.Token) {
		t.Errorf("the second step answered %+v", a)
	}

	// alice switches it on, and it counts from the next login.
	_, backup := s.enrolled(1)
	a = s.password("/login", "alice", changed)
	if a.Token != "" || a.Data.Challenge == "" {
		t.Fatalf("a login skipped the second step: %+v", a)
	}
	if err := s.db.Table("sys_user").Where("user_id = 1").Update("status", "1").Error; err != nil {
		t.Fatal(err)
	}
	if a := s.verify(a.Data.Challenge, backup[0]); a.Code != http.StatusGone || a.Token != "" {
		t.Errorf("a disabled account was answered %+v", a)
	}
}

func TestPasswordChangedWhileItIsCheckedGivesNoChallenge(t *testing.T) {
	s := newLoginServer(t)
	s.enrolled(1)
	// The role is read after the password was compared and before the challenge
	// is issued.
	var once sync.Once
	err := s.db.Callback().Query().After("gorm:query").Register("test:change-password", func(tx *gorm.DB) {
		if tx.Statement.Table != "sys_role" {
			return
		}
		once.Do(func() {
			db := tx.Session(&gorm.Session{NewDB: true})
			if err := db.Table("sys_user").Where("user_id = 1").Update("password", "another hash").Error; err != nil {
				t.Error(err)
			}
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	a := s.password("/login", "alice", password)
	if wrong := s.password("/login", "alice", "wrong"); a.Code == 200 || a.Data.Challenge != "" || a.Msg != wrong.Msg {
		t.Errorf("answered %+v, and a wrong password %+v", a, wrong)
	}
}

// Tenants number their users alike and share one cache. A challenge from one
// must mean nothing to another, whichever account it is for there.
func TestAChallengeIsGoodForItsOwnTenantOnly(t *testing.T) {
	s := newLoginServer(t)
	first := s.db
	s.enrolled(1)
	second := newLoginDB(t)
	s.db = second
	secret, backup := s.enrolled(1)

	s.db = first
	alice := s.password("/login", "alice", password).Data.Challenge
	bob := s.password("/login", "bob", password).Data.Challenge
	if alice == "" || bob == "" {
		t.Fatal("no challenge was issued")
	}
	s.db = second
	for _, code := range []string{totp(t, secret, 0), backup[0]} {
		if a := s.verify(alice, code); a.Code != http.StatusGone || a.Token != "" {
			t.Errorf("the other tenant answered %+v", a)
		}
	}
	if a := s.post("/login/enroll", map[string]string{"challenge": bob}); a.Code != http.StatusGone || a.Data.Secret != "" {
		t.Errorf("the other tenant enrolled with it: %+v", a)
	}
	// Nor was anything spent there.
	challenge := s.password("/login", "alice", password).Data.Challenge
	if a := s.verify(challenge, backup[0]); a.Code != 200 {
		t.Errorf("a login at the other tenant was answered %+v", a)
	}
}

// Every code below is right, so it is the challenge that has to be spent once.
func TestParallelRequestsGetOneToken(t *testing.T) {
	s := newLoginServer(t)
	secret, backup := s.enrolled(1)
	challenge := s.password("/login", "alice", password).Data.Challenge
	codes := append([]string{totp(t, secret, 0)}, backup[:4]...)
	answers := make([]answer, len(codes))
	var wg sync.WaitGroup
	for i, code := range codes {
		wg.Go(func() { answers[i] = s.verify(challenge, code) })
	}
	wg.Wait()
	tokens := 0
	for _, a := range answers {
		if a.Token != "" {
			tokens++
		} else if a.Code != http.StatusGone {
			t.Errorf("answered %+v", a)
		}
	}
	if tokens != 1 {
		t.Errorf("%d tokens for one challenge", tokens)
	}
}

// The two steps may be served by different instances, and the default cache is
// private to each.
func TestTheStepsNeedNoSharedCache(t *testing.T) {
	s := newLoginServer(t)
	challenge := s.password("/login", "bob", password).Data.Challenge
	sdk.Runtime.SetCacheAdapter(cache.NewMemory())
	setup := s.post("/login/enroll", map[string]string{"challenge": challenge})
	sdk.Runtime.SetCacheAdapter(cache.NewMemory())
	if a := s.verify(challenge, totp(t, setup.Data.Secret, 0)); a.Code != 200 || !s.admits(a.Token) {
		t.Errorf("answered %+v", a)
	}
}

// Somebody else who knows the password starts an enrolment of their own. Their
// secret must not be the one that ends up on the account.
func TestEnrollingBelongsToTheLoginThatStartedIt(t *testing.T) {
	s := newLoginServer(t)
	enroll := func() (challenge, secret string) {
		challenge = s.password("/login", "bob", password).Data.Challenge
		return challenge, s.post("/login/enroll", map[string]string{"challenge": challenge}).Data.Secret
	}
	bob, secret := enroll()
	other, otherSecret := enroll()
	if secret == "" || secret == otherSecret {
		t.Fatalf("secrets are %q and %q", secret, otherSecret)
	}
	if again := s.post("/login/enroll", map[string]string{"challenge": bob}); again.Data.Secret != secret {
		t.Error("reloading the page changed the secret")
	}
	if a := s.verify(bob, totp(t, otherSecret, 0)); a.Token != "" {
		t.Errorf("the other login's secret was accepted: %+v", a)
	}
	if a := s.verify(bob, totp(t, secret, 0)); a.Code != 200 || a.Token == "" {
		t.Errorf("answered %+v", a)
	}
	if a := s.verify(other, totp(t, otherSecret, 0)); a.Code != http.StatusGone || a.Token != "" {
		t.Errorf("the slower login was answered %+v", a)
	}
}

// The requirement is looked at when somebody logs in. A token is not looked up
// anywhere, so one that is out already runs until it expires.
func TestRequirementTakesEffectAtTheNextLogin(t *testing.T) {
	s := newLoginServer(t)
	token := s.password("/login", "alice", password).Token
	if err := s.db.Table("sys_role").Where("role_id = 1").Update("two_factor_required", true).Error; err != nil {
		t.Fatal(err)
	}
	if !s.admits(token) {
		t.Error("the open session ended")
	}
	if a := s.password("/login", "alice", password); a.Token != "" || !a.Data.SetupRequired {
		t.Errorf("the next login was answered %+v", a)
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
