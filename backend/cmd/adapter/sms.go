package adapter

// sms 域账户与签名的仓储适配器。
//
// # 对应关系
//
//	SmsAccountRepo   → sms.AccountRepository  （sms_accounts + 资源包/扣费聚合）
//	SmsBalanceRepo   → sms.BalanceReader      （finance_accounts 只读投影）
//	SmsSignatureRepo → sms.SignatureRepository
//	SmsUserBriefRepo → sms.UserBriefReader    （identity_users 只读投影）
//
// SQL 全部来自 `db/queries/sms/sms.sql` 的 sqlc 生成物
// （`db/gen/sms.sql.go`，函数名与参数名照抄，未做任何猜测）。
// 本文件只做形状转换与执行面选择，不手写 SQL。
//
// # 口径
//
//  1. **条数是条数、金额是金额**：`remaining_count` / `quantity` 是条，
//     `unit_price_cents` / `available_cents` 是分。两者不在本文件做任何算术。
//  2. 聚合列在 SQL 里已 `CAST(... AS SIGNED)`（SUM(BIGINT) 在 MySQL 是
//     DECIMAL，直接扫进 int64 在部分驱动版本下会失败），生成物因此是 int64。
//  3. **越权 = 无行**：签名查询把 `user_id` 与 `is_platform=0` 写进 WHERE，
//     无行统一翻译成 `sms.ErrSignatureNotFound`（`sql.ErrNoRows` 不向上透出）。
//  4. **PII**：`identity_users` 只选 `phone_masked`，不选 `phone`；
//     `sms_accounts.notify_email` 不在任何查询的列集里。
//  5. 事务作用域：sqlc 查询统一经 `smsQueries(ctx)` 选执行面，
//     使「另一个域用 InTx 包住读取」时能走同一事务（本项目既有约定，
//     见 txscope.go）。
//  6. 本域 13 张表均无 `deleted_at`，不加软删条件。
//
// # 关于「两条列表语句」
//
// 管理端签名列表拆成 `ListSmsSignaturesForAdmin`（全站）与
// `ListSmsSignaturesForAdminByUser`（按租户）两条：MySQL 引擎的 sqlc 不支持
// `WHERE user_id = COALESCE(narg, user_id)` 这种可选列过滤（判定为
// `column reference is ambiguous`，会让整个仓库 `sqlc generate` 失败）。
// 计数同理成对拆分，保证「列表与计数同 WHERE」。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/sms"
)

// 零值适配器（绕过构造函数）调用任何方法时的错误。
//
// 把「装配错误」报成普通 error 而不是让 nil 指针 panic：panic 在 HTTP
// handler 里会被兜底成 500，把装配问题伪装成「服务端 bug」。
var (
	errSmsAccountRepoNotReady   = errors.New("adapter: sms 账户仓储未初始化（请用 NewSmsAccountRepo 构造）")
	errSmsBalanceRepoNotReady   = errors.New("adapter: sms 余额读取器未初始化（请用 NewSmsBalanceRepo 构造）")
	errSmsSignatureRepoNotReady = errors.New("adapter: sms 签名仓储未初始化（请用 NewSmsSignatureRepo 构造）")
	errSmsUserBriefRepoNotReady = errors.New("adapter: sms 会员摘要仓储未初始化（请用 NewSmsUserBriefRepo 构造）")
)

// smsQueries 返回「当前应当使用的 Queries」：有事务作用域就用事务内的。
//
// 与 `ticket.go` 的 `queries(ctx)` 同一约定：所有 sqlc 查询必须经过它，
// 否则事务绑定失效。
func smsQueries(ctx context.Context, fallback *dbgen.Queries) (*dbgen.Queries, error) {
	if s := scopeFrom(ctx); s != nil {
		if s.q == nil {
			return nil, errors.New("adapter: sms 事务作用域里的 Queries 为 nil")
		}
		return s.q, nil
	}
	if fallback == nil {
		return nil, errors.New("adapter: sms 没有可用的 Queries（装配缺失）")
	}
	return fallback, nil
}

// ─────────────────────────────────────────────────────────────
// 账户
// ─────────────────────────────────────────────────────────────

// SmsAccountRepo 实现 `sms.AccountRepository`。
type SmsAccountRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewSmsAccountRepo 构造账户仓储；nil DB 直接拒绝（fail-closed）。
func NewSmsAccountRepo(db *sql.DB) (*SmsAccountRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &SmsAccountRepo{db: db, q: dbgen.New(db)}, nil
}

var _ sms.AccountRepository = (*SmsAccountRepo)(nil)

// ready 报告适配器是否已构造。
func (r *SmsAccountRepo) ready() error {
	if r == nil || r.db == nil || r.q == nil {
		return errSmsAccountRepoNotReady
	}
	return nil
}

// GetByUser 按租户读账户；无行返回 `sms.ErrAccountNotFound`。
func (r *SmsAccountRepo) GetByUser(ctx context.Context, userID uint64) (*sms.Account, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errors.New("adapter: 账户 userID 不能为 0")
	}

	q, err := smsQueries(ctx, r.q)
	if err != nil {
		return nil, err
	}
	row, err := q.GetSmsAccountByUser(ctx, userID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sms.ErrAccountNotFound
		}
		return nil, fmt.Errorf("adapter: 查询短信账户失败: %w", err)
	}

	acc := &sms.Account{
		ID:                 row.ID,
		UserID:             row.UserID,
		Status:             sms.AccountStatus(row.Status),
		PaygEnabled:        row.PaygEnabled,
		BillingStatus:      sms.BillingStatus(row.BillingStatus),
		PricingRuleID:      smsNullInt64ToUint64Ptr(row.PricingRuleID),
		AllowChannelChoice: row.AllowChannelChoice,
		CreatedAt:          smsNullTimeToPtr(row.CreatedAt),
	}
	if row.AllowTemplateSubmit.Valid {
		v := row.AllowTemplateSubmit.Bool
		acc.AllowTemplateSubmit = &v
	}
	if row.ObservationUntil.Valid {
		t := row.ObservationUntil.Time
		acc.ObservationUntil = &t
	}
	return acc, nil
}

// PackageSummary 聚合该租户的资源包可用余量（条数）。
func (r *SmsAccountRepo) PackageSummary(ctx context.Context, userID uint64, now time.Time) (sms.PackageSummary, error) {
	if err := r.ready(); err != nil {
		return sms.PackageSummary{}, err
	}
	if userID == 0 {
		return sms.PackageSummary{}, errors.New("adapter: 账户 userID 不能为 0")
	}
	if now.IsZero() {
		return sms.PackageSummary{}, errors.New("adapter: 聚合资源包余量需要非零时刻")
	}

	q, err := smsQueries(ctx, r.q)
	if err != nil {
		return sms.PackageSummary{}, err
	}
	n, err := q.SumSmsPackageAvailable(ctx, dbgen.SumSmsPackageAvailableParams{
		UserID:    userID,
		ExpiresAt: now.UTC(),
	})
	if err != nil {
		return sms.PackageSummary{}, fmt.Errorf("adapter: 聚合资源包余量失败: %w", err)
	}
	return sms.PackageSummary{AvailableRemaining: n}, nil
}

// MonthPaygUsage 统计本月按量扣费条数。
func (r *SmsAccountRepo) MonthPaygUsage(ctx context.Context, userID uint64, monthStart time.Time) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	if userID == 0 {
		return 0, errors.New("adapter: 账户 userID 不能为 0")
	}
	if monthStart.IsZero() {
		return 0, errors.New("adapter: 本月统计需要非零起点")
	}

	q, err := smsQueries(ctx, r.q)
	if err != nil {
		return 0, err
	}
	n, err := q.SumSmsMonthPaygUsage(ctx, dbgen.SumSmsMonthPaygUsageParams{
		UserID:    userID,
		CreatedAt: monthStart.UTC(),
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计本月按量扣费失败: %w", err)
	}
	return n, nil
}

// ResolveUnitPriceCents 解析对 quantity 条生效的单价（分/条）。
//
// 两级优先级在 Go 侧表达（租户专属 > 全局阶梯）：
// 两条 SQL 各自「无行」都合法，无行即该级没有命中。
// 都没有 → (0, nil)：`没配价格` 不是故障（与旧库返回 0 一致）。
func (r *SmsAccountRepo) ResolveUnitPriceCents(ctx context.Context, userID uint64, quantity int64, now time.Time) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	if userID == 0 {
		return 0, errors.New("adapter: 账户 userID 不能为 0")
	}
	if quantity < 1 {
		return 0, fmt.Errorf("adapter: 单价解析的 quantity 必须 >= 1（实际 %d）", quantity)
	}
	if now.IsZero() {
		return 0, errors.New("adapter: 单价解析需要非零时刻")
	}
	// min_count 是 INT UNSIGNED；quantity 超过 uint32 上界时按上界处理
	// （阶梯只可能更优惠，不会是悬崖式的语义变化；且超过 42 亿条/月的
	// 调用不应因参数越界变成 500）。
	qty := uint32(quantity) //nolint:gosec // G115: 下面显式夹到 uint32 上界
	if quantity > int64(^uint32(0)) {
		qty = ^uint32(0)
	}
	at := now.UTC()

	q, err := smsQueries(ctx, r.q)
	if err != nil {
		return 0, err
	}

	tenant, err := q.GetTenantSmsUnitPriceCents(ctx, dbgen.GetTenantSmsUnitPriceCentsParams{
		UserID:        sql.NullInt64{Int64: int64(userID), Valid: true},
		MinCount:      qty,
		EffectiveFrom: sql.NullTime{Time: at, Valid: true},
		EffectiveTo:   sql.NullTime{Time: at, Valid: true},
	})
	if err == nil {
		return tenant, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("adapter: 解析租户单价失败: %w", err)
	}

	global, err := q.GetGlobalSmsUnitPriceCents(ctx, dbgen.GetGlobalSmsUnitPriceCentsParams{
		MinCount:      qty,
		EffectiveFrom: sql.NullTime{Time: at, Valid: true},
		EffectiveTo:   sql.NullTime{Time: at, Valid: true},
	})
	if err == nil {
		return global, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil // 两级都没命中：未配置价格
	}
	return 0, fmt.Errorf("adapter: 解析全局单价失败: %w", err)
}

// ─────────────────────────────────────────────────────────────
// 现金余额（finance_accounts 只读投影）
// ─────────────────────────────────────────────────────────────

// SmsBalanceRepo 实现 `sms.BalanceReader`。
type SmsBalanceRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewSmsBalanceRepo 构造余额读取器；nil DB 直接拒绝。
func NewSmsBalanceRepo(db *sql.DB) (*SmsBalanceRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &SmsBalanceRepo{db: db, q: dbgen.New(db)}, nil
}

var _ sms.BalanceReader = (*SmsBalanceRepo)(nil)

// AvailableCents 返回该会员 CNY 账户的可用余额（分）。
//
// 账户不存在 = 余额 0（「还没有现金账户」与「余额为零」对展示等价），
// **不返回 error**；只有真实查询故障才冒泡——把故障吞成 0 会让用户
// 看到「余额 0」并反复充值。
func (r *SmsBalanceRepo) AvailableCents(ctx context.Context, userID uint64) (int64, error) {
	if r == nil || r.db == nil || r.q == nil {
		return 0, errSmsBalanceRepoNotReady
	}
	if userID == 0 {
		return 0, errors.New("adapter: 余额读取的 userID 不能为 0")
	}

	q, err := smsQueries(ctx, r.q)
	if err != nil {
		return 0, err
	}
	row, err := q.GetAccountByUser(ctx, dbgen.GetAccountByUserParams{
		UserID:   userID,
		Currency: "CNY", // 当前唯一支持的币种（finance.CurrencyCNY）
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, fmt.Errorf("adapter: 读取现金余额失败: %w", err)
	}
	return row.AvailableCents, nil
}

// ─────────────────────────────────────────────────────────────
// 签名
// ─────────────────────────────────────────────────────────────

// SmsSignatureRepo 实现 `sms.SignatureRepository`。
type SmsSignatureRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewSmsSignatureRepo 构造签名仓储；nil DB 直接拒绝。
func NewSmsSignatureRepo(db *sql.DB) (*SmsSignatureRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &SmsSignatureRepo{db: db, q: dbgen.New(db)}, nil
}

var _ sms.SignatureRepository = (*SmsSignatureRepo)(nil)

func (r *SmsSignatureRepo) ready() error {
	if r == nil || r.db == nil || r.q == nil {
		return errSmsSignatureRepoNotReady
	}
	return nil
}

// List 按过滤条件分页列出签名。
//
// 会员端调用时 `q.UserID` 一定非 nil（服务层强制覆盖）；管理端为 nil 表示全站。
// 两条路径分别走「按租户」与「全站」的生成查询，保证与 Count 的 WHERE 一致。
func (r *SmsSignatureRepo) List(ctx context.Context, q sms.SignatureQuery) ([]sms.Signature, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if q.Limit <= 0 {
		return nil, fmt.Errorf("adapter: 签名列表的 limit 必须为正（实际 %d）", q.Limit)
	}

	queries, err := smsQueries(ctx, r.q)
	if err != nil {
		return nil, err
	}
	status := smsStatusParam(q.Status)

	if q.UserID != nil {
		rows, lerr := queries.ListSmsSignaturesForUser(ctx, dbgen.ListSmsSignaturesForUserParams{
			UserID: *q.UserID,
			Status: status,
			Limit:  q.Limit,
			Offset: q.Offset,
		})
		if lerr != nil {
			return nil, fmt.Errorf("adapter: 查询签名列表失败: %w", lerr)
		}
		return smsSignaturesFromUserRows(rows), nil
	}

	rows, lerr := queries.ListSmsSignaturesForAdmin(ctx, dbgen.ListSmsSignaturesForAdminParams{
		Status: status,
		Limit:  q.Limit,
		Offset: q.Offset,
	})
	if lerr != nil {
		return nil, fmt.Errorf("adapter: 查询签名列表失败: %w", lerr)
	}
	return smsSignaturesFromAdminRows(rows), nil
}

// Count 统计与 List 同条件的总数。
//
// 关键一致性约定：**管理端按租户过滤时走会员端语句**（带 `is_platform = 0`），
// 与 List 的路径选择完全相同——因为 List 在 UserID 非 nil 时也走会员端语句。
// 「某租户的签名」不含平台预留行；管理端不过滤时走全站语句，能看到平台行。
func (r *SmsSignatureRepo) Count(ctx context.Context, q sms.SignatureQuery) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}

	queries, err := smsQueries(ctx, r.q)
	if err != nil {
		return 0, err
	}
	status := smsStatusParam(q.Status)

	if q.UserID != nil {
		total, cerr := queries.CountSmsSignaturesForUser(ctx, dbgen.CountSmsSignaturesForUserParams{
			UserID: *q.UserID,
			Status: status,
		})
		if cerr != nil {
			return 0, fmt.Errorf("adapter: 统计签名失败: %w", cerr)
		}
		return total, nil
	}

	total, cerr := queries.CountSmsSignaturesForAdmin(ctx, status)
	if cerr != nil {
		return 0, fmt.Errorf("adapter: 统计签名失败: %w", cerr)
	}
	return total, nil
}

// GetOwned 读取属于该租户的签名；无行返回 `sms.ErrSignatureNotFound`。
func (r *SmsSignatureRepo) GetOwned(ctx context.Context, userID, signatureID uint64) (*sms.Signature, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errors.New("adapter: 签名 userID 不能为 0")
	}
	if signatureID == 0 {
		return nil, errors.New("adapter: 签名 ID 不能为 0")
	}

	queries, err := smsQueries(ctx, r.q)
	if err != nil {
		return nil, err
	}
	row, err := queries.GetSmsSignatureOwned(ctx, dbgen.GetSmsSignatureOwnedParams{
		ID:     signatureID,
		UserID: userID,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sms.ErrSignatureNotFound
		}
		return nil, fmt.Errorf("adapter: 查询签名失败: %w", err)
	}
	return &sms.Signature{
		ID:               row.ID,
		UserID:           row.UserID,
		IsPlatform:       row.IsPlatform,
		Name:             row.Name,
		NormalizedName:   row.NormalizedName,
		Status:           sms.SignatureStatus(row.Status),
		ChannelType:      row.ChannelType,
		SignType:         row.SignType,
		Remark:           row.Remark,
		RejectReason:     row.RejectReason,
		ProviderSignID:   row.ProviderSignID,
		ProviderSignName: row.ProviderSignName,
		ProviderStatus:   row.ProviderStatus,
		IsDefault:        row.IsDefault,
		UsageCount:       int64(row.UsageCount),
		SubmittedAt:      smsNullTimeToPtr(row.SubmittedAt),
		ReviewedAt:       smsNullTimeToPtr(row.ReviewedAt),
		CreatedAt:        smsNullTimeToPtr(row.CreatedAt),
	}, nil
}

// smsSignaturesFromUserRows 把会员端查询行转为领域模型。
func smsSignaturesFromUserRows(rows []dbgen.ListSmsSignaturesForUserRow) []sms.Signature {
	out := make([]sms.Signature, 0, len(rows))
	for i := range rows {
		row := rows[i]
		out = append(out, sms.Signature{
			ID:               row.ID,
			UserID:           row.UserID,
			IsPlatform:       row.IsPlatform,
			Name:             row.Name,
			NormalizedName:   row.NormalizedName,
			Status:           sms.SignatureStatus(row.Status),
			ChannelType:      row.ChannelType,
			SignType:         row.SignType,
			Remark:           row.Remark,
			RejectReason:     row.RejectReason,
			ProviderSignID:   row.ProviderSignID,
			ProviderSignName: row.ProviderSignName,
			ProviderStatus:   row.ProviderStatus,
			IsDefault:        row.IsDefault,
			UsageCount:       int64(row.UsageCount),
			SubmittedAt:      smsNullTimeToPtr(row.SubmittedAt),
			ReviewedAt:       smsNullTimeToPtr(row.ReviewedAt),
			CreatedAt:        smsNullTimeToPtr(row.CreatedAt),
		})
	}
	return out
}

// smsSignaturesFromAdminRows 把管理端查询行转为领域模型。
func smsSignaturesFromAdminRows(rows []dbgen.ListSmsSignaturesForAdminRow) []sms.Signature {
	out := make([]sms.Signature, 0, len(rows))
	for i := range rows {
		row := rows[i]
		out = append(out, sms.Signature{
			ID:               row.ID,
			UserID:           row.UserID,
			IsPlatform:       row.IsPlatform,
			Name:             row.Name,
			NormalizedName:   row.NormalizedName,
			Status:           sms.SignatureStatus(row.Status),
			ChannelType:      row.ChannelType,
			SignType:         row.SignType,
			Remark:           row.Remark,
			RejectReason:     row.RejectReason,
			ProviderSignID:   row.ProviderSignID,
			ProviderSignName: row.ProviderSignName,
			ProviderStatus:   row.ProviderStatus,
			IsDefault:        row.IsDefault,
			UsageCount:       int64(row.UsageCount),
			SubmittedAt:      smsNullTimeToPtr(row.SubmittedAt),
			ReviewedAt:       smsNullTimeToPtr(row.ReviewedAt),
			CreatedAt:        smsNullTimeToPtr(row.CreatedAt),
		})
	}
	return out
}

// ─────────────────────────────────────────────────────────────
// 会员摘要
// ─────────────────────────────────────────────────────────────

// SmsUserBriefRepo 实现 `sms.UserBriefReader`。
type SmsUserBriefRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewSmsUserBriefRepo 构造会员摘要仓储；nil DB 直接拒绝。
func NewSmsUserBriefRepo(db *sql.DB) (*SmsUserBriefRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &SmsUserBriefRepo{db: db, q: dbgen.New(db)}, nil
}

var _ sms.UserBriefReader = (*SmsUserBriefRepo)(nil)

// GetBriefs 批量返回会员摘要（一次查询，禁止 N+1）。
//
// 只查 `phone_masked`，不查 `phone`：完整手机号没有任何管理端列表展示
// 需求（与 billing 的 `IdentityUserBriefRepo` 同一口径）。
func (r *SmsUserBriefRepo) GetBriefs(ctx context.Context, ids []uint64) (map[uint64]sms.UserBrief, error) {
	if r == nil || r.db == nil || r.q == nil {
		return nil, errSmsUserBriefRepoNotReady
	}
	out := make(map[uint64]sms.UserBrief, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	for _, id := range ids {
		if id == 0 {
			return nil, errors.New("adapter: 会员摘要的 userID 不能为 0")
		}
	}

	queries, err := smsQueries(ctx, r.q)
	if err != nil {
		return nil, err
	}
	rows, err := queries.ListIdentityUserBriefsByIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询会员摘要失败: %w", err)
	}

	for i := range rows {
		row := rows[i]
		out[row.ID] = sms.UserBrief{
			ID:          row.ID,
			Account:     row.Account,
			DisplayName: row.DisplayName,
			// 再过一次脱敏：库里理论上是脱敏列，但一旦被脏数据写成完整
			// 号码，这里是最后一道闸。
			PhoneMasked:  sms.MaskPhone(smsNullString(row.PhoneMasked)),
			CustomerType: row.CustomerType,
		}
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────
// 小工具
// ─────────────────────────────────────────────────────────────

// smsStatusParam 把领域状态转成 SQL 参数（nil → NULL，COALESCE 取列自身）。
//
// 语句里写作 `status = COALESCE(sqlc.narg('status'), status)`：NULL 参数让
// 条件恒真（不过滤）。sqlc 因此生成 `sql.NullString` 字段——这正是
// 「可选过滤」的类型表达，也让「nil 状态」在编译期就区别于空串状态。
func smsStatusParam(st *sms.SignatureStatus) sql.NullString {
	if st == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: string(*st), Valid: true}
}

// smsNullTimeToPtr 把 sql.NullTime 转成 *time.Time（NULL 保持 nil）。
func smsNullTimeToPtr(v sql.NullTime) *time.Time {
	if !v.Valid {
		return nil
	}
	t := v.Time
	return &t
}

// smsNullInt64ToUint64Ptr 把可空整数列转成 `*uint64`（<= 0 视为 NULL）。
//
// 0 不是合法主键（AUTO_INCREMENT 从 1 起），把它当「有值」会让 DTO 下发
// `"pricing_rule_id": "0"`，前端会去查一条不存在的规则。
func smsNullInt64ToUint64Ptr(v sql.NullInt64) *uint64 {
	if !v.Valid || v.Int64 <= 0 {
		return nil
	}
	u := uint64(v.Int64)
	return &u
}

// smsNullString 把 sql.NullString 转成 string（NULL → 空串）。
func smsNullString(v sql.NullString) string {
	if !v.Valid {
		return ""
	}
	return v.String
}

// ── 管理端签名单条详情（adminGetSmsSignature）────────────────────────────

// adminSignatureDetailSQL 按 ID 读任意租户的签名（管理端跨租户详情）。
//
// **不带 user_id 过滤**——这是与 `GetOwned` 的根本区别。管理端审核需要看到
// 任意租户的签名；用 `GetOwned` 会因归属不符返回 404，审核页点进去直接空白。
//
// 列集与 `GetSmsSignatureOwned` **逐字一致**，扫描目标也复用同一套映射，
// 避免两处字段漂移（漏一列会让后面的列依次错位，且不报错）。
const adminSignatureDetailSQL = `
SELECT id, user_id, is_platform, name, normalized_name, status,
       channel_type, sign_type, remark, reject_reason,
       provider_sign_id, provider_sign_name, provider_status,
       is_default, usage_count, submitted_at, reviewed_at, created_at
FROM sms_signatures
WHERE id = ?`

// GetForAdmin 实现 sms.SignatureRepository（管理端跨租户详情）。
func (r *SmsSignatureRepo) GetForAdmin(ctx context.Context, signatureID uint64) (*sms.SignatureWithUser, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if signatureID == 0 {
		return nil, errors.New("adapter: 签名 ID 不能为 0")
	}

	var (
		sig       sms.Signature
		channel   sql.NullString
		signType  sql.NullString
		remark    sql.NullString
		reject    sql.NullString
		provID    sql.NullString
		provName  sql.NullString
		provStat  sql.NullString
		submitted sql.NullTime
		reviewed  sql.NullTime
		created   sql.NullTime
		usage     int64
	)
	err := r.db.QueryRowContext(ctx, adminSignatureDetailSQL, signatureID).Scan(
		&sig.ID, &sig.UserID, &sig.IsPlatform, &sig.Name, &sig.NormalizedName, &sig.Status,
		&channel, &signType, &remark, &reject,
		&provID, &provName, &provStat,
		&sig.IsDefault, &usage, &submitted, &reviewed, &created,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sms.ErrSignatureNotFound
		}
		return nil, fmt.Errorf("adapter: 查询管理端签名详情失败: %w", err)
	}
	sig.ChannelType = channel.String
	sig.SignType = signType.String
	sig.Remark = remark.String
	sig.RejectReason = reject.String
	sig.ProviderSignID = provID.String
	sig.ProviderSignName = provName.String
	sig.ProviderStatus = provStat.String
	sig.UsageCount = usage
	sig.SubmittedAt = smsNullTimeToPtr(submitted)
	sig.ReviewedAt = smsNullTimeToPtr(reviewed)
	sig.CreatedAt = smsNullTimeToPtr(created)

	// 会员摘要由服务层补（仓储不持有 UserBriefReader——那会把展示依赖
	// 塞进持久层，且让仓储的每次构造都被迫注入一个只读投影）。
	return &sms.SignatureWithUser{Signature: sig}, nil
}
