package version

import (
	"strconv"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"go-admin/app/admin/models"
	"go-admin/common/twofactor"
)

const userMenuId = 3

// The part of the two tables this migration finds on an installation that
// predates it.
type userBeforeTwoFactor struct {
	UserId   int `gorm:"primaryKey;autoIncrement"`
	Username string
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
	db, err := gorm.Open(sqlite.Open("file::memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	upgradeOn(t, db)
}

func TestTwoFactorColumnsOnMySQL(t *testing.T)     { upgradeOn(t, mysqlDB(t)) }
func TestTwoFactorColumnsOnPostgres(t *testing.T)  { upgradeOn(t, postgresDB(t)) }
func TestTwoFactorColumnsOnSQLServer(t *testing.T) { upgradeOn(t, sqlserverDB(t)) }

func upgradeOn(t *testing.T, db *gorm.DB) {
	t.Helper()
	tables := []interface{}{new(twofactor.BackupCode), new(userBeforeTwoFactor), new(roleBeforeTwoFactor)}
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
}
