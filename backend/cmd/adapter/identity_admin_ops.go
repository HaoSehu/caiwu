package adapter

// 管理端 identity 审核与服务列表的适配器。
//
// # 为什么放这里而不是 identity 域内
//
// 两个能力都是「消费方接口」（见 internal/identity/admin_ops.go）：
//   - `identity.UserServiceLister`：数据在 **catalog** 域（`catalog_services`）；
//   - `identity.VerificationDirectory`：数据在 identity 自己的表上，但只是
//     一条管理端只读投影，不参与任何状态机判定。
//
// 服务列表**不能**在 identity 里直接查 catalog 表（域隔离硬规则）；在装配层
// 用只读投影实现，再注入 identity 是唯一同时满足「不跨域查表」与「不新建
// 第二份 catalog 查询服务」的做法。这里只读、不写、不 JOIN 其它域表。
//
// # 为什么又是手写 SQL
//
// 与 identity.go 的现有先例一致：`db/queries` 与 `db/gen` 在本批次不动
// （sqlc 重生成会与动态 DDL 迁移 000002 产生既有漂移，见该文件注释）。
// 列清单照抄查询所需字段，顺序与扫描目标逐一对应；任何加列必须同步
// 扫描结构体，否则会静默串列。
//
// # 脱敏
//
// 两个列表都只取 `phone_masked` / `display_name` / `real_name` /
// `verification_*`：不读 account / email / phone / id_card_encrypted。
// 证件号密文在 identity 侧没有解密设施，本适配器**不读取该列**，
// 从源头上杜绝「把密文当证件号回显」。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"caiwu/reconstruction/internal/identity"
)

// 服务状态的字符串 → 库内 TINYINT 映射。
//
// 取值与 catalog 域的 `ServiceStatus` 逐字一致（provisioning / active /
// suspended / terminated / failed）：管理端列表与客户端服务列表必须用同一套
// 状态词汇，否则同一实例在两张页面显示成两个不同状态。
//
// 库中 0 开通中 / 1 运行中 / 2 已暂停 / 3 已删除 / 4 异常。
// 未知字符串由 handler 的白名单挡住；这里仍返回错误，防止装配层直接调用时
// 静默忽略过滤条件。
func identityServiceStatusFilter(status string) (value int8, apply bool, err error) {
	switch strings.TrimSpace(status) {
	case "":
		return 0, false, nil
	case "provisioning":
		return 0, true, nil
	case "active":
		return 1, true, nil
	case "suspended":
		return 2, true, nil
	case "terminated":
		return 3, true, nil
	case "failed":
		return 4, true, nil
	default:
		return 0, false, fmt.Errorf("adapter: 服务状态过滤取值非法：%q", status)
	}
}

// identityServiceStatusLabel 把库内状态映射成稳定字符串。
//
// 未知值返回 "unknown" 而不是 "active"：把脏数据当运行中会让运营误判。
func identityServiceStatusLabel(status int8) string {
	switch status {
	case 0:
		return "provisioning"
	case 1:
		return "active"
	case 2:
		return "suspended"
	case 3:
		return "terminated"
	case 4:
		return "failed"
	default:
		return "unknown"
	}
}

// 服务列表/计数共用 WHERE 片段的前半段，保证两者条件**逐字一致**。
//
// 占位符顺序：user_id，可选 status，可选 expired 条件。
const identityAdminUserServicesWhere = `FROM catalog_services WHERE user_id = ?`

// identityAdminUserServicesColumns 是管理端服务列表的列清单。
//
// 不取 provision_data（含加密凭据）、locked_pricing / renew_coupon_snapshot
// （计费内部结构）：列表页不需要，且多带一列就多一份泄露面。
const identityAdminUserServicesColumns = `id, product_id, name, domain, billing_cycle,
       amount_cents, status, expires_at, auto_renew, suspended_reason, created_at`

// IdentityAdminOpsRepo 实现管理端的服务列表与实名审核列表。
type IdentityAdminOpsRepo struct {
	identityBase
}

// NewIdentityAdminOpsRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewIdentityAdminOpsRepo(db *sql.DB) (*IdentityAdminOpsRepo, error) {
	base, err := newIdentityBase(db)
	if err != nil {
		return nil, err
	}
	return &IdentityAdminOpsRepo{identityBase: base}, nil
}

// 编译期断言：两个消费方契约都必须真的满足。
var (
	_ identity.UserServiceLister     = (*IdentityAdminOpsRepo)(nil)
	_ identity.VerificationDirectory = (*IdentityAdminOpsRepo)(nil)
	_ identity.AdminUserDetailReader = (*IdentityAdminOpsRepo)(nil)
)

// identityAdminUserDetailSQL 读详情页的额外运营字段。
//
// 只读两列：admin_note（运营备注）与 promotion_ambassador_id（marketing 域
// 推广大使档位，跨域只存 ID）。软删行按不存在处理，与详情主查询同口径。
const identityAdminUserDetailSQL = `SELECT admin_note, promotion_ambassador_id
FROM identity_users
WHERE id = ? AND deleted_at IS NULL`

// GetAdminUserDetail 读详情页的额外运营字段。
//
// 不存在返回 identity.ErrUserNotFound（由 handler 映射 404），
// 而不是返回零值——那会让「用户不存在」看起来像「没有备注」。
func (r *IdentityAdminOpsRepo) GetAdminUserDetail(ctx context.Context,
	userID uint64) (*identity.AdminUserDetail, error) {
	if r == nil || r.db == nil {
		return nil, errIdentityRepoNil
	}
	ex, err := r.executor(ctx)
	if err != nil {
		return nil, err
	}
	var (
		note       sql.NullString
		ambassador sql.NullInt64
	)
	if scanErr := ex.QueryRowContext(ctx, identityAdminUserDetailSQL, userID).Scan(&note, &ambassador); scanErr != nil {
		if errors.Is(scanErr, sql.ErrNoRows) {
			return nil, identity.ErrUserNotFound
		}
		return nil, fmt.Errorf("adapter: 查询会员详情补充字段失败: %w", scanErr)
	}
	return &identity.AdminUserDetail{
		AdminNote:             identityNullToStringPtr(note),
		PromotionAmbassadorID: identityNullToUint64Ptr(ambassador),
	}, nil
}

// ListUserServices 分页列出某会员在 catalog 域的服务实例。
//
// status 为空表示全部；`expired` 是派生条件（到期时间已过且未终止），
// 用 UTC_TIMESTAMP(3) 判定：库里时间列统一按 UTC 存储，用本地时钟会让
// 「同一时刻在不同部署时区得到不同结果」。
func (r *IdentityAdminOpsRepo) ListUserServices(ctx context.Context, userID uint64,
	q identity.UserServiceQuery) ([]identity.UserServiceSummary, int64, error) {
	if r == nil || r.db == nil {
		return nil, 0, errIdentityRepoNil
	}
	lim, off, err := identityListPageArgs(q.Limit, q.Offset)
	if err != nil {
		return nil, 0, err
	}

	args := []any{userID}
	var conds []string
	if strings.TrimSpace(q.Status) == "expired" {
		// 派生状态：已过期但尚未终止。终止是终态，重复计入「已过期」没有运营意义。
		conds = append(conds, "status <> 3 AND expires_at IS NOT NULL AND expires_at <= UTC_TIMESTAMP(3)")
	} else {
		status, ok, serr := identityServiceStatusFilter(q.Status)
		if serr != nil {
			return nil, 0, serr
		}
		if ok {
			conds = append(conds, "status = ?")
			args = append(args, status)
		}
	}

	where := identityAdminUserServicesWhere
	if len(conds) > 0 {
		where += " AND " + strings.Join(conds, " AND ")
	}

	ex, err := r.executor(ctx)
	if err != nil {
		return nil, 0, err
	}

	var total int64
	if scanErr := ex.QueryRowContext(ctx, "SELECT COUNT(*) "+where, args...).Scan(&total); scanErr != nil {
		return nil, 0, fmt.Errorf("adapter: 统计会员服务失败: %w", scanErr)
	}
	if total == 0 {
		return []identity.UserServiceSummary{}, 0, nil
	}

	listArgs := append(append([]any{}, args...), lim, off)
	rows, err := ex.QueryContext(ctx,
		"SELECT "+identityAdminUserServicesColumns+" "+where+" ORDER BY id DESC LIMIT ? OFFSET ?",
		listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询会员服务失败: %w", err)
	}
	defer rows.Close()

	out := make([]identity.UserServiceSummary, 0, lim)
	for rows.Next() {
		var (
			item    identity.UserServiceSummary
			status  int8
			expires sql.NullTime
			suspend sql.NullString
			created sql.NullTime
		)
		if serr := rows.Scan(&item.ID, &item.ProductID, &item.Name, &item.Domain,
			&item.BillingCycle, &item.AmountCents, &status, &expires,
			&item.AutoRenew, &suspend, &created); serr != nil {
			return nil, 0, fmt.Errorf("adapter: 扫描会员服务行失败: %w", serr)
		}
		item.Status = identityServiceStatusLabel(status)
		if expires.Valid {
			t := expires.Time
			item.ExpiresAt = &t
		}
		if suspend.Valid {
			v := suspend.String
			item.SuspendedReason = &v
		}
		if created.Valid {
			t := created.Time
			item.CreatedAt = &t
		}
		out = append(out, item)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历会员服务失败: %w", rerr)
	}
	return out, total, nil
}

// identityVerificationsWhere 是实名审核列表与计数的共用 WHERE。
//
// `verification_status <> 0` 是审核队列的边界：0=从未提交，不属于审核范围；
// 混进来会让「待处理」被大量未提交会员淹没。
const identityVerificationsWhere = `FROM identity_users
WHERE deleted_at IS NULL AND verification_status <> 0`

// ListVerifications 分页列出已提交实名认证的会员（脱敏）。
//
// 排序 id DESC：与会员列表同口径（新注册在前），id 唯一保证分页稳定。
func (r *IdentityAdminOpsRepo) ListVerifications(ctx context.Context,
	q identity.VerificationListQuery) ([]identity.VerificationSummary, int64, error) {
	if r == nil || r.db == nil {
		return nil, 0, errIdentityRepoNil
	}
	lim, off, err := identityListPageArgs(q.Limit, q.Offset)
	if err != nil {
		return nil, 0, err
	}

	where := identityVerificationsWhere
	args := make([]any, 0, 1)
	if q.Status != nil {
		if !q.Status.Valid() {
			return nil, 0, fmt.Errorf("adapter: 实名状态过滤取值非法：%d", int8(*q.Status))
		}
		where += " AND verification_status = ?"
		args = append(args, int8(*q.Status))
	}

	ex, err := r.executor(ctx)
	if err != nil {
		return nil, 0, err
	}

	var total int64
	if scanErr := ex.QueryRowContext(ctx, "SELECT COUNT(*) "+where, args...).Scan(&total); scanErr != nil {
		return nil, 0, fmt.Errorf("adapter: 统计实名审核记录失败: %w", scanErr)
	}
	if total == 0 {
		return []identity.VerificationSummary{}, 0, nil
	}

	listArgs := append(append([]any{}, args...), lim, off)
	rows, err := ex.QueryContext(ctx,
		`SELECT id, display_name, phone_masked, real_name, verification_status,
		        verification_message, verified_at, created_at `+where+
			" ORDER BY id DESC LIMIT ? OFFSET ?", listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询实名审核记录失败: %w", err)
	}
	defer rows.Close()

	out := make([]identity.VerificationSummary, 0, lim)
	for rows.Next() {
		var (
			item     identity.VerificationSummary
			phone    sql.NullString
			status   int8
			verified sql.NullTime
			created  sql.NullTime
		)
		if serr := rows.Scan(&item.UserID, &item.DisplayName, &phone, &item.RealName,
			&status, &item.VerificationMessage, &verified, &created); serr != nil {
			return nil, 0, fmt.Errorf("adapter: 扫描实名审核行失败: %w", serr)
		}
		item.VerificationStatus = identity.VerificationStatus(status)
		item.PhoneMasked = identityNullToStringPtr(phone)
		if verified.Valid {
			t := verified.Time
			item.VerifiedAt = &t
		}
		if created.Valid {
			item.CreatedAt = created.Time
		}
		out = append(out, item)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历实名审核记录失败: %w", rerr)
	}
	return out, total, nil
}

// ── 实名概览（adminGetVerificationSummary）──────────────────────────────

// verificationStatsSQL 一次查出五个计数。
//
// 列与取值真源：000014_identity.up.sql 的 `verification_status`
// —— TINYINT，0 未认证 / 1 认证中 / 2 已认证 / 3 认证失败。
// 旧后台的 `unbound` 在本库里就是 0（**没有**独立的「未绑定」状态，
// 旧 PHP 常量的 5 在库里不存在，按 5 查会恒为 0）。
//
// 软删用户不计入：`deleted_at IS NULL`（旧后台 Eloquent 默认作用域同此）。
const verificationStatsSQL = `
SELECT
  COUNT(*) AS total,
  COALESCE(SUM(CASE WHEN verification_status = 2 THEN 1 ELSE 0 END), 0) AS verified,
  COALESCE(SUM(CASE WHEN verification_status = 1 THEN 1 ELSE 0 END), 0) AS pending,
  COALESCE(SUM(CASE WHEN verification_status = 3 THEN 1 ELSE 0 END), 0) AS failed,
  COALESCE(SUM(CASE WHEN verification_status = 0 THEN 1 ELSE 0 END), 0) AS unbound
FROM identity_users
WHERE deleted_at IS NULL`

// VerificationStats 实现 identity.AdminVerificationStatsReader。
func (r *IdentityAdminOpsRepo) VerificationStats(ctx context.Context) (identity.VerificationStats, error) {
	if r == nil || r.db == nil {
		return identity.VerificationStats{}, errors.New("adapter: IdentityAdminOpsRepo 未初始化")
	}
	var out identity.VerificationStats
	err := r.db.QueryRowContext(ctx, verificationStatsSQL).Scan(
		&out.Total, &out.Verified, &out.Pending, &out.Failed, &out.Unbound,
	)
	if err != nil {
		return identity.VerificationStats{}, fmt.Errorf("adapter: 统计实名概览失败: %w", err)
	}
	return out, nil
}
