package adapter

// 归档批次（platform_archive_batches）只读仓储 + 冷存储读取器。
//
// # 对应关系
//
//	ArchiveRepo    → archive.Repository        （列表 / 计数 / 按批次号取）
//	ArchiveArtifact → archive.ArtifactReader   （Inspect / ReadSample）
//
// 两个类型都依赖同一个 `*sql.DB`（Artifact 不需要，但它由同一个构造函数族
// 产出更便于装配时成对判断 nil，见 `NewArchiveArtifact` 的注释）。
//
// # 为什么用 sqlc 生成物 + 少量手写常量
//
// 列表/计数/详情三条语句已在 `db/queries/platform/archive.sql` 登记并由
// sqlc 生成（`db/gen/archive.sql.go`）。生成物的行类型（`ListArchiveBatchesRow`
// 等）与扫描顺序由 sqlc 保证，本文件只做「行 → 域模型」的映射。
//
// `channel` 过滤是**二选一语句**而不是 `(? = '' OR source_table = ?)`：
// 后者在 MySQL 上无法用到 `idx_source` 前缀（优化器对 OR 常量表达式的
// 处理随版本变化），而列表页是运维最常用的查询。代价是两条 SQL 的
// WHERE 必须与各自 Count 逐字一致——已由测试钉死。
//
// # 归档物读取（安全边界）
//
// 归档物路径来自数据库（`object_path`），**不是客户端输入**，但仍按不可信
// 处理：它可能被手工改库指向 `/etc/shadow`。因此：
//
//   - 只读普通文件（`os.Stat` 必须是 regular file，拒绝目录/设备/FIFO）；
//   - 单文件上限 `archiveMaxArtifactBytes`（4 GiB），超过直接拒绝；
//   - 单行上限 `archiveMaxLineBytes`（4 MiB），超长行报错而不是无限缓冲；
//   - 抽样最多读 `limit` 行，读到即停（不为统计总数而扫全文）。
//
// 不做「路径必须在某个根目录下」的限制：本仓没有归档根目录配置
// （config 里没有对应字段），而硬编码一个默认根目录会让部署在别处的
// 归档物全部读不到。路径白名单应在运维层（文件权限）保证——
// 已记入回执的 coordinatorTodo。

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/platform/archive"
)

// 归档物读取的安全上限。
const (
	// archiveMaxArtifactBytes 是单个归档物的大小上限（4 GiB）。
	//
	// 定这个数的理由：最坏情况下 Inspect 会流式读全文一次（内存恒定，
	// 不是一次性读入），4 GiB 在冷存储上是分钟级操作；再大的文件应当
	// 在运维层用专门工具核对，而不是经管理端 HTTP 请求触发。
	archiveMaxArtifactBytes = 4 << 30
	// archiveMaxLineBytes 是单行上限（4 MiB）。归档行是数据库行快照，
	// 正常远小于此；超长行几乎必然是路径配错（读到了日志/二进制）。
	archiveMaxLineBytes = 4 << 20
)

// errArchiveAdapterNotReady 是零值适配器（绕过构造函数）调用任何方法时的错误。
//
// 把「装配错误」报成普通 error 而不是让 nil 指针 panic：panic 在 HTTP
// handler 里会被兜底成 500，把装配问题伪装成「服务端 bug」。
var errArchiveAdapterNotReady = errors.New(
	"adapter: archive 仓储未初始化（请用 NewArchiveRepo 构造）")

// ─────────────────────────────────────────────────────────────
// 仓储
// ─────────────────────────────────────────────────────────────

// ArchiveRepo 把 sqlc 生成物适配成 `archive.Repository`。
type ArchiveRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewArchiveRepo 构造归档批次只读仓储；nil DB 直接拒绝。
func NewArchiveRepo(db *sql.DB) (*ArchiveRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（ArchiveRepo）")
	}
	return &ArchiveRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var _ archive.Repository = (*ArchiveRepo)(nil)

// List 返回一页归档批次。
func (r *ArchiveRepo) List(ctx context.Context, q archive.BatchQuery, limit, offset int) ([]archive.BatchRecord, error) {
	if r == nil || r.q == nil {
		return nil, errArchiveAdapterNotReady
	}
	if limit <= 0 {
		return nil, errors.New("adapter: List 的 limit 必须为正（否则 LIMIT 0 会静默返回空页）")
	}
	if offset < 0 {
		offset = 0
	}
	// 显式转 int32 前先校验范围：分页参数来自 HTTP 且已由 httpx.ParsePage
	// 限制在 1..100，但适配器也接受其他调用方（如运维脚本），静默溢出会让
	// `LIMIT -2147483648` 这类值跑到 SQL 里。
	lim, ok := toInt32(limit)
	if !ok {
		return nil, fmt.Errorf("adapter: limit %d 超出 int32 范围", limit)
	}
	off, ok := toInt32(offset)
	if !ok {
		return nil, fmt.Errorf("adapter: offset %d 超出 int32 范围", offset)
	}

	var (
		// 两个分支的行类型不同（sqlc 给每条语句各生成一个 Row 结构），
		// 因此先各自映射成域模型，而不是先汇到一个公共行类型。
		out []archive.BatchRecord
		err error
	)
	if q.Channel == "" {
		var rows []dbgen.ListArchiveBatchesRow
		rows, err = r.q.ListArchiveBatches(ctx, dbgen.ListArchiveBatchesParams{
			Limit:  lim,
			Offset: off,
		})
		out = make([]archive.BatchRecord, 0, len(rows))
		for _, row := range rows {
			out = append(out, mapArchiveRow(row.ID, row.BatchNo, row.SourceTable,
				row.SourceRows, row.Sha256, row.ObjectPath, row.Status, row.CreatedAt))
		}
	} else {
		var rows []dbgen.ListArchiveBatchesByTableRow
		rows, err = r.q.ListArchiveBatchesByTable(ctx, dbgen.ListArchiveBatchesByTableParams{
			SourceTable: q.Channel,
			Limit:       lim,
			Offset:      off,
		})
		out = make([]archive.BatchRecord, 0, len(rows))
		for _, row := range rows {
			out = append(out, mapArchiveRow(row.ID, row.BatchNo, row.SourceTable,
				row.SourceRows, row.Sha256, row.ObjectPath, row.Status, row.CreatedAt))
		}
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询归档批次失败: %w", err)
	}
	return out, nil
}

// Count 返回符合条件的总条数。
//
// WHERE 与 List 的两条语句**逐字一致**（不含 ORDER BY / LIMIT）：
// 不一致会导致 total 与 list 不符，前端分页器会显示不存在的页。
func (r *ArchiveRepo) Count(ctx context.Context, q archive.BatchQuery) (int, error) {
	if r == nil || r.q == nil {
		return 0, errArchiveAdapterNotReady
	}
	var (
		n   int64
		err error
	)
	if q.Channel == "" {
		n, err = r.q.CountArchiveBatches(ctx)
	} else {
		n, err = r.q.CountArchiveBatchesByTable(ctx, q.Channel)
	}
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计归档批次失败: %w", err)
	}
	return int(n), nil
}

// Get 按批次号取单个批次；不存在返回 archive.ErrBatchNotFound。
func (r *ArchiveRepo) Get(ctx context.Context, id string) (archive.BatchRecord, error) {
	if r == nil || r.q == nil {
		return archive.BatchRecord{}, errArchiveAdapterNotReady
	}
	if strings.TrimSpace(id) == "" {
		// 空批次号不做无意义查询；直接按「不存在」返回，避免
		// `WHERE batch_no = ''` 命中历史上可能存在的空行。
		return archive.BatchRecord{}, archive.ErrBatchNotFound
	}
	row, err := r.q.GetArchiveBatchByNo(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return archive.BatchRecord{}, archive.ErrBatchNotFound
		}
		return archive.BatchRecord{}, fmt.Errorf("adapter: 查询归档批次失败: %w", err)
	}
	return mapArchiveRow(row.ID, row.BatchNo, row.SourceTable,
		row.SourceRows, row.Sha256, row.ObjectPath, row.Status, row.CreatedAt), nil
}

// mapArchiveRow 是「库行 → 域模型」的唯一映射点。
//
// 状态归一化（8 态 → 5 态）集中在 `archive.NormalizeBatchStatus`，
// 这里只调用、不复制映射表：两份映射必然会分叉，而分叉时
// 「某个状态在列表里显示 published、在详情里显示 failed」是最难查的缺陷。
func mapArchiveRow(
	id uint64, batchNo, sourceTable string, sourceRows uint64,
	sha256Hex, objectPath, status string, createdAt time.Time,
) archive.BatchRecord {
	_ = id // 自增主键不对外（连号可枚举），对外只用 batch_no
	return archive.BatchRecord{
		ID:        batchNo,
		Channel:   sourceTable,
		Status:    archive.NormalizeBatchStatus(status),
		CreatedAt: createdAt,
		// source_rows 是 BIGINT UNSIGNED。超过 MaxInt64 的行数在现实中不可能
		// （单表行数上限远小于 9.2e18），但仍显式夹取而不是静默溢出成负数——
		// 负数行数会让恢复校验的「行数相等」判定永远失败，且报错文案荒谬。
		RowCount:     clampUint64ToInt64(sourceRows),
		ManifestHash: sha256Hex,
		ObjectPath:   objectPath,
	}
}

// clampUint64ToInt64 把 uint64 安全转成 int64（超出上限时取 MaxInt64）。
func clampUint64ToInt64(v uint64) int64 {
	const maxInt64 = uint64(1<<63 - 1)
	if v > maxInt64 {
		return int64(maxInt64)
	}
	return int64(v)
}

// toInt32 把 int 安全转成 int32。
func toInt32(v int) (int32, bool) {
	if v < math.MinInt32 || v > math.MaxInt32 {
		return 0, false
	}
	return int32(v), true
}

// ─────────────────────────────────────────────────────────────
// 冷存储读取器
// ─────────────────────────────────────────────────────────────

// ArchiveArtifact 实现 `archive.ArtifactReader`（本地文件）。
//
// 不依赖 DB：装配层总是与 ArchiveRepo 一起构造它，但两者解耦——
// 将来接对象存储只需换这个类型的实现，仓储与领域层不动。
type ArchiveArtifact struct{}

// NewArchiveArtifact 构造归档物读取器。
//
// 无参数、无失败路径：它不持有任何状态。保留构造函数是为了与其它适配器
// 的装配形状一致（协调者在 `buildHandlers` 里成对判断 nil）。
func NewArchiveArtifact() *ArchiveArtifact { return &ArchiveArtifact{} }

var _ archive.ArtifactReader = (*ArchiveArtifact)(nil)

// Inspect 一次遍历归档物，返回字节数、sha256 与行数。
//
// 实现要点：
//   - **单次遍历**：三件事来自同一次读，避免三倍 IO；
//   - 边读边哈希且**同时**逐行统计：分两次读会让 sha256 与行数可能
//     来自文件的不同版本（归档物被替换时）；
//   - 行数按「非空行」计：导出器在文件末尾写不写换行不应影响计数，
//     空行也不是记录。
func (a *ArchiveArtifact) Inspect(ctx context.Context, path string) (archive.ArtifactInfo, error) {
	var info archive.ArtifactInfo
	f, err := openArtifact(path)
	if err != nil {
		return info, err
	}
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil {
		return info, fmt.Errorf("adapter: stat 归档物失败: %w", err)
	}
	if st.Size() > archiveMaxArtifactBytes {
		return info, fmt.Errorf("adapter: 归档物 %d 字节，超过上限 %d",
			st.Size(), archiveMaxArtifactBytes)
	}
	info.SizeBytes = st.Size()

	h := sha256.New()
	// io.MultiWriter 让哈希与行扫描共用一次读。
	// 行扫描用 bufio.Scanner（带单行上限），哈希用 io.TeeReader 包住同一个 reader。
	br := bufio.NewReaderSize(io.TeeReader(ctxReader(ctx, f), h), 256<<10)
	sc := bufio.NewScanner(br)
	sc.Buffer(make([]byte, 0, 64<<10), archiveMaxLineBytes)

	var rows int64
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		rows++
	}
	if err := sc.Err(); err != nil {
		return info, fmt.Errorf("adapter: 扫描归档物失败: %w", err)
	}
	// Scanner 可能提前停止（读到 EOF 才自然结束），但 TeeReader 只在被读时
	// 才写哈希。为了确保哈希覆盖**全文**，把剩余字节读完。
	if _, err := io.Copy(h, br); err != nil {
		return info, fmt.Errorf("adapter: 计算归档物 sha256 失败: %w", err)
	}

	info.SHA256 = hex.EncodeToString(h.Sum(nil))
	info.Rows = rows
	return info, nil
}

// ReadSample 读取前 limit 行。
//
// truncated 的判定：读完 limit 行后再尝试读一行——
// 读到了说明还有更多（truncated=true），读到 EOF 说明恰好读完（false）。
// 用「文件大小估算」判 truncated 会在多字节字符与压缩文件上出错，
// 而多读一行是 O(1) 成本。
func (a *ArchiveArtifact) ReadSample(ctx context.Context, path string, limit int) (archive.Sample, error) {
	if limit <= 0 {
		return archive.Sample{}, errors.New("adapter: ReadSample 的 limit 必须为正")
	}
	f, err := openArtifact(path)
	if err != nil {
		return archive.Sample{}, err
	}
	defer func() { _ = f.Close() }()

	br := bufio.NewReaderSize(ctxReader(ctx, f), 256<<10)
	sc := bufio.NewScanner(br)
	sc.Buffer(make([]byte, 0, 64<<10), archiveMaxLineBytes)

	rows := make([]map[string]any, 0, limit)
	for len(rows) < limit && sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var obj map[string]any
		// 用 json.Number 保留大整数精度：归档行里可能有 uint64 主键
		// 超过 2^53，默认 float64 解码会静默改值。
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.UseNumber()
		if err := dec.Decode(&obj); err != nil {
			return archive.Sample{}, fmt.Errorf(
				"adapter: 归档物第 %d 条记录不是合法 JSON 对象: %w", len(rows)+1, err)
		}
		rows = append(rows, obj)
	}
	if err := sc.Err(); err != nil {
		return archive.Sample{}, fmt.Errorf("adapter: 读取归档物失败: %w", err)
	}

	truncated := false
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) > 0 {
			truncated = true
			break
		}
	}
	if err := sc.Err(); err != nil {
		return archive.Sample{}, fmt.Errorf("adapter: 读取归档物失败: %w", err)
	}

	return archive.Sample{Rows: rows, Truncated: truncated}, nil
}

// openArtifact 打开归档物并拒绝非普通文件。
//
// 路径来自数据库（`object_path`），可能是手工改库写入的任意字符串；
// 因此这里把它当不可信输入：拒绝目录 / 设备 / FIFO / socket。
// 用 `os.Open` 后再 `Stat` 而不是先 `Stat` 再 `Open`——
// 后者存在 TOCTOU（两次调用之间路径可被替换为符号链接），
// 打开后对同一 fd 取状态才是原子的。
func openArtifact(path string) (*os.File, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("adapter: 归档物路径为空")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("adapter: 打开归档物失败: %w", err)
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("adapter: stat 归档物失败: %w", err)
	}
	if !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("adapter: 归档物不是普通文件（mode=%s）", st.Mode())
	}
	return f, nil
}

// ctxReader 让长读可被请求取消（客户端断开时不至于读完 4 GiB）。
//
// 不用 http.Request 的 body 包装（那是响应侧），这里包装的是文件读：
// 每次 Read 前检查 ctx，取消后返回 ctx.Err()。
type ctxReaderImpl struct {
	ctx context.Context
	r   io.Reader
}

// Read 实现 io.Reader。
func (c ctxReaderImpl) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// ctxReader 包装一个 reader，使其在 ctx 取消后立即返回错误。
func ctxReader(ctx context.Context, r io.Reader) io.Reader {
	return ctxReaderImpl{ctx: ctx, r: r}
}
