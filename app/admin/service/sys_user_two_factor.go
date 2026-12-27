package service

import (
	"errors"
	"time"

	"github.com/go-admin-team/go-admin-core/v2/sdk/pkg"
	"github.com/go-admin-team/go-admin-core/v2/sdk/service"
	"gorm.io/gorm"

	"go-admin/app/admin/models"
	"go-admin/app/admin/service/dto"
	"go-admin/common/actions"
	"go-admin/common/twofactor"
)

// SysUserTwoFactor 用户的两步验证设置。验证码的校验与存储见 common/twofactor
type SysUserTwoFactor struct {
	service.Service
}

// ErrTwoFactorSetupExpired is an enrolment that has to be started again.
var ErrTwoFactorSetupExpired = errors.New("绑定已失效，请重新开始")

// twoFactorRefusals are the errors that are an answer to the user. Anything
// else is a fault of ours: logged here, and not repeated to the client.
var twoFactorRefusals = []error{
	twofactor.ErrCode, twofactor.ErrCodeUsed, twofactor.ErrLocked,
	twofactor.ErrNotEnabled, twofactor.ErrAlreadyEnabled,
}

func (e *SysUserTwoFactor) fail(err error) error {
	if errors.Is(err, twofactor.ErrChallenge) {
		return ErrTwoFactorSetupExpired
	}
	for _, refusal := range twoFactorRefusals {
		if errors.Is(err, refusal) {
			return err
		}
	}
	e.Log.Errorf("two-factor error: %s", err)
	return errors.New("操作失败，请联系管理员")
}

// GetStatus 获取两步验证状态
func (e *SysUserTwoFactor) GetStatus(userId int, resp *dto.TwoFactorStatusResp) error {
	store, err := twofactor.NewStore(e.Orm)
	if err != nil {
		return e.fail(err)
	}
	db := twofactor.Primary(e.Orm)
	var user models.SysUser
	if err = db.First(&user, userId).Error; err != nil {
		return e.fail(err)
	}
	var role models.SysRole
	if err = db.First(&role, user.RoleId).Error; err != nil {
		return e.fail(err)
	}
	resp.Enabled = user.TwoFactorEnabled
	resp.Required = role.TwoFactorRequired
	if resp.BackupCodesLeft, err = store.BackupCodesLeft(userId); err != nil {
		return e.fail(err)
	}
	return nil
}

// Setup 校验登录密码并生成密钥
//
// The password is asked for again because a session left open must not be
// enough to tie the account to somebody else's phone.
func (e *SysUserTwoFactor) Setup(userId int, c *dto.TwoFactorSetupReq, resp *dto.TwoFactorSetupResp) error {
	store, err := twofactor.NewStore(e.Orm)
	if err != nil {
		return e.fail(err)
	}
	var user models.SysUser
	if err = twofactor.Primary(e.Orm).First(&user, userId).Error; err != nil {
		return e.fail(err)
	}
	if ok, err := pkg.CompareHashAndPassword(user.Password, c.Password); err != nil || !ok {
		return errors.New("密码错误")
	}
	if user.TwoFactorEnabled {
		return e.fail(twofactor.ErrAlreadyEnabled)
	}
	if resp.Challenge, err = store.Issue(userId, user.Password, twofactor.PurposeSetup); err != nil {
		return e.fail(err)
	}
	ch, err := store.Find(resp.Challenge, twofactor.PurposeSetup)
	if err != nil {
		return e.fail(err)
	}
	if resp.Secret, resp.URI, err = store.Enroll(ch, user.Username); err != nil {
		return e.fail(err)
	}
	resp.ExpiresIn = int(twofactor.ChallengeTTL / time.Second)
	return nil
}

// Enable 确认验证码并启用
//
// It takes the challenge Setup answered with, so a session that did not start
// the enrolment cannot finish it, nor can one that started it long ago.
func (e *SysUserTwoFactor) Enable(userId int, c *dto.TwoFactorEnableReq, resp *dto.TwoFactorEnableResp) error {
	store, err := twofactor.NewStore(e.Orm)
	if err != nil {
		return e.fail(err)
	}
	ch, err := store.Find(c.Challenge, twofactor.PurposeSetup)
	if err != nil {
		return e.fail(err)
	}
	if ch.UserID != userId {
		return ErrTwoFactorSetupExpired
	}
	if resp.BackupCodes, err = store.Enable(ch, c.Code); err != nil {
		return e.fail(err)
	}
	return nil
}

// Disable 用户自己停用，需要一个有效的验证码或备用码
//
// A role that requires the second factor does not stop this. The next login
// asks for a new one, which is how a user moves to another phone.
func (e *SysUserTwoFactor) Disable(userId int, c *dto.TwoFactorCodeReq) error {
	store, err := twofactor.NewStore(e.Orm)
	if err != nil {
		return e.fail(err)
	}
	if _, err = store.Verify(userId, c.Code); err != nil {
		return e.fail(err)
	}
	if err = store.Disable(userId); err != nil {
		return e.fail(err)
	}
	return nil
}

// Reset 管理员解除用户的两步验证，返回该用户的用户名
func (e *SysUserTwoFactor) Reset(c *dto.ResetSysUserTwoFactorReq, p *actions.DataPermission) (string, error) {
	var user models.SysUser
	err := twofactor.Primary(e.Orm).Scopes(
		actions.Permission(user.TableName(), p),
	).First(&user, c.UserId).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", errors.New("无权更新该数据")
	}
	if err != nil {
		return "", e.fail(err)
	}
	store, err := twofactor.NewStore(e.Orm)
	if err != nil {
		return "", e.fail(err)
	}
	if err = store.Disable(user.UserId); err != nil {
		return "", e.fail(err)
	}
	return user.Username, nil
}
