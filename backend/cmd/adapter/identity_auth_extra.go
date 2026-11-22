package adapter

// identity 域「会员认证剩余端点」的持久化适配器。
//
// # 实现的消费方契约（见 internal/identity/client_auth_extra.go）
//
//	identity.NotificationPreferenceStore  通知偏好读写（identity_users 的 7 个开关）
//	identity.AlipayAccountStore           支付宝收款账号读写
//	identity.ClientAccountStore           按 PII 定位 / 改绑 / 建号 / 重置口令
//	identity.RefreshRevocationChecker     刷新令牌撤销查询（包装 authz.Revoked）
//	identity.RefreshRevoker               刷新令牌单令牌吊销（包装 authz.Revoke）
//	identity.VerificationCodeVerifier     验证码挑战的 HMAC 校验与一次性消费
//
// # SQL 来源
//
// 全部查询来自 `db/queries/identity/auth_extra.sql` 的 sqlc 生成物
// （`dbgen.AuthExtraQueries` 方法，生成文件 `db/gen/auth_extra.sql.go`）。
// 本文件**不再手抄 SQL**：SQL 文本、参数顺序与扫描目标都由生成物保证一致，
// 改查询只需改 .sql 再生成。
//
// # 事务边界
//
// 改绑 / 注册的「判重 + 写」必须在同一事务里（phone / email 没有唯一索引）。
// 本适配器用 `*sql.Tx` + 一个 ctx 作用域把它带进回调：回调里调用的任何
// ClientAccountStore 方法都会自动走**同一个事务**——这是行锁能生效的唯一前提。
// 与 finance 的 txScope 不同，identity 的 store 接口不在 InTx 回调签名里传 tx，
// 只能顺路把 tx 放进 ctx；`LockUser` 会**显式拒绝**非事务调用，防静默退化。
//
// # 1062 翻译
//
// `identity_users` 上只可能撞 `uk_account` 与 `uk_referral_code`。注册不写
// referral_code（新用户没有自己的码），因此 1062 只能是 account 冲突 →
// `identity.ErrAccountTaken`。其余 1062 视为装配缺陷，原样上抛（不要猜）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/identity"
	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// errIdentityAuthExtraNotReady 表示零值适配器被调用。
var errIdentityAuthExtraNotReady = errors.New(
	"adapter: identity 认证补全仓储未初始化（请用 NewIdentityAuthExtraRepo 构造）")

// verificationMaxAttempts 是单条挑战允许的失败次数上限。
//
// 与 SQL 的 `attempts < ?` 及 `IF(attempts + 1 >= ?, 'expired', ...)` 共用
// 同一个值：三处各写一个字面量，改上限时漏一处就会出现「窗口取 3 条、
// 失效阈值 5 次」这种半改状态。SQL 侧的候选窗口（LIMIT 5）由 .sql 固定。
const verificationMaxAttempts = 5

// IdentityAuthExtraRepo 实现本文件头列出的六个消费方契约。
type IdentityAuthExtraRepo struct {
	db *sql.DB
	q  *dbgen.Queries
	// secrets 是验证码 HMAC 的密钥材料（由装配层用 JWT secret 派生）。
	secrets *identity.CodeSecrets
	// clock 决定 updated_at 的写入值；生产为 time.Now。
	clock func() time.Time
}

// NewIdentityAuthExtraRepo 构造适配器。
//
// db 与 secrets 都不得为 nil：缺 secrets 时验证码校验会退化成「比较明文」，
// 那是把防枚举/防爆破的整条链路作废，必须在启动阶段失败。
func NewIdentityAuthExtraRepo(db *sql.DB, secrets *identity.CodeSecrets) (*IdentityAuthExtraRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	if secrets == nil {
		return nil, errors.New("adapter: identity.CodeSecrets 不能为 nil（验证码摘要需要密钥）")
	}
	return &IdentityAuthExtraRepo{
		db: db, q: dbgen.New(db), secrets: secrets, clock: time.Now,
	}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var (
	_ identity.NotificationPreferenceStore = (*IdentityAuthExtraRepo)(nil)
	_ identity.AlipayAccountStore          = (*IdentityAuthExtraRepo)(nil)
	_ identity.ClientAccountStore          = (*IdentityAuthExtraRepo)(nil)
	_ identity.VerificationCodeVerifier    = (*IdentityAuthExtraRepo)(nil)
)

// ─────────────────────────────────────────────────────────────────────────
// 事务作用域（ctx 传递）+ 连接选择
// ─────────────────────────────────────────────────────────────────────────

// authExtraScopeKey 是 ctx 里存事务句柄的键。
type authExtraScopeKey struct{}

// withAuthExtraScope 把事务挂到 ctx。
func withAuthExtraScope(ctx context.Context, tx *sql.Tx) context.Context {
	return context.WithValue(ctx, authExtraScopeKey{}, tx)
}

// scopeFromAuthExtra 取出 ctx 上的事务；没有则返回 nil。
func scopeFromAuthExtra(ctx context.Context) *sql.Tx {
	if tx, ok := ctx.Value(authExtraScopeKey{}).(*sql.Tx); ok {
		return tx
	}
	return nil
}

// queries 返回「当前应当使用的 Queries」：事务内用事务的，否则用 DB 的。
//
// **所有走生成物的方法都必须经过它**，否则事务绑定失效（行锁当场释放）。
func (r *IdentityAuthExtraRepo) queries(ctx context.Context) (*dbgen.Queries, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if tx := scopeFromAuthExtra(ctx); tx != nil {
		return dbgen.New(tx), nil
	}
	return r.q, nil
}

// InTx 在同一事务内执行 fn。
//
// 事务句柄经 ctx 传递（见 authExtraScope）：回调里的任何 ClientAccountStore
// 方法都会自动走同一事务，行锁因此一直持有到提交。
//
// 嵌套调用直接复用外层事务（不建 savepoint）：当前没有调用方需要内层回滚。
func (r *IdentityAuthExtraRepo) InTx(ctx context.Context, fn func(context.Context) error) error {
	if err := r.ready(); err != nil {
		return err
	}
	if fn == nil {
		return errors.New("adapter: InTx 的回调不能为 nil")
	}
	if scopeFromAuthExtra(ctx) != nil {
		return fn(ctx)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adapter: 开启事务失败: %w", err)
	}
	txCtx := withAuthExtraScope(ctx, tx)
	if err := fn(txCtx); err != nil {
		// 回滚失败不能让原始错误消失：用 errors.Join 同时保留两者。
		if rbErr := tx.Rollback(); rbErr != nil {
			return errors.Join(err, fmt.Errorf("adapter: 回滚事务失败: %w", rbErr))
		}
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("adapter: 提交事务失败: %w", err)
	}
	return nil
}

// ready 报告适配器是否已构造。
func (r *IdentityAuthExtraRepo) ready() error {
	if r == nil || r.db == nil || r.q == nil || r.clock == nil {
		return errIdentityAuthExtraNotReady
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────
// 通知偏好
// ─────────────────────────────────────────────────────────────────────────

// GetPreferences 读 7 个开关。
//
// **逐字段装配而不是按下标循环**：`GetClientNotificationPreferencesRow` 的字段名
// 与 identity 的事件键一一对应，写出来让「哪一列对应哪个场景」在本层可读可查。
// 顺序漂移只可能发生在生成物与 .sql 之间，那由 sqlc 保证。
func (r *IdentityAuthExtraRepo) GetPreferences(ctx context.Context,
	userID uint64) (*identity.NotificationPreferences, error) {
	if userID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := q.GetClientNotificationPreferences(ctx, userID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, identity.ErrUserNotFound
		}
		return nil, fmt.Errorf("adapter: 读取会员 %d 通知偏好失败: %w", userID, err)
	}
	toggles := map[string]bool{
		identity.ToggleLoginEmail:     row.LoginEmailAlert,
		identity.ToggleLogin:          row.LoginNotify,
		identity.ToggleLoginLocation:  row.LoginLocationAlert,
		identity.TogglePasswordChange: row.PasswordChangeAlert,
		identity.TogglePhoneChange:    row.PhoneChangeAlert,
		identity.ToggleEmailChange:    row.EmailChangeAlert,
		identity.ToggleMarketing:      row.MarketingAlert,
	}
	return &identity.NotificationPreferences{
		Channels:     identity.DeriveNotificationChannels(toggles[identity.ToggleLoginEmail]),
		EventToggles: toggles,
	}, nil
}

// UpdatePreferences 全量写 7 个开关。
//
// 缺失的事件键按 false 写（而不是跳过）：调用方（handler）总是传完整快照，
// 缺键说明上游合并逻辑有缺陷，把它写成 false 会让响应与库一致且可被测试抓到；
// 若静默保持原值，这种缺陷会一直隐藏。
//
// **不做存在性回读**：契约要求调用方先用 GetPreferences 解析会员（HTTP 层确实
// 如此）。UPDATE 的 0 行在 MySQL 表示「值未变」，不能据此判断「行不存在」——
// 在这里回读一次只会为每个「点了保存但没改东西」的请求多付一次往返。
func (r *IdentityAuthExtraRepo) UpdatePreferences(ctx context.Context, userID uint64,
	p identity.NotificationPreferences, at time.Time) error {
	if err := r.ready(); err != nil {
		return err
	}
	if userID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	q, err := r.queries(ctx)
	if err != nil {
		return err
	}
	err = q.UpdateClientNotificationPreferences(ctx, dbgen.UpdateClientNotificationPreferencesParams{
		LoginEmailAlert:     p.EventToggles[identity.ToggleLoginEmail],
		LoginNotify:         p.EventToggles[identity.ToggleLogin],
		LoginLocationAlert:  p.EventToggles[identity.ToggleLoginLocation],
		PasswordChangeAlert: p.EventToggles[identity.TogglePasswordChange],
		PhoneChangeAlert:    p.EventToggles[identity.TogglePhoneChange],
		EmailChangeAlert:    p.EventToggles[identity.ToggleEmailChange],
		MarketingAlert:      p.EventToggles[identity.ToggleMarketing],
		UpdatedAt:           at,
		ID:                  userID,
	})
	if err != nil {
		return fmt.Errorf("adapter: 保存会员 %d 通知偏好失败: %w", userID, err)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────
// 支付宝收款账号
// ─────────────────────────────────────────────────────────────────────────

// GetAlipayAccount 读收款账号（明文只在本层与领域层之间流动，不进响应）。
func (r *IdentityAuthExtraRepo) GetAlipayAccount(ctx context.Context,
	userID uint64) (*identity.AlipayAccount, error) {
	if userID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := q.GetClientAlipayAccount(ctx, userID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, identity.ErrUserNotFound
		}
		return nil, fmt.Errorf("adapter: 读取会员 %d 支付宝账号失败: %w", userID, err)
	}
	var updated *time.Time
	if !row.UpdatedAt.IsZero() {
		upd := row.UpdatedAt
		updated = &upd
	}
	return &identity.AlipayAccount{
		Account:   identityNullToStringPtr(row.AlipayAccount),
		RealName:  row.AlipayRealName,
		UpdatedAt: updated,
	}, nil
}

// UpdateAlipayAccount 只改账号列（姓名保持原值，理由见 .sql 注释）。
//
// 与 UpdatePreferences 一样不回读：存在性由调用方的 Get 保证（HTTP 层先读后写）。
func (r *IdentityAuthExtraRepo) UpdateAlipayAccount(ctx context.Context, userID uint64,
	account string, at time.Time) error {
	if err := r.ready(); err != nil {
		return err
	}
	if userID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	q, err := r.queries(ctx)
	if err != nil {
		return err
	}
	if err := q.UpdateClientAlipayAccount(ctx, dbgen.UpdateClientAlipayAccountParams{
		AlipayAccount: sql.NullString{String: account, Valid: true},
		UpdatedAt:     at,
		ID:            userID,
	}); err != nil {
		return fmt.Errorf("adapter: 保存会员 %d 支付宝账号失败: %w", userID, err)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────
// 按 PII 定位会员
// ─────────────────────────────────────────────────────────────────────────

// FindUserByPhone 按手机号查找（软删同形）。
func (r *IdentityAuthExtraRepo) FindUserByPhone(ctx context.Context, phone string) (*identity.User, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	v := strings.TrimSpace(phone)
	if v == "" {
		return nil, identity.ErrUserNotFound
	}
	row, ferr := q.FindClientUserByPhone(ctx, sql.NullString{String: v, Valid: true})
	if ferr != nil {
		if errors.Is(ferr, sql.ErrNoRows) {
			return nil, identity.ErrUserNotFound
		}
		return nil, fmt.Errorf("adapter: 按手机号查询会员失败: %w", ferr)
	}
	// 两种 Row 结构体的字段逐个相同（只有类型名不同），因此走同一个装配函数。
	return identityUserFromContactRow((*contactUserRow)(&row)), nil
}

// FindUserByEmail 按邮箱查找。
//
// 注意：identity_users.email 的 **collation 决定大小写敏感性**
// （utf8mb4_unicode_ci 不区分大小写），因此这里不做 ToLower 归一——
// 在 Go 侧归一而 DB 侧不归一会让「查到」与「写入」用两套口径。
func (r *IdentityAuthExtraRepo) FindUserByEmail(ctx context.Context, email string) (*identity.User, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	v := strings.TrimSpace(email)
	if v == "" {
		return nil, identity.ErrUserNotFound
	}
	row, ferr := q.FindClientUserByEmail(ctx, sql.NullString{String: v, Valid: true})
	if ferr != nil {
		if errors.Is(ferr, sql.ErrNoRows) {
			return nil, identity.ErrUserNotFound
		}
		return nil, fmt.Errorf("adapter: 按邮箱查询会员失败: %w", ferr)
	}
	// 两种 Row 结构体的字段逐个相同（只有类型不同），因此走同一个装配函数。
	return identityUserFromContactRow((*contactUserRow)(&row)), nil
}

// contactUserRow 是 FindClientUserByPhone/Email 两种生成行的统一形状。
//
// 为什么能直接转换：sqlc 为同一列清单生成的字段名、类型、顺序完全相同，
// 两个类型只是名字不同（布局一致）。这里用一次指针转换统一装配，
// 避免两份 30 行的拷贝在将来加列时漏掉其中一份。
//
// **安全前提**：两张行结构体必须保持逐字段同构。一旦 sqlc 改了任一查询的
// 列清单，编译期不会报错（指针转换是合法的），因此对应的 SQL 必须同改——
// 两条查询至今共用同一段列清单常量，改 .sql 时请保持它们一致。
type contactUserRow struct {
	ID                  uint64         `db:"id"`
	Account             string         `db:"account"`
	PasswordHash        string         `db:"password_hash"`
	PasswordAlgo        string         `db:"password_algo"`
	Email               sql.NullString `db:"email"`
	Phone               sql.NullString `db:"phone"`
	PhoneMasked         sql.NullString `db:"phone_masked"`
	DisplayName         string         `db:"display_name"`
	CustomerType        string         `db:"customer_type"`
	MemberLevelID       sql.NullInt64  `db:"member_level_id"`
	Company             string         `db:"company"`
	RealName            string         `db:"real_name"`
	IDCardEncrypted     sql.NullString `db:"id_card_encrypted"`
	VerificationStatus  int8           `db:"verification_status"`
	VerificationMessage string         `db:"verification_message"`
	VerifiedAt          sql.NullTime   `db:"verified_at"`
	ReferralCode        sql.NullString `db:"referral_code"`
	ReferrerUserID      sql.NullInt64  `db:"referrer_user_id"`
	TotalSalesCents     int64          `db:"total_sales_cents"`
	Status              int8           `db:"status"`
	LastLoginIp         sql.NullString `db:"last_login_ip"`
	LastLoginAt         sql.NullTime   `db:"last_login_at"`
	DeletedAt           sql.NullTime   `db:"deleted_at"`
	CreatedAt           time.Time      `db:"created_at"`
	UpdatedAt           time.Time      `db:"updated_at"`
}

// identityUserFromContactRow 把联系方式查询的行搬成域模型。
func identityUserFromContactRow(row *contactUserRow) *identity.User {
	if row == nil {
		return nil
	}
	return &identity.User{
		ID:                  row.ID,
		Account:             row.Account,
		PasswordHash:        row.PasswordHash,
		PasswordAlgo:        identity.PasswordAlgo(row.PasswordAlgo),
		Email:               identityNullToStringPtr(row.Email),
		Phone:               identityNullToStringPtr(row.Phone),
		PhoneMasked:         identityNullToStringPtr(row.PhoneMasked),
		DisplayName:         row.DisplayName,
		CustomerType:        identity.CustomerType(row.CustomerType),
		MemberLevelID:       identityNullToUint64Ptr(row.MemberLevelID),
		Company:             row.Company,
		RealName:            row.RealName,
		IDCardEncrypted:     identityNullToStringPtr(row.IDCardEncrypted),
		VerificationStatus:  identity.VerificationStatus(row.VerificationStatus),
		VerificationMessage: row.VerificationMessage,
		VerifiedAt:          identityNullToTimePtr(row.VerifiedAt),
		ReferralCode:        identityNullToStringPtr(row.ReferralCode),
		ReferrerUserID:      identityNullToUint64Ptr(row.ReferrerUserID),
		TotalSalesCents:     row.TotalSalesCents,
		Status:              identity.UserStatus(row.Status),
		LastLoginIP:         identityNullToStringPtr(row.LastLoginIp),
		LastLoginAt:         identityNullToTimePtr(row.LastLoginAt),
		DeletedAt:           identityNullToTimePtr(row.DeletedAt),
		CreatedAt:           row.CreatedAt,
		UpdatedAt:           row.UpdatedAt,
	}
}

// CountUsersByPhone 统计占用数（excludeUserID 为 0 时不排除）。
func (r *IdentityAuthExtraRepo) CountUsersByPhone(ctx context.Context, phone string,
	excludeUserID uint64) (int64, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return 0, err
	}
	n, cerr := q.CountClientUsersByPhone(ctx, dbgen.CountClientUsersByPhoneParams{
		Phone: sql.NullString{String: strings.TrimSpace(phone), Valid: true},
		ID:    excludeUserID,
	})
	if cerr != nil {
		return 0, fmt.Errorf("adapter: 统计手机号占用失败: %w", cerr)
	}
	return n, nil
}

// CountUsersByEmail 统计占用数。
func (r *IdentityAuthExtraRepo) CountUsersByEmail(ctx context.Context, email string,
	excludeUserID uint64) (int64, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return 0, err
	}
	n, cerr := q.CountClientUsersByEmail(ctx, dbgen.CountClientUsersByEmailParams{
		Email: sql.NullString{String: strings.TrimSpace(email), Valid: true},
		ID:    excludeUserID,
	})
	if cerr != nil {
		return 0, fmt.Errorf("adapter: 统计邮箱占用失败: %w", cerr)
	}
	return n, nil
}

// ─────────────────────────────────────────────────────────────────────────
// 改绑 / 建号 / 重置
// ─────────────────────────────────────────────────────────────────────────

// LockUser 在当前事务内对会员行加锁。
//
// **必须在 InTx 回调里调用**：不在事务里时（queries 走 *sql.DB）行锁在语句
// 结束即释放，加锁形同虚设。这里显式检查并报错，而不是静默退化——
// 静默退化会让并发改绑在没有锁的情况下都通过判重。
func (r *IdentityAuthExtraRepo) LockUser(ctx context.Context, userID uint64) error {
	if err := r.ready(); err != nil {
		return err
	}
	if userID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	if scopeFromAuthExtra(ctx) == nil {
		return errors.New("adapter: LockUser 必须在 ClientAccountStore.InTx 回调内调用（否则行锁立即释放）")
	}
	q, err := r.queries(ctx)
	if err != nil {
		return err
	}
	if _, lerr := q.LockClientUser(ctx, userID); lerr != nil {
		if errors.Is(lerr, sql.ErrNoRows) {
			return identity.ErrUserNotFound
		}
		return fmt.Errorf("adapter: 锁定会员 %d 失败: %w", userID, lerr)
	}
	return nil
}

// UpdatePhone 写新手机号与脱敏列。
func (r *IdentityAuthExtraRepo) UpdatePhone(ctx context.Context, userID uint64,
	phone, masked string, at time.Time) error {
	if err := r.ready(); err != nil {
		return err
	}
	if userID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	q, err := r.queries(ctx)
	if err != nil {
		return err
	}
	if uerr := q.UpdateClientPhone(ctx, dbgen.UpdateClientPhoneParams{
		Phone:       sql.NullString{String: strings.TrimSpace(phone), Valid: true},
		PhoneMasked: sql.NullString{String: masked, Valid: true},
		UpdatedAt:   at,
		ID:          userID,
	}); uerr != nil {
		// uk_phone_unique（000047）兜住并发改绑同号：两个事务各自通过了应用层
		// 判重后，后提交的那个会在这里拿到 1062。翻译成域哨兵，让服务层回 422
		// 「已被占用」而不是 500——这是**正常的业务竞争结果**，不是系统故障。
		// 与 InsertUser 同一口径：不把含 PII 的驱动原文拼进错误。
		if identityIsDuplicateKey(uerr) {
			return identity.ErrPhoneTaken
		}
		return fmt.Errorf("adapter: 保存会员 %d 手机号失败: %w", userID, uerr)
	}
	return nil
}

// UpdateEmail 写新邮箱。
func (r *IdentityAuthExtraRepo) UpdateEmail(ctx context.Context, userID uint64,
	email string, at time.Time) error {
	if err := r.ready(); err != nil {
		return err
	}
	if userID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	q, err := r.queries(ctx)
	if err != nil {
		return err
	}
	if uerr := q.UpdateClientEmail(ctx, dbgen.UpdateClientEmailParams{
		Email:     sql.NullString{String: strings.TrimSpace(email), Valid: true},
		UpdatedAt: at,
		ID:        userID,
	}); uerr != nil {
		// 同 UpdatePhone：uk_email_unique（000047）兜并发改绑同邮箱。
		if identityIsDuplicateKey(uerr) {
			return identity.ErrEmailTaken
		}
		return fmt.Errorf("adapter: 保存会员 %d 邮箱失败: %w", userID, uerr)
	}
	return nil
}

// InsertUser 建号并返回自增 ID。
//
// 1062 只可能来自 uk_account（注册路径不写 referral_code），翻译成
// `identity.ErrAccountTaken`。其余驱动错误原样上抛。
func (r *IdentityAuthExtraRepo) InsertUser(ctx context.Context,
	in identity.CreateClientUserInput) (uint64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	q, err := r.queries(ctx)
	if err != nil {
		return 0, err
	}
	res, ierr := q.InsertClientUser(ctx, dbgen.InsertClientUserParams{
		Account:        in.Account,
		PasswordHash:   in.PasswordHash,
		PasswordAlgo:   string(in.PasswordAlgo),
		Email:          identityOptionalString(in.Email),
		Phone:          identityOptionalString(in.Phone),
		PhoneMasked:    identityOptionalString(in.PhoneMasked),
		DisplayName:    "", // 新用户未设置
		CustomerType:   string(in.CustomerType),
		ReferrerUserID: identityUint64PtrToNull(in.ReferrerUserID),
		ReferredAt:     identityNullTime(in.ReferredAt),
		CreatedAt:      in.CreatedAt,
		UpdatedAt:      in.CreatedAt,
	})
	if ierr != nil {
		if identityIsDuplicateKey(ierr) {
			// **不要把驱动错误拼进错误文本**（第 1 道审查 B-6）：
			// MySQL 的 1062 原文是 `Duplicate entry '13800005678' for key ...`，
			// 完整手机号/邮箱会随 `%v` 进入错误链，而 `WriteProblem` 会把
			// cause 以 slog 落到 WARN 日志——敏感信息就此永久留在日志里。
			//
			// 用哨兵错误单独包装，原始原因只保留在**不含 PII** 的类型断言里：
			// 定位问题只需要知道「是哪个唯一键冲突」，不需要知道冲突的值。
			//
			// 000047 之后建号有三个唯一键可能冲突（此前只有 uk_account）。
			// 必须按键名区分：注册路径对三者的对外文案不同，而「手机号已占用」
			// 与「账号已注册」在契约里是两个不同的字段错误。
			return 0, identityDuplicateSentinel(ierr)
		}
		return 0, fmt.Errorf("adapter: 创建会员失败: %w", ierr)
	}
	id, lerr := res.LastInsertId()
	if lerr != nil {
		return 0, fmt.Errorf("adapter: 读取新会员 ID 失败: %w", lerr)
	}
	if id <= 0 {
		return 0, errors.New("adapter: 新会员 ID 非法（自增主键返回了非正值）")
	}
	return uint64(id), nil
}

// ReferrerByCode 按邀请码反查推荐人。
func (r *IdentityAuthExtraRepo) ReferrerByCode(ctx context.Context, code string) (uint64, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return 0, err
	}
	v := strings.TrimSpace(code)
	if v == "" {
		return 0, identity.ErrInviteCodeNotFound
	}
	id, ferr := q.FindClientUserIDByReferralCode(ctx, sql.NullString{String: v, Valid: true})
	if ferr != nil {
		if errors.Is(ferr, sql.ErrNoRows) {
			return 0, identity.ErrInviteCodeNotFound
		}
		return 0, fmt.Errorf("adapter: 解析邀请码失败: %w", ferr)
	}
	return id, nil
}

// UpdatePasswordCAS 以旧哈希为条件写新哈希。
func (r *IdentityAuthExtraRepo) UpdatePasswordCAS(ctx context.Context, userID uint64,
	oldHash, newHash string, algo identity.PasswordAlgo, at time.Time) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	if userID == 0 {
		return 0, errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	q, err := r.queries(ctx)
	if err != nil {
		return 0, err
	}
	res, uerr := q.UpdateClientPasswordReset(ctx, dbgen.UpdateClientPasswordResetParams{
		PasswordHash:   newHash,
		PasswordAlgo:   string(algo),
		UpdatedAt:      at,
		ID:             userID,
		PasswordHash_2: oldHash,
	})
	if uerr != nil {
		return 0, fmt.Errorf("adapter: 重置会员 %d 口令失败: %w", userID, uerr)
	}
	n, rerr := res.RowsAffected()
	if rerr != nil {
		return 0, fmt.Errorf("adapter: 读取口令重置影响行数失败: %w", rerr)
	}
	return n, nil
}

// TouchLogin 写最近登录信息（展示性字段）。
func (r *IdentityAuthExtraRepo) TouchLogin(ctx context.Context, userID uint64,
	clientIP string, at time.Time) error {
	if err := r.ready(); err != nil {
		return err
	}
	if userID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	// 复用 identity.go 里的手写语句（UserRepository.RecordLogin 同一条），
	// 经同一个事务作用域执行：这样两条登录路径写的是完全相同的两列。
	ex := r.executor(ctx)
	if _, err := ex.ExecContext(ctx, identityRecordUserLoginSQL, clientIP, at, userID); err != nil {
		return fmt.Errorf("adapter: 写入会员 %d 最近登录信息失败: %w", userID, err)
	}
	return nil
}

// executor 返回手写 SQL 的执行器：事务作用域优先，否则用 DB。
func (r *IdentityAuthExtraRepo) executor(ctx context.Context) identityExecer {
	if tx := scopeFromAuthExtra(ctx); tx != nil {
		return tx
	}
	return r.db
}

// ─────────────────────────────────────────────────────────────────────────
// 验证码校验
// ─────────────────────────────────────────────────────────────────────────

// Verify 校验验证码并一次性消费。
//
// 步骤（顺序即语义）：
//
//  1. 用 HMAC 把 (purpose, channel, target) 归一为 target_hash（明文不落库）；
//  2. 找出该目标的全部可用挑战（status=active、未过期、attempts 未超限）；
//  3. 逐条比对 HMAC(challenge_id + ":" + code)，命中即消费（CAS 到 consumed）；
//  4. 未命中则对**最近一条**累加失败次数（达上限即标 expired）。
//
// 为什么是逐条比对而不是按 code_hash 直接查：code_hash 含 challenge_id，
// 调用方只知道「码」不知道「当初用的是哪条挑战」，只能反查。
//
// **失败一律返回 ErrVerificationCodeInvalid**：不存在 / 过期 / 已消费 /
// 超限 / 码值不匹配在本函数内没有区别，调用方也无从区分（防枚举）。
func (r *IdentityAuthExtraRepo) Verify(ctx context.Context, purpose, channel, target,
	code string, at time.Time) error {
	if err := r.ready(); err != nil {
		return err
	}
	if r.secrets == nil || len(r.secrets.Key) == 0 {
		return errs.New(errs.CodePLTInternal, "adapter: 验证码密钥未配置")
	}
	q, err := r.queries(ctx)
	if err != nil {
		return err
	}
	targetHash := identity.CodeDigest(r.secrets, purpose, channel, target)
	candidates, lerr := q.ListActiveVerificationChallenges(ctx,
		dbgen.ListActiveVerificationChallengesParams{
			Purpose:    purpose,
			Method:     channel,
			TargetHash: targetHash,
			ExpiresAt:  at,
			Attempts:   verificationMaxAttempts,
		})
	if lerr != nil {
		return fmt.Errorf("adapter: 查询验证码挑战失败: %w", lerr)
	}

	for i := range candidates {
		want := identity.CodeDigest(r.secrets, candidates[i].ChallengeID, code)
		if !identity.DigestEqual(candidates[i].CodeHash, want) {
			continue
		}
		res, cerr := q.ConsumeVerificationChallenge(ctx,
			dbgen.ConsumeVerificationChallengeParams{ID: candidates[i].ID, ExpiresAt: at})
		if cerr != nil {
			return fmt.Errorf("adapter: 消费验证码失败: %w", cerr)
		}
		n, nerr := res.RowsAffected()
		if nerr != nil {
			return fmt.Errorf("adapter: 读取验证码消费结果失败: %w", nerr)
		}
		if n != 1 {
			// 0 行 = 被并发消费或刚好过期（SQL 带 `status = 'active'` 条件）。
			// **不**重试下一条候选：重试会让「同码命中两条挑战」变成可能。
			return identity.ErrVerificationCodeInvalid
		}
		return nil
	}

	// 未命中：对最近一条累加失败次数（达上限即失效）。
	// 没有候选时不累加——那意味着目标从未发过码或已全部失效。
	if len(candidates) > 0 {
		if berr := q.BumpVerificationChallengeAttempts(ctx,
			dbgen.BumpVerificationChallengeAttemptsParams{
				Attempts: verificationMaxAttempts, ID: candidates[0].ID,
			}); berr != nil {
			return fmt.Errorf("adapter: 累加验证码失败次数失败: %w", berr)
		}
	}
	return identity.ErrVerificationCodeInvalid
}

// ─────────────────────────────────────────────────────────────────────────
// 刷新令牌的撤销查询 / 吊销
// ─────────────────────────────────────────────────────────────────────────

// RefreshRevocationAdapter 把 platform/authz 的吊销列表适配成刷新令牌语义。
//
// 类型固定为 client：刷新令牌只发给会员端（admin 端没有刷新链路）。
type RefreshRevocationAdapter struct {
	revoker authz.Revoker
}

// NewRefreshRevocationAdapter 构造适配器；nil 直接拒绝（fail-closed）。
func NewRefreshRevocationAdapter(revoker authz.Revoker) (*RefreshRevocationAdapter, error) {
	if revoker == nil {
		return nil, errors.New("adapter: authz.Revoker 不能为 nil（刷新令牌撤销检查必须 fail-closed）")
	}
	return &RefreshRevocationAdapter{revoker: revoker}, nil
}

var (
	_ identity.RefreshRevocationChecker = (*RefreshRevocationAdapter)(nil)
	_ identity.RefreshRevoker           = (*RefreshRevocationAdapter)(nil)
)

// RevokedRefresh 查询 jti 是否被吊销，或签发时间早于主体水位。
func (a *RefreshRevocationAdapter) RevokedRefresh(ctx context.Context, jti, subject string,
	issuedAt time.Time) (bool, error) {
	if a == nil || a.revoker == nil {
		return false, errors.New("adapter: 刷新令牌撤销检查未初始化")
	}
	return a.revoker.Revoked(ctx, authz.TokenRef{
		JTI:      jti,
		Type:     authz.TypClient,
		Subject:  subject,
		IssuedAt: issuedAt.Unix(),
	})
}

// RevokeRefresh 按 jti 吊销一把刷新令牌（轮换时作废旧令牌）。
func (a *RefreshRevocationAdapter) RevokeRefresh(ctx context.Context, jti, _ string,
	expiresAt time.Time) (bool, error) {
	if a == nil || a.revoker == nil {
		return false, errors.New("adapter: 刷新令牌吊销未初始化")
	}
	// 这里不校验 subject：authz.Revoker.Revoke 只按 jti 定位，subject 已在
	// RevokedRefresh 阶段参与主体水位判定。传进来的 subject 保留在签名上，
	// 便于将来换成 jti 与 subject 联合索引的存储实现。
	return a.revoker.Revoke(ctx, jti, expiresAt)
}

// ─────────────────────────────────────────────────────────────────────────
// 内部工具
// ─────────────────────────────────────────────────────────────────────────

// identityIsDuplicateKey 判断错误是否为 MySQL 1062（唯一键冲突）。
func identityIsDuplicateKey(err error) bool {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return me.Number == 1062
	}
	return false
}

// identityDuplicateSentinel 把 1062 按**冲突的键名**翻译成对应域哨兵。
//
// 建号可能撞三个唯一键：
//   - `uk_account`        → ErrAccountTaken（登录账号已被注册）
//   - `uk_phone_unique`   → ErrPhoneTaken（000047 新增）
//   - `uk_email_unique`   → ErrEmailTaken（000047 新增）
//
// 依赖驱动原文里的键名是**唯一可行的判别方式**：1062 只给出「哪个键冲突」，
// 不给出结构化字段。键名是本仓自己定义的常量，不含用户数据，因此可以安全地
// 做子串判断——但**绝不能**把原文返回给调用方（原文里还有冲突值）。
//
// 无法识别的键名回落到 ErrAccountTaken：注册路径的主导冲突源是 account
// （它必然被写入），把它作为保守默认值不会误报成「手机号被占用」而误导用户。
func identityDuplicateSentinel(err error) error {
	var me *mysql.MySQLError
	if !errors.As(err, &me) {
		return identity.ErrAccountTaken
	}
	switch {
	case strings.Contains(me.Message, "uk_phone_unique"):
		return identity.ErrPhoneTaken
	case strings.Contains(me.Message, "uk_email_unique"):
		return identity.ErrEmailTaken
	default:
		return identity.ErrAccountTaken
	}
}

// identityNullTime 把可空时间转成 sql.NullTime。
func identityNullTime(v *time.Time) sql.NullTime {
	if v == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: *v, Valid: true}
}
