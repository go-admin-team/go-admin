package dto

import common "go-admin/common/models"

// TwoFactorStatusResp 当前用户的两步验证状态
type TwoFactorStatusResp struct {
	Enabled bool `json:"enabled"`
	// Required 当前角色要求两步验证
	Required bool `json:"required"`
	// BackupCodesLeft 未使用的备用码数量
	BackupCodesLeft int64 `json:"backupCodesLeft"`
}

// TwoFactorSetupReq 开始绑定，需要再次输入登录密码
type TwoFactorSetupReq struct {
	Password string `json:"password" binding:"required"`
}

// TwoFactorSetupResp 密钥只在这里返回一次
type TwoFactorSetupResp struct {
	Secret string `json:"secret"`
	// URI 是二维码的内容
	URI string `json:"uri"`
	// Challenge 需与验证码一起提交给 /user/two-factor/enable，只有发起绑定的一方才能完成绑定
	Challenge string `json:"challenge"`
	// ExpiresIn 是 Challenge 的有效期（秒）
	ExpiresIn int `json:"expiresIn"`
}

// TwoFactorEnableReq 用验证器上的 6 位数字确认绑定
type TwoFactorEnableReq struct {
	Challenge string `json:"challenge" binding:"required"`
	Code      string `json:"code" binding:"required"`
}

// TwoFactorCodeReq 验证器上的 6 位数字或备用码
type TwoFactorCodeReq struct {
	Code string `json:"code" binding:"required"`
}

// TwoFactorEnableResp 备用码只在这里返回一次
type TwoFactorEnableResp struct {
	BackupCodes []string `json:"backupCodes"`
}

// ResetSysUserTwoFactorReq 管理员解除用户的两步验证
type ResetSysUserTwoFactorReq struct {
	UserId int `json:"userId" comment:"用户ID" binding:"required"`
	common.ControlBy
}
