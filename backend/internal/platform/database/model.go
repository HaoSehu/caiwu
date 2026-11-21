// Package database 提供管理端「数据库运维」域的领域模型与用例。
//
// # 覆盖范围（api/openapi.yaml）
//
//	GET  /api/v1/admin/database/status                          adminGetDatabaseStatus
//	POST /api/v1/admin/database/optimizations                   adminCreateDatabaseOptimization
//	GET  /api/v1/admin/database/backups                         adminListDatabaseBackups
//	POST /api/v1/admin/database/backups                         adminCreateDatabaseBackup
//	POST /api/v1/admin/database/backups/{id}/verify             adminVerifyDatabaseBackup
//	POST /api/v1/admin/database/backups/{id}/restore_drill      adminRestoreDrillDatabaseBackup
//	GET  /api/v1/admin/database/backups/{id}/download           adminDownloadDatabaseBackup
//
// # 三类异步任务共用一个 kind，靠 payload 的 op 区分
//
// `platform_background_tasks.kind` 是平台级闭集，`background.Create` 会拒绝
// 未登记的 kind；未登记的 kind 也永远没有 worker 认领。本批不改
// `internal/platform/background`，因此备份 / 优化 / 恢复演练三类任务都落在
// `kind = 'db_backup'` 上，用 `payload_json.op` 区分（值见 Op* 常量）。
//
// 这条选择有一个必须由本包自己兜住的后果：**任何「这是不是一次备份」的判断
// 都必须带 op 条件**。仓储层的三条读查询（`db/queries/platform/database.sql`）
// 已经带上；`TaskRecord.Op()` 是应用层的第二道检查。
//
// # 幂等与单飞
//
//   - **单飞**（`FindActiveTask`）：备份、OPTIMIZE、恢复演练都会长时间占用
//     IO，且 OPTIMIZE 与 mysqldump 的快照互相干扰，因此同一时刻只允许一个
//     未完成的数据库维护任务。表上的 `uk_dedupe_active` 只对「同 kind + 同
//     dedupe_key」生效，三类任务共用 kind 却各用不同 key，唯一键拦不住
//     跨 op 并发——这条查询是唯一的拦截点。
//   - **幂等**（`FindByDedupe`）：恢复演练按契约要求 `Idempotency-Key`，
//     同键重放返回首次创建的任务，不产生第二条演练。
//
// # 执行器尚未接入（本批的真实状态，必须如实反映）
//
// 真正的 `mysqldump` 导出、`OPTIMIZE TABLE` 与「恢复到临时库做行数比对」
// 都需要一个 worker 进程与文件/对象存储，本批没有。因此三类任务在创建后
// **立即由本服务认领并标记失败**，失败原因写明「执行器未接入」：
//
//	Create → Claim → Fail("执行器未接入…")
//
// 这样做的三个理由：
//
//  1. **不能留 pending**：`FindActiveTask` 会把一条永远没人认领的 pending
//     当成「正在执行」，从此所有备份 / 优化 / 演练请求都被 409 拒绝——
//     一次点击把功能永久锁死。终态任务不参与单飞。
//  2. **不能假装成功**：没有文件却返回 completed，运维会以为「有备份」，
//     而恢复演练永远拿不到可恢复的产物——这正是旧系统 `markCompleted`
//     只记文件名与大小的缺陷（docs 明确要求「备份文件存在 ≠ 可恢复」）。
//  3. **留痕可查**：失败任务留在 `platform_background_tasks` 里，把
//     「点了没反应」变成「历史上明确记录过：执行器未接入」。
//
// Claim 采用「先抢后失败」：若已有真实 worker 抢走（ErrNotPending），
// 本服务**不再改写**它的状态，直接按当时状态返回——执行器接入后这段代码
// 不需要改动，桩会自然让位。
//
// # 分层
//
//   - 本包是 platform 下的横切能力：不 import 任何业务域，也不 import
//     `db/gen`；SQL 在 `db/queries/platform/database.sql`，实现落在
//     `cmd/adapter/database.go`。
//   - 校验失败用 `errs`（422）；「不存在」用 ErrBackupNotFound（404）；
//     「当前状态不允许」用 ErrConflict（409）。HTTP 层负责翻译。
package database

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/background"
)

// Op 是数据库维护任务的子类型（写入 payload_json.op）。
type Op string

const (
	// OpBackup 全量备份（mysqldump 导出 + sha256）。
	OpBackup Op = "backup"
	// OpOptimize 表优化（OPTIMIZE TABLE）。
	OpOptimize Op = "optimize"
	// OpRestoreDrill 恢复演练（恢复到临时库并逐表比对行数）。
	OpRestoreDrill Op = "restore_drill"
)

// String 返回 op 的字符串形式。
func (o Op) String() string { return string(o) }

// Valid 报告 op 是否在本包登记的集合内。
func (o Op) Valid() bool {
	switch o {
	case OpBackup, OpOptimize, OpRestoreDrill:
		return true
	default:
		return false
	}
}

// 输入约束。
const (
	// MaxTablesPerRequest 是单次请求携带的表数量上限，与旧系统
	// `OptimizeDatabaseTablesRequest` 的 `max:500` 对齐。
	MaxTablesPerRequest = 500
	// MaxTableNameLen 是 MySQL 标识符的最大长度（utf8mb4 下 identifier 上限 64）。
	//
	// 旧系统允许 128 个字符并在执行时转义反引号；这里直接按 MySQL 的真实
	// 上限拒绝——超过 64 的表名在任何 MySQL 上都不存在，放行只会让执行器
	// 拿到一个必然失败的输入。
	MaxTableNameLen = 64
	// backupVerifyReasonRunes 是写回 result_json 的「校验失败原因」长度上限。
	//
	// 300 是给人看的摘要，不是完整日志（完整原因在服务端日志里）。截断按
	// **字符**计：JSON_SET 对字符串不做截断，超长会把整条 result 撑大。
	backupVerifyReasonRunes = 300
	// statusSummaryLimit 是「最近一次完成 / 校验 / 演练」聚合时读取的行数上限。
	//
	// 保留策略把备份收敛到 10 份左右，500 行远超实际需要；即使历史行更多，
	// 「按 ID 倒序的前 N 行」也已覆盖最新状态——这里回答的是「最近一次」，
	// 不是「全量统计」。
	statusSummaryLimit = 500
	// ExecutorNotWiredCause 是桩执行器写进任务失败原因里的说明。
	//
	// 必须是**可行动的**一句话：运维看到它应当知道「不是坏了，是还没接」，
	// 以及接上之后可以重试。
	ExecutorNotWiredCause = "执行器未接入：本环境未配置数据库备份/优化执行器（mysqldump 导出、" +
		"OPTIMIZE TABLE 与临时库恢复都需要 worker 执行）；任务已标记失败，接入执行器后重新发起即可"
)

// tablesField 是表名清单的请求字段名（错误里指名用）。
const tablesField = "tables"

// tableNamePattern 是表名白名单：MySQL 标识符的保守子集。
//
// 为什么必须白名单：表名会进入执行器拼的 DDL（`OPTIMIZE TABLE \`x\“）与
// mysqldump 的 `--ignore-table`。转义反引号只能防住一部分注入面，而真实表名
// 永远落在这个字符集内——用白名单把「拼出来什么」彻底钉死。
var tableNamePattern = regexp.MustCompile(`^[A-Za-z0-9_$]{1,64}$`)

// ─────────────────────────────────────────────────────────────
// 任务记录
// ─────────────────────────────────────────────────────────────

// TaskRecord 是本域从 platform_background_tasks 读到的一条任务。
//
// 与 `background.Task` 的区别：这里**一定带 payload 与 result**。
// `background.Repository.Get` 的查询不选 payload_json（见该接口注释与
// `cmd/adapter/background_tasks.go` 的「列与域模型的差异」），而本域的
// 每一个判断（是不是备份、压缩方式、被演练的备份 ID）都依赖 payload。
type TaskRecord struct {
	// ID 任务主键
	ID uint64
	// Kind 恒为 db_backup（本域只读写该 kind）
	Kind background.TaskKind
	// Status 生命周期状态
	Status background.TaskStatus
	// ProgressPercent 进度 0..100
	ProgressPercent uint8
	// Payload 任务输入（payload_json，可为 nil）
	Payload json.RawMessage
	// Result 任务输出（result_json，可为 nil）
	Result json.RawMessage
	// Error 失败原因（成功时为空）
	Error string
	// DedupeKey 去重键（用于「同键重放」查询；无键时为空）
	DedupeKey string
	// CreatedAt 创建时刻（以数据库值为准）
	CreatedAt time.Time
	// FinishedAt 进入终态的时刻；未结束时为 nil
	FinishedAt *time.Time
}

// Op 解析任务输入里的 op。
//
// 为什么缺失时返回空 Op 而不是报错：调用方（如 VerifyBackup）需要把
// 「不是备份」与「是备份」区分开，而「缺失」在本域等同于「不是备份」。
// 解析失败（payload 不是 JSON 对象）同样返回空 Op——payload 由本域写入，
// 解析不了只可能是数据被外部改坏，按「不是备份」处理比 500 更安全。
func (r *TaskRecord) Op() Op {
	if r == nil || len(r.Payload) == 0 {
		return ""
	}
	var p struct {
		Op string `json:"op"`
	}
	if err := json.Unmarshal(r.Payload, &p); err != nil {
		return ""
	}
	return Op(strings.TrimSpace(p.Op))
}

// View 把任务记录映射成契约 `BackgroundTask` 的对外形状。
//
// 直接复用 `background.TaskView`：字段口径（时间 UTC、error/finished_at
// 显式 null）只有一份实现，两处各写一遍迟早分叉。
func (r *TaskRecord) View() background.TaskView {
	if r == nil {
		return background.TaskView{}
	}
	kind := r.Kind
	if kind == "" {
		kind = background.KindDBBackup
	}
	t := background.Task{
		ID:              r.ID,
		Kind:            kind,
		Status:          r.Status,
		ProgressPercent: r.ProgressPercent,
		Error:           r.Error,
		CreatedAt:       r.CreatedAt,
		FinishedAt:      r.FinishedAt,
	}
	return t.View()
}

// ─────────────────────────────────────────────────────────────
// 备份记录
// ─────────────────────────────────────────────────────────────

// backupResult 是执行器写进 result_json 的字段集合。
//
// 本批没有执行器，因此这些键在生产里暂时全为空；但校验 / 下载 / 状态汇总
// 都必须按这个形状读——执行器接入后不改读侧代码。
//
// 时间与布尔用 **string** 承载（SQL 侧 `CAST(... AS CHAR)` 写入
// `"2026-11-21T10:00:00Z"` / `"true"`），原因见 `database.sql` 文件头。
// `last_restore_drill_ok` 同时容忍 JSON 布尔与数字 1/0：外部执行器若直接写
// 了 `true`，读侧不该因为形状不同而丢掉这个字段。
type backupResult struct {
	// Path 备份文件绝对路径（或对象存储 key），校验与下载都靠它
	Path string `json:"path"`
	// Filename 对外展示的文件名
	Filename string `json:"filename"`
	// SizeBytes 文件字节数（分？不——这里是字节，不是金额，没有「分」的概念）
	SizeBytes *int64 `json:"size_bytes"`
	// SHA256 文件内容的十六进制摘要
	SHA256 string `json:"sha256"`
	// VerifiedAt 最近一次校验**通过**的时刻（RFC 3339）
	VerifiedAt string `json:"verified_at"`
	// LastVerifyAt 最近一次校验**尝试**的时刻（RFC 3339，成败都写）
	LastVerifyAt string `json:"last_verify_at"`
	// LastVerifyOK 最近一次校验是否通过（"true"/"false" 或 true/false 或 1/0）
	LastVerifyOK json.RawMessage `json:"last_verify_ok"`
	// LastVerifyError 最近一次校验失败的原因摘要
	LastVerifyError string `json:"last_verify_error"`
	// LastRestoreDrillAt 最近一次恢复演练的时刻（RFC 3339）
	LastRestoreDrillAt string `json:"last_restore_drill_at"`
	// LastRestoreDrillOK 最近一次恢复演练是否通过
	LastRestoreDrillOK json.RawMessage `json:"last_restore_drill_ok"`
	// Compression 创建时请求的压缩方式（gzip/zstd/none）
	Compression string `json:"compression"`
}

// parsedBackupResult 把原始 result_json 解析成可判断的结构。
//
// 解析失败返回零值而不是错误：列表页不能因为一条坏记录整页 500——
// 坏记录会以「没有文件名/校验和」的形态出现，并在 `deriveBackupStatus`
// 里被降级为 failed（见该函数）。
func parsedBackupResult(raw json.RawMessage) backupResult {
	var br backupResult
	if len(raw) == 0 {
		return br
	}
	if err := json.Unmarshal(raw, &br); err != nil {
		return backupResult{}
	}
	return br
}

// BackupRecord 是一次备份的对外模型（契约 `DatabaseBackup`）。
type BackupRecord struct {
	// ID 任务主键（对外十进制字符串）
	ID uint64
	// Status 对外状态（completed 但缺 sha256 / 大小时降级为 failed，见 deriveBackupStatus）
	Status background.TaskStatus
	// Filename 文件名为空表示执行器尚未写入
	Filename string
	// SizeBytes 文件字节数
	SizeBytes *int64
	// SHA256 十六进制摘要
	SHA256 string
	// VerifiedAt 最近一次校验通过的时刻
	VerifiedAt *time.Time
	// LastRestoreDrillAt 最近一次恢复演练的时刻
	LastRestoreDrillAt *time.Time
	// LastRestoreDrillOK 最近一次恢复演练是否通过（未演练为 nil）
	LastRestoreDrillOK *bool
	// Error 失败原因（含「completed 但缺校验和」的降级说明）
	Error string
	// CreatedAt 创建时刻
	CreatedAt time.Time
	// Payload 原始任务输入（排障用，不对外）
	Payload json.RawMessage
}

// deriveBackupStatus 决定一条备份对外显示的状态。
//
// 契约对 `adminCreateDatabaseBackup` 的描述是硬要求：
//
//	完成后必须有 sha256 与大小，否则不得视为 completed。
//
// 因此「completed 但缺 sha256/大小」的记录在**读路径**降级为 failed，
// 并把原因写进 Error。这不是篡改库里的状态——库里的行是执行器的历史记录，
// 而对外响应必须回答「这份备份能不能用」；缺校验和的备份无法证明可用，
// 显示成 completed 会让「恢复演练」与运维判断同时失真。
//
// 未知状态（外域误写 / 数据被改坏）同样降级为 failed，而不是把非法枚举
// 原样下发——客户端按枚举写 switch 时，未知值会走进 default 分支并静默
// 当成「正常」，那比一条明确的 failed 更危险。
func deriveBackupStatus(t *TaskRecord, r *backupResult) (status background.TaskStatus, reason string) {
	if t == nil {
		return background.StatusFailed, "任务记录缺失"
	}
	switch t.Status {
	case background.StatusPending, background.StatusRunning, background.StatusFailed:
		return t.Status, t.Error
	case background.StatusCompleted:
		var missing []string
		if strings.TrimSpace(r.SHA256) == "" {
			missing = append(missing, "sha256")
		}
		if r.SizeBytes == nil || *r.SizeBytes <= 0 {
			missing = append(missing, "size_bytes")
		}
		if len(missing) == 0 {
			return background.StatusCompleted, ""
		}
		return background.StatusFailed, fmt.Sprintf(
			"备份记录缺少 %s，不得视为已完成（执行器未写入校验信息）",
			strings.Join(missing, " 与 "))
	default:
		return background.StatusFailed, fmt.Sprintf("任务状态 %q 不在闭集内，按失败处理", string(t.Status))
	}
}

// NewBackupRecord 把任务记录映射为备份记录。
func NewBackupRecord(t *TaskRecord) *BackupRecord {
	if t == nil {
		return nil
	}
	br := parsedBackupResult(t.Result)
	status, errText := deriveBackupStatus(t, &br)
	rec := &BackupRecord{
		ID:        t.ID,
		Status:    status,
		Filename:  br.Filename,
		SHA256:    br.SHA256,
		Error:     errText,
		CreatedAt: t.CreatedAt,
		Payload:   t.Payload,
	}
	if br.SizeBytes != nil {
		size := *br.SizeBytes
		rec.SizeBytes = &size
	}
	if at, ok := parseRFC3339(br.VerifiedAt); ok {
		rec.VerifiedAt = &at
	}
	if at, ok := parseRFC3339(br.LastRestoreDrillAt); ok {
		rec.LastRestoreDrillAt = &at
	}
	if b, ok := parseBoolish(br.LastRestoreDrillOK); ok {
		rec.LastRestoreDrillOK = &b
	}
	return rec
}

// parseRFC3339 宽松解析时间字符串（空串与格式错都返回 false）。
//
// 用宽松策略的原因：这些值是外部执行器写的，格式不合规属于「字段缺失」，
// 不该让一个可选字段把整页列表打成 500。
func parseRFC3339(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// parseBoolish 解析「布尔状」的 JSON 原始值。
//
// 接受四种形状："true"/"false" 字符串、JSON 布尔、数字 1/0、空。
// 之所以要这么宽：写入侧由 SQL 的 `CAST('true' AS CHAR)` 产生字符串，
// 而外部执行器可能写 JSON 布尔；两者都必须能被读出来，否则
// `last_restore_drill_ok` 会静默变成 null（契约里它是可空布尔，null 表示
// 「没演练过」，与「演练失败」是相反的含义）。
func parseBoolish(raw json.RawMessage) (value, ok bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return false, false
	}
	if unquoted, err := strconv.Unquote(s); err == nil {
		s = strings.TrimSpace(unquoted)
	}
	switch strings.ToLower(s) {
	case "true", "1":
		return true, true
	case "false", "0":
		return false, true
	default:
		b, err := strconv.ParseBool(s)
		if err != nil {
			return false, false
		}
		return b, true
	}
}

// ─────────────────────────────────────────────────────────────
// 数据库状态
// ─────────────────────────────────────────────────────────────

// TableMetric 是一张表的容量读数（information_schema.tables）。
type TableMetric struct {
	// Name 表名
	Name string
	// Rows 行数（InnoDB 的 table_rows 是**估算值**，误差可达数倍）
	Rows uint64
	// DataBytes 数据长度（字节）
	DataBytes uint64
	// IndexBytes 索引长度（字节）
	IndexBytes uint64
}

// BackupSummary 是备份策略摘要（契约 `DatabaseStatus.backups`）。
type BackupSummary struct {
	// LastCompletedAt 最近一次成功完成的备份时刻
	LastCompletedAt *time.Time
	// LastVerifiedAt 最近一次校验通过的时刻
	LastVerifiedAt *time.Time
	// LastRestoreDrillAt 最近一次恢复演练的时刻（无论成败）
	LastRestoreDrillAt *time.Time
	// RetentionDays 保留天数；nil 表示未配置（契约该字段可选）
	RetentionDays *int64
}

// ServerStatus 是 `GET /admin/database/status` 的领域结果。
type ServerStatus struct {
	// SchemaVersion 当前迁移版本（golang-migrate 的 schema_migrations.version）
	SchemaVersion string
	// Engine 数据库服务版本描述（如 "MySQL 8.0.36"）
	Engine string
	// SizeBytes 全部表的数据 + 索引字节数之和
	SizeBytes uint64
	// Tables 逐表容量（按表名升序）
	Tables []TableMetric
	// Backups 备份策略摘要
	Backups BackupSummary
}

// TotalRows 返回全部表的行数之和。
func (s *ServerStatus) TotalRows() uint64 {
	if s == nil {
		return 0
	}
	var total uint64
	for _, t := range s.Tables {
		total += t.Rows
	}
	return total
}

// ─────────────────────────────────────────────────────────────
// 校验结果与下载票据
// ─────────────────────────────────────────────────────────────

// VerifyTableCheck 是 `RestoreCheckResult.tables[]` 的元素。
type VerifyTableCheck struct {
	// Name 表名
	Name string
	// ExpectedRows 生产库行数
	ExpectedRows int64
	// ActualRows 临时库行数
	ActualRows int64
	// OK 是否一致
	OK bool
}

// VerifyResult 是 `RestoreCheckResult` 的领域结果。
//
// 本批只产出「完整性校验」这一种（verify 端点）；`Tables` 留给恢复演练
// 复用同一形状（演练当前是异步任务，逐表结果写进任务的 result_json）。
type VerifyResult struct {
	// OK 是否通过
	OK bool
	// CheckedAt 本次校验时刻
	CheckedAt time.Time
	// Checksum 本次重算得到的摘要（读文件失败时为 nil）
	Checksum *string
	// ExpectedChecksum 记录中的摘要（记录缺失时为 nil）
	ExpectedChecksum *string
	// Tables 逐表比对结果（校验端点不产出）
	Tables []VerifyTableCheck
	// Errors 失败原因（OK=false 时**必须非空**）
	Errors []string
}

// DownloadTicket 是下载端点的领域结果（契约 `{url, expires_at}`）。
type DownloadTicket struct {
	// URL 一次性签名下载地址
	URL string
	// ExpiresAt 地址失效时刻
	ExpiresAt time.Time
}

// ─────────────────────────────────────────────────────────────
// 输入规范化
// ─────────────────────────────────────────────────────────────

// normalizeTables 校验并规范化表名清单。
//
// 规则（与旧系统 `OptimizeDatabaseTablesRequest` 对齐并收紧）：
//   - 去空白、去空项、去重（保留首次出现顺序）；
//   - 至少 1 张、最多 MaxTablesPerRequest 张；
//   - 每个表名必须命中 `^[A-Za-z0-9_$]{1,64}$`（见 tableNamePattern）。
//
// 为什么去重而不是报错：同一张表重复出现不会带来额外语义，报错只会让
// 前端多写一段去重逻辑；而**顺序**保留下来（不是排序）——执行器的逐表
// 结果与请求顺序对应，排序会让排障时的对照变难。
func normalizeTables(tables []string) ([]string, error) {
	if len(tables) == 0 {
		return nil, invalidf("%s 至少需要 1 张表", tablesField).
			WithFields(fieldError(tablesField, "至少需要 1 张表"))
	}
	if len(tables) > MaxTablesPerRequest {
		return nil, invalidf("%s 最多 %d 张表（收到 %d 张）", tablesField, MaxTablesPerRequest, len(tables)).
			WithFields(fieldError(tablesField, fmt.Sprintf("最多 %d 张表", MaxTablesPerRequest)))
	}
	out := make([]string, 0, len(tables))
	seen := make(map[string]bool, len(tables))
	for _, raw := range tables {
		name := strings.TrimSpace(raw)
		if name == "" {
			return nil, invalidf("%s 不能包含空表名", tablesField).
				WithFields(fieldError(tablesField, "不能包含空表名"))
		}
		if !tableNamePattern.MatchString(name) {
			return nil, invalidf("%s 里的 %q 不是合法的表名（只允许字母、数字、下划线与 $，最长 %d）",
				tablesField, name, MaxTableNameLen).
				WithFields(fieldError(tablesField, "含非法表名: "+name))
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out, nil
}

// 压缩方式（契约枚举 gzip/zstd/none）。
const (
	compressionGzip = "gzip"
	compressionZstd = "zstd"
	compressionNone = "none"
)

// normalizeCompression 校验压缩方式（缺省 gzip）。
func normalizeCompression(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return compressionGzip, nil
	}
	switch v {
	case compressionGzip, compressionZstd, compressionNone:
		return v, nil
	default:
		return "", invalidf("compression 只能是 gzip / zstd / none（收到 %q）", raw).
			WithFields(fieldError("compression", "不支持的压缩方式"))
	}
}

// normalizeStatusFilter 校验备份列表的 status 筛选。
//
// 空串表示不限状态；非空必须是闭集之一。未知值 422 而不是「查不到」：
// 静默返回空集会让人误以为「没有这类备份」。
func normalizeStatusFilter(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return "", nil
	}
	st := background.TaskStatus(v)
	if !st.Valid() {
		return "", invalidf("status 只能是 pending / running / completed / failed（收到 %q）", raw).
			WithFields(fieldError("status", "不在允许的枚举内"))
	}
	return v, nil
}

// sortTables 按表名升序（状态端点的稳定输出）。
//
// 独立成函数是为了让「状态列表的顺序」只有一个来源；SQL 里也 ORDER BY，
// 但两层都做（SQL 保证可读，代码保证即使 SQL 被改也不漂移）。
func sortTables(tables []TableMetric) {
	sort.Slice(tables, func(i, j int) bool { return tables[i].Name < tables[j].Name })
}

// truncateRunes 按字符截断（JSON 字符串不按字节截断，避免切坏中文）。
func truncateRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit])
}

// errInvalidState 是本包「状态不允许」的哨兵基类。
//
// 用哨兵而不是直接返回 errs.Error：领域层要能把「同一类冲突」统一翻译成
// 409，同时让具体文案由调用点决定（`fmt.Errorf("%w: 备份尚未完成", ...)`）。
var (
	// ErrBackupNotFound 表示备份任务不存在（或不是本域任务）。
	//
	// 对外的两种原因（不存在 / 不是备份）**必须同形**：区别开等于提供
	// ID 枚举能力。
	ErrBackupNotFound = errors.New("database: 备份任务不存在")
	// ErrConflict 表示当前状态不允许该操作（409）。
	ErrConflict = errors.New("database: 当前状态不允许该操作")
	// ErrDownloadUnavailable 表示「有备份记录但没有可用的下载通道」（500）。
	ErrDownloadUnavailable = errors.New("database: 备份下载通道未接线")
)
