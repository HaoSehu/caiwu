package adapter

// catalog 域商品分组写路径适配器（`catalog.GroupWriter`）。
//
// # 对应端点
//
//	POST   /api/v1/admin/product_groups        → CreateGroup
//	PATCH  /api/v1/admin/product_groups/{id}   → UpdateGroup
//	DELETE /api/v1/admin/product_groups/{id}   → DeleteGroup
//	（三条都需要先解析目标层级）               → ResolveGroupCandidates
//
// # 为什么手写 SQL 而不是 sqlc
//
// 与 `catalog_admin_extra.go` / `catalog_write.go` 同一先例：本批硬约束不允许
// 执行 `sqlc generate`，而适配器一旦引用尚未生成的函数就直接编译失败。
// `db/queries/catalog/group_write.sql` 已登记**全部**语句（供协调者统一生成），
// 本文件的 SQL 与它逐字等价（空白归一后）；生成后可按 `TODO(sqlc)` 逐条替换，
// 列集与参数顺序不变。
//
// # 三张表而不是一张表
//
// 迁移 `000011_catalog.up.sql` 有意保留了 first/second/third 三张独立表
// （理由见该文件 §「为什么不合并」：一级分组带 code / product_type / icon /
// banner_image / is_system，二三级没有）。因此「按 (level, id) 写哪张表」
// 必须显式分支，不能 UNION 后 UPDATE。
//
// # 事务与前置校验
//
// 每个方法都是一个事务：
//
//   - Create：校验父存在（同事务内 SELECT ... FOR SHARE 之外只用普通读，
//     INSERT 的外键本身即为最终保证）→ INSERT → 回读；
//   - Update：行锁读（FOR UPDATE）→（换父时）校验新父层级 → UPDATE → 回读；
//   - Delete：行锁读（判定存在/系统分组）→ 子分组计数 → 商品计数 → DELETE。
//
// 为什么删除要计数而不是「直接删、让外键报错」：1452/1451 翻译成 409 只能给出
// 一条泛化文案，运营还得自己去查是「子分组」还是「商品」挡住的；显式计数能
// 在响应里指名原因，且避免了先撞外键再回滚的无谓写。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/go-sql-driver/mysql"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/catalog"
)

// errGroupWriteNotReady 表示零值适配器被调用。
var errGroupWriteNotReady = errors.New(
	"adapter: catalog 分组写适配器未初始化（请用 NewCatalogGroupWriteRepo 构造）")

// CatalogGroupWriteRepo 实现 `catalog.GroupWriter`。
type CatalogGroupWriteRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewCatalogGroupWriteRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewCatalogGroupWriteRepo(db *sql.DB) (*CatalogGroupWriteRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &CatalogGroupWriteRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var _ catalog.GroupWriter = (*CatalogGroupWriteRepo)(nil)

// ready 报告适配器是否已构造。
func (r *CatalogGroupWriteRepo) ready() error {
	if r == nil || r.db == nil {
		return errGroupWriteNotReady
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 层级解析
// ─────────────────────────────────────────────────────────────

// ResolveGroupCandidates 返回该 ID 在三张分组表中**全部**命中的 (level, id)。
//
// 三张表各自 AUTO_INCREMENT，同号跨层共存是正常状态（不是脏数据），
// 因此这里返回切片而不是单值，由领域层决定「唯一命中才放行、多处命中报歧义」。
// 顺序固定 level 升序，保证同一份数据每次给出相同的候选序列。
func (r *CatalogGroupWriteRepo) ResolveGroupCandidates(ctx context.Context, id uint64) ([]catalog.GroupRef, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, nil
	}
	out := make([]catalog.GroupRef, 0, 1)
	for _, probe := range []struct {
		level uint8
		query string
	}{
		{1, existsFirstGroupSQL},
		{2, existsSecondGroupSQL},
		{3, existsThirdGroupSQL},
	} {
		var exists bool
		if err := r.db.QueryRowContext(ctx, probe.query, id).Scan(&exists); err != nil {
			return nil, fmt.Errorf("adapter: 探测 %d 级分组存在性失败: %w", probe.level, err)
		}
		if exists {
			out = append(out, catalog.GroupRef{Level: probe.level, ID: id})
		}
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────
// 新建
// ─────────────────────────────────────────────────────────────

// CreateGroup 在 in.Level 对应的表中插入一行并回读。
func (r *CatalogGroupWriteRepo) CreateGroup(ctx context.Context, in catalog.GroupCreateInput) (*catalog.ProductGroup, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if !validGroupLevel(in.Level) {
		// 领域层已校验；这里兜一次是因为「写错表」是不可逆的数据污染。
		return nil, fmt.Errorf("adapter: 分组层级非法 %d（只允许 1/2/3）", in.Level)
	}
	if in.Level > 1 && in.ParentID == nil {
		// 同样兜一次：`insertGroupStatement` 会解引用 ParentID，nil 会 panic。
		// 领域层（resolveCreateLevel / assertParentForExplicitLevel）保证
		// 二三级必带父，但仓储层不该把「上游漏校验」变成一次进程级 panic——
		// handler 的 Recover 兜住后只剩一条没有业务码的 500，排查成本极高。
		return nil, fmt.Errorf("adapter: %d 级分组必须提供父分组（parent_id 为 nil）", in.Level)
	}

	var newID uint64
	err := r.runInTx(ctx, func(tx *sql.Tx) error {
		// 父分组存在性在 INSERT 前显式判定：并发删除父分组会走到 1452，
		// 那时翻译成「父分组不存在」文案已经准确，但错误发生在写之后；
		// 先判一次能让绝大多数前置失败不产生任何写。
		if in.ParentID != nil {
			parentExists, err := groupExists(ctx, tx, in.Level-1, *in.ParentID)
			if err != nil {
				return err
			}
			if !parentExists {
				return catalog.ErrGroupNotFound
			}
		}
		args, query := insertGroupStatement(in)
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return translateGroupWriteError(err, "新建分组", catalog.ErrGroupNotFound)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return fmt.Errorf("adapter: 读取新建分组主键失败: %w", err)
		}
		if id <= 0 {
			return fmt.Errorf("adapter: 新建分组未返回有效主键（%d）", id)
		}
		newID = uint64(id)
		return nil
	})
	if err != nil {
		return nil, err
	}
	// 回读放在事务外：回读失败不应回滚一次已经成功的创建（重试会重复建行）。
	return r.getGroup(ctx, catalog.GroupRef{Level: in.Level, ID: newID})
}

// insertGroupStatement 按层级构造 INSERT 语句与参数。
//
// 三张表的列集不同（一级多 code / product_type / icon / banner_image / is_system），
// 这里只写**调用方提供了值**的列，其余走列默认值：
//   - 一级的 code / slug 唯一键允许 NULL（MySQL 唯一索引对多个 NULL 不冲突），
//     不传就落 NULL，避免多家一级分组撞 uk_code / uk_slug；
//   - is_visible 由 enabled 决定，未传时由领域层给出默认可见。
func insertGroupStatement(in catalog.GroupCreateInput) ([]any, string) {
	visible := int8(1)
	if in.Enabled != nil && !*in.Enabled {
		visible = 0
	}
	switch in.Level {
	case 1:
		return []any{in.Name, in.SortOrder, visible}, insertFirstGroupSQL
	case 2:
		return []any{*in.ParentID, in.Name, in.SortOrder, visible}, insertSecondGroupSQL
	default:
		return []any{*in.ParentID, in.Name, in.SortOrder, visible}, insertThirdGroupSQL
	}
}

// ─────────────────────────────────────────────────────────────
// 修改
// ─────────────────────────────────────────────────────────────

// UpdateGroup 修改一行（部分更新），返回更新后的完整行。
//
// # 为什么逐字段拼 SET
//
// `GroupUpdateInput` 用 nil 表达「不改动」，而 SQL 没有「不改动」的字面量。
// 三条固定 UPDATE（只改 name / 只改 sort / 只改 enabled）会退化成 8 种组合；
// 这里按实际提交的字段拼 SET 子句，**列名是常量、值全部走参数**，
// 不存在注入面（不拼接任何用户输入）。
//
// 一个字段都没提交时直接回读返回：这是合法的 no-op（客户端可能只做了一次
// 带空体的保存），不该报 422。
func (r *CatalogGroupWriteRepo) UpdateGroup(ctx context.Context, ref catalog.GroupRef, in catalog.GroupUpdateInput) (*catalog.ProductGroup, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if !validGroupLevel(ref.Level) {
		return nil, fmt.Errorf("adapter: 分组层级非法 %d（只允许 1/2/3）", ref.Level)
	}

	err := r.runInTx(ctx, func(tx *sql.Tx) error {
		// 行锁读：确认存在，并让同一分组的并发修改串行化。
		exists, err := groupExistsForUpdate(ctx, tx, ref)
		if err != nil {
			return err
		}
		if !exists {
			return catalog.ErrGroupNotFound
		}
		if in.ParentID != nil {
			// 一级分组没有父列：ref.Level-1 会是 0，groupExists 会报层级非法。
			// 领域层已拒绝这条路径，适配器在这里给出可读错误而不是让
			// 「分组层级非法 0」这种文案冒到日志里。
			if ref.Level == 1 {
				return fmt.Errorf("adapter: 一级分组不能设置父分组（id=%d）", ref.ID)
			}
			parentExists, err := groupExists(ctx, tx, ref.Level-1, *in.ParentID)
			if err != nil {
				return err
			}
			if !parentExists {
				return catalog.ErrGroupNotFound
			}
		}
		query, args := buildGroupUpdateSQL(ref, in)
		if query == "" {
			return nil // 无字段提交：合法 no-op
		}
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return translateGroupWriteError(err, "修改分组", catalog.ErrGroupNotFound)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return r.getGroup(ctx, ref)
}

// buildGroupUpdateSQL 按提交字段拼出 UPDATE 语句（列名常量 + 值参数）。
//
// 返回空串表示没有可更新的字段。`updated_at` 由列上的
// `ON UPDATE CURRENT_TIMESTAMP(3)` 自动推进，不需要也不应该手工赋值。
//
// # 一级分支为什么显式跳过 ParentID
//
// 一级分组表**没有父列**（`groupTableAndParentColumn(1)` 的 parentCol 是空串）。
// 若原样拼出 `" = ?"`，SQL 会变成 `SET  = ?, name = ?` —— 语法错误，
// 且错误信息只会说「near '= ?'」，排查成本极高。领域层已拒绝「一级分组带父」，
// 这里再兜一次：静默忽略比抛错差，但仍优于发出非法 SQL（前者只是少改一个
// 本不该存在的字段，后者会让整次更新失败）。
func buildGroupUpdateSQL(ref catalog.GroupRef, in catalog.GroupUpdateInput) (string, []any) {
	table, parentCol := groupTableAndParentColumn(ref.Level)
	if table == "" {
		return "", nil
	}
	sets := make([]string, 0, 5)
	args := make([]any, 0, 6)
	if in.Name != nil {
		sets = append(sets, "name = ?")
		args = append(args, *in.Name)
	}
	if in.ParentID != nil && parentCol != "" {
		sets = append(sets, parentCol+" = ?")
		args = append(args, *in.ParentID)
	}
	if in.SortOrder != nil {
		sets = append(sets, "sort_order = ?")
		args = append(args, *in.SortOrder)
	}
	if in.Enabled != nil {
		visible := int8(0)
		if *in.Enabled {
			visible = 1
		}
		sets = append(sets, "is_visible = ?")
		args = append(args, visible)
	}
	if len(sets) == 0 {
		return "", nil
	}
	args = append(args, ref.ID)
	return "UPDATE " + table + " SET " + strings.Join(sets, ", ") + " WHERE id = ?", args
}

// ─────────────────────────────────────────────────────────────
// 删除
// ─────────────────────────────────────────────────────────────

// DeleteGroup 删除一行；有下级分组 / 商品 / 系统内置时拒绝。
func (r *CatalogGroupWriteRepo) DeleteGroup(ctx context.Context, ref catalog.GroupRef) error {
	if err := r.ready(); err != nil {
		return err
	}
	if !validGroupLevel(ref.Level) {
		return fmt.Errorf("adapter: 分组层级非法 %d（只允许 1/2/3）", ref.Level)
	}

	return r.runInTx(ctx, func(tx *sql.Tx) error {
		// 行锁读同时取 is_system：系统分组连「有没有子分组」都不必再查。
		system, exists, err := groupSystemFlagForUpdate(ctx, tx, ref)
		if err != nil {
			return err
		}
		if !exists {
			return catalog.ErrGroupNotFound
		}
		if system {
			return catalog.ErrGroupSystem
		}

		children, err := countChildGroups(ctx, tx, ref)
		if err != nil {
			return err
		}
		if children > 0 {
			return catalog.ErrGroupHasChildren
		}
		products, err := countGroupProducts(ctx, tx, ref)
		if err != nil {
			return err
		}
		if products > 0 {
			return catalog.ErrGroupHasProducts
		}

		query := deleteGroupSQL(ref.Level)
		res, err := tx.ExecContext(ctx, query, ref.ID)
		if err != nil {
			// 并发插入的子分组/商品会在这里撞外键（1451/1452），
			// 翻译成「仍有引用」而不是 500。
			return translateGroupWriteError(err, "删除分组", catalog.ErrGroupHasChildren)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("adapter: 读取删除分组影响行数失败: %w", err)
		}
		if affected == 0 {
			// 行锁读已确认存在，走到这里说明事务隔离下被并发删掉了。
			return catalog.ErrGroupNotFound
		}
		return nil
	})
}

// ─────────────────────────────────────────────────────────────
// 回读
// ─────────────────────────────────────────────────────────────

// getGroup 按 (level, id) 回读一行完整分组。
func (r *CatalogGroupWriteRepo) getGroup(ctx context.Context, ref catalog.GroupRef) (*catalog.ProductGroup, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	query := getGroupSQL(ref.Level)
	if query == "" {
		return nil, fmt.Errorf("adapter: 分组层级非法 %d（只允许 1/2/3）", ref.Level)
	}
	row := r.db.QueryRowContext(ctx, query, ref.ID)
	g, err := scanGroupRow(ref.Level, row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, catalog.ErrGroupNotFound
		}
		return nil, err
	}
	return g, nil
}

// rowScanner 是 `*sql.Row` 与 `*sql.Rows` 的公共读取面。
type rowScanner interface {
	Scan(dest ...any) error
}

// scanGroupRow 按层级扫描一行分组。
//
// 列序与 getGroupSQL 各层级的 SELECT 逐字对应：
//
//	一级：id, code, product_type, name, slug, description, icon, banner_image,
//	      sort_order, is_visible, is_system, created_at, updated_at
//	二级：id, first_product_group_id, name, slug, description, banner_image,
//	      sort_order, is_visible, created_at, updated_at
//	三级：id, second_product_group_id, name, slug, description, sort_order,
//	      is_visible, created_at, updated_at
func scanGroupRow(level uint8, row rowScanner) (*catalog.ProductGroup, error) {
	switch level {
	case 1:
		var (
			id          uint64
			code        sql.NullString
			productType sql.NullString
			name        string
			slug        sql.NullString
			description sql.NullString
			icon        sql.NullString
			bannerImage sql.NullString
			sortOrder   int32
			isVisible   uint8
			isSystem    uint8
			createdAt   sql.NullTime
			updatedAt   sql.NullTime
		)
		if err := row.Scan(&id, &code, &productType, &name, &slug, &description,
			&icon, &bannerImage, &sortOrder, &isVisible, &isSystem,
			&createdAt, &updatedAt); err != nil {
			return nil, err
		}
		return &catalog.ProductGroup{
			ID:              id,
			Level:           1,
			Code:            adminNullString(code),
			ProductTypeCode: adminNullString(productType),
			Name:            name,
			Slug:            adminNullString(slug),
			Description:     adminNullString(description),
			Icon:            adminNullString(icon),
			BannerImage:     adminNullString(bannerImage),
			SortOrder:       sortOrder,
			Visible:         isVisible != 0,
			System:          isSystem != 0,
			CreatedAt:       adminNullTime(createdAt),
			UpdatedAt:       adminNullTime(updatedAt),
		}, nil
	case 2:
		var (
			id          uint64
			firstID     uint64
			name        string
			slug        sql.NullString
			description sql.NullString
			bannerImage sql.NullString
			sortOrder   int32
			isVisible   uint8
			createdAt   sql.NullTime
			updatedAt   sql.NullTime
		)
		if err := row.Scan(&id, &firstID, &name, &slug, &description, &bannerImage,
			&sortOrder, &isVisible, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		parent := firstID
		return &catalog.ProductGroup{
			ID:          id,
			Level:       2,
			ParentID:    &parent,
			Name:        name,
			Slug:        adminNullString(slug),
			Description: adminNullString(description),
			BannerImage: adminNullString(bannerImage),
			SortOrder:   sortOrder,
			Visible:     isVisible != 0,
			CreatedAt:   adminNullTime(createdAt),
			UpdatedAt:   adminNullTime(updatedAt),
		}, nil
	case 3:
		var (
			id          uint64
			secondID    uint64
			name        string
			slug        sql.NullString
			description sql.NullString
			sortOrder   int32
			isVisible   uint8
			createdAt   sql.NullTime
			updatedAt   sql.NullTime
		)
		if err := row.Scan(&id, &secondID, &name, &slug, &description,
			&sortOrder, &isVisible, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		parent := secondID
		return &catalog.ProductGroup{
			ID:          id,
			Level:       3,
			ParentID:    &parent,
			Name:        name,
			Slug:        adminNullString(slug),
			Description: adminNullString(description),
			SortOrder:   sortOrder,
			Visible:     isVisible != 0,
			CreatedAt:   adminNullTime(createdAt),
			UpdatedAt:   adminNullTime(updatedAt),
		}, nil
	default:
		return nil, fmt.Errorf("adapter: 分组层级非法 %d（只允许 1/2/3）", level)
	}
}

// ─────────────────────────────────────────────────────────────
// 事务与辅助查询
// ─────────────────────────────────────────────────────────────

// runInTx 在单个事务内执行 fn，失败整体回滚。
func (r *CatalogGroupWriteRepo) runInTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adapter: 开启分组写事务失败: %w", err)
	}
	fnErr := fn(tx)
	if fnErr != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return errors.Join(fnErr, fmt.Errorf("adapter: 回滚分组写事务失败: %w", rbErr))
		}
		return fnErr
	}
	if cerr := tx.Commit(); cerr != nil {
		return fmt.Errorf("adapter: 提交分组写事务失败: %w", cerr)
	}
	return nil
}

// groupExists 判定指定层级的分组是否存在（无锁读）。
//
// 只用于「父分组是否存在」这类**随后还会被外键最终保证**的前置判定：
// 这里读到 true 后父仍可能被并发删掉，那一次会由 INSERT 的 1452 兜住，
// 两条路径都返回 ErrGroupNotFound，文案一致。
func groupExists(ctx context.Context, tx *sql.Tx, level uint8, id uint64) (bool, error) {
	query := existsGroupSQL(level)
	if query == "" {
		return false, fmt.Errorf("adapter: 分组层级非法 %d（只允许 1/2/3）", level)
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, query, id).Scan(&exists); err != nil {
		return false, fmt.Errorf("adapter: 探测 %d 级分组存在性失败: %w", level, err)
	}
	return exists, nil
}

// groupExistsForUpdate 加行锁确认分组存在。
func groupExistsForUpdate(ctx context.Context, tx *sql.Tx, ref catalog.GroupRef) (bool, error) {
	query := selectGroupForUpdateSQL(ref.Level)
	if query == "" {
		return false, fmt.Errorf("adapter: 分组层级非法 %d（只允许 1/2/3）", ref.Level)
	}
	var id uint64
	err := tx.QueryRowContext(ctx, query, ref.ID).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("adapter: 行锁读 %d 级分组失败: %w", ref.Level, err)
	}
	return true, nil
}

// groupSystemFlagForUpdate 加行锁读一行并返回 is_system。
//
// 一级分组才有 is_system 列；二三级恒为 false（它们的删除约束来自
// 子分组与商品，而不是系统标记）。
func groupSystemFlagForUpdate(ctx context.Context, tx *sql.Tx, ref catalog.GroupRef) (system, exists bool, err error) {
	if ref.Level != 1 {
		ok, err := groupExistsForUpdate(ctx, tx, ref)
		return false, ok, err
	}
	var isSystem uint8
	err = tx.QueryRowContext(ctx, selectFirstGroupSystemForUpdateSQL, ref.ID).Scan(&isSystem)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, false, nil
	case err != nil:
		return false, false, fmt.Errorf("adapter: 行锁读一级分组失败: %w", err)
	}
	return isSystem != 0, true, nil
}

// countChildGroups 统计直接下级分组数量。
func countChildGroups(ctx context.Context, tx *sql.Tx, ref catalog.GroupRef) (int64, error) {
	query := countChildGroupsSQL(ref.Level)
	if query == "" {
		return 0, nil // 三级是叶子层，没有下级分组
	}
	var n int64
	if err := tx.QueryRowContext(ctx, query, ref.ID).Scan(&n); err != nil {
		return 0, fmt.Errorf("adapter: 统计下级分组失败: %w", err)
	}
	return n, nil
}

// countGroupProducts 统计分组下的商品数。
//
// **不过滤 deleted_at**：`catalog_products.product_group_id` 外键是
// ON DELETE RESTRICT，软删行同样会挡住物理 DELETE；只数未删行会让
// 「删分组」在最后一步撞外键变成 500。
func countGroupProducts(ctx context.Context, tx *sql.Tx, ref catalog.GroupRef) (int64, error) {
	query := countGroupProductsSQL(ref.Level)
	if query == "" {
		return 0, nil
	}
	var n int64
	if err := tx.QueryRowContext(ctx, query, ref.ID).Scan(&n); err != nil {
		return 0, fmt.Errorf("adapter: 统计分组商品失败: %w", err)
	}
	return n, nil
}

// translateGroupWriteError 把 MySQL 具体错误翻译成域哨兵，其余原样包装。
//
// # 为什么 1451/1452 的落点随操作而变
//
// 同一个外键错误号在不同操作里指的是**完全相反**的两件事：
//
//   - 新建/修改时，唯一的域内外键是「指向父分组」——1452 只可能是
//     「父分组在判定之后被并发删掉了」，运营要改的是 parent_id，
//     因此落 `ErrGroupNotFound`（→ 404/422「父分组不存在」）；
//   - 删除时，外键来自**下级分组与商品**——1451/1452 只可能是
//     「刚才数的时候还没有、此刻被插进来了」，运营要先处理下级，
//     因此落 `ErrGroupHasChildren`（→ 409）。
//
// 早先实现把两者都落 ErrGroupHasChildren，新建时父被删会报「请先删除下级分组」，
// 是把运营往反方向引。fkAs 由调用方按操作语义传入。
//
// # 1062（唯一键）
//
// 分组表有 `uk_first_slug (first_product_group_id, slug)` 与
// `uk_second_slug (second_product_group_id, slug)`。本写路径不写 slug，
// 但**换父**会改变唯一键的前缀列：把 A 从父 1 挪到父 2，若父 2 下已有一个
// 同 slug 的分组，就会撞唯一键。这是正常的业务冲突（→ 409），不是数据损坏，
// 因此单独翻成 ErrGroupSlugConflict。
func translateGroupWriteError(err error, action string, fkAs error) error {
	var myErr *mysql.MySQLError
	if errors.As(err, &myErr) {
		switch myErr.Number {
		case 1451, 1452:
			return fkAs
		case 1062:
			return fmt.Errorf("%w（%s）", catalog.ErrGroupSlugConflict, myErr.Message)
		}
	}
	return fmt.Errorf("adapter: %s失败: %w", action, err)
}

// validGroupLevel 报告层级是否落在 1..3。
func validGroupLevel(level uint8) bool { return level >= 1 && level <= 3 }

// groupTableAndParentColumn 返回层级对应的表名与父列名。
func groupTableAndParentColumn(level uint8) (table, parentCol string) {
	switch level {
	case 1:
		return "catalog_first_product_groups", ""
	case 2:
		return "catalog_second_product_groups", "first_product_group_id"
	case 3:
		return "catalog_third_product_groups", "second_product_group_id"
	default:
		return "", ""
	}
}

// existsGroupSQL 返回某层级的存在性探测语句。
func existsGroupSQL(level uint8) string {
	switch level {
	case 1:
		return existsFirstGroupSQL
	case 2:
		return existsSecondGroupSQL
	case 3:
		return existsThirdGroupSQL
	default:
		return ""
	}
}

// selectGroupForUpdateSQL 返回某层级的行锁读语句。
func selectGroupForUpdateSQL(level uint8) string {
	switch level {
	case 1:
		return selectFirstGroupForUpdateSQL
	case 2:
		return selectSecondGroupForUpdateSQL
	case 3:
		return selectThirdGroupForUpdateSQL
	default:
		return ""
	}
}

// getGroupSQL 返回某层级的完整回读语句。
func getGroupSQL(level uint8) string {
	switch level {
	case 1:
		return getFirstGroupSQL
	case 2:
		return getSecondGroupSQL
	case 3:
		return getThirdGroupSQL
	default:
		return ""
	}
}

// deleteGroupSQL 返回某层级的删除语句。
func deleteGroupSQL(level uint8) string {
	switch level {
	case 1:
		return deleteFirstGroupSQL
	case 2:
		return deleteSecondGroupSQL
	case 3:
		return deleteThirdGroupSQL
	default:
		return ""
	}
}

// countChildGroupsSQL 返回某层级的下级分组计数语句（三级无下级）。
func countChildGroupsSQL(level uint8) string {
	switch level {
	case 1:
		return countSecondGroupsByFirstSQL
	case 2:
		return countThirdGroupsBySecondSQL
	default:
		return ""
	}
}

// countGroupProductsSQL 返回某层级分组下的商品计数语句。
func countGroupProductsSQL(level uint8) string {
	switch level {
	case 1:
		return countProductsInFirstGroupSQL
	case 2:
		return countProductsInSecondGroupSQL
	case 3:
		return countProductsInThirdGroupSQL
	default:
		return ""
	}
}

// ─────────────────────────────────────────────────────────────
// SQL 常量（与 db/queries/catalog/group_write.sql 逐字等价）
// ─────────────────────────────────────────────────────────────

// ── 存在性探测 ──

// TODO(sqlc): 生成后改调 q.ExistsFirstProductGroup（见 group_write.sql）。
const existsFirstGroupSQL = `SELECT EXISTS(SELECT 1 FROM catalog_first_product_groups WHERE id = ?)`

// TODO(sqlc): 生成后改调 q.ExistsSecondProductGroup。
const existsSecondGroupSQL = `SELECT EXISTS(SELECT 1 FROM catalog_second_product_groups WHERE id = ?)`

// TODO(sqlc): 生成后改调 q.ExistsThirdProductGroup（复用 `product_write.sql`
// 的同名查询：同一条 SQL，sqlc 全局单包生成，重复声明会报重名）。
const existsThirdGroupSQL = `SELECT EXISTS(SELECT 1 FROM catalog_third_product_groups WHERE id = ?)`

// ── 行锁读 ──

// TODO(sqlc): 生成后改调 q.LockFirstProductGroup。
const selectFirstGroupForUpdateSQL = `SELECT id FROM catalog_first_product_groups WHERE id = ? FOR UPDATE`

// TODO(sqlc): 生成后改调 q.LockSecondProductGroup。
const selectSecondGroupForUpdateSQL = `SELECT id FROM catalog_second_product_groups WHERE id = ? FOR UPDATE`

// TODO(sqlc): 生成后改调 q.LockThirdProductGroup。
const selectThirdGroupForUpdateSQL = `SELECT id FROM catalog_third_product_groups WHERE id = ? FOR UPDATE`

// TODO(sqlc): 生成后改调 q.LockFirstProductGroupSystem。
const selectFirstGroupSystemForUpdateSQL = `SELECT is_system FROM catalog_first_product_groups WHERE id = ? FOR UPDATE`

// ── INSERT ──

// TODO(sqlc): 生成后改调 q.InsertFirstProductGroup。
const insertFirstGroupSQL = `INSERT INTO catalog_first_product_groups (name, sort_order, is_visible)
VALUES (?, ?, ?)`

// TODO(sqlc): 生成后改调 q.InsertSecondProductGroup。
const insertSecondGroupSQL = `INSERT INTO catalog_second_product_groups
  (first_product_group_id, name, sort_order, is_visible)
VALUES (?, ?, ?, ?)`

// TODO(sqlc): 生成后改调 q.InsertThirdProductGroup。
const insertThirdGroupSQL = `INSERT INTO catalog_third_product_groups
  (second_product_group_id, name, sort_order, is_visible)
VALUES (?, ?, ?, ?)`

// ── 回读（列序与 scanGroupRow 逐字对应）──

// TODO(sqlc): 生成后改调 q.GetFirstProductGroup。
const getFirstGroupSQL = `SELECT id, code, product_type, name, slug, description, icon, banner_image,
       sort_order, is_visible, is_system, created_at, updated_at
FROM catalog_first_product_groups
WHERE id = ?`

// TODO(sqlc): 生成后改调 q.GetSecondProductGroup。
const getSecondGroupSQL = `SELECT id, first_product_group_id, name, slug, description, banner_image,
       sort_order, is_visible, created_at, updated_at
FROM catalog_second_product_groups
WHERE id = ?`

// TODO(sqlc): 生成后改调 q.GetThirdProductGroup。
const getThirdGroupSQL = `SELECT id, second_product_group_id, name, slug, description,
       sort_order, is_visible, created_at, updated_at
FROM catalog_third_product_groups
WHERE id = ?`

// ── 删除前置计数 ──

// TODO(sqlc): 生成后改调 q.CountSecondGroupsByFirst。
const countSecondGroupsByFirstSQL = `SELECT COUNT(*) FROM catalog_second_product_groups WHERE first_product_group_id = ?`

// TODO(sqlc): 生成后改调 q.CountThirdGroupsBySecond。
const countThirdGroupsBySecondSQL = `SELECT COUNT(*) FROM catalog_third_product_groups WHERE second_product_group_id = ?`

// 商品计数**不过滤 deleted_at**（外键 RESTRICT 对软删行同样生效）。
// 一级/二级分组按「子孙分组」统计：商品只挂在三级分组上，直接按
// product_group_id 统计会恒为 0，让删除在最后一步撞外键变成 500。

// TODO(sqlc): 生成后改调 q.CountProductsInFirstGroup。
const countProductsInFirstGroupSQL = `SELECT COUNT(*)
FROM catalog_products p
JOIN catalog_third_product_groups t ON t.id = p.product_group_id
JOIN catalog_second_product_groups s ON s.id = t.second_product_group_id
WHERE s.first_product_group_id = ?`

// TODO(sqlc): 生成后改调 q.CountProductsInSecondGroup。
const countProductsInSecondGroupSQL = `SELECT COUNT(*)
FROM catalog_products p
JOIN catalog_third_product_groups t ON t.id = p.product_group_id
WHERE t.second_product_group_id = ?`

// TODO(sqlc): 生成后改调 q.CountProductsInThirdGroup。
const countProductsInThirdGroupSQL = `SELECT COUNT(*) FROM catalog_products WHERE product_group_id = ?`

// ── DELETE ──

// TODO(sqlc): 生成后改调 q.DeleteFirstProductGroup。
const deleteFirstGroupSQL = `DELETE FROM catalog_first_product_groups WHERE id = ?`

// TODO(sqlc): 生成后改调 q.DeleteSecondProductGroup。
const deleteSecondGroupSQL = `DELETE FROM catalog_second_product_groups WHERE id = ?`

// TODO(sqlc): 生成后改调 q.DeleteThirdProductGroup。
const deleteThirdGroupSQL = `DELETE FROM catalog_third_product_groups WHERE id = ?`
