package version

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/go-admin-team/go-admin-core/v2/sdk/config"
	"gorm.io/gorm"

	"go-admin/app/admin/models"
	"go-admin/common/twofactor"
)

const userMenuId = 3

// The part of the two tables this migration finds on an installation that
// predates it.
type userBeforeTwoFactor struct {
	UserId    int `gorm:"primaryKey;autoIncrement"`
	Username  string
	Password  string
	DeletedAt int64 `gorm:"not null;default:0"`
}

func (userBeforeTwoFactor) TableName() string { return "sys_user" }

type roleBeforeTwoFactor struct {
	RoleId   int `gorm:"primaryKey;autoIncrement"`
	RoleName string
}

func (roleBeforeTwoFactor) TableName() string { return "sys_role" }

func addUserMenu(t *testing.T, db *gorm.DB) {
	t.Helper()
	page := models.SysMenu{MenuId: userMenuId, MenuName: "SysUserManage", Paths: "/0/2/3", Permission: userMenuPermission, MenuType: "C"}
	if err := db.Create(&page).Error; err != nil {
		t.Fatal(err)
	}
}

func resetButtons(t *testing.T, db *gorm.DB) []models.SysMenu {
	t.Helper()
	var buttons []models.SysMenu
	if err := db.Where("permission = ?", resetTwoFactorPermission).Find(&buttons).Error; err != nil {
		t.Fatal(err)
	}
	return buttons
}

func TestResetTwoFactorButtonIsAddedOnceAndGrantedToNobody(t *testing.T) {
	db := openGenMenuDB(t)
	addUserMenu(t, db)
	addRole(t, db, 2, "userAdmin", userMenuId)

	for i := 0; i < 2; i++ {
		if err := addResetTwoFactorButton(db); err != nil {
			t.Fatalf("run %d: %v", i+1, err)
		}
	}

	buttons := resetButtons(t, db)
	if len(buttons) != 1 {
		t.Fatalf("%d buttons after two runs, want 1", len(buttons))
	}
	b := buttons[0]
	if want := "/0/2/3/" + strconv.Itoa(b.MenuId); b.ParentId != userMenuId || b.Paths != want || b.MenuType != "F" {
		t.Errorf("button is parent=%d paths=%q type=%q, want %d %q F", b.ParentId, b.Paths, b.MenuType, userMenuId, want)
	}
	if got := boundApis(t, db, b.MenuId); got != 1 {
		t.Errorf("button is bound to %d APIs, want 1", got)
	}
	if got := policies(t, db, "userAdmin"); len(got) != 0 {
		t.Errorf("a role that manages users was handed %v", got)
	}
}

func TestResetTwoFactorButtonNeedsTheUserPage(t *testing.T) {
	db := openGenMenuDB(t)
	if err := addResetTwoFactorButton(db); err != nil {
		t.Fatal(err)
	}
	if got := resetButtons(t, db); len(got) != 0 {
		t.Errorf("added %d buttons to a page that is not there", len(got))
	}
}

// Upgrading must not change how anybody logs in. The rows are written before
// the columns exist, as they are on an installation being upgraded.
func TestTwoFactorColumnsLeaveExistingRowsOff(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "test.db")+"?_pragma=busy_timeout(10000)"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if conn, err := db.DB(); err == nil {
			_ = conn.Close()
		}
	})
	upgradeOn(t, db)
}

func TestTwoFactorColumnsOnMySQL(t *testing.T)     { upgradeOn(t, mysqlDB(t)) }
func TestTwoFactorColumnsOnPostgres(t *testing.T)  { upgradeOn(t, postgresDB(t)) }
func TestTwoFactorColumnsOnSQLServer(t *testing.T) { upgradeOn(t, sqlserverDB(t)) }

func upgradeOn(t *testing.T, db *gorm.DB) {
	t.Helper()
	tables := []interface{}{new(twofactor.BackupCode), new(twofactor.Challenge), new(userBeforeTwoFactor), new(roleBeforeTwoFactor)}
	if err := db.Migrator().DropTable(tables...); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Migrator().DropTable(tables...) })
	if err := db.AutoMigrate(new(userBeforeTwoFactor), new(roleBeforeTwoFactor)); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&userBeforeTwoFactor{Username: "old"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&roleBeforeTwoFactor{RoleName: "old"}).Error; err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2; i++ {
		if err := addTwoFactorTables(db); err != nil {
			t.Fatalf("run %d: %v", i+1, err)
		}
	}

	var account twofactor.Account
	if err := db.Take(&account).Error; err != nil {
		t.Fatal(err)
	}
	if account.IsEnabled() || account.Secret != "" || account.LastStep != 0 || account.Fails != 0 || account.FailsUntil != 0 {
		t.Errorf("an existing user came out as %+v", account)
	}
	var required []bool
	if err := db.Raw("SELECT COALESCE(two_factor_required, ?) FROM sys_role", false).Scan(&required).Error; err != nil {
		t.Fatal(err)
	}
	if len(required) != 1 || required[0] {
		t.Errorf("an existing role came out as required=%v", required)
	}
	if !db.Migrator().HasTable(&twofactor.BackupCode{}) {
		t.Error("no backup code table")
	}
	if !db.Migrator().HasTable(&twofactor.Challenge{}) {
		t.Error("no challenge table")
	}
	logInOn(t, db, account.UserID)
}

// logInOn takes the upgraded user through enrolling and logging in. What keeps
// a challenge from being redeemed twice is a statement each database runs its
// own way, so it is worth asking all of them.
func logInOn(t *testing.T, db *gorm.DB, userID int) {
	t.Helper()
	previous := config.JwtConfig.Secret
	config.JwtConfig.Secret = "test"
	t.Cleanup(func() { config.JwtConfig.Secret = previous })
	store, err := twofactor.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	find := func(token string, purpose twofactor.Purpose) twofactor.Challenge {
		t.Helper()
		ch, err := store.Find(token, purpose)
		if err != nil {
			t.Fatal(err)
		}
		return ch
	}
	var hash string
	if err := db.Table("sys_user").Where("user_id = ?", userID).Pluck("password", &hash).Error; err != nil {
		t.Fatal(err)
	}
	token, err := store.Issue(userID, hash, twofactor.PurposeSetup)
	if err != nil {
		t.Fatal(err)
	}
	secret, _, err := store.Enroll(find(token, twofactor.PurposeSetup), "old")
	if err != nil {
		t.Fatal(err)
	}
	backupCodes, err := store.Enable(find(token, twofactor.PurposeSetup), authenticatorCode(t, secret))
	if err != nil {
		t.Fatal(err)
	}

	if token, err = store.Issue(userID, hash, twofactor.PurposeLogin); err != nil {
		t.Fatal(err)
	}
	ch := find(token, twofactor.PurposeLogin)
	errs := make([]error, 4)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { _, errs[i] = store.Redeem(ch, backupCodes[i]) })
	}
	wg.Wait()
	redeemed := 0
	for _, err := range errs {
		if err == nil {
			redeemed++
		} else if !errors.Is(err, twofactor.ErrChallenge) {
			t.Error(err)
		}
	}
	if redeemed != 1 {
		t.Errorf("one challenge was redeemed %d times", redeemed)
	}
	if left, err := store.BackupCodesLeft(userID); err != nil || left != int64(len(backupCodes)-1) {
		t.Errorf("%d backup codes left: %v", left, err)
	}
	changePasswordDuringLogins(t, db, store, userID, backupCodes[len(errs):])
}

// A new password against one login that is getting its challenge and one that is
// spending it. Whichever order the database puts them in, neither leaves a
// challenge behind, and none of them is turned away over a deadlock.
func changePasswordDuringLogins(t *testing.T, db *gorm.DB, store *twofactor.Store, userID int, codes []string) {
	t.Helper()
	account := func(tx *gorm.DB) *gorm.DB { return tx.Table("sys_user").Where("user_id = ?", userID) }
	for _, code := range codes {
		err := account(db).Updates(map[string]interface{}{"password": "before", "two_factor_fails": 0}).Error
		if err != nil {
			t.Fatal(err)
		}
		token, err := store.Issue(userID, "before", twofactor.PurposeLogin)
		if err != nil {
			t.Fatal(err)
		}
		ch, err := store.Find(token, twofactor.PurposeLogin)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var issue, redeem, change error
		wg.Go(func() { _, issue = store.Issue(userID, "before", twofactor.PurposeLogin) })
		wg.Go(func() { _, redeem = store.Redeem(ch, code) })
		wg.Go(func() {
			change = db.Transaction(func(tx *gorm.DB) error {
				if err := account(tx).Update("password", "after").Error; err != nil {
					return err
				}
				return twofactor.EndChallenges(tx, userID)
			})
		})
		wg.Wait()
		if change != nil {
			t.Errorf("the change: %v", change)
		}
		for name, err := range map[string]error{"issue": issue, "redeem": redeem} {
			if err != nil && !errors.Is(err, twofactor.ErrChallenge) {
				t.Errorf("%s: %v", name, err)
			}
		}
		var left int64
		if err := db.Model(&twofactor.Challenge{}).Where("user_id = ?", userID).Count(&left).Error; err != nil || left != 0 {
			t.Errorf("%d challenges outlived the password, %v", left, err)
		}
	}
}

// authenticatorCode stands in for the user's phone.
func authenticatorCode(t *testing.T, secret string) string {
	t.Helper()
	key, err := base32.StdEncoding.DecodeString(secret)
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha1.New, key)
	_ = binary.Write(mac, binary.BigEndian, time.Now().Unix()/30)
	sum := mac.Sum(nil)
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[sum[19]&15:])&0x7fffffff)%1_000_000)
}
