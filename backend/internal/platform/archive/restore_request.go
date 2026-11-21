package archive

// 本文件是「请求把归档恢复到临时库」端点（`adminRequestArchiveRestore`）的
// 领域模型与**能力边界**。
//
// # 覆盖范围（api/openapi.yaml）
//
//	POST /api/v1/admin/log_archives/{batch}/restore_requests
//	     adminRequestArchiveRestore（契约：202 + task_id，或 404 / 409）
//
// # 为什么不是「建一个任务然后立刻失败」
//
// 契约把这个端点声明成**异步受理**（202 + `task_id`），照例可以像
// `log_cleanup` 那样在 `platform_background_tasks` 建一条任务、立刻认领并
// 标记「执行器未接入」。本域**刻意不那么做**，有两个具体原因：
//
//  1. **恢复目标无法校验**。请求体的 `target_dsn_label` 是「运维预配置的
//     目标库标签」，本库没有 `platform_archive_restore_targets` 表
//     （`db/migrations/` 全目录零命中）。也就是说服务端**无法判断**
//     「这个标签存在吗、指向哪、是不是生产库」。一个不能校验目标库的
//     「恢复请求」被受理，比被拒绝危险得多：它会进任务队列，而任何未来的
//     执行器都会拿着一个未经验证的标签去找连接串。
//  2. **没有执行器**。`internal/platform/backup.MySQLRestorer` 能恢复到
//     **它自己创建的**一次性临时库（`caiwu_drill_*`），但它不接受
//     「按标签解析 DSN」，也不回写恢复进度。恢复业务表的语义（哪些表、
//     冲突怎么处理、是否影响在线库）完全没有定义。
//
// 因此本端点做两件**真实**的事：校验请求与批次是否存在（404 / 422 是真结论），
// 然后返回 **501 + `PLT_NOT_IMPLEMENTED`** 并写明缺什么。**不返回 202
// 和伪造的 task_id**——那等于向调用方承诺一件不会发生的事。
//
// # 解除阻塞需要什么
//
//  1. 迁移：`platform_archive_restore_targets`（label / dsn_ciphertext /
//     只读账号 / 最近校验时间）+ `platform_archive_restore_requests`
//     （batch_no / target_label / reason / dry_run / task_id / requested_by / created_at）；
//  2. `background` 登记新 kind（如 `archive_restore`）并让 worker 轮询；
//  3. 执行器：按 label 解析 DSN → 导入归档物 → 逐表行数比对 → 只允许
//     写入目标临时库（不得连在线库）。
//
// 三项都落地后，本文件改为「建任务 + 202」，HTTP 层把 `ErrRestoreNotWired`
// 分支换成 `httpx.Accepted`。

import (
	"errors"
	"strings"

	"caiwu/reconstruction/internal/platform/errs"
)

// 请求体约束（与契约逐字一致）。
const (
	// RestoreReasonMinRunes 是 `reason` 的最小长度（契约 minLength: 10）。
	//
	// 按**字符**计而不是字节：中文理由 10 个字≈30 字节，按字节校验会让
	// 「恢复演练」这种 4 字理由被当成「不足」而拒绝，文案与用户看到的不符。
	RestoreReasonMinRunes = 10
	// RestoreReasonMaxRunes 是 `reason` 的最大长度（契约 maxLength: 500）。
	RestoreReasonMaxRunes = 500
	// RestoreTargetLabelMaxLen 是 `target_dsn_label` 的长度上限。
	//
	// 契约没给 maxLength；取 64 是因为标签会落进日志与任务 payload，
	// 而运维标签的常见形态是短英文标识（drill-eu1 / recovery-2026q4）。
	// 超长标签几乎必然是误传了 DSN 本身——那正是本端点最该拒绝的输入。
	RestoreTargetLabelMaxLen = 64
)

// RestoreRequest 是一次恢复请求的（已校验）输入。
type RestoreRequest struct {
	// Batch 是归档批次号（路径参数）。
	Batch string
	// TargetDSNLabel 是运维预配置的目标库标签（**不是** DSN 本身）。
	TargetDSNLabel string
	// Reason 是恢复原因（审计用）。
	Reason string
	// DryRun 为 true 时只校验可恢复性，不导入数据（契约 default: true）。
	DryRun bool
}

// ErrRestoreNotWired 表示「恢复请求」能力没有数据面与执行器。
//
// 它是结论而不是故障：重试、改部署、加权限都不会让它成功——必须先有
// 目标库登记表与执行器（见文件头）。
var ErrRestoreNotWired = errors.New(
	"archive: 恢复请求尚未接入（缺 platform_archive_restore_targets 目标库登记表与恢复执行器）")

// Validate 校验请求。
//
// 规则（顺序不影响结论，但错误文案要指向**第一个**该改的字段）：
//
//  1. 批次号非空且不超 40 字符（与 `batch_no VARCHAR(40)` 对齐）；
//  2. 目标标签非空、不超 64 字符、**不得包含 DSN 痕迹**（`://` 或 `@`）；
//  3. 理由去掉首尾空白后长度在 10..500 个字符之间。
//
// 第 2 条的最后一项是本端点的安全要点：契约明确「不直接传 DSN，避免
// 凭据外泄」。如果调用方把 `mysql://user:pass@host/db` 填进标签，它会
// 被写进任务 payload 与审计日志——而 payload 是运维可查的明文。
// 在入口拒绝，比事后从日志里删凭据可靠。
func (r RestoreRequest) Validate() error {
	batch := strings.TrimSpace(r.Batch)
	if batch == "" {
		return restoreInvalid("batch", "批次号不能为空")
	}
	if len(batch) > 40 {
		return restoreInvalid("batch", "批次号最多 40 个字符")
	}

	label := strings.TrimSpace(r.TargetDSNLabel)
	if label == "" {
		return restoreInvalid("target_dsn_label",
			"必须指定目标库标签（运维预配置的标签，不是 DSN）")
	}
	if len(label) > RestoreTargetLabelMaxLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"目标库标签最多 %d 个字符（收到 %d）", RestoreTargetLabelMaxLen, len(label)).
			WithFields(errs.FieldError{Field: "target_dsn_label", Message: "过长"})
	}
	if strings.Contains(label, "://") || strings.Contains(label, "@") {
		// 不把收到的值回显进 detail：它可能就是含密码的 DSN。
		return errs.New(errs.CodePLTValidationFailed,
			"target_dsn_label 必须是运维预配置的标签，不得直接传 DSN").
			WithFields(errs.FieldError{
				Field:   "target_dsn_label",
				Message: "疑似 DSN（含 :// 或 @）；凭据不得进入请求体",
			})
	}

	reason := strings.TrimSpace(r.Reason)
	n := len([]rune(reason))
	if n < RestoreReasonMinRunes {
		return errs.Newf(errs.CodePLTValidationFailed,
			"恢复原因至少 %d 个字符（收到 %d）", RestoreReasonMinRunes, n).
			WithFields(errs.FieldError{Field: "reason", Message: "过短"})
	}
	if n > RestoreReasonMaxRunes {
		return errs.Newf(errs.CodePLTValidationFailed,
			"恢复原因最多 %d 个字符（收到 %d）", RestoreReasonMaxRunes, n).
			WithFields(errs.FieldError{Field: "reason", Message: "过长"})
	}
	return nil
}

// NotWiredError 返回带批次号的未接入错误。
//
// 带批次号是为了让 detail 能对上调用方刚查过的那个归档——运维在
// 「这个批次能不能恢复」的上下文里看到一句话，不需要再去核对是哪个请求。
func (r RestoreRequest) NotWiredError() error {
	return errors.New("归档批次 " + strings.TrimSpace(r.Batch) +
		" 的恢复请求尚未接入：本库没有目标库登记表（platform_archive_restore_targets）" +
		"与恢复执行器，无法校验 target_dsn_label，也无法把归档导入临时库")
}

// restoreInvalid 是本文件的 422 工厂（带字面量字段名）。
//
// 不复用 logcleanup 的 errInvalid：那个在另一个包且未导出。本文件只需要
// 「字段 + 说明」这一种形状，就地定义比跨包导出更小。
func restoreInvalid(field, detail string) error {
	return errs.New(errs.CodePLTValidationFailed, detail).
		WithFields(errs.FieldError{Field: field, Message: detail})
}
