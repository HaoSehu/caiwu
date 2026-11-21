// identity_member_level_admin.go —— 管理端会员等级的适配器
// （`identity.MemberLevelAdminRepo`）。
//
// # 为什么手写 SQL 而不是 sqlc
//
// 本批三条查询（列表 + 会员数、名称查重、新建）需要新增 sqlc 声明才能生成；
// 而任务的硬约束禁止改 `db/gen/**`。仓内已有同一先例：`identity.go` 的
// `identityListDiscountsByLevelSQL` 等六条手写查询，理由与这里相同。
//
// 手写 SQL 与生成物共用同一套执行器选择：ctx 上挂了 txScope 就走同一事务，
// 否则走 *sql.DB（见 `identityBase.executor`）。
//
// # 为什么不用 sqlc 生成物里的 ListMemberLevels
//
// 它只返回等级本体，不返回会员数，也不返回折扣比例——而契约的
// `MemberLevel` 要求 `member_count`，列表还必须回显 `discount_bp`
// （见 internal/identity/member_level_admin.go 的文件头）。
// 用三条小查询拼装（等级 + 分组会员数 + 分组折扣）比一条巨型 LEFT JOIN
// 更易读，也不会因某个 JOIN 条件写错而静默少行。
package adapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/identity"
)

// identityMemberLevelAdminColumns 是等级本体列清单（与 ListMemberLevels 逐字一致）。
const identityMemberLevelAdminColumns = `id, name, status, remark, created_at, updated_at`

// identityListMemberLevelsWithMetaSQL 列出全部等级（含停用）。
//
// 只选本体列，会员数与折扣由下面两条 GROUP BY 查询补齐：
// 一条不返回任何等级的 LEFT JOIN 会让「等级列表」本身依赖折扣表与用户表的
// 行数，而这两张表都可能很大（identity_users 是主表）。
const identityListMemberLevelsWithMetaSQL = `SELECT ` + identityMemberLevelAdminColumns + `
FROM identity_member_levels
ORDER BY id`

// identityCountMembersByLevelSQL 按等级聚合会员数。
//
// **只统计未软删会员**：软删账号不占等级配额，把它们算进去会让运营误判
// 「这个等级还有人，不能删」。
// 只返回「有会员的等级」——调用方对缺失等级补 0，避免 LEFT JOIN 语义的歧义。
const identityCountMembersByLevelSQL = `SELECT member_level_id, COUNT(*)
FROM identity_users
WHERE deleted_at IS NULL AND member_level_id IS NOT NULL
GROUP BY member_level_id`

// identityDiscountsByLevelSQL 按等级聚合折扣。
//
// 一个等级可以有多档折扣（唯一键是「等级 × 营销组」）。契约的
// `discount_bp` 是单值，因此按以下口径归一：
//   - 该等级**只有一条** type=1（保留比例）折扣 → 取它；
//   - 该等级有**多条** → 返回 NULL（不猜），由消费方按「未配置」渲染；
//   - 该等级只有 type=2（固定减免）折扣 → 返回 NULL：固定减免是金额，
//     不能伪装成比例。
//
// 为什么不用 `MIN`/`MAX` 取一条：那会在多组配置不同折扣时静默返回其中一个，
// 运营看到 9000 却不知道它对应哪个组——比返回空更难排查。
const identityDiscountsByLevelSQL = `SELECT member_level_id,
       CASE WHEN COUNT(*) = 1 AND MAX(discount_type) = 1
            THEN MAX(discount_ratio_bp) ELSE NULL END
FROM identity_member_level_group_discounts
GROUP BY member_level_id`

// identityCountMemberLevelsByNameSQL 名称查重。
//
// `exclude_id = 0` 表示新建；更新时传自身 ID 以允许保留原名。
// 表上 `name` **没有**唯一索引（对比 catalog_product_groups 的 uk_name），
// 因此唯一性只能在应用层保证（先查后插）。
const identityCountMemberLevelsByNameSQL = `SELECT COUNT(*)
FROM identity_member_levels
WHERE name = ? AND (? = 0 OR id <> ?)`

// identityInsertMemberLevelSQL 新建等级。
//
// 只写三列：表上只有 name / status / remark（见 000014 迁移）。
const identityInsertMemberLevelSQL = `INSERT INTO identity_member_levels (name, status, remark)
VALUES (?, ?, ?)`

// identityGetMemberLevelByIDSQL 回读新建的等级（拿 DB 生成的时间列）。
const identityGetMemberLevelByIDSQL = `SELECT ` + identityMemberLevelAdminColumns + `
FROM identity_member_levels WHERE id = ?`

// identityUpsertLevelDiscountSQL 写入「等级 × 营销组」折扣。
//
// `ON DUPLICATE KEY UPDATE` 而不是「先删后插」：
//   - 唯一键 `uk_level_group` 决定冲突行；
//   - 同一条语句在并发下也是原子的，不会出现「删掉后插入失败」的空窗。
//
// 只写 type=1 的形状（discount_ratio_bp 非空、discount_amount_cents 为 NULL），
// 以满足 `ck_mlgd_shape`。`discount_ratio_bp` 是 INT UNSIGNED，负值会被
// MySQL 拒绝——域层已在入口拦住（1..10000）。
const identityUpsertLevelDiscountSQL = `INSERT INTO identity_member_level_group_discounts
  (member_level_id, marketing_product_group_id, discount_type, discount_ratio_bp, discount_amount_cents)
VALUES (?, ?, 1, ?, NULL)
ON DUPLICATE KEY UPDATE
  discount_type = 1,
  discount_ratio_bp = VALUES(discount_ratio_bp),
  discount_amount_cents = NULL`

// identityListMarketingGroupIDsSQL 列出营销组 ID（用于确定默认组）。
//
// 读的是 `catalog_product_groups`（000011，有域内外键的口径），
// 与 `internal/catalog` 的营销组实现同一张表——两处若读不同的同义表，
// 「运营在营销组页面看到 3 个组」与「等级折扣说无法确定」会互相矛盾。
const identityListMarketingGroupIDsSQL = `SELECT id FROM catalog_product_groups ORDER BY id LIMIT 2`

// IdentityMemberLevelAdminRepo 实现 `identity.MemberLevelAdminRepo`。
type IdentityMemberLevelAdminRepo struct {
	identityBase
}

// NewIdentityMemberLevelAdminRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewIdentityMemberLevelAdminRepo(db *sql.DB) (*IdentityMemberLevelAdminRepo, error) {
	base, err := newIdentityBase(db)
	if err != nil {
		return nil, err
	}
	return &IdentityMemberLevelAdminRepo{identityBase: base}, nil
}

// 编译期断言：适配器必须真的满足域接口。
var _ identity.MemberLevelAdminRepo = (*IdentityMemberLevelAdminRepo)(nil)

// ready 是零值守卫。
//
// `identityBase.executor` 本身也会在 `db` 与 `q` 都为空时报错，但那是
// **方法调用之后**：`r.executor` 在 `r == nil` 时已经先解引用 panic 了。
// 本方法让「漏调构造函数」返回一个明确的装配错误，而不是空指针崩溃——
// 崩溃会带着整个进程退出，而装配错误只影响这一个端点。
func (r *IdentityMemberLevelAdminRepo) ready() error {
	if r == nil {
		return errIdentityRepoNil
	}
	return nil
}

// ListLevelsWithCounts 返回全部等级、各自的会员数与折扣比例。
//
// 三次查询而不是一次 JOIN：理由见 `identityListMemberLevelsWithMetaSQL`。
// 三次之间没有事务包裹——等级配置是低频写、读侧容忍毫秒级不一致
// （新建等级的瞬间查列表可能看到等级但会员数还是 0，这本来就是事实）。
func (r *IdentityMemberLevelAdminRepo) ListLevelsWithCounts(ctx context.Context) (
	[]identity.MemberLevelWithCount, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	ex, err := r.executor(ctx)
	if err != nil {
		return nil, err
	}

	levels, err := r.listLevels(ctx, ex)
	if err != nil {
		return nil, err
	}
	if len(levels) == 0 {
		return []identity.MemberLevelWithCount{}, nil
	}

	counts, err := r.memberCountsByLevel(ctx, ex)
	if err != nil {
		return nil, err
	}
	discounts, err := r.discountsByLevel(ctx, ex)
	if err != nil {
		return nil, err
	}

	out := make([]identity.MemberLevelWithCount, 0, len(levels))
	for i := range levels {
		id := levels[i].ID
		out = append(out, identity.MemberLevelWithCount{
			MemberLevel: levels[i],
			MemberCount: counts[id], // 缺失即为 0（无会员）
			DiscountBP:  discounts[id],
		})
	}
	return out, nil
}

// listLevels 读等级本体。
func (r *IdentityMemberLevelAdminRepo) listLevels(ctx context.Context,
	ex identityExecer) ([]identity.MemberLevel, error) {
	rows, err := ex.QueryContext(ctx, identityListMemberLevelsWithMetaSQL)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询会员等级失败: %w", err)
	}
	defer rows.Close()

	out := make([]identity.MemberLevel, 0, 8)
	for rows.Next() {
		var (
			id        uint64
			name      string
			status    int8
			remark    sql.NullString
			createdAt time.Time
			updatedAt time.Time
		)
		if scanErr := rows.Scan(&id, &name, &status, &remark, &createdAt, &updatedAt); scanErr != nil {
			return nil, fmt.Errorf("adapter: 扫描会员等级行失败: %w", scanErr)
		}
		out = append(out, identity.MemberLevel{
			ID:        id,
			Name:      name,
			Status:    identity.MemberLevelStatus(status),
			Remark:    identityNullToStringPtr(remark),
			CreatedAt: createdAt,
			UpdatedAt: updatedAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历会员等级失败: %w", err)
	}
	return out, nil
}

// memberCountsByLevel 读「等级 → 会员数」映射。
func (r *IdentityMemberLevelAdminRepo) memberCountsByLevel(ctx context.Context,
	ex identityExecer) (map[uint64]int64, error) {
	rows, err := ex.QueryContext(ctx, identityCountMembersByLevelSQL)
	if err != nil {
		return nil, fmt.Errorf("adapter: 统计等级会员数失败: %w", err)
	}
	defer rows.Close()

	out := make(map[uint64]int64, 8)
	for rows.Next() {
		var (
			levelID uint64
			count   int64
		)
		if scanErr := rows.Scan(&levelID, &count); scanErr != nil {
			return nil, fmt.Errorf("adapter: 扫描等级会员数失败: %w", scanErr)
		}
		out[levelID] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历等级会员数失败: %w", err)
	}
	return out, nil
}

// discountsByLevel 读「等级 → 折扣比例」映射。
//
// 映射里没有某个等级，或在途值为 NULL，都表示「无法用单值表达」
// （无折扣 / 多组配置 / 只有固定减免），域层按 0 渲染。
func (r *IdentityMemberLevelAdminRepo) discountsByLevel(ctx context.Context,
	ex identityExecer) (map[uint64]int32, error) {
	rows, err := ex.QueryContext(ctx, identityDiscountsByLevelSQL)
	if err != nil {
		return nil, fmt.Errorf("adapter: 统计等级折扣失败: %w", err)
	}
	defer rows.Close()

	out := make(map[uint64]int32, 8)
	for rows.Next() {
		var (
			levelID uint64
			ratioBP sql.NullInt64
		)
		if scanErr := rows.Scan(&levelID, &ratioBP); scanErr != nil {
			return nil, fmt.Errorf("adapter: 扫描等级折扣失败: %w", scanErr)
		}
		if !ratioBP.Valid {
			// NULL 表示多组配置 / 仅固定减免：不写入映射（域层按 0 处理）。
			continue
		}
		// `discount_ratio_bp` 是 INT UNSIGNED 且 CHECK 限定 0..10000，
		// 理论上不会越界；这里仍显式判界，避免脏数据回绕成负数。
		if ratioBP.Int64 < 0 || ratioBP.Int64 > memberLevelRatioBPMax {
			return nil, fmt.Errorf(
				"adapter: 等级 %d 的折扣比例 %d 越界（0..%d），数据损坏",
				levelID, ratioBP.Int64, memberLevelRatioBPMax)
		}
		out[levelID] = int32(ratioBP.Int64) // #nosec G115 -- 上一行已判界
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历等级折扣失败: %w", err)
	}
	return out, nil
}

// memberLevelRatioBPMax 是 `discount_ratio_bp` 的 CHECK 上界（万分比满额）。
const memberLevelRatioBPMax = 10000

// CountByName 返回同名等级数；excludeID 为 0 表示新建。
func (r *IdentityMemberLevelAdminRepo) CountByName(ctx context.Context,
	name string, excludeID uint64) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	ex, err := r.executor(ctx)
	if err != nil {
		return 0, err
	}
	// excludeID 是 BIGINT UNSIGNED；传 int64 会让 >MaxInt64 的 ID 变成负数。
	// 管理端 ID 远小于该上限，但仍显式判界，避免「判断条件静默失效」。
	exclude, ok := uint64ToNullInt64(excludeID)
	if !ok {
		return 0, fmt.Errorf("adapter: 排除的等级 ID %d 超出 BIGINT 上限", excludeID)
	}
	var count int64
	if scanErr := ex.QueryRowContext(ctx, identityCountMemberLevelsByNameSQL,
		name, exclude.Int64, exclude.Int64).Scan(&count); scanErr != nil {
		return 0, fmt.Errorf("adapter: 校验会员等级名称失败: %w", scanErr)
	}
	return count, nil
}

// CreateLevel 插入一条等级并回读。
func (r *IdentityMemberLevelAdminRepo) CreateLevel(ctx context.Context,
	in identity.MemberLevelCreateInput) (*identity.MemberLevel, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	ex, err := r.executor(ctx)
	if err != nil {
		return nil, err
	}
	remark := nullStringFromStringPtr(in.Remark)
	res, err := ex.ExecContext(ctx, identityInsertMemberLevelSQL,
		strings.TrimSpace(in.Name), int8(in.Status), remark)
	if err != nil {
		// 唯一键冲突在表上不存在（name 无唯一索引），但并发下仍可能由
		// 未来加的索引触发；翻译成域哨兵而不是 500。
		if isDuplicateKey(err) {
			return nil, fmt.Errorf("adapter: 会员等级名称冲突: %w", identity.ErrMemberLevelNameConflict)
		}
		return nil, fmt.Errorf("adapter: 新建会员等级失败: %w", err)
	}
	id, idErr := res.LastInsertId()
	if idErr != nil {
		return nil, fmt.Errorf("adapter: 读取新建会员等级主键失败: %w", idErr)
	}
	if id <= 0 {
		// AUTO_INCREMENT 恒 >= 1；<=0 只可能是驱动/代理异常，
		// 转成 uint64 会得到 18e18 这样的假 ID。
		return nil, fmt.Errorf("adapter: 新建会员等级返回非法主键 %d", id)
	}

	var (
		gotID     uint64
		name      string
		status    int8
		gotRemark sql.NullString
		createdAt time.Time
		updatedAt time.Time
	)
	scanErr := ex.QueryRowContext(ctx, identityGetMemberLevelByIDSQL, id).Scan(
		&gotID, &name, &status, &gotRemark, &createdAt, &updatedAt)
	if scanErr != nil {
		// 回读失败必须报错：调用方拿到一个没有 created_at 的等级行，
		// 前端的时间列会渲染成空，而「刚建的等级没有创建时间」无法解释。
		return nil, fmt.Errorf("adapter: 回读新建会员等级失败: %w", scanErr)
	}
	return &identity.MemberLevel{
		ID:        gotID,
		Name:      name,
		Status:    identity.MemberLevelStatus(status),
		Remark:    identityNullToStringPtr(gotRemark),
		CreatedAt: createdAt,
		UpdatedAt: updatedAt,
	}, nil
}

// UpsertDefaultDiscount 在指定营销组上写入该等级的保留比例。
func (r *IdentityMemberLevelAdminRepo) UpsertDefaultDiscount(ctx context.Context,
	levelID, groupID uint64, ratioBP int32) error {
	if err := r.ready(); err != nil {
		return err
	}
	if levelID == 0 || groupID == 0 {
		return errors.New("adapter: 写入等级折扣的等级 ID 与营销组 ID 都不能为 0")
	}
	if ratioBP < 0 {
		// 列是 INT UNSIGNED；负值会被 MySQL 拒绝，但错误信息只有列名。
		// 在入口拦住并说清原因，避免把它伪装成一次数据库故障。
		return fmt.Errorf("adapter: 折扣比例不能为负：%d", ratioBP)
	}
	ex, err := r.executor(ctx)
	if err != nil {
		return err
	}
	if _, execErr := ex.ExecContext(ctx, identityUpsertLevelDiscountSQL,
		levelID, groupID, int64(ratioBP)); execErr != nil {
		return fmt.Errorf("adapter: 写入等级折扣失败: %w", execErr)
	}
	return nil
}

// DefaultMarketingGroupID 返回可用作「等级默认折扣」落点的营销组 ID。
//
// 语义见域契约：0 表示没有营销组；多于一个返回
// `identity.ErrMemberLevelDefaultGroupUnresolved`。
//
// SQL 带 `LIMIT 2`：只需区分「0 / 1 / 多个」，读全表没有意义。
func (r *IdentityMemberLevelAdminRepo) DefaultMarketingGroupID(ctx context.Context) (uint64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	ex, err := r.executor(ctx)
	if err != nil {
		return 0, err
	}
	rows, err := ex.QueryContext(ctx, identityListMarketingGroupIDsSQL)
	if err != nil {
		return 0, fmt.Errorf("adapter: 查询营销组失败: %w", err)
	}
	defer rows.Close()

	ids := make([]uint64, 0, 2)
	for rows.Next() {
		var id uint64
		if scanErr := rows.Scan(&id); scanErr != nil {
			return 0, fmt.Errorf("adapter: 扫描营销组 ID 失败: %w", scanErr)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("adapter: 遍历营销组失败: %w", err)
	}
	switch len(ids) {
	case 0:
		return 0, nil
	case 1:
		return ids[0], nil
	default:
		return 0, identity.ErrMemberLevelDefaultGroupUnresolved
	}
}

// nullStringFromStringPtr 把可空字符串转为 sql.NullString。
//
// nil → NULL；非 nil → 值（**空串也写成空串**，不折叠成 NULL）。
// 折叠会让「调用方明确想写空串」与「调用方没传」产生同样的库内状态，
// 而这一层的职责只是形状转换，不替调用方做语义裁决。
func nullStringFromStringPtr(v *string) sql.NullString {
	if v == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *v, Valid: true}
}
