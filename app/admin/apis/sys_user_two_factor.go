package apis

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"github.com/go-admin-team/go-admin-core/v2/jwtauth/user"
	"github.com/go-admin-team/go-admin-core/v2/sdk/api"

	"go-admin/app/admin/service"
	"go-admin/app/admin/service/dto"
	"go-admin/common/actions"
	"go-admin/common/middleware/handler"
)

type SysUserTwoFactor struct {
	api.Api
}

// GetStatus
// @Summary 获取当前用户的两步验证状态
// @Tags 个人中心
// @Success 200 {object} response.Response{data=dto.TwoFactorStatusResp} "{"code": 200, "data": {...}}"
// @Router /api/v1/user/two-factor [get]
// @Security Bearer
func (e SysUserTwoFactor) GetStatus(c *gin.Context) {
	s := service.SysUserTwoFactor{}
	if err := e.MakeContext(c).MakeOrm().MakeService(&s.Service).Errors; err != nil {
		e.Logger.Error(err)
		e.Error(500, err, err.Error())
		return
	}
	resp := dto.TwoFactorStatusResp{}
	if err := s.GetStatus(user.GetUserId(c), &resp); err != nil {
		e.Error(500, err, err.Error())
		return
	}
	e.OK(resp, "查询成功")
}

// Setup
// @Summary 开始绑定验证器
// @Description 校验登录密码后返回密钥。此时尚未启用，需再用 /user/two-factor/enable 提交一个验证码
// @Tags 个人中心
// @Accept  application/json
// @Product application/json
// @Param data body dto.TwoFactorSetupReq true "body"
// @Success 200 {object} response.Response{data=dto.TwoFactorSetupResp} "{"code": 200, "data": {...}}"
// @Router /api/v1/user/two-factor/setup [post]
// @Security Bearer
func (e SysUserTwoFactor) Setup(c *gin.Context) {
	s := service.SysUserTwoFactor{}
	req := dto.TwoFactorSetupReq{}
	if err := e.MakeContext(c).MakeOrm().Bind(&req, binding.JSON).MakeService(&s.Service).Errors; err != nil {
		e.Logger.Error(err)
		e.Error(http.StatusBadRequest, err, "参数错误")
		return
	}
	resp := dto.TwoFactorSetupResp{}
	if err := s.Setup(user.GetUserId(c), &req, &resp); err != nil {
		e.Error(http.StatusBadRequest, err, err.Error())
		return
	}
	e.OK(resp, "")
}

// Enable
// @Summary 启用两步验证
// @Description 提交 setup 返回的 challenge 和一个验证码。返回的备用码只显示这一次；410 表示绑定已失效，需重新开始
// @Tags 个人中心
// @Accept  application/json
// @Product application/json
// @Param data body dto.TwoFactorEnableReq true "body"
// @Success 200 {object} response.Response{data=dto.TwoFactorEnableResp} "{"code": 200, "data": {...}}"
// @Router /api/v1/user/two-factor/enable [post]
// @Security Bearer
func (e SysUserTwoFactor) Enable(c *gin.Context) {
	s := service.SysUserTwoFactor{}
	req := dto.TwoFactorEnableReq{}
	if err := e.MakeContext(c).MakeOrm().Bind(&req, binding.JSON).MakeService(&s.Service).Errors; err != nil {
		e.Logger.Error(err)
		e.Error(http.StatusBadRequest, err, "参数错误")
		return
	}
	resp := dto.TwoFactorEnableResp{}
	if err := s.Enable(user.GetUserId(c), &req, &resp); err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, service.ErrTwoFactorSetupExpired) {
			code = http.StatusGone
		}
		e.Error(code, err, err.Error())
		return
	}
	handler.LoginLogToDB(c, "2", "启用两步验证", user.GetUserName(c))
	e.OK(resp, "两步验证已启用")
}

// Disable
// @Summary 停用两步验证
// @Description 需要验证器上的验证码或一个备用码
// @Tags 个人中心
// @Accept  application/json
// @Product application/json
// @Param data body dto.TwoFactorCodeReq true "body"
// @Success 200 {object} response.Response "{"code": 200, "data": [...]}"
// @Router /api/v1/user/two-factor/disable [post]
// @Security Bearer
func (e SysUserTwoFactor) Disable(c *gin.Context) {
	s := service.SysUserTwoFactor{}
	req := dto.TwoFactorCodeReq{}
	if err := e.MakeContext(c).MakeOrm().Bind(&req, binding.JSON).MakeService(&s.Service).Errors; err != nil {
		e.Logger.Error(err)
		e.Error(http.StatusBadRequest, err, "参数错误")
		return
	}
	if err := s.Disable(user.GetUserId(c), &req); err != nil {
		handler.LoginLogToDB(c, "1", "停用两步验证失败", user.GetUserName(c))
		e.Error(http.StatusBadRequest, err, err.Error())
		return
	}
	handler.LoginLogToDB(c, "2", "停用两步验证", user.GetUserName(c))
	e.OK(nil, "两步验证已停用")
}

// Reset
// @Summary 解除用户的两步验证
// @Description 用于用户丢失验证器且没有备用码时
// @Tags 用户
// @Accept  application/json
// @Product application/json
// @Param data body dto.ResetSysUserTwoFactorReq true "body"
// @Success 200 {object} response.Response "{"code": 200, "data": [...]}"
// @Router /api/v1/user/two-factor/reset [put]
// @Security Bearer
func (e SysUserTwoFactor) Reset(c *gin.Context) {
	s := service.SysUserTwoFactor{}
	req := dto.ResetSysUserTwoFactorReq{}
	if err := e.MakeContext(c).MakeOrm().Bind(&req, binding.JSON).MakeService(&s.Service).Errors; err != nil {
		e.Logger.Error(err)
		e.Error(http.StatusBadRequest, err, "参数错误")
		return
	}
	// One's own goes through Disable, which asks for a code. Otherwise an
	// administrator's open session would be enough to remove the second factor
	// from the administrator's own account.
	if req.UserId == user.GetUserId(c) {
		err := errors.New("请在个人中心停用自己的两步验证")
		e.Error(http.StatusBadRequest, err, err.Error())
		return
	}
	//数据权限检查
	p := actions.GetPermissionFromContext(c)
	username, err := s.Reset(&req, p)
	if err != nil {
		e.Error(http.StatusBadRequest, err, err.Error())
		return
	}
	handler.LoginLogToDB(c, "2", "两步验证被管理员 "+user.GetUserName(c)+" 解除", username)
	e.OK(req.UserId, "已解除两步验证")
}
