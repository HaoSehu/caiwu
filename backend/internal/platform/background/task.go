// Package background 提供通用后台任务（platform_background_tasks）的领域层。
//
// # 解决什么问题
//
// 契约里的多个「异步操作」端点（插件扫描 / 插件升级 / 数据库备份 / 日志清理 /
// 媒体迁移）都以 202 受理并返回同一个 `BackgroundTask` 形状，但此前没有落点：
// 任务状态只能存在进程内存或 Redis，重启即丢，也无法回答「昨天那次备份到底
// 成功没有」。本包把「创建 → 排队 → 运行 → 完成/失败」这条生命周期收敛成
// 一个领域模型 + 一个用例集，各域只提供 kind 与 payload，不各写一套状态机。
//
// # 状态机
//
//	pending ──Claim──▶ running ──Complete──▶ completed
//	                     └──────Fail──────▶ failed
//
// 转移**全部**带前置状态条件（SQL 的 `WHERE status = ...`）：
//
//   - `Claim` 只在 pending 上生效 → 两个 worker 同时抢同一条时只有一个能拿到
//     1 行，另一个拿到 0 行。这是「任务不被重复执行」的唯一手段；
//   - `Progress` / `Complete` / `Fail` 只在 running 上生效 → 已结束的任务
//     不会被迟到的 worker 写回进度或改写终态（否则「失败」会被覆盖成「完成」，
//     告警与重试判断全部失真）；
//   - `finished_at` 与终态在**同一条 UPDATE** 里写（表上有 CHECK 约束保证
//     「终态 ⟺ finished_at 非空」）。
//
// # 去重语义（必须知道的一条 schema 事实）
//
// 表上的唯一键建在生成列 `dedupe_active` 上：
//
//	CASE WHEN status IN ('pending','running')
//	     THEN CONCAT(COALESCE(dedupe_key,''), ':', kind)
//	     ELSE NULL END
//
// 注意 COALESCE 把 NULL 折叠成空串：**没有 dedupe_key 时生成值是 `:kind`，
// 而不是 NULL**。也就是说，当前 schema 下「不传去重键」并不等于「不去重」，
// 而是「同一 kind 同时只允许一个未完成任务」。本包按 schema 的实际行为实现
// （注释与实现不得各说一套），并把这条差异记入回执的 coordinatorTodo——
// 若产品要的是「NULL 表示不去重」，迁移里应改成
// `CASE WHEN status IN ('pending','running') AND dedupe_key IS NOT NULL ...`。
//
// 在现有 schema 下，Create 撞唯一键时会**复用**同 key 的未完成任务并原样返回，
// 调用方拿到的 Task.ID 与 kind 都可用；若该任务已经在 running，后续 Claim
// 会返回 ErrNotPending，worker 因此不会重复执行。
//
// # 与其它层的边界
//
//   - 本包是 platform 下的横切能力：**不 import 任何业务域**，也不含 HTTP 层。
//   - 持久化在 `cmd/adapter/background_tasks.go`，SQL 在
//     `db/queries/platform/background_tasks.sql`（sqlc 生成）。
//   - 错误口径：入参问题用 `errs`（422），状态冲突用本包的哨兵错误
//     （ErrNotPending / ErrNotRunning），「不存在」用 ErrTaskNotFound（404）。
//     哨兵错误由将来的 HTTP 层翻译成 problem+json，领域层不依赖 net/http。
//
// # 不得写入的内容
//
// payload / result 会原样落库，运维与排障人员可以直接查询。**密钥、令牌、
// 密码、身份证号、银行卡号等不得写入这两个字段**——需要引用凭据时只存
// 凭据的标识（如 key id），由执行方按标识自行解析。
package background

import (
	"encoding/json"
	"strconv"
	"time"
)

// TaskKind 是任务类型。关闭集合，原因见包注释「为什么拼错必须 422」。
//
// 新增类型必须同时做两件事：① 在此登记；② 让对应域的 worker 按该 kind 轮询。
// 只做①会创建一条永远没人认领的任务，表现为「点了没反应」。
type TaskKind string

const (
	// KindPluginScan 插件清单扫描（对照磁盘与数据库，发现篡改）。
	KindPluginScan TaskKind = "plugin_scan"
	// KindPluginUpgrade 插件升级（升级前后校验清单指纹）。
	KindPluginUpgrade TaskKind = "plugin_upgrade"
	// KindDBBackup 数据库备份。
	KindDBBackup TaskKind = "db_backup"
	// KindLogCleanup 日志清理。
	KindLogCleanup TaskKind = "log_cleanup"
	// KindMediaMigration 媒体文件迁移（本地 ↔ 对象存储）。
	KindMediaMigration TaskKind = "media_migration"
)

// Valid 报告任务类型是否在登记集合内。
func (k TaskKind) Valid() bool {
	switch k {
	case KindPluginScan, KindPluginUpgrade, KindDBBackup, KindLogCleanup, KindMediaMigration:
		return true
	default:
		return false
	}
}

// TaskStatus 是任务状态，对应表上的 `ck_bg_status` 闭集。
type TaskStatus string

const (
	// StatusPending 已创建，等待 worker 认领。
	StatusPending TaskStatus = "pending"
	// StatusRunning 已被某个 worker 认领，执行中。
	StatusRunning TaskStatus = "running"
	// StatusCompleted 成功完成（finished_at 非空）。
	StatusCompleted TaskStatus = "completed"
	// StatusFailed 失败（finished_at 非空，error 记录原因）。
	StatusFailed TaskStatus = "failed"
)

// Valid 报告状态是否合法。
func (s TaskStatus) Valid() bool {
	switch s {
	case StatusPending, StatusRunning, StatusCompleted, StatusFailed:
		return true
	default:
		return false
	}
}

// Active 报告任务是否仍处于「未完成」阶段（pending / running）。
//
// 与表的生成列 dedupe_active 的判定条件逐字对应：只有这两种状态参与去重。
func (s TaskStatus) Active() bool {
	return s == StatusPending || s == StatusRunning
}

// Terminal 报告任务是否已进入终态（completed / failed）。
func (s TaskStatus) Terminal() bool {
	return s == StatusCompleted || s == StatusFailed
}

// ActorType 是任务发起方类型，对应表上的 `ck_bg_creator_type` 闭集。
type ActorType string

const (
	// ActorAdmin 管理端员工。
	ActorAdmin ActorType = "admin"
	// ActorClient 会员。
	ActorClient ActorType = "client"
	// ActorSystem 系统内部（进程启动自检、事件驱动的后续动作）。
	ActorSystem ActorType = "system"
	// ActorScheduler 定时调度器。
	ActorScheduler ActorType = "scheduler"
)

// Valid 报告发起方类型是否合法。
func (t ActorType) Valid() bool {
	switch t {
	case ActorAdmin, ActorClient, ActorSystem, ActorScheduler:
		return true
	default:
		return false
	}
}

// Actor 是一次任务操作的发起方。
//
// ID 的语义按类型区分，且**必须自洽**（见 Validate）：
// admin / client 对应真实账号 ID；system / scheduler 必须为 0——
// 给系统主体填一个真实管理员 ID，审计里就会出现「系统以某人身份发起」的
// 假记录，责任无法追溯。
type Actor struct {
	Type ActorType
	// ID 客户为会员 ID，员工为管理员 ID，system / scheduler 为 0
	ID uint64
}

// Validate 校验发起方自洽。
func (a Actor) Validate() error {
	if !a.Type.Valid() {
		return invalidf("未知的任务发起方类型 %q", string(a.Type)).
			WithFields(fieldError("actor_type", "未知的发起方类型"))
	}
	switch a.Type {
	case ActorAdmin, ActorClient:
		if a.ID == 0 {
			return invalidf("%s 发起方的账号 ID 不能为 0（无法审计是谁发起的）", string(a.Type)).
				WithFields(fieldError("actor_id", "不能为 0"))
		}
	case ActorSystem, ActorScheduler:
		if a.ID != 0 {
			return invalidf("%s 发起方不得携带账号 ID（收到 %d），否则审计里会出现冒名记录",
				string(a.Type), a.ID).
				WithFields(fieldError("actor_id", "系统主体不得携带账号 ID"))
		}
	default:
		// 已由 Valid() 拦下；此处显式兜底让 exhaustive 满意，
		// 同时防止将来新增枚举值却忘了在本 switch 里给规则。
		return invalidf("未知的任务发起方类型 %q", string(a.Type)).
			WithFields(fieldError("actor_type", "未知的发起方类型"))
	}
	return nil
}

// Task 是一次后台任务的领域模型。
//
// 字段与 `platform_background_tasks` 一一对应；`Payload` / `Result` 保存
// 各域自定义的 JSON（不解析、不改写，原样存取）。
type Task struct {
	ID uint64
	// Kind 是任务类型（决定谁来执行）
	Kind TaskKind
	// Status 是生命周期状态
	Status TaskStatus
	// ProgressPercent 是进度 0..100（终态恒为 100 或保持失败时的值）
	ProgressPercent uint8
	// Payload 是任务输入参数（payload_json）。nil 表示未提供。
	//
	// **读路径限制**：当前 sqlc 生成的两条读查询（Get / List）没有选取
	// payload_json 列，因此它们返回的 Task.Payload 恒为 nil；只有 Create
	// 的返回值带回入参快照。worker 要按 payload 执行任务，需要先补齐
	// `GetBackgroundTask` 的列并重新生成（见回执 coordinatorTodo）。
	Payload json.RawMessage
	// Result 是任务输出（result_json），完成时写入；失败时为 nil。
	Result json.RawMessage
	// Error 是失败原因（最长 500 字符，成功时为空）
	Error string
	// DedupeKey 是去重键（空表示未提供，语义见包注释）
	DedupeKey string
	// CreatedByType / CreatedByID 是发起方（跨域只存 ID）
	CreatedByType ActorType
	CreatedByID   uint64
	// StartedAt 是 worker 认领时刻；pending 时为 nil
	StartedAt *time.Time
	// FinishedAt 是进入终态的时刻；未结束时为 nil
	FinishedAt *time.Time
	// CreatedAt 是创建时刻（以数据库写入值为准）
	CreatedAt time.Time
}

// Actor 返回任务发起方。
func (t *Task) Actor() Actor {
	if t == nil {
		return Actor{}
	}
	return Actor{Type: t.CreatedByType, ID: t.CreatedByID}
}

// OwnedBy 报告任务是否由 a 发起。
//
// HTTP 层据此实现「越权一律 404」：他人发起的任务与不存在的任务**响应必须
// 同形**，否则可以通过 ID 枚举出「哪些任务存在」。system / scheduler 的 ID
// 恒为 0，因此同类系统主体互相可见——系统主体本就是一个整体，没有「谁」。
func (t *Task) OwnedBy(a Actor) bool {
	if t == nil {
		return false
	}
	return t.CreatedByType == a.Type && t.CreatedByID == a.ID
}

// TaskView 是契约 `BackgroundTask` 的对外形状（api/openapi.yaml）。
//
// 字段与契约逐字对齐：id / kind / status / created_at 必填；
// progress_percent 可选（恒输出 0..100）；error / finished_at 显式可空，
// 因此用指针且**不带 omitempty**——客户端拿到的永远是 `null` 而不是缺字段。
//
// 不含 payload / result：它们可能包含各域的内部参数，契约也未声明。
type TaskView struct {
	ID              string     `json:"id"`
	Kind            string     `json:"kind"`
	Status          string     `json:"status"`
	ProgressPercent uint8      `json:"progress_percent"`
	Error           *string    `json:"error"`
	CreatedAt       time.Time  `json:"created_at"`
	FinishedAt      *time.Time `json:"finished_at"`
}

// View 把领域模型映射为对外 DTO。
//
// 时间统一转 UTC：数据库按 UTC 存储（DSN `loc=UTC`），响应若带本地时区偏移，
// 前端按浏览器时区再渲染一次就会多减/多加一个时区。
func (t *Task) View() TaskView {
	if t == nil {
		return TaskView{}
	}
	var errText *string
	if t.Error != "" {
		s := t.Error
		errText = &s
	}
	var finished *time.Time
	if t.FinishedAt != nil {
		u := t.FinishedAt.UTC()
		finished = &u
	}
	return TaskView{
		ID:              strconv.FormatUint(t.ID, 10),
		Kind:            string(t.Kind),
		Status:          string(t.Status),
		ProgressPercent: t.ProgressPercent,
		Error:           errText,
		CreatedAt:       t.CreatedAt.UTC(),
		FinishedAt:      finished,
	}
}
