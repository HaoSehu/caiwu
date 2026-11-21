package adapter

// 供应商**修改**的仓储实现（`upstream.SupplierUpdateRepository`）。
//
// # 为什么单独一个文件
//
// `upstream.go` 承担的语义已经很多（读路径 + 绑定 + 手写 SQL 缺口说明）；
// 修改是另一条链路：它要写 `updated_at`、要区分「行不存在」与「值未变化」、
// 要把驱动错误翻译成域哨兵。混进同文件会让「这条错误是读路径还是写路径的」
// 只能靠读函数体判断。
//
// # 为什么调用 sqlc 生成的 `UpdateSupplier`
//
// 查询真源是 `db/queries/upstream/upstream.sql` 的 `-- name: UpdateSupplier`，
// `db/gen/upstream.sql.go` 已按它生成 `Queries.UpdateSupplier`
// （协调者的 `sqlc generate` 已落地）。仓储规则要求「所有查询经 sqlc 生成，
// 禁止手写 SQL」，因此在生成可用后不再保留一份逐字复制的常量：
// 两份真源即便当下一致，也会在下次改列时静默分叉。
//
// 走 `r.store.queries(ctx)` 而不是直接 `dbgen.New(r.store.db)`：前者在 ctx
// 上挂了事务作用域时返回事务内的 Queries，与其它写路径保持同一事务边界。
//
// # 关于「0 行受影响」
//
// MySQL 默认返回 **changed rows** 而不是 matched rows（除非 DSN 打开
// clientFoundRows）：保存时什么都没改（例如运营只点了保存）会得到 0，
// 与「行已被并发删除」无法区分。因此 0 行时回查一次主键——行在 → 幂等成功，
// 行不在 → `ErrSupplierNotFound`（服务层映射 404）。回查只在 0 行时发生，
// 正常修改没有额外往返。
//
// # 为什么错误翻译在这里而不是服务层
//
// `uk_code` 冲突（MySQL 1062）是**存储事实**：服务层不 import 驱动，
// 也无从知道冲突来自哪条索引。翻译成 `ErrSupplierCodeTaken` 是本层的职责，
// HTTP 层据此输出 409（与创建路径同一口径）。本语句不写 `code`，正常路径
// 撞不到 `uk_code`；保留翻译是为了「将来放开编码编辑」时不会把驱动原始
// 错误透给客户端（那会泄露索引名与 SQL 片段）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/upstream"
)

// 编译期断言：修改仓储必须满足域契约（签名漂移在编译期暴露）。
var _ upstream.SupplierUpdateRepository = (*UpstreamSupplierRepo)(nil)

// Update 写入整行可编辑字段（不含 code / created_at）。
//
// 语句来自 sqlc 生成的 `Queries.UpdateSupplier`（真源
// `db/queries/upstream/upstream.sql` 的同名查询），因此 `code` 列在 SQL 层
// 就不存在第二处拷贝——编码不可修改只由服务层判断，SQL 少一列是第二道保证。
func (r *UpstreamSupplierRepo) Update(ctx context.Context, s *upstream.Supplier, now time.Time) error {
	if !r.ready() {
		return errUpstreamAdapterNotReady
	}
	if s == nil {
		return errors.New("adapter: 供应商不能为 nil")
	}
	if s.ID == 0 {
		return errors.New("adapter: 供应商 ID 不能为 0")
	}
	if now.IsZero() {
		// 传零值会让「最后修改时间」落成 0001-01-01，比 NULL 更难发现。
		return errors.New("adapter: updated_at 不能为零值时间")
	}

	dbStatus, err := upSupplierStatusToDB(s.Status)
	if err != nil {
		return err
	}

	res, err := r.store.queries(ctx).UpdateSupplier(ctx, dbgen.UpdateSupplierParams{
		Name:         s.Name,
		ContactName:  upStringPtrToNull(s.ContactName),
		ContactPhone: upStringPtrToNull(s.ContactPhone),
		ContactEmail: upStringPtrToNull(s.ContactEmail),
		Website:      upStringPtrToNull(s.Website),
		Status:       dbStatus,
		SortOrder:    s.SortOrder,
		Notes:        upStringPtrToNull(s.Notes),
		// 列可空：传 NULL 会清空「最后修改时间」，必须给非空 UTC。
		UpdatedAt: sql.NullTime{Time: now.UTC(), Valid: true},
		ID:        s.ID,
	})
	if err != nil {
		if isDuplicateKey(err) {
			return fmt.Errorf("adapter: 供应商 %d 的编码唯一键冲突: %w", s.ID, upstream.ErrSupplierCodeTaken)
		}
		return fmt.Errorf("adapter: 修改供应商 %d 失败: %w", s.ID, err)
	}

	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("adapter: 读取供应商 %d 的受影响行数失败: %w", s.ID, err)
	}
	if affected > 0 {
		return nil
	}
	// 0 行：可能是「值未变化」，也可能是「行不存在」。回查区分。
	if _, gerr := r.GetByID(ctx, s.ID); gerr != nil {
		if errors.Is(gerr, upstream.ErrSupplierNotFound) {
			return upstream.ErrSupplierNotFound
		}
		return gerr
	}
	return nil
}
