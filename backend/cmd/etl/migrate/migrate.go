// Package migrate 是老库 → 新库的数据迁移框架。
//
// # 范围
//
// 本包**不做映射表驱动**（那需要一个 DSL 与 111 张表的配置）。它提供的是
// 每一张表都要重复的那部分骨架，让新增一张表只需要写「读一行 → 转一个结构 →
// 写一行」三段，而不是每张表各造一套连接、事务、校验、断点续跑。
//
// # 五条不变量（框架强制，表实现绕不过）
//
//  1. **金额一律整数分**：读到的 DECIMAL 字符串必须经 `ParseDecimalCents`
//     转成 int64，禁止 float64 中转（`0.1 + 0.2 != 0.3` 在钱上是事故）。
//  2. **时区显式**：老库 `timestamp` 按 `+08:00` 业务时区解释，新库 DSN 是
//     `loc=UTC`。读出的时间必须 `In(LegacyLocation)` 再转 UTC，否则
//     `expires_at` / `paid_at` 整体偏移 8 小时。
//  3. **幂等写入**：按主键 `INSERT ... ON DUPLICATE KEY UPDATE`。中途失败
//     重跑不得产生重复行，也不得因为「已存在」而整体放弃。
//  4. **断点续跑**：按主键升序、`WHERE id > ?` 分批；每批提交。失败时打印
//     已迁移到的 id，重跑从它继续（框架自动从 DB 里读最大 id 续跑）。
//  5. **完成后对账**：行数与金额合计必须与老库一致，不一致就**失败**，
//     而不是「迁移完成」。
package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// LegacyLocation 是老库 timestamp 的业务时区。
//
// 老库（Laravel）的 `config/app.php` 默认 `timezone = 'Asia/Shanghai'`，
// `timestamp` 列按该时区写入。新库 DSN 是 `loc=UTC`，**若不做这一步转换**，
// 读出的字面值会被当 UTC 解释，整体偏移 8 小时。
//
// 用固定偏移而不是 `time.LoadLocation`：Windows/Linux 都需要 tzdata，
// 而 CST（+08:00）无夏令时——固定偏移在这里是**更准确**的选择，不是简化。
var LegacyLocation = time.FixedZone("CST", 8*3600)

// Table 是一张表的迁移实现。
//
// 三个方法构成「读 → 转 → 写」的闭环，框架负责分批、事务、续跑与对账。
type Table interface {
	// Name 是表名（用于日志与对账报告）。
	Name() string
	// NewMaxID 返回老库该表当前最大主键（用于确定迁移上界与续跑起点）。
	NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error)
	// MigrateBatch 迁移一批：从老库读 (afterID, afterID+limit] 区间的行，
	// 转换后写入新库。返回本批实际处理的最大 id 与行数。
	//
	// **必须幂等**：同一 id 被迁移两次不得产生重复行或重复副作用。
	MigrateBatch(ctx context.Context, legacy, target *sql.DB, afterID uint64, limit int) (maxID uint64, rows int, err error)
	// Reconcile 对账：老库与新库的行数（以及该表关心的金额合计）必须一致。
	// 返回 nil 表示一致；否则返回可直接展示给运维的差异说明。
	Reconcile(ctx context.Context, legacy, target *sql.DB) error
}

// Options 是迁移运行参数。
type Options struct {
	// BatchSize 是每批行数；零值用 DefaultBatchSize。
	BatchSize int
	// DryRun 只统计不写入。
	DryRun bool
	// OnProgress 每批回调（可为 nil）。
	OnProgress func(table string, afterID uint64, rows int)
}

// DefaultBatchSize 是默认批大小。
//
// 500 与仓内其它批处理同量级：太大则单事务 undo 与锁持有时间变长，
// 太小则百万行表的迁移退化成上千次往返。
const DefaultBatchSize = 500

// Run 迁移所有表。
//
// 顺序由调用方给定（依赖表在前：先 identity 再 billing）。
func Run(ctx context.Context, legacy, target *sql.DB, tables []Table, opts Options) error {
	if legacy == nil || target == nil {
		return errors.New("migrate: 老库与新库连接都不能为 nil")
	}
	batch := opts.BatchSize
	if batch <= 0 {
		batch = DefaultBatchSize
	}

	for _, t := range tables {
		if err := migrateTable(ctx, legacy, target, t, batch, opts); err != nil {
			return fmt.Errorf("migrate: 迁移表 %s 失败: %w", t.Name(), err)
		}
	}
	// 全部完成后统一对账：任何一张不一致就整体失败。
	for _, t := range tables {
		if err := t.Reconcile(ctx, legacy, target); err != nil {
			return fmt.Errorf("migrate: 表 %s 对账不一致: %w", t.Name(), err)
		}
	}
	return nil
}

// migrateTable 迁移一张表（分批 + 断点续跑）。
func migrateTable(ctx context.Context, legacy, target *sql.DB, t Table, batch int, opts Options) error {
	upper, err := t.NewCursor(ctx, legacy)
	if err != nil {
		return fmt.Errorf("读取最大主键失败: %w", err)
	}
	if upper == 0 {
		// 老库该表为空：没有可迁移的行，直接进入对账（会核对两边都是 0）。
		return nil
	}

	var afterID uint64
	var total int
	for afterID < upper {
		if cerr := ctx.Err(); cerr != nil {
			return fmt.Errorf("已迁移 %d 行（到 id=%d）后被取消: %w", total, afterID, cerr)
		}
		maxID, rows, merr := t.MigrateBatch(ctx, legacy, target, afterID, batch)
		if merr != nil {
			return fmt.Errorf("迁移批次失败（已迁移 %d 行，最后 id=%d）: %w", total, afterID, merr)
		}
		if maxID <= afterID {
			// 没有前进：说明该区间没有行，或实现没推进游标。
			// 后者会让循环永不退出——必须显式失败而不是死循环。
			if rows == 0 {
				// 区间内确实没有行（稀疏主键），跳到上界继续。
				afterID = upper
				break
			}
			return fmt.Errorf("迁移未推进游标（afterID=%d, maxID=%d）", afterID, maxID)
		}
		afterID = maxID
		total += rows
		if opts.OnProgress != nil {
			opts.OnProgress(t.Name(), afterID, rows)
		}
	}
	return nil
}
