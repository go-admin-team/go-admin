package handler

import (
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	jwt "github.com/go-admin-team/go-admin-core/v2/jwtauth"
	"github.com/go-admin-team/go-admin-core/v2/response"
	"github.com/go-admin-team/go-admin-core/v2/sdk/api"
	"github.com/go-admin-team/go-admin-core/v2/sdk/pkg"
	"gorm.io/gorm"

	"go-admin/common/twofactor"
)

const (
	outcomeKey     = "go-admin/login/outcome"
	backupCodesKey = "go-admin/login/backup-codes"
)

// outcome is what the steps in front of jwtauth's LoginHandler came to.
// Authenticator hands it on, so that jwtauth stays the one place a token is
// made and the one place a wrong password is answered.
type outcome struct {
	id  identity
	err error
}

func finishLogin(c *gin.Context, mw *jwt.GinJWTMiddleware, id identity, err error) {
	c.Set(outcomeKey, outcome{id: id, err: err})
	mw.LoginHandler(c)
}

func (i identity) needsSecondStep() bool {
	return i.user.TwoFactorEnabled || i.role.TwoFactorRequired
}

// LoginChallenge is the answer to a right password on an account that has a
// second step.
type LoginChallenge struct {
	// Challenge goes back with the code to /api/v1/login/verify.
	Challenge string `json:"challenge"`
	// Methods are the kinds of code accepted.
	Methods []twofactor.Method `json:"methods"`
	// SetupRequired means the role demands a second factor and the account has
	// none yet: /api/v1/login/enroll comes first.
	SetupRequired bool `json:"setupRequired"`
	// ExpiresIn is how long the challenge lasts, in seconds.
	ExpiresIn int `json:"expiresIn"`
}

// LoginHandler checks the password. An account without a second factor gets its
// token at once, exactly as before; any other gets a challenge.
//
// Unlike the captcha, the second step does not depend on application.mode.
func LoginHandler(mw *jwt.GinJWTMiddleware) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := firstStep(c)
		if err != nil {
			finishLogin(c, mw, id, err)
			return
		}
		if !id.needsSecondStep() {
			LoginLogToDB(c, "2", "登录成功", id.user.Username)
			finishLogin(c, mw, id, nil)
			return
		}

		challenge, err := issueChallenge(c, id.user)
		if errors.Is(err, twofactor.ErrChallenge) {
			LoginLogToDB(c, "1", "登录失败，密码已变更", id.user.Username)
			finishLogin(c, mw, identity{}, jwt.ErrFailedAuthentication)
			return
		}
		if err != nil {
			api.GetRequestLogger(c).Errorf("issue two-factor challenge: %s", err)
			LoginLogToDB(c, "1", "密码验证通过，两步验证发起失败", id.user.Username)
			response.Error(c, http.StatusInternalServerError, nil, "登录失败，请稍后再试")
			return
		}
		LoginLogToDB(c, "2", "密码验证通过，待两步验证", id.user.Username)
		response.OK(c, LoginChallenge{
			Challenge:     challenge,
			Methods:       twofactor.Methods,
			SetupRequired: !id.user.TwoFactorEnabled,
			ExpiresIn:     int(twofactor.ChallengeTTL / time.Second),
		}, "请完成两步验证")
	}
}

func issueChallenge(c *gin.Context, user SysUser) (string, error) {
	db, err := pkg.GetOrm(c)
	if err != nil {
		return "", err
	}
	store, err := twofactor.NewStore(db)
	if err != nil {
		return "", err
	}
	return store.Issue(user.UserId, user.Password, twofactor.PurposeLogin)
}

// LoginEnrollReq 登录过程中绑定验证器
type LoginEnrollReq struct {
	Challenge string `json:"challenge" binding:"required"`
}

// LoginEnroll 登录过程中绑定验证器
// @Summary 登录过程中绑定验证器
// @Description 角色要求两步验证而账号尚未启用时，凭登录返回的 challenge 获取密钥，随后用 /api/v1/login/verify 提交验证码
// @Tags 登陆
// @Accept  application/json
// @Product application/json
// @Param data body LoginEnrollReq true "challenge"
// @Success 200 {object} response.Response "{"code": 200, "data": {"secret": "...", "uri": "otpauth://..."}}"
// @Router /api/v1/login/enroll [post]
func LoginEnroll(c *gin.Context) {
	var req LoginEnrollReq
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, http.StatusBadRequest, nil, "参数错误")
		return
	}
	s, ok := openSecondStep(c, req.Challenge)
	if !ok {
		return
	}
	secret, uri, err := s.store.Enroll(s.challenge, s.id.user.Username)
	if err != nil {
		s.refuse(c, err)
		return
	}
	response.OK(c, gin.H{"secret": secret, "uri": uri}, "")
}

// LoginVerifyReq 登录第二步
type LoginVerifyReq struct {
	Challenge string `json:"challenge" binding:"required"`
	// Code 验证器上的 6 位数字，或一个备用码
	Code string `json:"code" binding:"required"`
}

// LoginVerify 登录第二步
// @Summary 登录第二步
// @Description 用 challenge 和验证码换取 token。返回内容与 /api/v1/login 相同；若本次同时完成了绑定，另含只显示一次的 backupCodes
// @Tags 登陆
// @Accept  application/json
// @Product application/json
// @Param data body LoginVerifyReq true "challenge 和验证码"
// @Success 200 {string} string "{"code": 200, "expire": "2019-08-07T12:45:48+08:00", "token": "..." }"
// @Router /api/v1/login/verify [post]
func LoginVerify(mw *jwt.GinJWTMiddleware) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req LoginVerifyReq
		if err := c.ShouldBindJSON(&req); err != nil {
			response.Error(c, http.StatusBadRequest, nil, "参数错误")
			return
		}
		s, ok := openSecondStep(c, req.Challenge)
		if !ok {
			return
		}

		msg := "登录成功"
		if s.id.user.TwoFactorEnabled {
			method, err := s.store.Redeem(s.challenge, req.Code)
			if err != nil {
				s.refuse(c, err)
				return
			}
			if method == twofactor.MethodBackup {
				msg = "登录成功，使用备用码"
			}
		} else {
			codes, err := s.store.Enable(s.challenge, req.Code)
			if err != nil {
				s.refuse(c, err)
				return
			}
			c.Set(backupCodesKey, codes)
			msg = "登录成功，并启用两步验证"
		}

		LoginLogToDB(c, "2", msg, s.id.user.Username)
		finishLogin(c, mw, s.id, nil)
	}
}

// LoginResponse is jwtauth's own login answer, plus the backup codes when this
// login is the one that created them.
func LoginResponse(c *gin.Context, _ int, token string, expire time.Time) {
	body := gin.H{
		"code":             http.StatusOK,
		"success":          true,
		"token":            token,
		"currentAuthority": token,
		"expire":           expire.Format(time.RFC3339),
	}
	if codes, ok := c.Get(backupCodesKey); ok {
		body["backupCodes"] = codes
	}
	c.JSON(http.StatusOK, body)
}

// secondStep is a challenge that checked out, with the account behind it as it
// is now rather than as it was when the password was entered.
type secondStep struct {
	id        identity
	store     *twofactor.Store
	challenge twofactor.Challenge
}

// openSecondStep answers the request itself when it returns false.
func openSecondStep(c *gin.Context, challenge string) (s secondStep, ok bool) {
	log := api.GetRequestLogger(c)
	db, err := pkg.GetOrm(c)
	if err != nil {
		log.Errorf("get db error, %s", err)
		response.Error(c, http.StatusInternalServerError, nil, "数据库连接获取失败")
		return s, false
	}
	// The database is the one this host's tenant uses, and the challenge is in
	// it: another tenant's is not found here.
	s.store, err = twofactor.NewStore(db)
	if err != nil {
		s.refuse(c, err)
		return s, false
	}
	s.challenge, err = s.store.Find(challenge, twofactor.PurposeLogin)
	if errors.Is(err, twofactor.ErrChallenge) {
		response.Error(c, http.StatusGone, err, "")
		return s, false
	}
	if err != nil {
		s.refuse(c, err)
		return s, false
	}
	// Disabled or deleted since the password was entered: say no more than an
	// expired challenge would.
	s.id, err = identityByID(twofactor.Primary(db), s.challenge.UserID)
	if err != nil {
		LoginLogToDB(c, "1", "两步验证失败，账号不可用", s.id.user.Username)
		response.Error(c, http.StatusGone, twofactor.ErrChallenge, "")
		return s, false
	}
	return s, true
}

func identityByID(tx *gorm.DB, userID int) (id identity, err error) {
	err = tx.Table("sys_user").Where("user_id = ? and status = '2'", userID).First(&id.user).Error
	if err != nil {
		return id, err
	}
	id.role, err = getRole(tx, id.user.RoleId)
	return id, err
}

// refuse logs which way the second step failed and answers the request. What
// was entered is in neither.
func (s secondStep) refuse(c *gin.Context, err error) {
	var reason string
	code, msg := http.StatusBadRequest, err.Error()
	switch {
	case errors.Is(err, twofactor.ErrCode):
		reason = "两步验证失败，验证码错误"
	case errors.Is(err, twofactor.ErrCodeUsed):
		reason = "两步验证失败，验证码已使用过"
	case errors.Is(err, twofactor.ErrLocked):
		reason = "两步验证失败，错误次数过多已锁定"
	case errors.Is(err, twofactor.ErrChallenge):
		// It was good when this request began: another one used it first, or
		// the password changed in between.
		reason = "两步验证失败，登录凭据已失效"
		code = http.StatusGone
	case errors.Is(err, twofactor.ErrNotEnabled), errors.Is(err, twofactor.ErrAlreadyEnabled):
		// The account changed under the login: an administrator switched the
		// second factor off, or another session switched it on.
		reason = "两步验证失败，账号状态已变化"
		code, msg = http.StatusGone, twofactor.ErrChallenge.Error()
	default:
		reason = "两步验证失败，系统错误"
		code, msg = http.StatusInternalServerError, "两步验证失败，请联系管理员"
		api.GetRequestLogger(c).Errorf("two-factor login: %s", err)
	}
	LoginLogToDB(c, "1", reason, s.id.user.Username)
	response.Error(c, code, nil, msg)
}
