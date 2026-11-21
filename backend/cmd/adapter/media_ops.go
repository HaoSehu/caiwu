package adapter

// 媒体库存储驱动用量的持久化适配器。
//
// # 对应关系
//
//	MediaOpsRepo → content.MediaStorageUsageReader
//	               （MediaUsageByDisk）
//
// 迁移受理（`adminCreateMediaMigration`）**不需要**本适配器：它整条路径
// 都走 `platform_background_tasks`，由 `BackgroundTaskRepo` 承担。
// 因此本文件只有一个方法。
//
// # SQL 来源
//
// 语句登记在 `db/queries/content/media_ops.sql`（供协调者统一跑
// sqlc generate）。与同批其它适配器一致：用**逐字等价**的手写参数化
// SQL，这样在 `db/gen` 重新生成之前代码也能编译与测试；生成物落地后
// 可逐条替换为 `dbgen.Queries` 调用而不改变行为。
//
// # 为什么不过滤 disk
//
// 闭集清单的真源是 `internal/content/media_storage.go` 里的常量，不是 SQL。
// 若在这里 `WHERE disk IN ('local','s3','oss','cos')`，新增一个驱动就要
// 同时改 SQL 与 Go 常量——两处漂移时，新驱动会永远显示 0 文件。
// 聚合全量、由域层按闭集挑行，是唯一不会分叉的划分。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/content"
)

// errMediaOpsRepoNotReady 是零值适配器被调用时的错误。
//
// 报普通 error 而不是让 nil 指针 panic：panic 在 HTTP 层会被兜底成 500，
// 把「装配漏了」伪装成「服务端 bug」。
var errMediaOpsRepoNotReady = errors.New(
	"adapter: 媒体运维仓储未初始化（请用 NewMediaOpsRepo 构造）")

// MediaOpsRepo 实现 `content.MediaStorageUsageReader`。
type MediaOpsRepo struct {
	db *sql.DB
}

// NewMediaOpsRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewMediaOpsRepo(db *sql.DB) (*MediaOpsRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（MediaOpsRepo）")
	}
	return &MediaOpsRepo{db: db}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var _ content.MediaStorageUsageReader = (*MediaOpsRepo)(nil)

// ready 校验适配器可用。
func (r *MediaOpsRepo) ready() error {
	if r == nil || r.db == nil {
		return errMediaOpsRepoNotReady
	}
	return nil
}

// MediaUsageByDisk 返回按存储驱动聚合的文件数与总字节数。
//
// 返回值**不排序**（SQL 已按 disk 排序，域层按闭集顺序重排）：
// 排序是展示决策，属于域层。
func (r *MediaOpsRepo) MediaUsageByDisk(ctx context.Context) ([]content.MediaDiskUsage, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	// TODO(sqlc): 生成后改调 q.CountMediaFilesByDisk。
	rows, err := r.db.QueryContext(ctx, mediaUsageByDiskSQL)
	if err != nil {
		return nil, fmt.Errorf("adapter: 聚合媒体存储用量失败: %w", err)
	}
	// 用内联 defer 而不是同目录的 closeRows：sqlclosecheck 只认这个形状
	// （closeRows 是普通函数调用，它无法看到里面关的是哪一行）。
	// 关闭错误在这里没有处置价值——驱动会自行回收连接，而主流程错误
	// 已经通过返回值上报。
	defer func() { _ = rows.Close() }()

	out := make([]content.MediaDiskUsage, 0, 8)
	for rows.Next() {
		var (
			disk       string
			fileCount  int64
			totalBytes int64
		)
		if err := rows.Scan(&disk, &fileCount, &totalBytes); err != nil {
			return nil, fmt.Errorf("adapter: 扫描存储用量行失败: %w", err)
		}
		out = append(out, content.MediaDiskUsage{
			Disk:       content.MediaDisk(disk),
			FileCount:  fileCount,
			TotalBytes: totalBytes,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历存储用量结果集失败: %w", err)
	}
	return out, nil
}

// mediaUsageByDiskSQL 与 `db/queries/content/media_ops.sql` 的
// `CountMediaFilesByDisk` 逐字等价。
//
// COALESCE 是给 SUM 兜底：某驱动若只有 0 字节文件，SUM 得到 0；
// 但 GROUP BY 已保证每组至少一行，NULL 只可能来自 SUM 对 NULL 列的
// 处理（size_bytes 是 NOT NULL DEFAULT 0，实际不会发生）。
const mediaUsageByDiskSQL = `
SELECT disk, COUNT(*) AS file_count, COALESCE(SUM(size_bytes), 0) AS total_bytes
FROM content_media_files
GROUP BY disk
ORDER BY disk ASC`
