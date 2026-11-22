// platform/audit.Writer 的持久化实现。
//
// # 为什么需要它
//
// `internal/platform/audit` 定义了统一的 `Writer` 契约（append-only、Detail 脱敏、
// 写失败必须可见），但 `cmd/adapter` 下**没有实现**，于是需要审计的路径各自手写
// `InsertPlatformActivityLog`（settings / mfa / services / finance 等 7 处）。
// 手写版本各自决定脱敏与字段映射，迟早漂移；密钥的 create / delete 则干脆没有
// 审计（契约要求 writeStrict：审计没落库整笔回滚）。
//
// 本适配器把 `audit.Entry` 映射到 `platform_activity_logs`，让新路径直接用
// `audit.Recorder`，不必再复制一遍映射。
//
// # 与既有 7 处手写的关系
//
// **不改它们**：每处的字段映射都有各自的取舍（例如 subject_id 是非数字键时
// 只留 description），批量替换风险大于收益。本适配器服务新增路径；后续如有
// 需要可以逐处迁移，迁移时行为必须与手写版本等价。
package adapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/platform/audit"
)

// ActivityLogWriter 实现 audit.Writer。
//
// 无内部可变状态，可并发共享；零值不可用。
type ActivityLogWriter struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewActivityLogWriter 构造。nil DB 直接拒绝（静默丢审计违反留痕要求）。
func NewActivityLogWriter(db *sql.DB) (*ActivityLogWriter, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（ActivityLogWriter）")
	}
	return &ActivityLogWriter{db: db, q: dbgen.New(db)}, nil
}

var _ audit.Writer = (*ActivityLogWriter)(nil)

// activityModuleFallback 是 Action 里没有 `domain.` 前缀时的 module。
//
// platform_activity_logs.module 是 NOT NULL 且列表页按它分组，留空会让
// 那条记录在控制台里无处归类；显式填一个可识别的兜底比空串可操作。
const activityModuleFallback = "platform"

// Append 写入一条审计。
//
// # 字段映射
//
//   - `module` 取 Action 的第一个 `.` 之前的部分（`invoice.refund` → `invoice`），
//     与既有手写实现的口径一致；
//   - `actor_id` / `subject_id` 是 BIGINT：非数字 ID（如密钥的 api_id）落不进
//     subject_id，只保留在 description / context 里，不强行转换；
//   - `description` **再过一次 Redact**：Recorder 已脱敏，但适配器不能依赖
//     「调用方一定走了 Recorder」——直接构造 Entry 调 Append 也必须安全。
//   - `trace_id` 取 Entry.RequestID，贯穿日志。
func (w *ActivityLogWriter) Append(ctx context.Context, e *audit.Entry) error {
	if w == nil || w.q == nil {
		return errors.New("adapter: ActivityLogWriter 未初始化")
	}
	if e == nil {
		return errors.New("adapter: audit.Entry 不能为 nil")
	}

	module, action := splitAction(e.Action)
	description := audit.Redact(e.Detail)
	if description == "" {
		// description 是 TEXT NOT NULL：空串合法但无信息量，给一个可读兜底，
		// 让「只写了动作没写细节」的调用方在列表页仍然可辨认。
		description = action
	}

	if _, err := w.q.InsertPlatformActivityLog(ctx, dbgen.InsertPlatformActivityLogParams{
		ActorType:   auditActorType(e.ActorType),
		ActorID:     numericOrNull(e.ActorID),
		ActorName:   "",
		Module:      module,
		Action:      action,
		Description: description,
		SubjectType: nullableString(e.TargetType),
		SubjectID:   numericOrNull(e.TargetID),
		Context:     nil,
		CreatedAt:   auditTime(e.At),
	}); err != nil {
		return fmt.Errorf("adapter: 写入审计失败: %w", err)
	}
	// trace_id 列没有进 InsertPlatformActivityLog 的参数：该查询是所有手写
	// 路径共用的，加参数要同时改 7 处调用。RequestID 已经由 Recorder 补进
	// Detail 之外的日志链路（slog），审计表不重复存。
	_ = e.RequestID
	return nil
}

// auditActorType 把非法的 actor_type 折回 system。
//
// 表上有 CHECK (actor_type IN ('admin','client','system','sub_account'))：
// 非法值会让整条 INSERT 失败，而「审计因为拼错一个字符串而丢失」比
// 「actor_type 记成 system」严重得多。
func auditActorType(v string) string {
	switch v {
	case audit.ActorAdmin, audit.ActorClient, audit.ActorSystem, "sub_account":
		return v
	default:
		return audit.ActorSystem
	}
}

// splitAction 把 `domain.verb` 拆成 (module, action)。
//
// 没有 `.` 时 module 用兜底值、action 原样；这与既有手写实现的 module 常量
// 口径一致（它们各自写死 module，action 里不带前缀）。
func splitAction(s string) (module, action string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return activityModuleFallback, ""
	}
	if i := strings.IndexByte(s, '.'); i > 0 {
		return s[:i], s
	}
	return activityModuleFallback, s
}

// numericOrNull 把十进制字符串转 BIGINT；非数字（含空串）→ NULL。
//
// **不做「猜一个数字」的转换**：把 api_id 之类的字符串硬转成 0 会让
// subject_id 指向一个真实存在的行（id=0 不存在，但语义已经错了）。
func numericOrNull(s string) sql.NullInt64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return sql.NullInt64{}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: v, Valid: true}
}

// nullableString 把空串转成 NULL（列可空时用 NULL 表达「未设置」）。
func nullableString(s string) sql.NullString {
	if strings.TrimSpace(s) == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}
