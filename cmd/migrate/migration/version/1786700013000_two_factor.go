package version

import (
	"errors"
	"fmt"
	"runtime"

	"gorm.io/gorm"

	"go-admin/app/admin/models"
	"go-admin/cmd/migrate/migration"
	common "go-admin/common/models"
	"go-admin/common/twofactor"
)

// Two-factor login: columns on sys_user for the user's second factor, one on
// sys_role for requiring it, the tables of backup codes and of logins waiting
// for their second step, and the button with which an administrator clears
// another user's second factor.
//
// Nothing here turns it on for anybody. Every existing user is left without a
// second factor and every existing role without the requirement, so logging in
// is unchanged until somebody asks for it.
//
// The button is granted to no role. It takes a protection off somebody else's
// account, which no role holds today, so handing it out is left to whoever
// runs the installation. The admin role is let through without a policy.
//
// Ordered after 1786700003000, so the runtime models are used.
func init() {
	_, fileName, _, _ := runtime.Caller(0)
	migration.Migrate.SetVersion(migration.GetFilename(fileName), _1786700013000TwoFactor)
}

const (
	userMenuPermission           = "admin:sysUser:list"
	resetTwoFactorPermission     = "admin:sysUser:resetTwoFactor"
	resetTwoFactorPath           = "/api/v1/user/two-factor/reset"
	resetTwoFactorAction         = "PUT"
	resetTwoFactorTitle          = "解除两步验证"
	resetTwoFactorSort       int = 50
)

func _1786700013000TwoFactor(db *gorm.DB, version string) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := addTwoFactorTables(tx); err != nil {
			return err
		}
		if err := addResetTwoFactorButton(tx); err != nil {
			return err
		}
		return tx.Create(&common.Migration{Version: version}).Error
	})
}

func addTwoFactorTables(tx *gorm.DB) error {
	// Column by column rather than AutoMigrate: Account describes only its own
	// part of sys_user.
	m := tx.Migrator()
	for _, field := range []string{"Enabled", "Secret", "LastStep", "Fails", "FailsUntil"} {
		if !m.HasColumn(&twofactor.Account{}, field) {
			if err := m.AddColumn(&twofactor.Account{}, field); err != nil {
				return err
			}
		}
	}
	if !m.HasColumn(&models.SysRole{}, "TwoFactorRequired") {
		if err := m.AddColumn(&models.SysRole{}, "TwoFactorRequired"); err != nil {
			return err
		}
	}
	return m.AutoMigrate(&twofactor.BackupCode{}, &twofactor.Challenge{})
}

// addResetTwoFactorButton adds the button beside the other buttons of the user
// management page. A deployment that has removed that page gets none.
func addResetTwoFactorButton(tx *gorm.DB) error {
	var page models.SysMenu
	err := tx.Where("permission = ? AND menu_type = ?", userMenuPermission, "C").First(&page).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}

	var api models.SysApi
	err = tx.Where("path = ? AND action = ?", resetTwoFactorPath, resetTwoFactorAction).First(&api).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		api = models.SysApi{Title: resetTwoFactorTitle, Path: resetTwoFactorPath, Action: resetTwoFactorAction, Type: "BUS"}
		err = tx.Create(&api).Error
	}
	if err != nil {
		return err
	}

	var button models.SysMenu
	err = tx.Where("permission = ?", resetTwoFactorPermission).First(&button).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		button = models.SysMenu{
			Title: resetTwoFactorTitle, Icon: "app-group-fill", MenuType: "F",
			Action: resetTwoFactorAction, Permission: resetTwoFactorPermission,
			ParentId: page.MenuId, Sort: resetTwoFactorSort, Visible: "0", IsFrame: "1",
		}
		if err = tx.Create(&button).Error; err != nil {
			return err
		}
		err = tx.Model(&button).Update("paths", fmt.Sprintf("%s/%d", page.Paths, button.MenuId)).Error
	}
	if err != nil {
		return err
	}
	return tx.Model(&button).Association("SysApi").Append(&api)
}
