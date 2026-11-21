package alerts

// Package alerts 提供平台告警（platform_alerts）的管理端查询与闭环用例。
//
// # 覆盖范围（api/openapi.yaml）
//
//	GET  /api/v1/admin/alerts                      adminListAlerts
//	POST /api/v1/admin/alerts/{id}/acknowledge     adminAcknowledgeAlert
//	POST /api/v1/admin/alerts/{id}/resolve         adminResolveAlert
//
// # 这条业务为什么存在
//
// 旧系统里「关键定时任务连续失败」「备份校验失败」「对账差异累积」只回写
// 对应任务详情的字段：运营既没有红点、也没有入口，只能靠人主动去翻任务页。
// `platform_alerts` 把这四类问题收敛成一条带生命周期的记录，
// 由管理端仪表盘的 `open_alerts` 计数暴露出来。
//
// # 状态机与两条 CHECK 约束（本域最容易踩的地方）
//
// 迁移 000044 在表上写了两条一致性约束，它们决定了**每条 UPDATE 必须写哪些列**：
//
//	ck_alert_ack_consistency
//	  (status IN ('acknowledged','resolved')) = (acknowledged_at IS NOT NULL)
//	ck_alert_resolve_consistency
//	  (status = 'resolved') = (resolved_at IS NOT NULL)
//
// 第一条约等于「一旦离开 open，`acknowledged_at` 就必须有值」。因此
//
//   - `open → acknowledged`：必须同时写 `acknowledged_at`；
//   - `open → resolved`（**跳过确认直接解决**）：也必须写 `acknowledged_at`，
//     否则 UPDATE 会被 CHECK 拒绝，表现为「关闭告警」这个动作 500。
//
// 本包按「resolve 时用 `COALESCE(acknowledged_at, <now>)` 补齐」实现，
// 保留原有的确认时刻（若已确认过），只对跳过确认的记录补一个。
// `acknowledged_by` 在跳过确认时**保持 NULL**——它是「谁点了确认」的记录，
// 补一个当前管理员会让审计误以为有人确认过。这条语义与 CHECK 不冲突
// （CHECK 只约束 `acknowledged_at`）。
//
// # 去重键（dedupe_active）与「解决后可再报」
//
// `dedupe_active` 是生成列：`status IN ('open','acknowledged')` 时等于
// `dedupe_key`，`resolved` 时变 NULL。唯一键建在它上面，于是
//
//	同类告警针对同一资源，同时只能有一条未闭环记录；
//	一旦解决，同一问题再次出现会**新建一行**（旧行保留可查）。
//
// 这是表的既有设计，本包不对此做任何推断或补偿。
//
// # 只读 + 闭环，不含「产生告警」
//
// 本批端点里没有创建告警的入口：写入方应当是巡检任务（定时对账、备份校验、
// 滞留支付扫描）。那些执行器在 Go 侧都还没有，因此当前这张表在生产上会是
// 空的。**不要**为此在 HTTP 层加一个「手工造告警」的端点——告警的价值在于
// 它来自自动巡检，手工造的记录会污染 `open_alerts` 这个健康指标。
// 已记入回执的 coordinatorTodo。
//
// # 不得返回的内容
//
// `dedupe_key` **不对外**：它把内部巡检口径拼成字符串
// （例如 `reconciliation_diffs_open:invoice:123`），暴露出去等于公开
// 巡检项的内部命名与资源编号规则。`updated_at` 同样不返回：契约没有该字段，
// 而它只反映最后一次写库时刻，对运营没有信息量。

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// 领域哨兵错误。
//
// 用哨兵而不是新增业务错误码：errs 码表不在本批边界内，而 HTTP 层需要把
// 「资源不存在」与「状态冲突」分别翻译成 404 / 409。翻译口径与
// `internal/platform/schedule`、`internal/platform/database` 一致。
var (
	// ErrAlertNotFound 表示告警不存在（404）。
	//
	// 违反「越权 404」的边界？不——本域是管理端全局资源，没有租户维度，
	// 「存在但无权读」的情形不存在；404 只表示这一行确实不在。
	ErrAlertNotFound = errors.New("alerts: 告警不存在")
	// ErrAlertConflict 表示告警当前状态不允许该操作（409）。
	ErrAlertConflict = errors.New("alerts: 告警当前状态不允许该操作")
)

// Status 是告警状态（契约 `Alert.status` 的三态闭集）。
type Status string

const (
	// StatusOpen 未处理。
	StatusOpen Status = "open"
	// StatusAcknowledged 已确认，未解决。
	StatusAcknowledged Status = "acknowledged"
	// StatusResolved 已解决（闭环）。
	StatusResolved Status = "resolved"
)

// Valid 报告状态是否在契约闭集内。
func (s Status) Valid() bool {
	switch s {
	case StatusOpen, StatusAcknowledged, StatusResolved:
		return true
	default:
		return false
	}
}

// Severity 是严重度（契约 `Alert.severity` 的三态闭集）。
type Severity string

const (
	// SeverityInfo 提示。
	SeverityInfo Severity = "info"
	// SeverityWarning 警告（表的默认值）。
	SeverityWarning Severity = "warning"
	// SeverityCritical 严重，应当优先处理。
	SeverityCritical Severity = "critical"
)

// Valid 报告严重度是否在契约闭集内。
func (s Severity) Valid() bool {
	switch s {
	case SeverityInfo, SeverityWarning, SeverityCritical:
		return true
	default:
		return false
	}
}

// Kind 是告警类型（契约 `Alert.kind` 的八态闭集）。
//
// 需要注意：**表上对 kind 没有 CHECK 约束**（迁移只约束了 status / severity）。
// 因此从库里读出的 kind 可能不在这个闭集内（写入方写错、或将来契约扩枚举
// 而迁移未跟上）。本包的对策见 `Service.List` 的注释：原样透出并记一条
// warn 日志，**不做归一**——把未知 kind 伪造成某个合法值会掩盖真正的写入
// bug，而读侧本来就不该替写入侧擦屁股。
type Kind string

const (
	// KindScheduleFailure 定时任务连续失败。
	KindScheduleFailure Kind = "schedule_failure"
	// KindBackupVerifyFailed 备份校验失败。
	KindBackupVerifyFailed Kind = "backup_verify_failed"
	// KindBackupRestoreDrillFailed 备份恢复演练失败。
	KindBackupRestoreDrillFailed Kind = "backup_restore_drill_failed"
	// KindReconciliationDiffsOpen 对账差异累积未处理。
	KindReconciliationDiffsOpen Kind = "reconciliation_diffs_open"
	// KindStuckPayments 滞留支付。
	KindStuckPayments Kind = "stuck_payments"
	// KindAckPending 幂等记录等待人工核销。
	KindAckPending Kind = "ack_pending"
	// KindQuotaExhausted 额度耗尽。
	KindQuotaExhausted Kind = "quota_exhausted"
	// KindPluginManifestTampered 插件清单被篡改。
	KindPluginManifestTampered Kind = "plugin_manifest_tampered"
)

// Valid 报告 kind 是否在契约闭集内。
func (k Kind) Valid() bool {
	switch k {
	case KindScheduleFailure, KindBackupVerifyFailed, KindBackupRestoreDrillFailed,
		KindReconciliationDiffsOpen, KindStuckPayments, KindAckPending,
		KindQuotaExhausted, KindPluginManifestTampered:
		return true
	default:
		return false
	}
}

// 解决说明的长度边界。
const (
	// ResolutionMinRunes 是解决说明的最小长度（契约 `minLength: 5`）。
	//
	// 按**字符**计而不是字节：中文一句「已扩容并复核」只有 6 个字符，
	// 按字节算会放过单字回复，按字符算则与「一句话说清」的意图一致。
	ResolutionMinRunes = 5
	// ResolutionMaxRunes 是解决说明的最大长度。
	//
	// **不是契约的 1000**：迁移 000044 的 `resolution` 列是 `VARCHAR(500)`。
	// 契约与库在这里不一致，本包取**交集**（500）——超出时在写库之前返回 422。
	//
	// 为什么不截断、也不放行：截断会让客户端以为全文已保存；放行则在严格
	// SQL 模式下变成 500（MySQL 拒绝超长值）、在非严格模式下被静默截断，
	// 两者都比「提前拒绝并说明」差。列宽与契约的差额已写入 coordinatorTodo。
	ResolutionMaxRunes = 500
)

// Record 是 `platform_alerts` 的一行（已按列裁剪）。
//
// 可空列用指针而不是零值：`acknowledged_by` 的 NULL 与 0 语义不同
// （NULL = 没确认过，0 = 一个不存在的管理员 ID，属于脏数据），
// 混用会让「跳过确认直接解决」看起来像「被 0 号管理员确认过」。
//
// `DedupeKey` 刻意**不在本结构里**：见包注释「不得返回的内容」。
type Record struct {
	// ID 是主键。
	ID uint64
	// Kind / Severity / Status 是三个枚举列（原始字符串，校验见 Service）。
	Kind     string
	Severity string
	Status   string
	// Message 是人类可读的告警内容。
	Message string
	// ResourceType / ResourceID 是关联对象（跨域只存类型名与字符串 ID）。
	ResourceType *string
	ResourceID   *string
	// AcknowledgedBy / AcknowledgedAt 是确认动作的留痕。
	AcknowledgedBy *uint64
	AcknowledgedAt *time.Time
	// ResolvedBy / ResolvedAt / Resolution 是闭环动作的留痕。
	ResolvedBy *uint64
	ResolvedAt *time.Time
	Resolution *string
	// CreatedAt 是告警产生时刻（表列非空）。
	CreatedAt time.Time
}

// StatusEnum 把原始状态转成枚举。
func (r *Record) StatusEnum() Status {
	if r == nil {
		return ""
	}
	return Status(strings.TrimSpace(r.Status))
}

// View 是契约 `Alert` 的对外形状。
//
// 字段与契约逐字对齐：id / kind / severity / status / message / created_at
// 必填；其余可空。可空字段**不带 omitempty**——客户端拿到的永远是显式
// `null` 而不是缺字段，避免「没确认」与「字段不存在」在解析层混为一谈。
//
// 所有时刻统一转 UTC：数据库按 UTC 存储（DSN `loc=UTC`），响应若带本地
// 时区偏移，前端按浏览器时区再渲染一次就会多减/多加一个时区。
type View struct {
	ID             string     `json:"id"`
	Kind           string     `json:"kind"`
	Severity       string     `json:"severity"`
	Status         string     `json:"status"`
	Message        string     `json:"message"`
	ResourceType   *string    `json:"resource_type"`
	ResourceID     *string    `json:"resource_id"`
	AcknowledgedBy *string    `json:"acknowledged_by"`
	Resolution     *string    `json:"resolution"`
	CreatedAt      time.Time  `json:"created_at"`
	ResolvedAt     *time.Time `json:"resolved_at"`
}

// View 把一行记录映射为对外 DTO。
func (r *Record) View() View {
	if r == nil {
		return View{}
	}
	var ackBy *string
	if r.AcknowledgedBy != nil {
		s := strconv.FormatUint(*r.AcknowledgedBy, 10)
		ackBy = &s
	}
	var resolvedAt *time.Time
	if r.ResolvedAt != nil {
		u := r.ResolvedAt.UTC()
		resolvedAt = &u
	}
	return View{
		ID:             strconv.FormatUint(r.ID, 10),
		Kind:           r.Kind,
		Severity:       r.Severity,
		Status:         r.Status,
		Message:        r.Message,
		ResourceType:   cloneString(r.ResourceType),
		ResourceID:     cloneString(r.ResourceID),
		AcknowledgedBy: ackBy,
		Resolution:     cloneString(r.Resolution),
		CreatedAt:      r.CreatedAt.UTC(),
		ResolvedAt:     resolvedAt,
	}
}

// cloneString 复制一个可空字符串指针。
//
// 存在的理由：DTO 会穿过 JSON 编码器与测试断言，若与领域记录共享同一个
// 指针，将来任何对记录字段的原地修改都会「穿透」到已发出的响应对象上。
// 代价是一次分配，收益是消除别名。
func cloneString(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// Filter 是列表筛选条件；零值表示不筛。
type Filter struct {
	// Status 为空表示不按状态筛。
	Status Status
	// Severity 为空表示不按严重度筛。
	Severity Severity
}

// ParseStatusFilter 解析 `?status=`；空串表示不筛选。
//
// 非法值返回 422 而不是静默忽略：忽略会让调用方以为筛选生效了
// （例如把 `?status=opne` 的拼写错误当成「全部告警」）。
func ParseStatusFilter(raw string) (Status, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	s := Status(v)
	if !s.Valid() {
		return "", errs.New(errs.CodePLTValidationFailed,
			"status 只能是 open / acknowledged / resolved").
			WithFields(errs.FieldError{Field: "status", Message: "不支持的状态值: " + v})
	}
	return s, nil
}

// ParseSeverityFilter 解析 `?severity=`；空串表示不筛选。
func ParseSeverityFilter(raw string) (Severity, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	s := Severity(v)
	if !s.Valid() {
		return "", errs.New(errs.CodePLTValidationFailed,
			"severity 只能是 info / warning / critical").
			WithFields(errs.FieldError{Field: "severity", Message: "不支持的严重度: " + v})
	}
	return s, nil
}

// ValidateResolution 校验解决说明，返回去掉首尾空白后的值。
//
// 校验顺序（全部在写库之前）：
//  1. 去首尾空白后不得为空；
//  2. 字符数在 `ResolutionMinRunes..ResolutionMaxRunes` 之间。
//
// 不做任何截断：被截掉的那半句话可能正是「为什么这个问题可以关闭」。
func ValidateResolution(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	n := len([]rune(v))
	if n == 0 {
		return "", errs.New(errs.CodePLTValidationFailed, "resolution 不能为空").
			WithFields(errs.FieldError{Field: "resolution", Message: "不能为空"})
	}
	if n < ResolutionMinRunes {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"resolution 至少 %d 个字符（当前 %d）", ResolutionMinRunes, n).
			WithFields(errs.FieldError{
				Field:   "resolution",
				Message: "过短，请说明处理依据与结果",
			})
	}
	if n > ResolutionMaxRunes {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"resolution 最多 %d 个字符（当前 %d）", ResolutionMaxRunes, n).
			WithFields(errs.FieldError{
				Field:   "resolution",
				Message: "过长，请精简后重试",
			})
	}
	return v, nil
}

// Repository 是告警台账的持久化契约，由 `cmd/adapter` 实现。
//
// 所有方法的上限/偏移都由调用方校验过（limit 1..100，offset ≥ 0），
// 实现只负责执行。返回的 `Record` 必须只含 `Record` 声明的列
// （**不得**选 `dedupe_key` 与 `updated_at`，见包注释）。
type Repository interface {
	// List 按筛选条件分页取告警，按 `created_at DESC, id DESC` 排序。
	List(ctx context.Context, f Filter, limit, offset int) ([]Record, error)
	// Count 统计条数，WHERE 必须与 List 逐字一致。
	Count(ctx context.Context, f Filter) (int, error)
	// Get 按 id 取一条；不存在返回 ErrAlertNotFound。
	//
	// **只有「查不到」才返回 ErrAlertNotFound**：DB 故障原样上抛，
	// 由 HTTP 层归一成 500——把故障报成 404 会让运营以为告警被删了。
	Get(ctx context.Context, id uint64) (*Record, error)
	// Acknowledge 把**处于 open** 的告警推进到 acknowledged。
	//
	// 必须是条件更新（`WHERE id=? AND status='open'`）：返回 false 表示
	// 状态已被别人推进（或已是 acknowledged / resolved），调用方据此返回 409。
	// 同时必须写 `acknowledged_at`，否则触发 `ck_alert_ack_consistency`。
	Acknowledge(ctx context.Context, id, adminID uint64, at time.Time) (bool, error)
	// Resolve 把**未闭环**（open / acknowledged）的告警推进到 resolved。
	//
	// 条件更新（`WHERE id=? AND status IN ('open','acknowledged')`）：
	// 返回 false 表示已闭环或状态被改动。
	//
	// 实现**必须**用 `COALESCE(acknowledged_at, ?)` 补齐确认时刻：
	// 直接从 open 关闭时 `acknowledged_at` 仍是 NULL，而
	// `ck_alert_ack_consistency` 要求 resolved 状态下它非空。漏掉这一步
	// 会让「关闭告警」在碰到「未确认」的记录时稳定失败。
	Resolve(ctx context.Context, id, adminID uint64, resolution string, at time.Time) (bool, error)
}
