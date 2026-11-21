package archive

// 本文件是「归档批次查询 / 抽样 / 恢复只读校验」三个管理端端点的领域层。
//
// # 覆盖范围（api/openapi.yaml）
//
//	GET  /api/v1/admin/log_archives                          adminListLogArchives
//	GET  /api/v1/admin/log_archives/{batch}/sample            adminSampleLogArchive
//	POST /api/v1/admin/log_archives/{batch}/restore_check     adminCheckLogArchiveRestore
//
// 第四个端点 `POST .../{batch}/restore_requests` **不在本文件**：它需要
// `platform_archive_restore_targets`（`db/migrations/` 全目录零命中）与
// 一个 `archive_restore` 执行器。`platform_background_tasks` 已由
// 000043 建好、`background` 包也已可用——阻塞点只剩「目标库标签无法校验」
// 与「没有恢复执行器」两项，见 restore_request.go 文件头。
//
// 本包原本只是「purge 状态机守卫」（见 archive.go）。本文件把它扩展成一个
// **只读查询域**，但刻意不碰 archive.go 的守卫语义：那部分服务的对象是
// 「能不能删生产数据」，改动它的风险远高于收益。两个文件共用同一套
// 状态词表常量（StatusStaged / StatusPublished / StatusPurged），新增的
// 两个契约状态（verified / failed）只在这里登记。
//
// # 表与契约的口径差异（本域最重要的一段）
//
// 契约 `LogArchiveBatch` 描述的是**两阶段 manifest 协议**的归档物：
// table_name / expected_rows / exported_rows / file_size / manifest_path /
// published_path / checksum_sha256 + 5 态状态机。
//
// 新库当前只有 `platform_archive_batches`（000030），它是「半死表迁出」模型：
//
//	batch_no / source_table / source_rows / min_id / max_id / time_from /
//	time_to / sha256 / object_path / key_kids / status('completed'|'failed') / note
//
// 两者**不是同一张表的两代**，而是两种归档模型。本批硬规则不允许建表
// （迁移属协调者边界），因此这里做**显式映射**，并把差异逐条写下来——
// 静默把 source_rows 当 expected_rows 用而不写清楚，后人无从判断哪一边错：
//
//	契约字段        真实来源                         说明
//	-----------     ------------------------------   --------------------------------
//	id              batch_no                         对外标识用批次号，不用自增 id
//	channel         source_table                     channel 与来源表按 1:1 解释
//	status          status（归一化，见 Normalize）    见 statusAliases
//	created_at      created_at                       —
//	row_count       source_rows                      「预期行数」在本模型里就是导出时的行数
//	size_bytes      **无来源**                       表里没有 file_size 列 → 输出 0（契约 optional，省略）
//	manifest_hash   sha256                           归档物**全文**的 sha256（不是 manifest 文件自身的哈希）
//
// `size_bytes` 为什么不 stat 文件：列表一页 100 行就是 100 次磁盘 IO，
// 而且归档物可能在对象存储上（stat 不可用）。宁可省略一个 optional 字段，
// 也不做一个「有时对、有时慢、有时失败」的字段。
//
// # channel 语义（必须由产品最终确认）
//
// 契约 `adminListLogs` 的 channel 是 9 个固定枚举（activity / runtime /
// admin-logins / api / sms / email / tasks / gateway / schedules），而
// `adminListLogArchives` 的 channel 是**自由字符串**。本实现取
// 「channel == 来源表名」（与旧库 `archive_items.table_name` 一致），
// 不做枚举闭集校验：归档白名单随运维调整，写死闭集会让新增表无法查询。
// 但这也意味着 `?channel=activity` 查不到任何数据（表名是
// `platform_activity_logs`）——**该映射需要产品定义**，见 coordinatorTodo。

import (
	"context"
	"errors"
	"time"
)

// ─────────────────────────────────────────────────────────────
// 状态
// ─────────────────────────────────────────────────────────────

// BatchStatus 是契约 `LogArchiveBatch.status` 的 5 态闭集。
//
// 与 archive.go 的三个守卫常量同名同值（staged / published / purged），
// 这里额外补上契约里的 verified / failed。
type BatchStatus string

const (
	// BatchStatusStaged 已导出，未校验。
	BatchStatusStaged BatchStatus = StatusStaged
	// BatchStatusVerified 校验通过，未发布。
	BatchStatusVerified BatchStatus = "verified"
	// BatchStatusPublished 已发布，可 purge。
	BatchStatusPublished BatchStatus = StatusPublished
	// BatchStatusPurged 源数据已清除。
	BatchStatusPurged BatchStatus = StatusPurged
	// BatchStatusFailed 失败或需要人工处置。
	BatchStatusFailed BatchStatus = "failed"
)

// Valid 报告状态是否在契约闭集内。
func (s BatchStatus) Valid() bool {
	switch s {
	case BatchStatusStaged, BatchStatusVerified, BatchStatusPublished,
		BatchStatusPurged, BatchStatusFailed:
		return true
	default:
		return false
	}
}

// statusAliases 把库里的历史状态映射为契约 5 态。
//
// 为什么需要别名表而不是「只认 completed/failed」：
//   - 新库 `platform_archive_batches.status` 是 `completed` / `failed`，
//     **没有 CHECK 约束**，历史数据里可能混入旧 V2 协议的 8 态
//     （planned / staging / verified / published / purging / purged /
//     failed / needs_recovery）；
//   - 契约只有 5 态，映射必须显式并附带语义，而不是让前端看到未知值后
//     自行猜测（前端会把它渲染成「未知」，运维也就无从判断能否恢复）。
//
// 映射原则（按「数据现在在哪」判定，不按字面相似度）：
//
//	completed      → published   迁出完成，归档物已落盘并校验过
//	planned        → staged      已登记、尚未导出
//	staging        → staged      导出中（对读者而言仍是「还没好」）
//	verified       → verified    —
//	published      → published   —
//	purging        → published   源数据正在删；**归档物仍完整可恢复**，所以不是 failed
//	purged         → purged      —
//	needs_recovery → failed      需要人工处置，绝不能显示成「可用」
var statusAliases = map[string]BatchStatus{
	"completed":      BatchStatusPublished,
	"planned":        BatchStatusStaged,
	"staging":        BatchStatusStaged,
	"verified":       BatchStatusVerified,
	"published":      BatchStatusPublished,
	"purging":        BatchStatusPublished,
	"purged":         BatchStatusPurged,
	"failed":         BatchStatusFailed,
	"needs_recovery": BatchStatusFailed,
}

// NormalizeBatchStatus 把库里的原始状态归一为契约 5 态。
//
// 未登记的值一律返回 BatchStatusFailed：**fail-closed**。
// 把未知状态显示成 staged / published 会让运维以为批次可用，
// 而真正的问题（升级后新增状态、手工改库写错）就此被掩盖。
// 调用方应当记一条 warn 日志（handler 层已如此），让原始值仍可追溯。
func NormalizeBatchStatus(raw string) BatchStatus {
	if s, ok := statusAliases[raw]; ok {
		return s
	}
	// 允许库里直接写契约值（未来若按契约改造表结构，无需改这里）。
	if BatchStatus(raw).Valid() {
		return BatchStatus(raw)
	}
	return BatchStatusFailed
}

// ─────────────────────────────────────────────────────────────
// 模型
// ─────────────────────────────────────────────────────────────

// ErrBatchNotFound 表示归档批次不存在。
//
// 管理端无租户概念，因此不存在与「无权查看」同形：都只有「不存在」。
var ErrBatchNotFound = errors.New("archive: 归档批次不存在")

// ErrArtifactUnavailable 表示归档物不可读（路径未配置 / 不存在 / 不是本地文件 / 超限）。
//
// 与「校验不通过」（ok=false）分开：那是**结论**，这是**没法得出结论**。
// 把「读不到文件」也报成 ok=false 会让运维分不清「归档坏了」和「路径配错了」。
var ErrArtifactUnavailable = errors.New("archive: 归档物不可读")

// BatchRecord 是一个归档批次的领域读模型（管理端查询用）。
//
// 为什么不与 archive.go 的 `Batch` 合并：那是 **purge 状态机守卫** 的入参
// （只需 Table / Status / Checksum，且被删除路径使用），本类型是**管理端
// 读取**的投影（多出 Channel / CreatedAt / ManifestHash / ObjectPath）。
// 合并会把「能不能删生产数据」的守卫绑上两个只有查询才需要的字段，
// 并逼着所有守卫调用点给它们填零值。
type BatchRecord struct {
	// ID 是对外标识（库里的 batch_no）。
	ID string
	// Channel 是通道（库里的 source_table）。
	Channel string
	// Status 是归一化后的契约状态。
	Status BatchStatus
	// CreatedAt 是批次创建时刻。
	CreatedAt time.Time
	// RowCount 是归档行数（库里的 source_rows）。
	RowCount int64
	// ManifestHash 是归档物全文的 sha256（库里的 sha256）。
	ManifestHash string
	// ObjectPath 是归档物路径（服务器本地路径或对象存储 key）。
	//
	// **不对外下发**：它是内部目录结构，暴露给前端等于泄露部署细节。
	// 仅供抽样与恢复校验在服务端读取。
	ObjectPath string
}

// BatchQuery 是列表筛选条件。
//
// Channel 为空表示不过滤。**没有**时间范围过滤：契约的列表端点只声明了
// page / page_size / channel 三个查询参数，多支持一个就是契约外行为。
type BatchQuery struct {
	Channel string
}

// BatchPage 是一页批次。
//
// 不叫 `Page`：httpx 已有同名泛型，同包内再定义 `Page` 会让读者在
// 「HTTP 分页信封」与「仓储返回值」之间反复猜测。
type BatchPage struct {
	Items []BatchRecord
	Total int
}

// Repository 是归档批次的只读仓储契约，由 cmd/adapter 实现。
//
// 只有读：本域不写批次（导出/清除由 cmd/etl 的 ETL 进程负责）。
// 给它加写方法会让「管理端接口能改归档账本」成为可能，而归档账本是
// 数据去向的唯一凭据。
type Repository interface {
	// List 返回一页批次（按创建时间倒序）。
	List(ctx context.Context, q BatchQuery, limit, offset int) ([]BatchRecord, error)
	// Count 返回符合筛选条件的总条数。WHERE 必须与 List 逐字一致。
	Count(ctx context.Context, q BatchQuery) (int, error)
	// Get 按对外标识（batch_no）取单个批次；不存在返回 ErrBatchNotFound。
	Get(ctx context.Context, id string) (BatchRecord, error)
}

// ─────────────────────────────────────────────────────────────
// 抽样
// ─────────────────────────────────────────────────────────────

// Sample 是一次抽样结果。
//
// Rows 里的 map 直接来自归档 NDJSON 的一行，字段名保持归档时原样
// （不重命名、不裁剪）：抽样用于排障，改写字段会让「归档里到底是什么」
// 这个问题失去意义。
type Sample struct {
	Rows      []map[string]any
	Truncated bool
}

// SampleReader 从冷存储读取归档物的前 N 行。
//
// 由 cmd/adapter 实现（本地文件 / 对象存储）。**必须在实现里限制单行与
// 总量**：归档行可能非常大，无上限读取会让一次排障请求打满内存。
type SampleReader interface {
	// ReadSample 读取 path 的前 limit 行；truncated 表示还有更多行。
	ReadSample(ctx context.Context, path string, limit int) (Sample, error)
}

// Checksummer 计算文件的 sha256（hex）。
//
// 消费方接口：装配层注入 `backup.FileVerifier{}`（同层平台包，形状完全一致），
// 本包不 import backup——归档校验与备份演练是两件事，共用的只是「算哈希」
// 这一个动作，让它们互相 import 会把两种语义绑在一起。
type Checksummer interface {
	Sum(ctx context.Context, path string) (string, error)
}

// ─────────────────────────────────────────────────────────────
// 恢复校验
// ─────────────────────────────────────────────────────────────

// RestoreTableCheck 是单表（本模型下即单批次）的比对结果。
type RestoreTableCheck struct {
	// Name 是表名（库里的 source_table）。
	Name string
	// ExpectedRows 是归档时记录的行数。
	ExpectedRows int64
	// ActualRows 是重新扫描归档物得到的行数。
	ActualRows int64
	// OK 表示该表行数与校验和都对得上。
	OK bool
}

// RestoreCheck 是只读恢复校验的结论。
type RestoreCheck struct {
	// CheckedAt 是校验完成时刻。
	CheckedAt time.Time
	// OK 表示**全部**检查通过。任一项失败即 false。
	OK bool
	// Checksum 是本次重新计算的归档物 sha256（计算失败时为空）。
	Checksum string
	// ExpectedChecksum 是批次记录里的 sha256（未记录时为空）。
	ExpectedChecksum string
	// Tables 是逐表比对结果。本模型单表，因此最多一条；
	// 但保持数组形状——契约如此，且未来若改成「一表一批」的多表批次不用改契约。
	Tables []RestoreTableCheck
	// Errors 是逐条失败原因（中文，可直接展示给运维）。
	//
	// **不得**在失败时留空：空的 errors + ok=false 是无法处置的结论。
	Errors []string
}

// ─────────────────────────────────────────────────────────────
// 常量
// ─────────────────────────────────────────────────────────────

const (
	// SampleDefaultLimit 是抽样默认行数（契约 default: 100）。
	SampleDefaultLimit = 100
	// SampleMinLimit 是抽样最小行数（契约 minimum: 1）。
	SampleMinLimit = 1
	// SampleMaxLimit 是抽样最大行数（契约 maximum: 1000）。
	SampleMaxLimit = 1000
)
