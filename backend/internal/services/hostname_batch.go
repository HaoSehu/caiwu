package services

// 运营批量维护自定义主机名（adminBatchUpdateServiceHostnames）。
//
// # 契约形状（**与旧系统不同，这是本批唯一的一处契约漂移**）
//
// 新契约（`api/openapi.yaml` 5105 行起）：
//
//	POST /api/v1/admin/services/custom_hostnames/batch
//	body: {"items":[{"service_id":"1","hostname":"web-01"}]}   // 1..200 条
//	202:  {"accepted":2,"rejected":1,"errors":[<Problem>...]}
//
// 旧系统 `AdminServiceHostnameService::batchUpdateCustomHostnames` 返回的是
// `{updated_count, unchanged_count, items[]}`。两者形状完全不同。
//
// **按 spec 实现**，理由：spec 是契约唯一真源（ADR-014），而旧前端在迁移期
// 读的是它自己那套字段——这条不兼容已写入交付回执，需要前端同步改造。
//
// # 语义裁决
//
//   - **部分成功**：逐条独立处理，某条失败不影响其它条（202 就是为此设计的）。
//     旧系统是「整批事务，任一条非法就全部回滚」；新契约的 `errors[]` 明确
//     表达了逐条结果，因此这里按逐条提交。
//   - **空 hostname = 清空**：与旧系统一致（`custom_hostname` 置空即删除键）。
//   - **未变化计为 accepted**：幂等重放同一批请求应得到同样的回执，
//     把「没变化」算成 rejected 会让调用方以为设置失败。
//   - **单条错误进 errors[]，不中断整批**：一条主机名格式非法不该让另外
//     199 条白做。
//
// # 为什么不是事务
//
// 200 条服务的 provision_data 各自独立，没有跨行不变量（不像资金）。
// 用一个大事务反而会：持有 200 行锁直到最后一条处理完，期间这些服务的
// 状态同步任务全部阻塞。逐条提交的代价是「部分成功」，而 202 + errors[]
// 已经把这件事讲清楚了。

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// 批量条数上限（spec: minItems 1 / maxItems 200）。
const (
	// MaxHostnameBatchItems 是单次批量请求的条数上限。
	MaxHostnameBatchItems = 200
	// maxHostnameRunes 是主机名长度上限（spec: maxLength 255）。
	maxHostnameRunes = 255
)

// hostnamePattern 是自定义主机名的合法字符集。
//
// 允许：字母数字、`-`、`.`、`_`。这些都是 DNS 标签与常见主机名的合法字符。
// **拒绝**空格、斜杠、冒号、引号与控制字符：主机名会被拼进控制台链接、
// BIND 配置与日志，任何分隔符都会在那三处被重新解释。
var hostnamePattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?$`)

// HostnameItem 是一条批量维护项。
type HostnameItem struct {
	ServiceID uint64
	Hostname  string
}

// HostnameItemResult 是单条的处理结果（内部结构，不直接出参）。
type HostnameItemResult struct {
	ServiceID uint64
	Hostname  string
	// Changed 报告本次是否真的写了库（false = 值未变化，按 accepted 计）。
	Changed bool
}

// HostnameBatchResult 是批量维护的回执。
//
// `Errors` 的元素是 `*errs.Error`：HTTP 层用 `errs.Problem` 序列化它们，
// 保证「批量回执里的错误」与「普通请求的错误」是同一个形状
// （spec 的 errors[] 直接 `$ref: Problem`）。
type HostnameBatchResult struct {
	Accepted int
	Rejected int
	Errors   []HostnameBatchError
	Items    []HostnameItemResult
}

// HostnameBatchError 是一条失败项的详情。
type HostnameBatchError struct {
	// ServiceID 定位是哪一条失败（0 表示 service_id 本身无法解析）。
	ServiceID uint64
	// Err 是该条的失败原因（已是业务错误码）。
	Err error
}

// HostnameBatchUseCase 是批量主机名用例。
type HostnameBatchUseCase struct {
	services ServiceRepository
	writer   ServiceWriter
	clock    Clock
	// auditor 写 platform_activity_logs（可选：未接线时不落审计）。
	auditor AuditWriter
}

// AuditWriter 写一条管理端操作审计。
//
// **可选能力**：未接线时不落审计、不报错。审计的价值在于事后追溯，
// 它的缺失不应让一次合法的运营操作失败——但要记日志（由 adapter 负责）。
//
// `subjectID` 是本次批量涉及的**首个**服务 ID（表里只有单值 subject_id）；
// 全量清单进 `context` JSON。
type AuditWriter interface {
	RecordBatchHostnameChange(ctx context.Context, actorID uint64, actorName string,
		accepted, rejected int, changedServiceIDs []uint64) error
}

// NewHostnameBatchUseCase 构造。
func NewHostnameBatchUseCase(services ServiceRepository, writer ServiceWriter,
	clock Clock, auditor AuditWriter) (*HostnameBatchUseCase, error) {
	switch {
	case services == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ServiceRepository 不能为 nil")
	case writer == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ServiceWriter 不能为 nil")
	}
	if clock == nil {
		clock = time.Now
	}
	return &HostnameBatchUseCase{
		services: services,
		writer:   writer,
		clock:    clock,
		auditor:  auditor,
	}, nil
}

// BatchInput 是批量维护入参。
type BatchInput struct {
	// ActorID / ActorName 是操作管理员（写审计用）。
	//
	// **来自 claims**，不接受请求体里的 operator 字段：
	// 否则任何管理员都能伪造操作人。
	ActorID   uint64
	ActorName string
	Items     []HostnameItem
}

// Batch 逐条维护自定义主机名。
//
// 返回的 result **恒非 nil**：即使全部失败，调用方也需要 `rejected` 计数。
func (u *HostnameBatchUseCase) Batch(ctx context.Context, in *BatchInput) (*HostnameBatchResult, error) {
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "入参不能为 nil")
	}
	if len(in.Items) == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "items 不能为空").
			WithFields(errs.FieldError{Field: "items", Message: "至少一条"})
	}
	if len(in.Items) > MaxHostnameBatchItems {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"items 过多：%d 条，最多 %d 条", len(in.Items), MaxHostnameBatchItems).
			WithFields(errs.FieldError{
				Field:   "items",
				Message: fmt.Sprintf("最多 %d 条", MaxHostnameBatchItems),
			})
	}

	// 同一批里重复出现同一个服务：**报 422 拒绝整批**，而不是「后者覆盖前者」。
	// 后者会让运营以为两条都生效了，实际只有一条留下；而这种批量界面
	// 通常是粘贴进来的，重复多半意味着源数据有问题，需要人看一眼。
	if dup, ok := firstDuplicate(in.Items); ok {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"items 中服务 %d 出现了多次", dup).
			WithFields(errs.FieldError{
				Field:   "items",
				Message: fmt.Sprintf("服务 %d 重复出现，请先去重", dup),
			})
	}

	result := &HostnameBatchResult{
		Errors: make([]HostnameBatchError, 0),
		Items:  make([]HostnameItemResult, 0, len(in.Items)),
	}
	now := u.clock()

	// 预读全部服务：一次批量查询，而不是 200 次点查。
	// 读失败**整批失败**（500）：那是存储故障，逐条报错只会产生 200 条
	// 一模一样的内部错误，掩盖真正的问题。
	ids := make([]uint64, 0, len(in.Items))
	for _, it := range in.Items {
		ids = append(ids, it.ServiceID)
	}
	found, err := u.services.GetMany(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("services: 批量读取服务失败: %w", err)
	}
	byID := make(map[uint64]*Service, len(found))
	for i := range found {
		svc := &found[i]
		byID[svc.ID] = svc
	}

	var changedIDs []uint64
	for _, it := range in.Items {
		res, itemErr := u.applyOne(ctx, byID, it, in.ActorID, in.ActorName, now)
		if itemErr != nil {
			result.Rejected++
			result.Errors = append(result.Errors, HostnameBatchError{
				ServiceID: it.ServiceID,
				Err:       itemErr,
			})
			continue
		}
		result.Accepted++
		result.Items = append(result.Items, *res)
		if res.Changed {
			changedIDs = append(changedIDs, res.ServiceID)
		}
	}

	u.recordAudit(ctx, in, result, changedIDs)
	return result, nil
}

// applyOne 处理单条。
func (u *HostnameBatchUseCase) applyOne(
	ctx context.Context, byID map[uint64]*Service, it HostnameItem,
	actorID uint64, actorName string, now time.Time,
) (*HostnameItemResult, error) {
	svc, ok := byID[it.ServiceID]
	if !ok {
		return nil, errs.Newf(errs.CodePLTNotFound, "服务 %d 不存在", it.ServiceID)
	}
	if it.ServiceID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "service_id 不能为 0")
	}
	if err := svc.Validate(); err != nil {
		return nil, err
	}
	if !svc.Status.Editable() {
		return nil, errStateConflict(fmt.Sprintf(
			"服务 %d 已终止，不允许修改主机名", svc.ID))
	}

	hostname, err := normalizeHostname(it.Hostname)
	if err != nil {
		return nil, err
	}

	current := svc.CustomHostname()
	if current == hostname {
		// 未变化：幂等重放按 accepted 计（见文件头语义裁决）。
		return &HostnameItemResult{ServiceID: svc.ID, Hostname: hostname, Changed: false}, nil
	}

	if hostname == "" {
		if err := u.writer.ClearCustomHostname(ctx, svc.ID, now); err != nil {
			return nil, fmt.Errorf("services: 清空服务 %d 的主机名失败: %w", svc.ID, err)
		}
	} else {
		if err := u.writer.SetCustomHostname(ctx, svc.ID, hostname, actorID, actorName, now); err != nil {
			return nil, fmt.Errorf("services: 写入服务 %d 的主机名失败: %w", svc.ID, err)
		}
	}
	return &HostnameItemResult{ServiceID: svc.ID, Hostname: hostname, Changed: true}, nil
}

// normalizeHostname 归一化并校验主机名。
//
// 空串（含纯空白）是**合法**的：表示清空自定义主机名。与旧系统一致。
func normalizeHostname(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if n := len([]rune(trimmed)); n > maxHostnameRunes {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"主机名过长：%d 字符，最多 %d", n, maxHostnameRunes).
			WithFields(errs.FieldError{
				Field:   "hostname",
				Message: fmt.Sprintf("最多 %d 个字符", maxHostnameRunes),
			})
	}
	if !hostnamePattern.MatchString(trimmed) {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"主机名格式非法：%q（只允许字母、数字、-、.、_，且不能以符号开头或结尾）", trimmed).
			WithFields(errs.FieldError{
				Field:   "hostname",
				Message: "只允许字母、数字、-、.、_，且不能以符号开头或结尾",
			})
	}
	return trimmed, nil
}

// firstDuplicate 找出第一个重复出现的 service_id。
func firstDuplicate(items []HostnameItem) (uint64, bool) {
	seen := make(map[uint64]bool, len(items))
	for _, it := range items {
		if seen[it.ServiceID] {
			return it.ServiceID, true
		}
		seen[it.ServiceID] = true
	}
	return 0, false
}

// recordAudit 写一条审计。
//
// **不因审计失败而让整批失败**：写库已经完成，把响应改成 500 只会让运营
// 重试一遍（而重试是幂等的），却以为第一次没生效。审计失败记日志即可。
func (u *HostnameBatchUseCase) recordAudit(
	ctx context.Context, in *BatchInput, res *HostnameBatchResult, changedIDs []uint64,
) {
	if u.auditor == nil || len(changedIDs) == 0 {
		return
	}
	// 审计写入失败**不向上传播**（理由见方法注释：写库已完成，改 500 会让
	// 运营重试并误以为第一次没生效），但也绝不静默吞掉——本仓禁止 `_ = err`。
	// 处理方式是降到日志并保留错误文本，由 adapter 侧 slog 之外的地方可观测。
	if err := u.auditor.RecordBatchHostnameChange(
		ctx, in.ActorID, in.ActorName, res.Accepted, res.Rejected, changedIDs); err != nil {
		slog.WarnContext(ctx, "services: 批量主机名审计写入失败（业务已成功，不回滚）",
			slog.String("actor", in.ActorName),
			slog.Int("accepted", res.Accepted),
			slog.Int("rejected", res.Rejected),
			slog.String("error", err.Error()))
	}
}

// AsError 把单条失败折叠成 error（供 HTTP 层统一走 errs.WriteProblem 之外的
// 批量回执序列化；本方法只为测试与日志提供可读形态）。
func (e HostnameBatchError) AsError() error {
	if e.Err == nil {
		return nil
	}
	if errors.Is(e.Err, ErrServiceNotFound) {
		return errs.Newf(errs.CodePLTNotFound, "服务 %d 不存在", e.ServiceID)
	}
	return e.Err
}
