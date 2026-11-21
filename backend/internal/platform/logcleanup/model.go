package logcleanup

// 本文件是「运行日志清理」两个管理端端点的领域模型与校验规则。
//
// # 覆盖范围（api/openapi.yaml）
//
//	GET  /api/v1/admin/log_cleanups     adminListLogCleanups
//	POST /api/v1/admin/log_cleanups     adminCreateLogCleanup（202 / 409）
//
// # 存储：复用通用后台任务表
//
// 清理是**异步**操作（大表 DELETE 可能持续几分钟），契约也把它声明成
// `BackgroundTask` 的扩展（`LogCleanup` = `allOf: [BackgroundTask, {...}]`）。
// 因此两个端点都落在 `platform_background_tasks`，`kind = 'log_cleanup'`：
//
//	payload_json = {"channel":"activity","before":"2026-10-01T00:00:00Z","dry_run":true}
//	result_json  = {"deleted_rows":1234,"capacity_guard_passed":true}
//
// 为什么把 channel / before 放进 payload 而不是建一张 log_cleanups 表：
// 任务的生命周期（pending → running → completed/failed）与其它异步任务完全
// 相同，只多两个输入参数与两个输出字段。建专表会让「我的异步任务」查询
// 退化成 UNION，而各域的 worker 也要学两套状态机。
//
// # channel 是闭集，且由代码映射到确定的表
//
// 清理是**破坏性**操作。若 channel 是自由字符串、由服务层拼表名，那么
// 一个拼写错误（或恶意输入）就能让 DELETE 落到任何表上。因此：
//
//   - channel 只接受 6 个登记值（见 channels），其余一律 422；
//   - 表名与时间列由**代码常量**给出，绝不来自请求；
//   - `all_db` **不支持**：旧库的「全部数据库日志」会一次删多张表，
//     与「容量守卫 + 分通道归档」的运维节奏冲突，且失败后无法判断
//     哪张表删到一半。要全量清理就按通道逐个提交。
//
// # 时间列不是统一的 created_at
//
// `identity_admin_login_logs` 的语义时间列是 `logged_at`（登录尝试时刻），
// `created_at` 只是行写入时刻（批量补录时会与 logged_at 差很远）。
// 用错列会把「刚补录的历史登录记录」当成新数据保留，或把新记录当成旧数据删除。
//
// # 为什么 `dry_run` 默认 true
//
// 契约的默认值就是 true。旧库的注释写得很直白：「默认预览、显式执行」。
// 一次误点不该删掉生产日志——预览能看到「会删多少行」，执行才有代价。
//
// # 执行器未接入时的行为（必须如实反映）
//
//   - `dry_run = true`：**同步**统计待删行数（一条 COUNT，只读），任务
//     直接 completed 并写入真实的 `deleted_rows`。这不是桩——它给运营的
//     就是「这次清理会删多少行」这个真实答案。
//   - `dry_run = false`：真删需要执行器（分批 DELETE + binlog 限速 +
//     归档前置校验）。当前没有，因此任务创建后被认领并标记失败，
//     失败原因写明「执行器未接入」。**绝不**在请求线程里直接 DELETE：
//     那会在 HTTP 超时后留下「删到一半」的表，且没有任何审计与容量前置。

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// Channel 是清理通道（契约 `LogCleanup.channel`）。
//
// 闭集，理由见文件头「channel 是闭集」。
type Channel string

const (
	// ChannelActivity 业务审计日志（platform_activity_logs）。
	//
	// 表名带 `platform_` 前缀是本库的命名约定；channel 取值沿用旧库
	// 运营熟悉的短名（`activity`），映射在 channels 里完成。
	ChannelActivity Channel = "activity"
	// ChannelAdminLogin 管理员登录日志（identity_admin_login_logs）。
	ChannelAdminLogin Channel = "admin_login"
	// ChannelAPI 开放 API 调用记录（identity_api_call_logs）。
	ChannelAPI Channel = "api"
	// ChannelSMS 短信投递日志（notification_message_logs，channel='sms'）。
	ChannelSMS Channel = "sms"
	// ChannelEmail 邮件投递日志（notification_message_logs，channel='email'）。
	ChannelEmail Channel = "email"
	// ChannelScheduleRun 调度执行日志（platform_schedule_run_logs）。
	ChannelScheduleRun Channel = "schedule_run"
)

// ChannelSpec 是一个清理通道的物理落点。
//
// 字段导出：适配器（`cmd/adapter`）要用它拼表名与时间列。这是**唯一**
// 允许把表名带出本包的方式——值为代码常量，不可能来自请求。
type ChannelSpec struct {
	// Table 是目标表名（代码常量，绝不来自请求）。
	Table string
	// TimeColumn 是判定「早于 before」的时间列。
	TimeColumn string
	// FilterColumn / FilterValue 非空时附加一个等值条件
	// （notification_message_logs 用 channel 列区分短信与邮件）。
	FilterColumn string
	FilterValue  string
	// Label 是中文名（错误文案与日志用）。
	Label string
}

// channels 是 channel → 物理落点 的唯一映射。
//
// 用 map 而不是 switch：新增通道只改一处，且 `Valid` / `Spec` / `Label`
// 共用同一份数据，不会出现「Valid 认了但映射没加」的死角。
var channels = map[Channel]ChannelSpec{
	ChannelActivity: {
		Table: "platform_activity_logs", TimeColumn: "created_at",
		Label: "业务审计日志",
	},
	ChannelAdminLogin: {
		Table: "identity_admin_login_logs", TimeColumn: "logged_at",
		Label: "管理员登录日志",
	},
	ChannelAPI: {
		Table: "identity_api_call_logs", TimeColumn: "created_at",
		Label: "开放 API 调用记录",
	},
	ChannelSMS: {
		Table: "notification_message_logs", TimeColumn: "created_at",
		FilterColumn: "channel", FilterValue: "sms",
		Label: "短信日志",
	},
	ChannelEmail: {
		Table: "notification_message_logs", TimeColumn: "created_at",
		FilterColumn: "channel", FilterValue: "email",
		Label: "邮件日志",
	},
	ChannelScheduleRun: {
		Table: "platform_schedule_run_logs", TimeColumn: "created_at",
		Label: "调度执行日志",
	},
}

// Valid 报告通道是否在登记集合内。
func (c Channel) Valid() bool {
	_, ok := channels[c]
	return ok
}

// Spec 返回通道的物理落点。
//
// 第二个返回值表示是否登记过：未登记的通道**不得**被拼进任何 SQL。
func (c Channel) Spec() (ChannelSpec, bool) {
	s, ok := channels[c]
	return s, ok
}

// Label 返回中文名（未登记时回落到原始值）。
func (c Channel) Label() string {
	if s, ok := channels[c]; ok {
		return s.Label
	}
	return string(c)
}

// ParseChannel 解析并校验 channel。
//
// 空串与未知值都是 422：**不接受**「空 = 全部通道」。一次清理多个通道
// 会让失败后的影响面无法界定（见文件头）。
func ParseChannel(raw string) (Channel, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", errInvalid("channel", "必须指定清理通道")
	}
	c := Channel(v)
	if !c.Valid() {
		return "", errInvalid("channel",
			"不支持的清理通道（可选："+knownChannelList()+"）")
	}
	return c, nil
}

// knownChannelList 返回登记通道的稳定列表（错误文案用）。
//
// 手写顺序而不是遍历 map：map 遍历随机，同一个错误每次文案不同，
// 前端快照测试与用户看到的提示都会飘。
func knownChannelList() string {
	return "activity / admin_login / api / sms / email / schedule_run"
}

// TaskKindLogCleanup 是任务类型（与 `background.KindLogCleanup` 同值）。
//
// 不直接引用 background 包的常量：本域的 SQL 与筛选用的是**字面量**
// `'log_cleanup'`，若常量与字面量分叉，任务会「建了但列表查不到」。
// 用 `const` + 编译期断言（TestTaskKindMatchesBackground）把两者钉在一起。
const TaskKindLogCleanup = "log_cleanup"

// ─────────────────────────────────────────────────────────────
// 容量守卫
// ─────────────────────────────────────────────────────────────

// CapacityGuardBytes 是容量守卫阈值（2 GiB，与旧库
// `db:logs:capacity-guard --threshold-mb=2048` 的默认值一致）。
//
// 超阈值时**拒绝执行**（409），要求先归档：在已经很大的表上做全表 DELETE
// 会产生与行数成正比的 binlog，并长时间持有行锁——那正是「清理日志导致
// 业务写入超时」的经典事故。
//
// 写成常量而不是读配置：`log_archive` 组的键闭集（settings 域）里没有
// 「容量阈值」这一项，加键会改另一个域的校验规则。改成可配置需要一个
// 产品决策（阈值是运维参数还是系统设置），已记入 coordinatorTodo。
const CapacityGuardBytes uint64 = 2 << 30

// ─────────────────────────────────────────────────────────────
// 错误
// ─────────────────────────────────────────────────────────────

// ErrCapacityGuard 表示目标表超过容量阈值，拒绝执行（对外 409）。
var ErrCapacityGuard = errors.New("logcleanup: 目标表超过容量阈值，请先归档")

// ErrTaskNotFound 表示清理任务不存在（对外 404）。
var ErrTaskNotFound = errors.New("logcleanup: 清理任务不存在")

// errInvalid 是本域的 422 工厂。
func errInvalid(field, detail string) error {
	return errs.New(errs.CodePLTValidationFailed, detail).
		WithFields(errs.FieldError{Field: field, Message: detail})
}

// ─────────────────────────────────────────────────────────────
// 视图
// ─────────────────────────────────────────────────────────────

// Row 是仓储层返回的一行**原始**任务（payload / result 未解码）。
//
// 解码放在域层（`Row.Record`）而不是适配器：payload/result 的字段语义
// 属于领域知识，适配器只负责扫描与传递字节。若适配器解码，两处
// （适配器 + 域）就会各有一份 struct，字段漂移时不会报错。
type Row struct {
	ID              uint64
	Status          string
	ProgressPercent uint8
	Error           string
	CreatedAt       time.Time
	FinishedAt      *time.Time
	Payload         json.RawMessage
	Result          json.RawMessage
}

// Record 把一行原始任务解码成领域记录。
//
// payload 损坏时 channel 为空、before 为零值、dryRun 为 false——列表仍显示
// 这条任务（ID / 状态 / 时间都在），而不是整页 500。
func (r *Row) Record() Record {
	if r == nil {
		return Record{}
	}
	channel, before, dryRun, _ := decodePayload(r.Payload)
	deleted, guard := decodeResult(r.Result)
	return Record{
		ID:                  r.ID,
		Status:              r.Status,
		ProgressPercent:     r.ProgressPercent,
		Error:               r.Error,
		CreatedAt:           r.CreatedAt,
		FinishedAt:          r.FinishedAt,
		Channel:             channel,
		Before:              before,
		DryRun:              dryRun,
		DeletedRows:         deleted,
		CapacityGuardPassed: guard,
	}
}

// Record 是 `platform_background_tasks` 里一条 log_cleanup 任务（已解码）。
//
// 字段是本域从 payload/result 里**显式解析**出来的子集：
// 不解码整个 JSON，也不把未知键透出——payload/result 是 worker 的
// 自由字段，里面可能放内部参数。
type Record struct {
	ID              uint64
	Status          string
	ProgressPercent uint8
	Error           string
	CreatedAt       time.Time
	FinishedAt      *time.Time
	// Channel / Before / DryRun 来自 payload_json。
	Channel Channel
	Before  time.Time
	DryRun  bool
	// DeletedRows / CapacityGuardPassed 来自 result_json；未完成时为 nil。
	DeletedRows         *uint64
	CapacityGuardPassed *bool
}

// View 是契约 `LogCleanup` 的对外形状（BackgroundTask + 4 字段）。
//
// 可空字段**不带 omitempty**：客户端拿到的永远是显式 `null`，
// 避免「还没结果」与「字段不存在」在解析层混为一谈。
type View struct {
	ID              string     `json:"id"`
	Kind            string     `json:"kind"`
	Status          string     `json:"status"`
	ProgressPercent uint8      `json:"progress_percent"`
	Error           *string    `json:"error"`
	CreatedAt       time.Time  `json:"created_at"`
	FinishedAt      *time.Time `json:"finished_at"`

	Channel             string    `json:"channel"`
	Before              time.Time `json:"before"`
	DeletedRows         *uint64   `json:"deleted_rows"`
	CapacityGuardPassed *bool     `json:"capacity_guard_passed"`
	// DryRun 不在契约里，但**必须**回传：不做预览的清理与只做预览的清理
	// 在列表里长得一模一样，运营会分不清哪一条真的删过数据。
	// 这是契约缺口，已记入 coordinatorTodo。
	DryRun bool `json:"dry_run"`
}

// View 把一条记录映射为对外 DTO。
func (r *Record) View() View {
	if r == nil {
		return View{}
	}
	var errText *string
	if r.Error != "" {
		s := r.Error
		errText = &s
	}
	var finished *time.Time
	if r.FinishedAt != nil {
		u := r.FinishedAt.UTC()
		finished = &u
	}
	var deleted *uint64
	if r.DeletedRows != nil {
		v := *r.DeletedRows
		deleted = &v
	}
	var guard *bool
	if r.CapacityGuardPassed != nil {
		v := *r.CapacityGuardPassed
		guard = &v
	}
	return View{
		ID:                  formatID(r.ID),
		Kind:                TaskKindLogCleanup,
		Status:              r.Status,
		ProgressPercent:     r.ProgressPercent,
		Error:               errText,
		CreatedAt:           r.CreatedAt.UTC(),
		FinishedAt:          finished,
		Channel:             string(r.Channel),
		Before:              r.Before.UTC(),
		DeletedRows:         deleted,
		CapacityGuardPassed: guard,
		DryRun:              r.DryRun,
	}
}

// formatID 把内部 uint64 转成对外十进制字符串（契约 `id` 是 string）。
func formatID(id uint64) string {
	if id == 0 {
		return ""
	}
	return strconv.FormatUint(id, 10)
}

// ─────────────────────────────────────────────────────────────
// payload / result 编解码
// ─────────────────────────────────────────────────────────────

// payload 是写进 `payload_json` 的结构。
//
// 字段名带 op 前缀不符本域需要（kind 已经区分了任务类型），但保留 `op`
// 与 database 域一致，便于将来把「日志清理」拆成多种子操作时平滑扩展。
type payload struct {
	Op      string `json:"op"`
	Channel string `json:"channel"`
	Before  string `json:"before"`
	DryRun  bool   `json:"dry_run"`
}

// payloadOp 是本域写入的 op 值。
//
// 读路径用它做**二次过滤**：`kind='log_cleanup'` 目前只有本域写入，
// 但一个 kind 被两个域共用时（database 域的 db_backup 就是），
// 没有 op 条件的列表会把别的子类型混进来。
const payloadOp = "log_cleanup"

// encodePayload 生成 payload JSON。
//
// `before` 存 RFC 3339 字符串：JSON 数字会被不同驱动落成不同精度，
// 而字符串在 MySQL 各版本上都稳定（与 database 域同一口径）。
func encodePayload(channel Channel, before time.Time, dryRun bool) (json.RawMessage, error) {
	raw, err := json.Marshal(payload{
		Op:      payloadOp,
		Channel: string(channel),
		Before:  before.UTC().Format(time.RFC3339),
		DryRun:  dryRun,
	})
	if err != nil {
		return nil, fmt.Errorf("logcleanup: 序列化任务参数失败: %w", err)
	}
	return raw, nil
}

// decodePayload 从 payload JSON 里取出本域需要的三个字段。
//
// 解析失败**不报错**，返回零值 + false：一条历史任务的 payload 损坏时，
// 列表仍应显示它（有 ID / 状态 / 时间），而不是整个列表 500。
// 调用方据此把 channel 显示为空、before 显示为零值。
func decodePayload(raw json.RawMessage) (channel Channel, before time.Time, dryRun, ok bool) {
	if len(raw) == 0 {
		return "", time.Time{}, false, false
	}
	var p payload
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", time.Time{}, false, false
	}
	if p.Op != "" && p.Op != payloadOp {
		// 不是本域的任务：读路径不该返回它（SQL 已按 kind 过滤，
		// 这一层是防御性判断）。
		return "", time.Time{}, false, false
	}
	channel = Channel(strings.TrimSpace(p.Channel))
	before, _ = time.Parse(time.RFC3339, strings.TrimSpace(p.Before))
	return channel, before, p.DryRun, true
}

// result 是写进 `result_json` 的结构。
type result struct {
	DeletedRows         uint64 `json:"deleted_rows"`
	CapacityGuardPassed bool   `json:"capacity_guard_passed"`
}

// encodeResult 生成 result JSON。
func encodeResult(deletedRows uint64, guardPassed bool) (json.RawMessage, error) {
	raw, err := json.Marshal(result{
		DeletedRows:         deletedRows,
		CapacityGuardPassed: guardPassed,
	})
	if err != nil {
		return nil, fmt.Errorf("logcleanup: 序列化任务结果失败: %w", err)
	}
	return raw, nil
}

// decodeResult 从 result JSON 里取出两个字段；未完成的任务返回 nil。
func decodeResult(raw json.RawMessage) (*uint64, *bool) {
	if len(raw) == 0 {
		return nil, nil
	}
	var r result
	if err := json.Unmarshal(raw, &r); err != nil {
		// 结果损坏：保留任务本身，结果字段输出 null（而不是 0 / false）。
		// 0 行与「未知」在运维判断上是相反的结论。
		return nil, nil
	}
	deleted := r.DeletedRows
	guard := r.CapacityGuardPassed
	return &deleted, &guard
}
