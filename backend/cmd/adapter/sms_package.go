package adapter

// sms 域资源包仓储适配器（`sms.ResourcePackRepository`）。
//
// # 对应关系
//
//	SmsPackageRepo → sms.ResourcePackRepository
//
// 三个只读端点：
//   - GET /api/v1/client/sms/packages                    → ListResourcePacksByUser + CountResourcePacksByUser
//   - GET /api/v1/client/sms/packages/{id}/transactions  → GetResourcePackOwned + List/CountPackTransactions
//   - GET /api/v1/client/sms/packages/catalog            → ListSmsPackageSkusOnSale
//
// SQL 全部来自 `db/queries/sms/sms_package.sql` 的 sqlc 生成物
// （`db/gen/sms_package.sql.go`）。本文件只做形状转换与迭代，不手写 SQL。
//
// # 口径
//
//  1. **条数不是金额**：total_count / used_count / remaining_count / delta_count /
//     count_after 都是整数条数，与 finance 域的 *_cents 是两套量纲。
//     `unit_price_cents` **不在任何查询的列集里**——它是成本口径，
//     能由售价与条数反推平台毛利，会员端不得看到。
//  2. 可用性以 `expires_at` 为准，**不看 status**（契约 clientListSmsPackages
//     明写「可用性以过期时间为准，不看状态」）。列表与计数都不过滤 status、
//     不过滤 remaining_count：条数为 0 的包仍是用户的历史资产。
//  3. 所有租户侧查询都带 `user_id = ?`：越权行在 SQL 层就不可见，
//     仓储返回 `sms.ErrResourcePackNotFound`，handler 统一 404。
//  4. 本域 13 张表均无 deleted_at，不要加软删条件。
//  5. 时间列 DATETIME(3) 由驱动按 UTC 解析，SQL 里不做时区转换。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/sms"
)

// errSmsPackageRepoNotReady 是零值适配器（绕过构造函数）调用任何方法时的错误。
//
// 把「装配错误」报成普通 error 而不是让 nil 指针 panic：panic 在 HTTP
// handler 里会被兜底成 500，把装配问题伪装成「服务端 bug」。
var errSmsPackageRepoNotReady = errors.New(
	"adapter: sms 资源包仓储未初始化（请用 NewSmsPackageRepo 构造）")

// SmsPackageRepo 把 `sms_resource_packs` / `sms_pack_transactions` /
// `sms_package_skus` 三张表适配成 `sms.ResourcePackRepository`。
type SmsPackageRepo struct {
	q *dbgen.Queries
}

// NewSmsPackageRepo 构造资源包只读仓储；nil DB 直接拒绝。
func NewSmsPackageRepo(db *sql.DB) (*SmsPackageRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &SmsPackageRepo{q: dbgen.New(db)}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var _ sms.ResourcePackRepository = (*SmsPackageRepo)(nil)

// ready 报告适配器是否已构造。零值调用一律返回 errSmsPackageRepoNotReady。
func (r *SmsPackageRepo) ready() error {
	if r == nil || r.q == nil {
		return errSmsPackageRepoNotReady
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 映射
// ─────────────────────────────────────────────────────────────

// toSmsResourcePack 把生成物行转为领域模型。
//
// 条数列在库里是 INT UNSIGNED（生成物为 uint32），转 int64 是**拓宽**，
// 不会溢出；反方向（int64 → uint32）在其它地方才需要防护。
func toSmsResourcePack(
	id uint64, userID uint64, packageNo string, skuID sql.NullInt64,
	source, nameSnapshot string,
	totalCount, usedCount, remainingCount uint32,
	status string, effectiveAt, expiresAt time.Time, createdAt sql.NullTime,
) *sms.ResourcePack {
	pack := &sms.ResourcePack{
		ID:             id,
		UserID:         userID,
		PackageNo:      packageNo,
		SkuID:          nullInt64ToUint64Ptr(skuID),
		Name:           nameSnapshot,
		Source:         source,
		TotalCount:     int64(totalCount),
		UsedCount:      int64(usedCount),
		RemainingCount: int64(remainingCount),
		Status:         status,
		EffectiveAt:    effectiveAt,
		ExpiresAt:      expiresAt,
	}
	if createdAt.Valid {
		t := createdAt.Time
		pack.CreatedAt = &t
	}
	return pack
}

// nullInt64ToUint64Ptr 把可空整数列转成 `*uint64`（<= 0 视为 NULL）。
//
// 0 不是合法主键（AUTO_INCREMENT 从 1 起），把它当「有值」会让 DTO 下发
// `"source_id": "0"`，前端点击会跳到一个不存在的批次。
func nullInt64ToUint64Ptr(v sql.NullInt64) *uint64 {
	if !v.Valid || v.Int64 <= 0 {
		return nil
	}
	u := uint64(v.Int64)
	return &u
}

// ─────────────────────────────────────────────────────────────
// 仓储实现
// ─────────────────────────────────────────────────────────────

// ListByUser 列出该租户的全部资源包（含已过期、已用完）。
//
// `now` 只用于排序（未过期在前），**不用于过滤**——生成物把它绑定到
// `CASE WHEN expires_at > ?` 的 CASE 判据上，不是 WHERE 条件。
func (r *SmsPackageRepo) ListByUser(ctx context.Context, userID uint64, now time.Time, limit, offset int32) ([]sms.ResourcePack, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errors.New("adapter: userID 不能为 0")
	}
	rows, err := r.q.ListResourcePacksByUser(ctx, dbgen.ListResourcePacksByUserParams{
		UserID:    userID,
		ExpiresAt: now,
		Limit:     limit,
		Offset:    offset,
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询资源包失败: %w", err)
	}
	out := make([]sms.ResourcePack, 0, len(rows))
	for _, row := range rows {
		out = append(out, *toSmsResourcePack(
			row.ID, row.UserID, row.PackageNo, row.SkuID,
			row.Source, row.NameSnapshot,
			row.TotalCount, row.UsedCount, row.RemainingCount,
			row.Status, row.EffectiveAt, row.ExpiresAt, row.CreatedAt,
		))
	}
	return out, nil
}

// CountByUser 统计该租户的资源包总数（与 ListByUser 同口径，不过滤状态）。
func (r *SmsPackageRepo) CountByUser(ctx context.Context, userID uint64) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	if userID == 0 {
		return 0, errors.New("adapter: userID 不能为 0")
	}
	total, err := r.q.CountResourcePacksByUser(ctx, userID)
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计资源包失败: %w", err)
	}
	return total, nil
}

// GetOwned 读取属于该租户的资源包。
//
// 无行（不存在或不属于该租户）**必须**返回 `sms.ErrResourcePackNotFound`，
// 不能返回 `(nil, nil)`：上层据 `errors.Is` 映射 404，返回 nil 会让
// handler 拿到空指针并 panic。
func (r *SmsPackageRepo) GetOwned(ctx context.Context, userID, packID uint64) (*sms.ResourcePack, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if userID == 0 || packID == 0 {
		return nil, errors.New("adapter: userID / packID 不能为 0")
	}
	row, err := r.q.GetResourcePackOwned(ctx, dbgen.GetResourcePackOwnedParams{
		ID:     packID,
		UserID: userID,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sms.ErrResourcePackNotFound
		}
		return nil, fmt.Errorf("adapter: 查询资源包失败: %w", err)
	}
	return toSmsResourcePack(
		row.ID, row.UserID, row.PackageNo, row.SkuID,
		row.Source, row.NameSnapshot,
		row.TotalCount, row.UsedCount, row.RemainingCount,
		row.Status, row.EffectiveAt, row.ExpiresAt, row.CreatedAt,
	), nil
}

// ListTransactions 按包主键倒序（最新在前）列出流水。
func (r *SmsPackageRepo) ListTransactions(ctx context.Context, userID, packID uint64, limit, offset int32) ([]sms.PackTransaction, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if userID == 0 || packID == 0 {
		return nil, errors.New("adapter: userID / packID 不能为 0")
	}
	rows, err := r.q.ListPackTransactions(ctx, dbgen.ListPackTransactionsParams{
		PackID: packID,
		UserID: userID,
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询资源包流水失败: %w", err)
	}
	out := make([]sms.PackTransaction, 0, len(rows))
	for _, row := range rows {
		out = append(out, sms.PackTransaction{
			ID:           row.ID,
			PackID:       row.PackID,
			Type:         row.Type,
			DeltaCount:   int64(row.DeltaCount),
			BalanceAfter: int64(row.CountAfter),
			SourceID:     nullInt64ToUint64Ptr(row.MessageID),
			CreatedAt:    row.CreatedAt,
		})
	}
	return out, nil
}

// CountTransactions 统计该包的流水条数（与 ListTransactions 同 WHERE）。
func (r *SmsPackageRepo) CountTransactions(ctx context.Context, userID, packID uint64) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	if userID == 0 || packID == 0 {
		return 0, errors.New("adapter: userID / packID 不能为 0")
	}
	total, err := r.q.CountPackTransactions(ctx, dbgen.CountPackTransactionsParams{
		PackID: packID,
		UserID: userID,
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计资源包流水失败: %w", err)
	}
	return total, nil
}

// ListCatalog 返回上架规格（status = 1），按 sort_order、id 升序。
//
// 货架规模是个位数到几十，不分页；契约形状为 `{data: [...]}`。
func (r *SmsPackageRepo) ListCatalog(ctx context.Context) ([]sms.PackageSKU, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	rows, err := r.q.ListSmsPackageSkusOnSale(ctx)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询资源包货架失败: %w", err)
	}
	out := make([]sms.PackageSKU, 0, len(rows))
	for _, row := range rows {
		out = append(out, sms.PackageSKU{
			ID:           row.ID,
			Code:         row.Code,
			Name:         row.Name,
			Messages:     int64(row.Count),
			PriceCents:   row.PriceCents,
			ValidityDays: int64(row.ValidDays),
			Enabled:      row.Status,
			SortOrder:    int64(row.SortOrder),
		})
	}
	return out, nil
}
