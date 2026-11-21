package schedulequeue

// 本文件是「调度队列作业」两个管理端端点的领域模型与状态映射。
//
// # 覆盖范围（api/openapi.yaml）
//
//	GET  /api/v1/admin/schedule_queue_jobs                    adminListScheduleQueueJobs
//	POST /api/v1/admin/schedule_queue_jobs/{id}/retry         adminRetryScheduleQueueJob
//
// # 数据源：`platform_outbox`（不是 Laravel 的 jobs 表）
//
// 旧系统直接读 Laravel 数据库队列的两张表（`jobs` / `failed_jobs`）。
// 新库**没有也不该有**这两张表：它们由 Laravel 的队列驱动维护，Go 侧不存在
// 同一个「队列进程」去消费它们。新库的等价物是 `platform_outbox`
// （000031）——事务性发件箱：与业务同事务写入、异步投递、失败退避、可转 dead。
//
// 因此本域做的是**显式映射**，而不是假装两者同构：
//
//	契约字段      platform_outbox 列      说明
//	---------     -------------------     ------------------------------------
//	id            id                     对外转字符串
//	queue         aggregate_type         聚合类型（invoice / ticket …），作为「队列名」
//	name          event_type             事件类型（domain.verb），作为「作业名」
//	status        见 statusMapping       5 态 → 契约 4 态
//	attempt       attempts               已尝试投递次数
//	available_at  next_attempt_at        下一次可被取走的时刻（退避到期）
//	error         last_error             最近一次失败原因
//	created_at    created_at             —
//
// `queue` 取 aggregate_type 而不是 event_type：契约的 `?queue=` 是**粗粒度**
// 过滤（运营想「看所有账单相关作业」），而 event_type 太细（`invoice.paid` /
// `invoice.refunded` 各算一个）。聚合类型恰好是那个分组维度。
//
// # 状态映射（必须逐条显式，不能让前端看到未知值）
//
//	pending     → pending    从未投递
//	processing  → reserved   已被某个投递器实例取走（租约中）
//	delivered   → done       投递成功
//	failed      → failed     投递失败，退避后重试
//	dead        → failed     重试耗尽，需人工介入（error 里带「重试耗尽」标记）
//
// **dead 折叠成 failed**：契约没有「需人工介入」这一档。折叠时必须把
// 「重试耗尽」写进 `error`，否则运营会把一条永远不会自动重试的记录当成
// 「等一会儿就好了」——这正是本域最危险的一种误读。
//
// 筛选是反向的：`?status=failed` 必须展开成 `('failed','dead')`，
// 否则 dead 的记录在「失败」筛选里看不到（与 schedule 域
// `DBRunStatusesFor` 同一手法）。
//
// # 重试的语义
//
// `adminRetryScheduleQueueJob` 把一条 **failed 或 dead** 的记录重置为
// pending：`attempts = 0`、`next_attempt_at = 现在`、`last_error = NULL`、
// 清掉 `claimed_at` / `claim_token`。
//
// 三条约束：
//
//  1. **只允许 failed / dead**：对 pending 或 processing 重试会与正在
//     投递的实例竞争（processing 的租约还没到期，重置会让同一事件被两个
//     实例各投一次——消费方按 event_id 去重能挡住副作用，但计数会错）。
//     delivered 的记录**不得**重试：重投一条已成功的事件是纯粹的风险。
//  2. **attempts 归零而不是保留**：保留会让下一次失败立刻撞上 maxAttempts，
//     表现为「重试了但马上又 dead」。
//  3. **条件更新（CAS）**：`WHERE id=? AND status IN ('failed','dead')`，
//     影响 0 行时回查区分 404（不存在）与 409（状态不符）——
//     与 alerts / schedule 两域同一口径。

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// Status 是契约 `QueueJob.status` 的 4 态闭集。
type Status string

const (
	// StatusPending 待投递。
	StatusPending Status = "pending"
	// StatusReserved 已被投递器取走（租约中）。
	StatusReserved Status = "reserved"
	// StatusDone 投递成功。
	StatusDone Status = "done"
	// StatusFailed 投递失败（含重试耗尽）。
	StatusFailed Status = "failed"
)

// Valid 报告状态是否在契约闭集内。
func (s Status) Valid() bool {
	switch s {
	case StatusPending, StatusReserved, StatusDone, StatusFailed:
		return true
	}
	return false
}

// DBStatuses 把契约状态展开成 outbox 的台账状态集合。
//
// failed 必须展开成 ('failed','dead')：dead 是「重试耗尽的失败」，
// 折叠显示成 failed，筛选也必须一起带上——否则运维按「失败」筛选时，
// 最需要人工介入的那批记录恰好被筛掉了。
//
// done 只对应 delivered：processing 不能算 done（租约中的事件随时可能失败）。
func (s Status) DBStatuses() []string {
	switch s {
	case StatusPending:
		return []string{"pending"}
	case StatusReserved:
		return []string{"processing"}
	case StatusDone:
		return []string{"delivered"}
	case StatusFailed:
		return []string{"failed", "dead"}
	default:
		return nil
	}
}

// ParseStatusFilter 解析 `?status=`；空串表示不筛选。
//
// 非法值 422 而不是静默忽略：忽略会让调用方以为筛选生效了
// （例如把 `?status=resrved` 的拼写错误当成「全部作业」）。
func ParseStatusFilter(raw string) (Status, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	s := Status(v)
	if !s.Valid() {
		return "", errs.New(errs.CodePLTValidationFailed,
			"status 只能是 pending / reserved / done / failed").
			WithFields(errs.FieldError{Field: "status", Message: "不支持的状态值: " + v})
	}
	return s, nil
}

// normalizeStatus 把 outbox 的台账状态归一成契约 4 态。
//
// 未知状态（历史脏数据 / 新增的台账状态）一律归成 failed 并**保留原文**
// 在 error 里：静默归成 pending 会让一条卡死的事件看起来「马上就会跑」。
func normalizeStatus(raw string) Status {
	switch strings.TrimSpace(raw) {
	case "pending":
		return StatusPending
	case "processing":
		return StatusReserved
	case "delivered":
		return StatusDone
	case "failed", "dead":
		return StatusFailed
	default:
		return StatusFailed
	}
}

// MaxQueueFilterLen / MaxNameFilterLen 是过滤参数的长度上限。
//
// 与列宽对齐（aggregate_type / event_type 都是 VARCHAR(64)）：
// 超长的过滤值不可能命中任何行，但让它们进 SQL 只会浪费一次索引扫描。
const (
	MaxQueueFilterLen = 64
	MaxNameFilterLen  = 64
)

// ParseQueueFilter 解析 `?queue=`；空串表示不筛选。
func ParseQueueFilter(raw string) (string, error) {
	return parseTextFilter("queue", raw, MaxQueueFilterLen)
}

// parseTextFilter 校验一个自由文本过滤参数。
//
// 只去首尾空白并限长：`aggregate_type` 是 `[a-z_]` 词表，但本域不假设它
// （将来的聚合类型可能带连字符）——过滤是等值比较、走参数化，不做字符集
// 白名单不会引入注入面。
func parseTextFilter(field, raw string, maxLen int) (string, error) {
	v := strings.TrimSpace(raw)
	if len(v) > maxLen {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"%s 最多 %d 个字符（收到 %d）", field, maxLen, len(v)).
			WithFields(errs.FieldError{Field: field, Message: "过长"})
	}
	return v, nil
}

// ─────────────────────────────────────────────────────────────
// 错误
// ─────────────────────────────────────────────────────────────

// ErrJobNotFound 表示作业不存在（对外 404）。
//
// 「不是 outbox 行」与「不存在」对外同形：暴露这个差别等于提供 ID 枚举。
var ErrJobNotFound = errors.New("schedulequeue: 队列作业不存在")

// ErrJobNotRetryable 表示作业当前状态不允许重试（对外 409）。
//
// 只允许 failed / dead：见文件头「重试的语义」。
var ErrJobNotRetryable = errors.New("schedulequeue: 队列作业当前状态不允许重试")

// ─────────────────────────────────────────────────────────────
// 视图与记录
// ─────────────────────────────────────────────────────────────

// Record 是 `platform_outbox` 的一行（已按列裁剪）。
//
// 刻意**不**含 payload / claim_token / updated_at：payload 是事件内容
// （可能含用户 ID、金额），契约未声明，多回一列就多一份泄露面。
type Record struct {
	ID          uint64
	EventType   string
	Aggregate   string
	RawStatus   string
	Attempts    uint32
	NextAttempt time.Time
	LastError   string
	CreatedAt   time.Time
}

// View 是契约 `QueueJob` 的对外形状。
//
// 可空字段（error）**不带 omitempty**：客户端拿到的永远是显式 `null`。
// 所有时刻统一 UTC（数据库按 UTC 存储）。
type View struct {
	ID          string    `json:"id"`
	Queue       string    `json:"queue"`
	Name        string    `json:"name"`
	Status      string    `json:"status"`
	Attempt     uint32    `json:"attempt"`
	AvailableAt time.Time `json:"available_at"`
	Error       *string   `json:"error"`
	CreatedAt   time.Time `json:"created_at"`
}

// View 把一行记录映射为对外 DTO。
func (r *Record) View() View {
	if r == nil {
		return View{}
	}
	var errText *string
	if text := r.ErrorText(); text != "" {
		s := text
		errText = &s
	}
	return View{
		ID:          formatUint(r.ID),
		Queue:       r.Aggregate,
		Name:        r.EventType,
		Status:      string(normalizeStatus(r.RawStatus)),
		Attempt:     r.Attempts,
		AvailableAt: r.NextAttempt.UTC(),
		Error:       errText,
		CreatedAt:   r.CreatedAt.UTC(),
	}
}

// ErrorText 返回对外展示的失败原因。
//
// 两件事在这里做，而不是在 SQL 里：
//   - dead 状态补一句「重试耗尽，需人工介入」：契约没有这一档，
//     不补的话运营会把一条永远不会自动重试的记录当成「等一会儿就好」；
//   - 未知状态补一句原文：让运维看到「这条记录的状态不在预期闭集里」。
func (r *Record) ErrorText() string {
	if r == nil {
		return ""
	}
	base := strings.TrimSpace(r.LastError)
	switch strings.TrimSpace(r.RawStatus) {
	case "dead":
		const hint = "重试耗尽，需人工介入"
		if base == "" {
			return hint
		}
		return hint + "：" + base
	case "pending", "processing", "delivered", "failed":
		return base
	default:
		const hint = "未知状态"
		raw := strings.TrimSpace(r.RawStatus)
		if base == "" {
			return hint + "：" + raw
		}
		return hint + "：" + raw + "；" + base
	}
}

// formatUint 把内部 uint64 转成对外十进制字符串（契约 `id` 是 string）。
func formatUint(id uint64) string {
	if id == 0 {
		return ""
	}
	return strconv.FormatUint(id, 10)
}

// invalidf 构造 422 业务错误（本包内部使用）。
func invalidf(format string, args ...any) *errs.Error {
	return errs.Newf(errs.CodePLTValidationFailed, format, args...)
}

// fieldError 构造字段级错误。
func fieldError(field, msg string) errs.FieldError {
	return errs.FieldError{Field: field, Message: msg}
}
