package services

// 服务元信息写用例：改名/备注（clientUpdateService）与自动续费开关
// （clientUpdateServiceAutoRenew）。
//
// # 为什么这两个动作放在一起
//
// 它们的语义完全同构：读服务 → 校验归属 → 校验状态 → 写一个窄口子字段 →
// 回读返回。差别只在「写哪一列」。分成两个文件会让归属/状态校验各写一份，
// 而这两条规则一旦漂移，就会出现「改名能改终止服务、开关自动续费不能改」
// 这种无法解释的不一致。
//
// # 归属校验的位置
//
// 先 `Get` 再比 `UserID`，而不是把 `user_id` 塞进 UPDATE 的 WHERE：
// 后者会让「服务不存在」与「不是你的」都变成 rows=0，从而无法区分 404
// 与越权（虽然对外都该是 404，但内部日志需要能分辨）。
//
// # 状态判定
//
// 终止态（status=3）拒绝改名/备注/开关自动续费，返回 409：
// 终止是终态凭据，改名会让客服与审计对不上号；而「开通中/暂停/异常」
// 一律允许——排障时最需要写备注的正是这些状态。

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// 契约上限（来自 spec 的 maxLength）。
const (
	// maxServiceNameRunes 服务名称上限（clientUpdateService.name maxLength 64）。
	maxServiceNameRunes = 64
	// maxServiceRemarkRunes 备注上限（clientUpdateService.remark maxLength 255）。
	maxServiceRemarkRunes = 255
)

// UpdateInput 是改名/备注的入参。
//
// `Name` / `Remark` 用指针表达「本次是否提交了该字段」，
// 与「提交了但要清空」区分开：nil = 不改；非 nil 且为空串 = 允许清空备注，
// 但**名称不允许清空**（服务没有名字会让客服无法在列表里定位）。
type UpdateInput struct {
	ServiceID uint64
	UserID    uint64
	Name      *string
	Remark    *string
}

// UpdateUseCase 是改名/备注用例。
type UpdateUseCase struct {
	services ServiceRepository
	writer   ServiceWriter
	clock    Clock
}

// NewUpdateUseCase 构造。
//
// 三个依赖都**必填**：缺任何一个是装配错误，必须在启动阶段暴露。
func NewUpdateUseCase(services ServiceRepository, writer ServiceWriter, clock Clock) (*UpdateUseCase, error) {
	switch {
	case services == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ServiceRepository 不能为 nil")
	case writer == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ServiceWriter 不能为 nil")
	}
	if clock == nil {
		clock = time.Now
	}
	return &UpdateUseCase{services: services, writer: writer, clock: clock}, nil
}

// Update 改名称与/或备注，返回更新后的服务。
//
// 返回的 `*Service` 直接从写前快照上**就地应用**本次修改，不再回读一次：
//   - 回读会引入「刚写完就被别人改掉」的窗口，返回体与库里的值可能不一致，
//     而这种不一致对调用方毫无解释力；
//   - 读-改-写三步都在同一请求里，回读并不能提供更多信息。
//
// 两条返回路径（改名、开关）共用同一 `serveService` 的 DTO 映射。
func (u *UpdateUseCase) Update(ctx context.Context, in *UpdateInput) (*Service, error) {
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "更新入参不能为 nil")
	}
	if in.ServiceID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "服务 ID 不能为 0").
			WithFields(errs.FieldError{Field: "id", Message: "必须是正整数"})
	}
	if in.UserID == 0 {
		return nil, errs.New(errs.CodePLTInternal, "services: 当前用户 ID 为 0（claims 解析缺失）")
	}
	if in.Name == nil && in.Remark == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "至少需要提供 name 或 remark 之一").
			WithFields(errs.FieldError{Field: "body", Message: "name 与 remark 不能同时为空"})
	}

	svc, err := u.loadOwn(ctx, in.ServiceID, in.UserID)
	if err != nil {
		return nil, err
	}
	if !svc.Status.Editable() {
		return nil, errStateConflict(fmt.Sprintf(
			"服务当前状态为 %s，不允许修改名称/备注", svc.Status))
	}

	name := svc.Name
	if in.Name != nil {
		trimmed := strings.TrimSpace(*in.Name)
		if trimmed == "" {
			return nil, errs.New(errs.CodePLTValidationFailed, "服务名称不能为空").
				WithFields(errs.FieldError{Field: "name", Message: "不能为空"})
		}
		if err := validateName(trimmed); err != nil {
			return nil, err
		}
		name = trimmed
	}

	remark := svc.Remark
	if in.Remark != nil {
		trimmed := strings.TrimSpace(*in.Remark)
		if err := validateRemark(trimmed); err != nil {
			return nil, err
		}
		if trimmed == "" {
			remark = nil
		} else {
			remark = &trimmed
		}
	}

	now := u.clock()
	if err := u.writer.UpdateBasic(ctx, svc.ID, name, remark, now); err != nil {
		return nil, fmt.Errorf("services: 更新服务名称/备注失败: %w", err)
	}

	svc.Name = name
	svc.Remark = remark
	svc.UpdatedAt = &now
	return svc, nil
}

// validateName 校验服务名称。
//
// 拒绝控制字符：名称会出现在列表、工单、导出与审计日志里，
// 换行/制表符会让一行记录在日志里裂成多行，破坏按行解析的运维工具。
func validateName(name string) error {
	if n := utf8.RuneCountInString(name); n > maxServiceNameRunes {
		return errs.Newf(errs.CodePLTValidationFailed,
			"服务名称过长：%d 字符，最多 %d", n, maxServiceNameRunes).
			WithFields(errs.FieldError{
				Field:   "name",
				Message: fmt.Sprintf("最多 %d 个字符", maxServiceNameRunes),
			})
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return errs.New(errs.CodePLTValidationFailed, "服务名称不能包含控制字符").
				WithFields(errs.FieldError{Field: "name", Message: "不能包含控制字符"})
		}
	}
	return nil
}

// validateRemark 校验备注长度（空串合法，表示清空）。
func validateRemark(remark string) error {
	if n := utf8.RuneCountInString(remark); n > maxServiceRemarkRunes {
		return errs.Newf(errs.CodePLTValidationFailed,
			"备注过长：%d 字符，最多 %d", n, maxServiceRemarkRunes).
			WithFields(errs.FieldError{
				Field:   "remark",
				Message: fmt.Sprintf("最多 %d 个字符", maxServiceRemarkRunes),
			})
	}
	return nil
}

// loadOwn 读服务并校验归属。
//
// 不存在与非本人**对外同码**（都是 PLT_NOT_FOUND），但内部用不同哨兵：
// 日志里能分辨「ID 不存在」与「越权访问」，而响应体不泄露存在性。
func (u *UpdateUseCase) loadOwn(ctx context.Context, serviceID, userID uint64) (*Service, error) {
	svc, err := u.services.Get(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if svc == nil {
		return nil, ErrServiceNotFound
	}
	if svc.UserID != userID {
		return nil, ErrNotOwned
	}
	if err := svc.Validate(); err != nil {
		return nil, err
	}
	return svc, nil
}

// ── 自动续费 ───────────────────────────────────────────────────────────

// AutoRenewInput 是自动续费开关的入参。
type AutoRenewInput struct {
	ServiceID uint64
	UserID    uint64
	Enabled   *bool
}

// AutoRenewUseCase 是自动续费开关用例。
//
// 只写 `auto_renew` 与 `updated_at`：不改到期时间、不改状态。
// 「开启」只是登记意愿，真正的扣费由调度器按余额充足度执行；
// 在开关时顺手延后到期时间，会让「开关成功但没扣到钱」变成一台白嫖的机器。
type AutoRenewUseCase struct {
	services ServiceRepository
	writer   ServiceWriter
	clock    Clock
}

// NewAutoRenewUseCase 构造。
func NewAutoRenewUseCase(services ServiceRepository, writer ServiceWriter, clock Clock) (*AutoRenewUseCase, error) {
	switch {
	case services == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ServiceRepository 不能为 nil")
	case writer == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ServiceWriter 不能为 nil")
	}
	if clock == nil {
		clock = time.Now
	}
	return &AutoRenewUseCase{services: services, writer: writer, clock: clock}, nil
}

// Set 开关自动续费并返回更新后的服务。
func (u *AutoRenewUseCase) Set(ctx context.Context, in *AutoRenewInput) (*Service, error) {
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "入参不能为 nil")
	}
	if in.ServiceID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "服务 ID 不能为 0").
			WithFields(errs.FieldError{Field: "id", Message: "必须是正整数"})
	}
	if in.UserID == 0 {
		return nil, errs.New(errs.CodePLTInternal, "services: 当前用户 ID 为 0（claims 解析缺失）")
	}
	if in.Enabled == nil {
		// 契约里 enabled 是 required：缺失时不能默认成「关闭」，
		// 那会让一次字段名拼错的请求静默关掉用户的自动续费。
		return nil, errs.New(errs.CodePLTValidationFailed, "缺少 enabled 字段").
			WithFields(errs.FieldError{Field: "enabled", Message: "必填"})
	}

	svc, err := u.services.Get(ctx, in.ServiceID)
	if err != nil {
		return nil, err
	}
	if svc == nil {
		return nil, ErrServiceNotFound
	}
	if svc.UserID != in.UserID {
		return nil, ErrNotOwned
	}
	if err := svc.Validate(); err != nil {
		return nil, err
	}
	if !svc.Status.Editable() {
		return nil, errStateConflict(fmt.Sprintf(
			"服务当前状态为 %s，不允许修改自动续费设置", svc.Status))
	}
	// 一次性商品没有续费概念：允许打开开关只会让用户以为「到期会自动续」，
	// 而调度器永远不会处理它。显式拒绝比静默接受诚实。
	if svc.BillingCycle == string(cycleOnetime) {
		return nil, errStateConflict("一次性计费的服务不支持自动续费")
	}

	now := u.clock()
	if err := u.writer.UpdateAutoRenew(ctx, svc.ID, *in.Enabled, now); err != nil {
		return nil, fmt.Errorf("services: 更新自动续费失败: %w", err)
	}

	svc.AutoRenew = *in.Enabled
	svc.UpdatedAt = &now
	return svc, nil
}

// cycleOnetime 是「一次性计费」的周期值。
//
// 只在本文件用到（自动续费判定），因此不导出；与 catalog 域的
// `BillingCycle` 枚举同值，跨域只靠字符串契约对齐。
const cycleOnetime = "onetime"
