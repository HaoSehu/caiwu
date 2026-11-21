package sms

// 本文件是**第四批：租户签名 / 模板 CRUD** 的两条守卫规则。
//
// # 覆盖端点（api/openapi.yaml，本批 7 条）
//
//	POST   /client/sms/signatures            clientCreateSmsSignature
//	PATCH  /client/sms/signatures/{id}       clientUpdateSmsSignature
//	DELETE /client/sms/signatures/{id}       clientDeleteSmsSignature
//	POST   /client/sms/signatures/{id}/offline  clientOfflineSmsSignature
//	POST   /client/sms/templates             clientCreateSmsTemplate
//	PATCH  /client/sms/templates/{id}        clientUpdateSmsTemplate
//	DELETE /client/sms/templates/{id}        clientDeleteSmsTemplate
//
// 这 7 条的 handler、状态机与写语句都已存在：
//
//	写语句  db/queries/sms/sms_write.sql（已生成 db/gen/sms_write.sql.go）
//	用例层  internal/sms/write.go（CreateSignature…DeleteTemplate）
//	传输层  internal/sms/write_http.go + admin_write.go（offline 的 client 版）
//	适配器  cmd/adapter/sms_write.go
//
// **本文件补的不是「还能调通」，而是两条会让上面那套跑出安全问题的缺口**：
//
// 1. `sms_templates.signature_id` 没有外键，也没有归属约束。原实现
//    `CreateTemplate` / `UpdateTemplate` 把 `signature_id` 直接落库，
//    不校验它属于谁——于是 A 租户可以绑定 B 租户的签名，然后用 B 的
//    企业签名发信。这是**跨租户冒用**，不是「体验瑕疵」。
// 2. `DeleteSignature` 直接物理删除。`sms_templates.signature_id` 是普通
//    索引列（000042），删掉签名后模板仍指向一个不存在的 ID：模板列表照常
//    显示、发送时才失败，且失败点离根因很远。删除前必须先数引用。
//
// # 为什么做成独立接口而不是直接加在两个写仓储上
//
// `SignatureWriteRepository` / `TemplateWriteRepository` 由
// `cmd/adapter/sms_write.go` 的 `SmsWriteRepo` 实现，那份文件属于前批
// 交付物。往接口上加方法会强制它同步长出实现——两批改动耦合在一起，
// 回滚任何一批都要动另一批。
//
// 所以守卫单独成契约，由 `cmd/adapter/sms_client_write.go` 的
// `SmsClientWriteRepo` 实现，并以 `WriteDeps.Guards` 注入。
//
// # nil 守卫是**调用期** fail-closed，不是静默放行
//
// 装配层漏注入 `Guards` 时，7 条端点里的其余 5 条（创建签名、改签名、
// 下线、改模板内容、删模板）照常可用；只有**依赖守卫的两条**
// （删签名、绑定签名的模板写）返回 500「装配缺失」。
//
// 为什么不是构造期拒绝：`WriteDeps` 是前批已发布的构造入口，把它变成
// 「多一个必填项」会让未同步更新的装配（包括测试里的 20 多处 fixture）
// 全部构造失败。而构造期放行的代价只是「少两条守卫」，调用期拒绝则保证
// **任何一次真实请求都不会在缺守卫的情况下被放行**——安全属性没有打折。
//
// 反过来，如果这里写成「guards == nil 就跳过校验」，漏装配的部署会
// 静默接受跨租户签名，且没有任何信号。这是必须避免的那种「静默降级」。

import (
	"context"
	"errors"
	"strconv"

	"caiwu/reconstruction/internal/platform/errs"
)

// 模板绑定签名时的守卫错误。
//
// 映射 **422**：
//   - 契约 `clientCreateSmsTemplate` / `clientUpdateSmsTemplate` 只声明
//     201/200 + 422（create 另有 429）。用 404 会与「模板不存在」混淆，
//     用 403 会泄露「这个签名存在但不是你的」。
//   - 422 的字段级错误指向 `signature_id`，客户端能直接定位到那个字段。
//
// 注意：`ErrSignatureBindNotFound` **不区分**「不存在」与「属于他人」。
// 区分它们等于提供签名 ID 的存在性预言机。
var ErrSignatureBindNotFound = errors.New("sms: 签名不存在或不属于当前租户")

// SignatureBindRecord 是「模板可绑定的签名」的最小投影。
//
// 只有 4 列：绑定判定需要 `user_id` / `is_platform` 复核归属，
// 需要 `status` 拒绝终态。其余列（remark / provider_* / source_proof）
// 与判定无关——不读即不进日志、不进错误详情。
type SignatureBindRecord struct {
	ID         uint64
	UserID     uint64
	IsPlatform bool
	Status     SignatureStatus
}

// ClientWriteGuards 是第四批 CRUD 端点的守卫契约。
//
// 实现方必须保证：
//   - `GetBindableSignature` 的 WHERE 已按「本租户 或 平台预留」收敛，
//     无行时返回 `ErrSignatureBindNotFound` 语义的错误（不是 (nil, nil)）；
//   - `CountTemplatesBySignature` **不加租户过滤**：引用计数错报小值会让
//     删除放过一个仍被引用的签名（见 db/queries/sms/client_write.sql）。
type ClientWriteGuards interface {
	// GetBindableSignature 读取可用于模板绑定的签名。
	//
	// 只返回「当前租户自己的」或「平台预留的」；其余一律按不存在处理。
	GetBindableSignature(ctx context.Context, userID, signatureID uint64) (*SignatureBindRecord, error)
	// CountTemplatesBySignature 统计引用该签名的模板数（跨租户）。
	CountTemplatesBySignature(ctx context.Context, signatureID uint64) (int64, error)
}


// requireGuards 拒绝未装配守卫的服务。
//
// 见文件头「nil 守卫是调用期 fail-closed」：这里返回 500 而不是放行。
func (s *WriteService) requireGuards() error {
	if s == nil || s.guards == nil {
		return errs.New(errs.CodePLTInternal,
			"sms: 写服务的签名/模板守卫未装配（WriteDeps.Guards 缺失），拒绝执行以避免跳过归属校验")
	}
	return nil
}

// assertSignatureBindable 校验签名可被当前租户的模板绑定。
//
// # 为什么「下线」要拒绝
//
// `offline` 是终态（见 write_model.go 的迁移表）：签名下线后不能恢复，
// 也不能重新提审。让新模板绑定一个已经下线的签名，等于允许创建
// 「永远发不出去」的模板——用户会以为模板建好了，发送时才收到
// 「签名不可用」。
//
// # 为什么 pending / rejected 允许
//
// 模板与签名是**一起**提交上游审核的（旧库 SmsSignatureService 的提审
// 逻辑把绑定的签名一并报备）。要求在绑定时签名已经 approved 会形成死锁：
// 新签名必须先审核通过才能建模板，而审核通过又要先有模板。因此只拦终态。
func (s *WriteService) assertSignatureBindable(ctx context.Context, userID, signatureID uint64) error {
	if err := s.requireGuards(); err != nil {
		return err
	}
	rec, err := s.guards.GetBindableSignature(ctx, userID, signatureID)
	if err != nil {
		if errors.Is(err, ErrSignatureBindNotFound) {
			return newWriteFault(ErrWriteUnsupported,
				"signature_id 指向的签名不存在，或不属于当前租户",
				errs.FieldError{Field: "signature_id", Message: "签名不存在或不属于当前租户"})
		}
		return err
	}
	if rec == nil {
		// (nil, nil) 是适配器实现缺陷：不能当成「校验通过」。
		return errs.New(errs.CodePLTInternal,
			"sms: 签名绑定校验未返回数据（适配器实现缺陷）").
			WithCause(ErrSignatureBindNotFound)
	}
	// 归属复核：适配器 WHERE 已收敛，这里再断言一次。
	if rec.ID != signatureID {
		return errs.New(errs.CodePLTInternal,
			"sms: 签名绑定校验返回了错误的行（适配器实现缺陷）")
	}
	if rec.IsPlatform {
		if rec.UserID != 0 {
			// 平台签名必须 user_id=0（表注释口径）。user_id 非 0 却标了
			// is_platform 的行是脏数据，不能当作平台豁免放行。
			return newWriteFault(ErrWriteUnsupported,
				"signature_id 指向的签名归属异常，不能用于绑定",
				errs.FieldError{Field: "signature_id", Message: "签名归属异常"})
		}
	} else if rec.UserID != userID {
		return newWriteFault(ErrWriteUnsupported,
			"signature_id 指向的签名不存在，或不属于当前租户",
			errs.FieldError{Field: "signature_id", Message: "签名不存在或不属于当前租户"})
	}
	if rec.Status == SignatureOffline {
		return newWriteFault(ErrWriteUnsupported,
			"signature_id 指向的签名已下线，不能再被模板绑定",
			errs.FieldError{Field: "signature_id", Message: "签名已下线，请换一个签名"})
	}
	return nil
}

// assertSignatureDeletable 校验签名没有被模板引用。
//
// 计数失败必须冒泡（不能当成 0）：0 会让删除直接放行，而真实引用
// 可能是 1..N——那是「删了才发现模板悬空」。
func (s *WriteService) assertSignatureDeletable(ctx context.Context, signatureID uint64) error {
	if err := s.requireGuards(); err != nil {
		return err
	}
	refs, err := s.guards.CountTemplatesBySignature(ctx, signatureID)
	if err != nil {
		return err
	}
	if refs < 0 {
		return errs.Newf(errs.CodePLTInternal, "模板引用计数为负：%d，仓储适配器异常", refs)
	}
	if refs > 0 {
		// 409（对象状态冲突），不是 422：参数没问题，是签名现在删不了。
		// 详情只说数量，不说是谁的模板（跨租户引用时不泄露他人存在性）。
		return newWriteFault(ErrWriteConflict,
			"该签名仍被 "+strconv.FormatInt(refs, 10)+" 个模板引用，请先删除或改绑这些模板")
	}
	return nil
}
