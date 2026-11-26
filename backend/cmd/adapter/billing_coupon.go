package adapter

// billing 域优惠券仓储适配器（`billing.CouponRepository` /
// `billing.CouponClaimRepository` / `billing.OwnedCouponRepository`）。
//
// # 对应关系
//
//	BillingCouponRepo → billing.CouponRepository
//	                  → billing.CouponClaimRepository
//	                  → billing.OwnedCouponRepository
//
// 三个接口放在同一个类型上：依赖完全相同（一个 `*sql.DB`），
// `billing.NewCouponService` 又要求三者同时注入；拆开只会让装配层
// 反复传同一个池子（同一先例见 `SmsAdminReadRepo` 与 `BillingAdminExtraRepo`）。
//
// # SQL 来源与「为什么手写」
//
// 全部语句已登记在 `db/queries/billing/coupons.sql`，`sqlc generate` 能产出
// 同名函数（已用临时 sqlc 工程验证：16 个方法、参数顺序与列集一致）。
// 但本批并行执行时，别的域的查询文件会让**全仓** `sqlc generate` 失败，
// 而 `db/gen/**` 又禁止手改——因此适配器按 `catalog_admin_extra.go` /
// `sms_admin_read.go` 的既有先例用**参数化手写 SQL**，文本与 .sql 文件
// 逐字等价（空白归一后），生成后可按 `TODO(sqlc)` 逐条替换。
//
// 拼接进 SQL 的**只有包内常量**（列集、WHERE 片段、ORDER BY）；
// 用户输入一律走 `?` 占位符。
//
// # 事务与行锁
//
// 所有语句都经 `billingConn(ctx, r.db)`：有事务作用域时自动加入
// （见 `cmd/adapter/billing_tx.go`）。`LockByID` 的 `FOR UPDATE` 只有在
// 事务内才持有到提交——非事务调用时它退化成普通读，函数注释里已写明。
//
// # 软删
//
// `billing_coupons` 带 `deleted_at`，所有读取都必须过滤；
// **唯独券码查重不过滤**：`uk_code` 是物理唯一键，软删行仍占码。
//
// # 跨域只读投影
//
// `UserHasPaidInvoice` 读 billing 自身的 `billing_invoices`；
// `UserHoldsAnyProduct` 读 catalog 域的 `catalog_services`（跨域，只读投影，
// 与 `admin_extra` 读 `identity_users`、`ServiceConsoleRepo` 读
// `catalog_services` 同一口径：只做形状转换，不做业务裁决）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/billing"
)

// errCouponRepoNotReady 是零值适配器（绕过构造函数）被调用时的错误。
//
// 报成普通 error 而不是让 nil 指针 panic：panic 在 HTTP handler 里会被
// 兜底成 500，把装配问题伪装成「服务端 bug」。
var errCouponRepoNotReady = errors.New(
	"adapter: billing 优惠券仓储未初始化（请用 NewBillingCouponRepo 构造）")

// BillingCouponRepo 把 `billing_coupons` / `billing_user_coupons` 适配成
// 三个消费方契约。
//
// 无内部可变状态，可并发共享；零值不可用。
type BillingCouponRepo struct {
	db *sql.DB
}

// NewBillingCouponRepo 构造仓储；nil DB 直接拒绝（fail-closed）。
func NewBillingCouponRepo(db *sql.DB) (*BillingCouponRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（BillingCouponRepo）")
	}
	return &BillingCouponRepo{db: db}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var (
	_ billing.CouponRepository      = (*BillingCouponRepo)(nil)
	_ billing.CouponClaimRepository = (*BillingCouponRepo)(nil)
	_ billing.OwnedCouponRepository = (*BillingCouponRepo)(nil)
)

// ready 报告适配器是否已构造。
func (r *BillingCouponRepo) ready() error {
	if r == nil || r.db == nil {
		return errCouponRepoNotReady
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// SQL 常量（只拼接包内常量）
// ─────────────────────────────────────────────────────────────

// couponReadColumns 是券模板读列集（与 `scanCouponTemplate` 同序）。
//
// `claimed_count` / `used_count` 读时聚合，不读 `billing_coupons.used_count`：
// 那个计数列目前没有写入路径（券核销尚未迁移），读它恒为 0。
const couponReadColumns = `c.id, c.name, c.code, c.distribution_type, c.discount_type,
       c.discount_value_cents, c.discount_percent_bp,
       c.min_amount_cents, c.max_discount_amount_cents,
       c.product_ids, c.total_usage_limit, c.per_user_limit,
       c.status, c.starts_at, c.expires_at, c.created_at,
       CAST((SELECT COUNT(*) FROM billing_user_coupons AS uc
             WHERE uc.coupon_id = c.id) AS SIGNED) AS claimed_count,
       CAST((SELECT COUNT(*) FROM billing_user_coupons AS uc
             WHERE uc.coupon_id = c.id AND uc.status = 2) AS SIGNED) AS used_count`

// couponAdminWhere 是管理端列表的 WHERE 片段（列表与计数**逐字共用**）。
//
// **14 个占位符**，顺序见 `couponAdminArgs`：kw×1、pattern×3、mode×5、now×5。
// 参数由 `couponAdminArgs` 统一构造，**不要在调用点手写参数列表**：
// 少一个 `now` 会让 MySQL 报 `expected 14 arguments, got 13`（整个端点 500），
// 而且这种错位在 sqlmock 里只要期望值也写错就测不出来。
const couponAdminWhere = `c.deleted_at IS NULL
  AND (? = ''
       OR c.name LIKE ? ESCAPE '!'
       OR c.description LIKE CAST(? AS CHAR) ESCAPE '!'
       OR c.code LIKE ? ESCAPE '!')
  AND (? = ''
       OR (? = 'paused' AND c.status = 0)
       OR (? = 'draft' AND c.status = 1
           AND c.starts_at IS NOT NULL AND c.starts_at > ?)
       OR (? = 'active' AND c.status = 1
           AND (c.starts_at IS NULL OR c.starts_at <= ?)
           AND (c.expires_at IS NULL OR c.expires_at >= ?))
       OR (? = 'expired' AND c.status = 1
           AND (c.starts_at IS NULL OR c.starts_at <= ?)
           AND c.expires_at IS NOT NULL AND c.expires_at < ?))`

// ownedCouponColumns 是持券读列集（与 `scanOwnedCoupon` 同序）。
const ownedCouponColumns = `uc.id, uc.coupon_id, uc.user_id,
       uc.status AS user_status, uc.claimed_at, uc.used_at,
       c.name, c.discount_type, c.discount_value_cents, c.discount_percent_bp,
       c.status AS coupon_status, c.starts_at, c.expires_at`

// ownedCouponWhere 是持券列表的 WHERE 片段（列表与计数共用）。
//
// **9 个占位符**，顺序见 `ownedCouponArgs`：user_id×1、mode×4、now×4。
// 必须与 `couponAdminWhere` 一样由构造函数统一给出参数。
const ownedCouponWhere = `uc.user_id = ?
  AND (? = ''
       OR (? = 'used' AND uc.status = 2)
       OR (? = 'available' AND uc.status = 1 AND c.status = 1
           AND (c.starts_at IS NULL OR c.starts_at <= ?)
           AND (c.expires_at IS NULL OR c.expires_at >= ?))
       OR (? = 'expired'
           AND (uc.status = 3
                OR (uc.status = 1
                    AND (c.status = 0
                         OR (c.starts_at IS NOT NULL AND c.starts_at > ?)
                         OR (c.expires_at IS NOT NULL AND c.expires_at < ?))))))`

// publicCouponColumns 是公开可领券的列集（与管理端一致）。
const publicCouponColumns = couponReadColumns

// publicCouponWhere 是公开可领券的 WHERE 片段（自包含时间参数）。
const publicCouponWhere = `c.deleted_at IS NULL
  AND c.distribution_type = 'public'
  AND c.status = 1
  AND (c.starts_at IS NULL OR c.starts_at <= ?)
  AND (c.expires_at IS NULL OR c.expires_at >= ?)
  AND (c.total_usage_limit IS NULL OR c.total_usage_limit = 0
       OR (SELECT COUNT(*) FROM billing_user_coupons AS uc
           WHERE uc.coupon_id = c.id) < c.total_usage_limit)
  AND NOT EXISTS (SELECT 1 FROM billing_user_coupons AS uc
                  WHERE uc.coupon_id = c.id AND uc.user_id = ?)`

// ─────────────────────────────────────────────────────────────
// 行扫描
// ─────────────────────────────────────────────────────────────

// couponRow 是 `billing_coupons` 的读行（含两个聚合计数）。
type couponRow struct {
	ID                     uint64
	Name                   string
	Code                   string
	DistributionType       string
	DiscountType           string
	DiscountValueCents     int64
	DiscountPercentBp      sql.NullInt32
	MinAmountCents         int64
	MaxDiscountAmountCents sql.NullInt64
	ProductIds             *json.RawMessage
	TotalUsageLimit        sql.NullInt32
	PerUserLimit           sql.NullInt32
	Status                 int8
	StartsAt               sql.NullTime
	ExpiresAt              sql.NullTime
	CreatedAt              time.Time
	ClaimedCount           int64
	UsedCount              int64
}

// scanCouponRow 按 couponReadColumns 的顺序填充（含聚合列）。
func (row *couponRow) scan(s interface{ Scan(...any) error }) error {
	return s.Scan(
		&row.ID, &row.Name, &row.Code, &row.DistributionType, &row.DiscountType,
		&row.DiscountValueCents, &row.DiscountPercentBp,
		&row.MinAmountCents, &row.MaxDiscountAmountCents,
		&row.ProductIds, &row.TotalUsageLimit, &row.PerUserLimit,
		&row.Status, &row.StartsAt, &row.ExpiresAt, &row.CreatedAt,
		&row.ClaimedCount, &row.UsedCount,
	)
}

// lockedCouponRow 是 `LockByID` 的读行（**比 couponRow 多三个资格列**，
// 少两个聚合列：行锁期间不做 COUNT(*)）。
type lockedCouponRow struct {
	couponRow
	RequiresProductIds *json.RawMessage
	OnlyOldClient      uint8
}

// toTemplate 把读行转成领域视图。
//
// `Scope` 由 `product_ids` 反推：非空 → product，否则 all。库没有
// scope 列（见 `internal/billing/coupon.go` 的对照表），这是唯一无损的映射。
func (row *couponRow) toTemplate() (*billing.CouponTemplate, error) {
	productIDs, err := decodeIDJSON(row.ProductIds, "product_ids")
	if err != nil {
		return nil, err
	}
	scope := billing.CouponScopeAll
	if len(productIDs) > 0 {
		scope = billing.CouponScopeProduct
	}
	return &billing.CouponTemplate{
		ID:                     row.ID,
		Name:                   row.Name,
		Code:                   row.Code,
		DistributionType:       row.DistributionType,
		Scope:                  scope,
		ProductIDs:             productIDs,
		DiscountType:           row.DiscountType,
		DiscountValueCents:     row.DiscountValueCents,
		DiscountPercentBp:      nullInt32Ptr(row.DiscountPercentBp),
		MinAmountCents:         row.MinAmountCents,
		MaxDiscountAmountCents: nullInt64Ptr(row.MaxDiscountAmountCents),
		TotalUsageLimit:        nullInt32Ptr(row.TotalUsageLimit),
		PerUserLimit:           nullInt32Ptr(row.PerUserLimit),
		DBStatus:               row.Status,
		StartsAt:               nullTimePtr(row.StartsAt),
		ExpiresAt:              nullTimePtr(row.ExpiresAt),
		CreatedAt:              row.CreatedAt,
		ClaimedCount:           row.ClaimedCount,
		UsedCount:              row.UsedCount,
	}, nil
}

// ownedCouponRow 是持券读行。
type ownedCouponRow struct {
	ID                 uint64
	CouponID           uint64
	UserID             uint64
	UserStatus         int8
	ClaimedAt          sql.NullTime
	UsedAt             sql.NullTime
	Name               string
	DiscountType       string
	DiscountValueCents int64
	DiscountPercentBp  sql.NullInt32
	CouponStatus       int8
	StartsAt           sql.NullTime
	ExpiresAt          sql.NullTime
}

// scanOwnedCouponRow 按 ownedCouponColumns 的顺序填充。
func (row *ownedCouponRow) scan(s interface{ Scan(...any) error }) error {
	return s.Scan(
		&row.ID, &row.CouponID, &row.UserID,
		&row.UserStatus, &row.ClaimedAt, &row.UsedAt,
		&row.Name, &row.DiscountType, &row.DiscountValueCents, &row.DiscountPercentBp,
		&row.CouponStatus, &row.StartsAt, &row.ExpiresAt,
	)
}

// toUserCoupon 把读行转成领域视图。
func (row *ownedCouponRow) toUserCoupon() *billing.UserCoupon {
	return &billing.UserCoupon{
		ID:                 row.ID,
		CouponID:           row.CouponID,
		UserID:             row.UserID,
		DBStatus:           row.UserStatus,
		Name:               row.Name,
		DiscountType:       row.DiscountType,
		DiscountValueCents: row.DiscountValueCents,
		DiscountPercentBp:  nullInt32Ptr(row.DiscountPercentBp),
		CouponDBStatus:     row.CouponStatus,
		StartsAt:           nullTimePtr(row.StartsAt),
		ExpiresAt:          nullTimePtr(row.ExpiresAt),
		ClaimedAt:          nullTimePtr(row.ClaimedAt),
		UsedAt:             nullTimePtr(row.UsedAt),
	}
}

// ─────────────────────────────────────────────────────────────
// CouponRepository
// ─────────────────────────────────────────────────────────────

// Get 按 ID 读券模板；不存在（含软删）返回 `billing.ErrCouponNotFound`。
func (r *BillingCouponRepo) Get(ctx context.Context, id uint64) (*billing.CouponTemplate, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	const q = `SELECT ` + couponReadColumns + `
FROM billing_coupons AS c
WHERE c.id = ? AND c.deleted_at IS NULL`
	var row couponRow
	if err := row.scan(billingConn(ctx, r.db).QueryRowContext(ctx, q, id)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, billing.ErrCouponNotFound
		}
		return nil, fmt.Errorf("adapter: 读取优惠券 %d 失败: %w", id, err)
	}
	return row.toTemplate()
}

// List 管理端分页列表 + 总数。
//
// `limit <= 0` 表示**只取总数、不取行**：服务层用它把「计数」与「取行」
// 合成一次仓储调用（见 `billing.CouponService.List`）。
func (r *BillingCouponRepo) List(ctx context.Context, f billing.CouponFilter, limit, offset int32) ([]billing.CouponTemplate, int64, error) {
	if err := r.ready(); err != nil {
		return nil, 0, err
	}
	args := couponAdminArgs(f)

	var total int64
	countQuery := `SELECT COUNT(*) FROM billing_coupons AS c WHERE ` + couponAdminWhere
	if err := billingConn(ctx, r.db).QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计优惠券数失败: %w", err)
	}
	if limit <= 0 || total == 0 {
		return nil, total, nil
	}

	listQuery := `SELECT ` + couponReadColumns + `
FROM billing_coupons AS c
WHERE ` + couponAdminWhere + `
ORDER BY c.sort_order DESC, c.id DESC
LIMIT ? OFFSET ?`
	listArgs := make([]any, 0, len(args)+2)
	listArgs = append(listArgs, args...)
	listArgs = append(listArgs, limit, offset)
	rows, err := billingConn(ctx, r.db).QueryContext(ctx, listQuery, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询优惠券列表失败: %w", err)
	}
	defer rows.Close()

	out := make([]billing.CouponTemplate, 0, limit)
	for rows.Next() {
		var row couponRow
		if serr := row.scan(rows); serr != nil {
			return nil, 0, fmt.Errorf("adapter: 扫描优惠券行失败: %w", serr)
		}
		tpl, cerr := row.toTemplate()
		if cerr != nil {
			return nil, 0, cerr
		}
		out = append(out, *tpl)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历优惠券结果集失败: %w", rerr)
	}
	return out, total, nil
}

// InsertCoupon 新建券模板；券码冲突返回 `billing.ErrCouponCodeTaken`。
func (r *BillingCouponRepo) InsertCoupon(ctx context.Context, d billing.CouponDraft, code, operator, traceID string) (uint64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	productIDs, err := encodeIDJSON(d.ScopeIDs)
	if err != nil {
		return 0, err
	}
	const q = `INSERT INTO billing_coupons
  (name, code, distribution_type, discount_type,
   discount_value_cents, discount_percent_bp,
   min_amount_cents, max_discount_amount_cents, product_ids,
   total_usage_limit, per_user_limit, status, starts_at, expires_at,
   operator_name, trace_id)
VALUES (?, ?, 'public', ?, ?, ?, ?, ?, ?, ?, NULL, 1, ?, ?, ?, ?)`
	res, ierr := billingConn(ctx, r.db).ExecContext(ctx, q,
		d.Name, code, d.DiscountType,
		d.ValueCents, nullInt32Value(d.ValuePercentBp),
		d.MinAmountCents, nullInt64Value(d.MaxDiscountAmountCents), productIDs,
		nullInt32Value(d.TotalQuantity),
		nullTimeValue(d.StartsAt), nullTimeValue(d.ExpiresAt),
		nullStringFromString(operator), nullStringFromString(traceID),
	)
	if ierr != nil {
		if isDuplicateKey(ierr) {
			// **不要把驱动错误拼进错误文本**：1062 原文含冲突的券码，
			// 而 WriteProblem 会把 cause 落到 WARN 日志。
			return 0, billing.ErrCouponCodeTaken
		}
		return 0, fmt.Errorf("adapter: 创建优惠券失败: %w", ierr)
	}
	id, lerr := res.LastInsertId()
	if lerr != nil {
		return 0, fmt.Errorf("adapter: 读取新券 ID 失败: %w", lerr)
	}
	// LastInsertId 恒 >= 1（AUTO_INCREMENT）；显式判负避免 G115 误报。
	if id <= 0 {
		return 0, fmt.Errorf("adapter: 新券 ID 非正（%d）", id)
	}
	return uint64(id), nil
}

// Update 全量更新券模板；不存在返回 `billing.ErrCouponNotFound`。
func (r *BillingCouponRepo) Update(ctx context.Context, id uint64, d billing.CouponDraft, operator, traceID string) error {
	if err := r.ready(); err != nil {
		return err
	}
	productIDs, err := encodeIDJSON(d.ScopeIDs)
	if err != nil {
		return err
	}
	const q = `UPDATE billing_coupons
SET name = ?, discount_type = ?, discount_value_cents = ?, discount_percent_bp = ?,
    min_amount_cents = ?, max_discount_amount_cents = ?, product_ids = ?,
    total_usage_limit = ?, starts_at = ?, expires_at = ?,
    operator_name = ?, trace_id = ?, updated_at = CURRENT_TIMESTAMP(3)
WHERE id = ? AND deleted_at IS NULL`
	res, uerr := billingConn(ctx, r.db).ExecContext(ctx, q,
		d.Name, d.DiscountType, d.ValueCents, nullInt32Value(d.ValuePercentBp),
		d.MinAmountCents, nullInt64Value(d.MaxDiscountAmountCents), productIDs,
		nullInt32Value(d.TotalQuantity),
		nullTimeValue(d.StartsAt), nullTimeValue(d.ExpiresAt),
		nullStringFromString(operator), nullStringFromString(traceID), id,
	)
	if uerr != nil {
		return fmt.Errorf("adapter: 更新优惠券 %d 失败: %w", id, uerr)
	}
	n, rerr := res.RowsAffected()
	if rerr != nil {
		return fmt.Errorf("adapter: 读取优惠券 %d 更新行数失败: %w", id, rerr)
	}
	if n == 0 {
		// MySQL 的 RowsAffected 对「值完全没变」的 UPDATE 返回 0，
		// 直接当 404 会误报。因此再确认一次存在性。
		if _, gerr := r.Get(ctx, id); gerr != nil {
			return gerr
		}
	}
	return nil
}

// UpdateStatus 启停/置过期；不存在返回 `billing.ErrCouponNotFound`。
func (r *BillingCouponRepo) UpdateStatus(ctx context.Context, id uint64, status int8, expiresAt *time.Time, operator, traceID string) error {
	if err := r.ready(); err != nil {
		return err
	}
	// expiresAt 为 nil 时**保留原值**：启用/停用不应顺带清掉有效期。
	const q = `UPDATE billing_coupons
SET status = ?, expires_at = COALESCE(?, expires_at),
    operator_name = ?, trace_id = ?, updated_at = CURRENT_TIMESTAMP(3)
WHERE id = ? AND deleted_at IS NULL`
	res, uerr := billingConn(ctx, r.db).ExecContext(ctx, q,
		status, nullTimeValue(expiresAt), nullStringFromString(operator), nullStringFromString(traceID), id,
	)
	if uerr != nil {
		return fmt.Errorf("adapter: 更新优惠券 %d 状态失败: %w", id, uerr)
	}
	n, rerr := res.RowsAffected()
	if rerr != nil {
		return fmt.Errorf("adapter: 读取优惠券 %d 状态更新行数失败: %w", id, rerr)
	}
	if n == 0 {
		if _, gerr := r.Get(ctx, id); gerr != nil {
			return gerr
		}
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// CouponClaimRepository
// ─────────────────────────────────────────────────────────────

// LockByID 行锁读取券模板（`SELECT ... FOR UPDATE`）。
//
// **必须在 `billing.TxRunner` 的回调内调用**：非事务调用时行锁在语句结束
// 即释放，`billing.CouponService.Claim` 的「锁 → 判 → 写」保护就失效了。
// 这里不做「是否在事务内」的运行时检查（ctx 里的作用域是包内实现细节），
// 而是靠调用点唯一（Claim）与 sqlmock 用例把事务形状钉死。
func (r *BillingCouponRepo) LockByID(ctx context.Context, id uint64) (*billing.CouponTemplate, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	const q = `SELECT c.id, c.name, c.code, c.distribution_type, c.discount_type,
       c.discount_value_cents, c.discount_percent_bp,
       c.min_amount_cents, c.max_discount_amount_cents,
       c.product_ids, c.requires_product_ids, c.only_old_client,
       c.total_usage_limit, c.per_user_limit,
       c.status, c.starts_at, c.expires_at, c.created_at
FROM billing_coupons AS c
WHERE c.id = ? AND c.deleted_at IS NULL
FOR UPDATE`
	var (
		row                couponRow
		requiresProductIDs *json.RawMessage
		onlyOldClient      uint8
	)
	serr := billingConn(ctx, r.db).QueryRowContext(ctx, q, id).Scan(
		&row.ID, &row.Name, &row.Code, &row.DistributionType, &row.DiscountType,
		&row.DiscountValueCents, &row.DiscountPercentBp,
		&row.MinAmountCents, &row.MaxDiscountAmountCents,
		&row.ProductIds, &requiresProductIDs, &onlyOldClient,
		&row.TotalUsageLimit, &row.PerUserLimit,
		&row.Status, &row.StartsAt, &row.ExpiresAt, &row.CreatedAt,
	)
	if serr != nil {
		if errors.Is(serr, sql.ErrNoRows) {
			return nil, billing.ErrCouponNotFound
		}
		return nil, fmt.Errorf("adapter: 行锁读取优惠券 %d 失败: %w", id, serr)
	}
	tpl, terr := row.toTemplate()
	if terr != nil {
		return nil, terr
	}
	reqIDs, derr := decodeIDJSON(requiresProductIDs, "requires_product_ids")
	if derr != nil {
		return nil, derr
	}
	tpl.RequiresProductIDs = reqIDs
	tpl.OnlyOldClient = onlyOldClient == 1
	return tpl, nil
}

// CountClaimed 该券的领取总数（含已用/已回收）。
func (r *BillingCouponRepo) CountClaimed(ctx context.Context, couponID uint64) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	const q = `SELECT COUNT(*) FROM billing_user_coupons WHERE coupon_id = ?`
	var n int64
	if err := billingConn(ctx, r.db).QueryRowContext(ctx, q, couponID).Scan(&n); err != nil {
		return 0, fmt.Errorf("adapter: 统计券 %d 的领取数失败: %w", couponID, err)
	}
	return n, nil
}

// CountClaimedByUser 该用户对该券的持券数（`uk_coupon_user` 保证 0 或 1）。
func (r *BillingCouponRepo) CountClaimedByUser(ctx context.Context, couponID, userID uint64) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	const q = `SELECT COUNT(*) FROM billing_user_coupons WHERE coupon_id = ? AND user_id = ?`
	var n int64
	if err := billingConn(ctx, r.db).QueryRowContext(ctx, q, couponID, userID).Scan(&n); err != nil {
		return 0, fmt.Errorf("adapter: 统计用户 %d 持有券 %d 的数量失败: %w", userID, couponID, err)
	}
	return n, nil
}

// InsertUserCoupon 写持券记录；唯一键冲突返回 `billing.ErrCouponAlreadyClaimed`。
func (r *BillingCouponRepo) InsertUserCoupon(ctx context.Context, couponID, userID uint64, claimedAt time.Time) (uint64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	const q = `INSERT INTO billing_user_coupons
  (coupon_id, user_id, receive_type, status, claimed_at, created_at, updated_at)
VALUES (?, ?, 'claim', 1, ?, CURRENT_TIMESTAMP(3), CURRENT_TIMESTAMP(3))`
	res, ierr := billingConn(ctx, r.db).ExecContext(ctx, q, couponID, userID, claimedAt)
	if ierr != nil {
		if isDuplicateKey(ierr) {
			// 1062 可能来自 uk_coupon_user（重复领取）或 uk_uid（券实例号冲突，
			// 但不写 uid 所以不会发生）。前者是正常业务结果，翻译成哨兵错误；
			// 消息里不带驱动原文，避免把 user_id/coupon_id 组合扩散到日志。
			return 0, billing.ErrCouponAlreadyClaimed
		}
		return 0, fmt.Errorf("adapter: 写持券记录失败: %w", ierr)
	}
	id, lerr := res.LastInsertId()
	if lerr != nil {
		return 0, fmt.Errorf("adapter: 读取新持券 ID 失败: %w", lerr)
	}
	if id <= 0 {
		return 0, fmt.Errorf("adapter: 新持券 ID 非正（%d）", id)
	}
	return uint64(id), nil
}

// UserHasPaidInvoice 用户名下是否有已成交的购买账单（仅老客判定）。
//
// 口径逐条对齐旧系统 `CouponOwnershipService::hasUserPlacedOrder`：
// type ∈ (new, renew)，status ∈ (paid, refunded)。旧库的 `normal` 已由
// 000010 归一为 `new`，故这里不含 normal。
func (r *BillingCouponRepo) UserHasPaidInvoice(ctx context.Context, userID uint64) (bool, error) {
	if err := r.ready(); err != nil {
		return false, err
	}
	const q = `SELECT EXISTS (
    SELECT 1 FROM billing_invoices
    WHERE user_id = ?
      AND type IN ('new', 'renew')
      AND status IN ('paid', 'refunded')
)`
	var placed bool
	if err := billingConn(ctx, r.db).QueryRowContext(ctx, q, userID).Scan(&placed); err != nil {
		return false, fmt.Errorf("adapter: 校验用户 %d 的成交资格失败: %w", userID, err)
	}
	return placed, nil
}

// UserHoldsAnyProduct 用户名下是否有任一指定产品的运行中服务。
//
// 跨域只读投影（catalog 域 `catalog_services`）；`status = 1` 是「运行中」
// （000011 `ck_services_status` 的取值 1）。
func (r *BillingCouponRepo) UserHoldsAnyProduct(ctx context.Context, userID uint64, productIDs []uint64) (bool, error) {
	if err := r.ready(); err != nil {
		return false, err
	}
	if len(productIDs) == 0 {
		return false, nil
	}
	// IN 列表按数量展开占位符：**值全部走参数**（不是字符串拼接）。
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(productIDs)), ",")
	q := `SELECT EXISTS (
    SELECT 1 FROM catalog_services
    WHERE user_id = ? AND product_id IN (` + placeholders + `) AND status = 1
)`
	args := make([]any, 0, len(productIDs)+1)
	args = append(args, userID)
	for _, id := range productIDs {
		args = append(args, id)
	}
	var holds bool
	if err := billingConn(ctx, r.db).QueryRowContext(ctx, q, args...).Scan(&holds); err != nil {
		return false, fmt.Errorf("adapter: 校验用户 %d 的持有产品资格失败: %w", userID, err)
	}
	return holds, nil
}

// ─────────────────────────────────────────────────────────────
// OwnedCouponRepository
// ─────────────────────────────────────────────────────────────

// ListOwned 用户持券分页 + 总数。
func (r *BillingCouponRepo) ListOwned(ctx context.Context, userID uint64, f billing.OwnedCouponFilter, limit, offset int32) ([]billing.UserCoupon, int64, error) {
	if err := r.ready(); err != nil {
		return nil, 0, err
	}
	args := ownedCouponArgs(userID, f)

	countQuery := `SELECT COUNT(*)
FROM billing_user_coupons AS uc
JOIN billing_coupons AS c ON c.id = uc.coupon_id AND c.deleted_at IS NULL
WHERE ` + ownedCouponWhere
	var total int64
	if err := billingConn(ctx, r.db).QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计用户 %d 的持券数失败: %w", userID, err)
	}
	if limit <= 0 || total == 0 {
		return nil, total, nil
	}

	listQuery := `SELECT ` + ownedCouponColumns + `
FROM billing_user_coupons AS uc
JOIN billing_coupons AS c ON c.id = uc.coupon_id AND c.deleted_at IS NULL
WHERE ` + ownedCouponWhere + `
ORDER BY uc.id DESC
LIMIT ? OFFSET ?`
	listArgs := make([]any, 0, len(args)+2)
	listArgs = append(listArgs, args...)
	listArgs = append(listArgs, limit, offset)
	rows, err := billingConn(ctx, r.db).QueryContext(ctx, listQuery, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询用户 %d 的持券失败: %w", userID, err)
	}
	defer rows.Close()

	out := make([]billing.UserCoupon, 0, limit)
	for rows.Next() {
		var row ownedCouponRow
		if serr := row.scan(rows); serr != nil {
			return nil, 0, fmt.Errorf("adapter: 扫描持券行失败: %w", serr)
		}
		out = append(out, *row.toUserCoupon())
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历持券结果集失败: %w", rerr)
	}
	return out, total, nil
}

// GetOwned 单条持券（必须带 userID；越权行在 SQL 层不可见）。
func (r *BillingCouponRepo) GetOwned(ctx context.Context, id, userID uint64) (*billing.UserCoupon, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	const q = `SELECT ` + ownedCouponColumns + `
FROM billing_user_coupons AS uc
JOIN billing_coupons AS c ON c.id = uc.coupon_id
WHERE uc.id = ? AND uc.user_id = ?`
	var row ownedCouponRow
	if err := row.scan(billingConn(ctx, r.db).QueryRowContext(ctx, q, id, userID)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, billing.ErrUserCouponNotFound
		}
		return nil, fmt.Errorf("adapter: 读取持券 %d 失败: %w", id, err)
	}
	return row.toUserCoupon(), nil
}

// ListPublicClaimable 公开可领券（已排除该用户已领过的券）。
func (r *BillingCouponRepo) ListPublicClaimable(ctx context.Context, userID uint64, now time.Time, limit int32) ([]billing.CouponTemplate, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, nil
	}
	now = filterNow(now)
	q := `SELECT ` + publicCouponColumns + `
FROM billing_coupons AS c
WHERE ` + publicCouponWhere + `
ORDER BY c.sort_order DESC, c.id DESC
LIMIT ?`
	rows, err := billingConn(ctx, r.db).QueryContext(ctx, q, now, now, userID, limit)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询可领取优惠券失败: %w", err)
	}
	defer rows.Close()

	out := make([]billing.CouponTemplate, 0, limit)
	for rows.Next() {
		var row couponRow
		if serr := row.scan(rows); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描可领券行失败: %w", serr)
		}
		tpl, cerr := row.toTemplate()
		if cerr != nil {
			return nil, cerr
		}
		out = append(out, *tpl)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历可领券结果集失败: %w", rerr)
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────
// 参数与 JSON 工具
// ─────────────────────────────────────────────────────────────

// filterNow 返回派生状态判定要用的时刻。
//
// 优先用调用方传入的（服务层从注入的 clock 取，保证与 DTO 派生同一时刻）；
// 零值时退回当前时刻——只有直接调仓储的测试会走到这一支。
func filterNow(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t.UTC()
}

// adminCouponArgs 把筛选翻译成 `couponAdminWhere` 的**完整参数序列**。
//
// 顺序（14 个，与 `couponAdminWhere` 的占位符逐字对应）：
//
//	1  kw          空串表示不过滤
//	2  pattern     name LIKE
//	3  pattern     description LIKE
//	4  pattern     code LIKE
//	5  mode        '' / active / paused / expired / draft
//	6  mode        paused 分支
//	7  mode        draft 分支
//	8  now         draft 分支的起始时间比较
//	9  mode        active 分支
//	10 now         active：starts_at <= now
//	11 now         active：expires_at >= now
//	12 mode        expired 分支
//	13 now         expired：starts_at <= now
//	14 now         expired：expires_at < now
//
// **必须一次给全 14 个**：少给会让 MySQL 直接拒绝语句（`expected 14
// arguments, got 13`），端点整体 500。用构造函数而不是在调用点手写，
// 就是为了让「加一个占位符」只需要改一处。
func couponAdminArgs(f billing.CouponFilter) []any {
	kw := strings.TrimSpace(f.Keyword)
	pattern := ""
	if kw != "" {
		pattern = "%" + escapeLike(kw) + "%"
	}
	mode := ""
	if f.Status != nil {
		// draft 在 SQL 里是**派生分支**（status=1 且 starts_at 在将来），
		// 不是独立枚举值，因此原样传下去即可命中第 7/8 个占位符；
		// 传不认识的值会让四个分支都不匹配 → 空集，与服务层口径一致。
		mode = string(*f.Status)
	}
	now := filterNow(f.Now)
	return []any{
		kw, pattern, pattern, pattern,
		mode, mode, mode, now,
		mode, now, now,
		mode, now, now,
	}
}

// ownedCouponArgs 把持券筛选翻译成 `ownedCouponWhere` 的**完整参数序列**。
//
// 顺序（9 个，与 `ownedCouponWhere` 的占位符逐字对应）：
//
//	1 user_id
//	2 mode        空串表示不过滤
//	3 mode        used 分支
//	4 mode        available 分支
//	5 now         available：starts_at <= now
//	6 now         available：expires_at >= now
//	7 mode        expired 分支
//	8 now         expired：starts_at > now
//	9 now         expired：expires_at < now
func ownedCouponArgs(userID uint64, f billing.OwnedCouponFilter) []any {
	mode := ""
	if f.Status != nil {
		mode = string(*f.Status)
	}
	now := filterNow(f.Now)
	return []any{
		userID,
		mode, mode, mode, now, now,
		mode, now, now,
	}
}

// encodeIDJSON 把 ID 列表编码成 JSON 数组（空列表 → nil，落 SQL NULL）。
func encodeIDJSON(ids []uint64) (*json.RawMessage, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(ids)
	if err != nil {
		return nil, fmt.Errorf("adapter: 编码 ID 列表失败: %w", err)
	}
	raw := json.RawMessage(b)
	return &raw, nil
}

// decodeIDJSON 把 JSON 数组列解码成 ID 列表。
//
// 列可空（NULL）或为 `[]`：两者都返回 nil（等价于「无」）。
// 非法 JSON 返回错误而不是静默当空——那会让「需持有指定产品」的券
// 对所有人开放，是**多发优惠**级别的错误。
func decodeIDJSON(raw *json.RawMessage, column string) ([]uint64, error) {
	if raw == nil || len(*raw) == 0 {
		return nil, nil
	}
	var ids []uint64
	if err := json.Unmarshal(*raw, &ids); err != nil {
		return nil, fmt.Errorf("adapter: 列 %s 的 JSON 不是 ID 数组: %w", column, err)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return ids, nil
}

// ─────────────────────────────────────────────────────────────
// 可空值转换
// ─────────────────────────────────────────────────────────────
//
// 包内已有的 nullInt32Ptr / nullTimePtr 是反方向（NullX → *T），
// 命名相近但语义相反；这里用 *Value 后缀避免撞名。
// `nullInt64Ptr` 在包内**没有**对应实现（其它域只用 int32/time），
// 因此这里补一份。

// nullInt64Ptr 把 sql.NullInt64 转成 *int64。
func nullInt64Ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	out := v.Int64
	return &out
}

// nullInt32Value 把 *int32 转成 sql.NullInt32（nil → NULL）。
func nullInt32Value(v *int32) sql.NullInt32 {
	if v == nil {
		return sql.NullInt32{}
	}
	return sql.NullInt32{Int32: *v, Valid: true}
}

// nullInt64Value 把 *int64 转成 sql.NullInt64（nil → NULL）。
func nullInt64Value(v *int64) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *v, Valid: true}
}

// nullTimeValue 把 *time.Time 转成 sql.NullTime（nil → NULL）。
func nullTimeValue(v *time.Time) sql.NullTime {
	if v == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: *v, Valid: true}
}

// ── 券与活动概览（adminGetCouponSummary / adminGetCouponCampaignSummary）──

// couponSummarySQL 一次查出七项计数。
//
// # 口径（与旧后台 `AdminCouponSummaryResource` 对齐）
//
//   - total          全部券模板（含禁用、含已过期）
//   - disabled       status = 0
//   - expired        status = 1 **且** expires_at 已过（派生状态，不落库）
//   - active         status = 1 **且**（无有效期 或 未过期）
//   - public_total   distribution_type = 'public'
//   - private_total  distribution_type = 'private'
//   - total_used     持券表里已使用的券数（used_at IS NOT NULL）
//
// 注意 `active` 与 `expired` 必须**互斥**：把「禁用且过期」算进 expired 会让
// 两个数加起来超过总数，运营对账时会被当成 bug。这里用 status = 1 卡住。
//
// 时间参数由 Go 传入（数据库会话时区是 UTC，不能用 NOW()）。
const couponSummarySQL = `
SELECT
  COUNT(*) AS total,
  COALESCE(SUM(CASE WHEN status = 1 THEN 1 ELSE 0 END), 0) AS total_enabled,
  COALESCE(SUM(CASE WHEN status = 1 AND expires_at IS NOT NULL AND expires_at <= ?
                   THEN 1 ELSE 0 END), 0) AS expired,
  COALESCE(SUM(CASE WHEN status = 0 THEN 1 ELSE 0 END), 0) AS disabled,
  COALESCE(SUM(CASE WHEN distribution_type = 'public'  THEN 1 ELSE 0 END), 0) AS public_total,
  COALESCE(SUM(CASE WHEN distribution_type = 'private' THEN 1 ELSE 0 END), 0) AS private_total
FROM billing_coupons`

// couponUsedCountSQL 统计已使用的持券数。
//
// 单独一条：`billing_user_coupons` 的规模与券模板不在一个量级，
// 与模板表 JOIN 会把汇总放大（每张券乘上它的持有数）。
const couponUsedCountSQL = `
SELECT COUNT(*) FROM billing_user_coupons WHERE used_at IS NOT NULL`

// CouponSummary 实现 billing.CouponSummarizer。
func (r *BillingCouponRepo) CouponSummary(ctx context.Context, now time.Time) (billing.CouponSummary, error) {
	if r == nil || r.db == nil {
		return billing.CouponSummary{}, errCouponRepoNotReady
	}
	var (
		out        billing.CouponSummary
		totalOn int64
	)
	err := r.db.QueryRowContext(ctx, couponSummarySQL, now).Scan(
		&out.Total, &totalOn, &out.Expired, &out.Disabled,
		&out.PublicTotal, &out.PrivateTotal,
	)
	if err != nil {
		return billing.CouponSummary{}, fmt.Errorf("adapter: 统计券概览失败: %w", err)
	}
	// active = 启用 − 已过期（互斥口径，见 SQL 注释）。
	out.Active = totalOn - out.Expired
	if out.Active < 0 {
		out.Active = 0
	}
	if uerr := r.db.QueryRowContext(ctx, couponUsedCountSQL).Scan(&out.TotalUsed); uerr != nil {
		return billing.CouponSummary{}, fmt.Errorf("adapter: 统计券使用数失败: %w", uerr)
	}
	return out, nil
}

// couponCampaignSummarySQL 一次查出四项计数。
//
// `generated_today` 用「今天发出去的券」而非活动本身的创建时间：
// 活动是**长期**的，用它创建时间判断「今日」没有意义。
// 发放记录落在 `billing_coupons.coupon_campaign_id` 上（同一活动每天可发多次）。
// 列名**不是** `campaign_id`——见 000010 建表语句。
const couponCampaignSummarySQL = `
SELECT
  COUNT(*) AS total,
  COALESCE(SUM(CASE WHEN status = 1 THEN 1 ELSE 0 END), 0) AS active,
  COALESCE(SUM(CASE WHEN status = 0 THEN 1 ELSE 0 END), 0) AS disabled,
  (SELECT COUNT(*) FROM billing_coupons
   WHERE coupon_campaign_id IS NOT NULL AND created_at >= ?) AS generated_today
FROM billing_coupon_campaigns`

// CouponCampaignSummary 实现 billing.CouponCampaignSummarizer。
func (r *BillingCouponRepo) CouponCampaignSummary(
	ctx context.Context, dayStart time.Time,
) (billing.CouponCampaignSummary, error) {
	if r == nil || r.db == nil {
		return billing.CouponCampaignSummary{}, errCouponRepoNotReady
	}
	var out billing.CouponCampaignSummary
	err := r.db.QueryRowContext(ctx, couponCampaignSummarySQL, dayStart).Scan(
		&out.Total, &out.Active, &out.Disabled, &out.GeneratedToday,
	)
	if err != nil {
		return billing.CouponCampaignSummary{}, fmt.Errorf("adapter: 统计活动概览失败: %w", err)
	}
	return out, nil
}
