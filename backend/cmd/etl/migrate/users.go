// 会员表（老 `users` → 新 `identity_users`）的迁移实现。
//
// 这是**范式表**：其余表照着它写三段（读 → 转 → 写）+ 一条对账即可。
//
// # 字段映射
//
//	users.id              → identity_users.id（保留主键：下游全部按它关联）
//	users.email           → identity_users.email
//	users.phone           → identity_users.phone + phone_masked（派生）
//	users.password        → password_hash + password_algo（按形态推断）
//	users.nickname        → display_name
//	users.total_sales_amount (DECIMAL 元) → total_sales_cents (BIGINT 分)
//	users.id_card         → id_card_encrypted（**原样搬运**：两边都是 Laravel
//	                        Crypt 信封，新库用同一把 APP_KEY 解密）
//	users.*_alert         → 同名 tinyint 列（语义未变）
//	users.account         ← **新库多出来的列**：老库没有 account，
//	                        取值规则见 accountFor()
//
// # account 列怎么填
//
// 新库 `identity_users.account` 是登录账号唯一键（NOT NULL + UNIQUE）。
// 老库没有这一列——用户要么用邮箱要么用手机号登录。迁移时的取值顺序：
//
//	email 非空 → email（最稳定，用户最可能记得）
//	否则 phone 非空 → phone
//	否则 email#<id>（兜底：两者都没有的账号无法用凭据登录，但仍需满足唯一键）
//
// 兜底形态刻意不可登录（含 `#`，不在任何登录校验的合法字符集里）：
// 这类账号本来就没有可用凭据，给它们一个能猜到的 account 反而是风险。
package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// UsersTable 迁移会员表。
type UsersTable struct{}

// Name 返回表名。
func (UsersTable) Name() string { return "identity_users" }

// NewCursor 返回老库 users 的最大 id。
func (UsersTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	var maxID sql.NullInt64
	if err := legacy.QueryRowContext(ctx, "SELECT MAX(id) FROM `users`").Scan(&maxID); err != nil {
		return 0, err
	}
	if !maxID.Valid {
		return 0, nil
	}
	return uint64(maxID.Int64), nil
}

// legacyUserRow 是老库一行的读取形态（可空列用 sql.NullXxx）。
type legacyUserRow struct {
	ID                  uint64
	Email               sql.NullString
	Password            string
	Nickname            string
	Phone               sql.NullString
	Company             string
	QQ                  string
	AlipayRealName      string
	AlipayAccount       sql.NullString
	ReferralCode        sql.NullString
	ReferrerUserID      sql.NullInt64
	MemberLevelID       sql.NullInt64
	CustomerType        string
	PromotionAmbassador sql.NullInt64
	TotalSalesAmount    string
	ReferredAt          sql.NullTime
	Status              int8
	LoginEmailAlert     int8
	LoginNotify         int8
	LoginLocationAlert  int8
	PasswordChangeAlert int8
	PhoneChangeAlert    int8
	EmailChangeAlert    int8
	MarketingAlert      int8
	RealName            string
	IDCard              sql.NullString
	VerificationStatus  int8
	VerificationMessage string
	VerificationCertify sql.NullString
	VerifiedAt          sql.NullTime
	LastLoginIP         sql.NullString
	LastLoginAt         sql.NullTime
	AdminNote           sql.NullString
	CreatedAt           sql.NullTime
	UpdatedAt           sql.NullTime
	DeletedAt           sql.NullTime
}

const legacyUserColumns = `
  id, email, password, nickname, phone, company, qq,
  alipay_real_name, alipay_account, referral_code, referrer_user_id,
  member_level_id, customer_type, promotion_ambassador_id, total_sales_amount,
  referred_at, status, login_email_alert, login_notify, login_location_alert,
  password_change_alert, phone_change_alert, email_change_alert, marketing_alert,
  real_name, id_card, verification_status, verification_message,
  verification_certify_id, verified_at, last_login_ip, last_login_at,
  admin_note, created_at, updated_at, deleted_at`

// MigrateBatch 迁移 (afterID, afterID+limit] 区间的行。
func (UsersTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx,
		"SELECT "+legacyUserColumns+" FROM `users` WHERE id > ? ORDER BY id ASC LIMIT ?",
		afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 users 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (
		maxID uint64 = afterID
		count int
	)
	for rows.Next() {
		var r legacyUserRow
		if serr := rows.Scan(&r.ID, &r.Email, &r.Password, &r.Nickname, &r.Phone, &r.Company,
			&r.QQ, &r.AlipayRealName, &r.AlipayAccount, &r.ReferralCode, &r.ReferrerUserID,
			&r.MemberLevelID, &r.CustomerType, &r.PromotionAmbassador, &r.TotalSalesAmount,
			&r.ReferredAt, &r.Status, &r.LoginEmailAlert, &r.LoginNotify, &r.LoginLocationAlert,
			&r.PasswordChangeAlert, &r.PhoneChangeAlert, &r.EmailChangeAlert, &r.MarketingAlert,
			&r.RealName, &r.IDCard, &r.VerificationStatus, &r.VerificationMessage,
			&r.VerificationCertify, &r.VerifiedAt, &r.LastLoginIP, &r.LastLoginAt,
			&r.AdminNote, &r.CreatedAt, &r.UpdatedAt, &r.DeletedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描老库 users 行失败: %w", serr)
		}
		if werr := upsertUser(ctx, target, &r); werr != nil {
			return maxID, count, fmt.Errorf("写入 identity_users id=%d 失败: %w", r.ID, werr)
		}
		maxID = r.ID
		count++
	}
	if rerr := rows.Err(); rerr != nil {
		return maxID, count, fmt.Errorf("遍历老库 users 失败: %w", rerr)
	}
	return maxID, count, nil
}

// upsertUserSQL 按主键幂等写入。
//
// `ON DUPLICATE KEY UPDATE` 而非 `INSERT IGNORE`：中途失败重跑时，
// 老库可能在两次运行之间被修正过（例如补绑了手机号），重跑应当以老库为准更新，
// 而不是「已经存在就跳过」留下陈旧值。
const upsertUserSQL = `
INSERT INTO identity_users (
  id, account, password_hash, password_algo, email, phone, phone_masked,
  display_name, customer_type, member_level_id, company, qq,
  alipay_real_name, alipay_account, real_name, id_card_encrypted,
  verification_status, verification_message, verification_certify_id, verified_at,
  referral_code, referrer_user_id, referred_at, promotion_ambassador_id,
  total_sales_cents, login_email_alert, login_notify, login_location_alert,
  password_change_alert, phone_change_alert, email_change_alert, marketing_alert,
  status, last_login_ip, last_login_at, admin_note,
  created_at, updated_at, deleted_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE
  account = VALUES(account), password_hash = VALUES(password_hash),
  password_algo = VALUES(password_algo), email = VALUES(email), phone = VALUES(phone),
  phone_masked = VALUES(phone_masked), display_name = VALUES(display_name),
  customer_type = VALUES(customer_type), member_level_id = VALUES(member_level_id),
  company = VALUES(company), qq = VALUES(qq),
  alipay_real_name = VALUES(alipay_real_name), alipay_account = VALUES(alipay_account),
  real_name = VALUES(real_name), id_card_encrypted = VALUES(id_card_encrypted),
  verification_status = VALUES(verification_status),
  verification_message = VALUES(verification_message),
  verification_certify_id = VALUES(verification_certify_id), verified_at = VALUES(verified_at),
  referral_code = VALUES(referral_code), referrer_user_id = VALUES(referrer_user_id),
  referred_at = VALUES(referred_at), promotion_ambassador_id = VALUES(promotion_ambassador_id),
  total_sales_cents = VALUES(total_sales_cents),
  login_email_alert = VALUES(login_email_alert), login_notify = VALUES(login_notify),
  login_location_alert = VALUES(login_location_alert),
  password_change_alert = VALUES(password_change_alert),
  phone_change_alert = VALUES(phone_change_alert),
  email_change_alert = VALUES(email_change_alert), marketing_alert = VALUES(marketing_alert),
  status = VALUES(status), last_login_ip = VALUES(last_login_ip),
  last_login_at = VALUES(last_login_at), admin_note = VALUES(admin_note),
  updated_at = VALUES(updated_at), deleted_at = VALUES(deleted_at)`

// upsertUser 转换并写入一行。
func upsertUser(ctx context.Context, target *sql.DB, r *legacyUserRow) error {
	algo, err := LegacyPasswordAlgo(r.Password)
	if err != nil {
		return err
	}
	cents, err := ParseDecimalCents(r.TotalSalesAmount)
	if err != nil {
		return err
	}

	phone := nullStr(r.Phone)
	email := nullStr(r.Email)
	createdAt := LegacyTime(mustTime(r.CreatedAt, time.Now()))
	updatedAt := LegacyTime(mustTime(r.UpdatedAt, createdAt))

	_, err = target.ExecContext(ctx, upsertUserSQL,
		r.ID,
		accountFor(email, phone, r.ID),
		r.Password, algo,
		nullStr(r.Email), phone, maskPhone(phone),
		r.Nickname, r.CustomerType, nullInt(r.MemberLevelID), r.Company, r.QQ,
		r.AlipayRealName, nullStr(r.AlipayAccount), r.RealName, nullStr(r.IDCard),
		r.VerificationStatus, r.VerificationMessage, nullStr(r.VerificationCertify),
		nullTime(r.VerifiedAt),
		nullStr(r.ReferralCode), nullInt(r.ReferrerUserID), nullTime(r.ReferredAt),
		nullInt(r.PromotionAmbassador),
		cents,
		r.LoginEmailAlert, r.LoginNotify, r.LoginLocationAlert, r.PasswordChangeAlert,
		r.PhoneChangeAlert, r.EmailChangeAlert, r.MarketingAlert,
		r.Status, nullStr(r.LastLoginIP), nullTime(r.LastLoginAt), nullStr(r.AdminNote),
		createdAt, updatedAt, nullTime(r.DeletedAt),
	)
	return err
}

// Reconcile 对账：行数 + 累计消费合计。
//
// 两条都比对，因为**行数一致但金额错**是最容易漏的一类：某一行的小数解析
// 错了，行数照样对得上，只有合计能发现。
func (UsersTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	var legacyCount, targetCount int64
	if err := legacy.QueryRowContext(ctx, "SELECT COUNT(*) FROM `users`").Scan(&legacyCount); err != nil {
		return fmt.Errorf("统计老库 users 失败: %w", err)
	}
	if err := target.QueryRowContext(ctx, "SELECT COUNT(*) FROM identity_users").Scan(&targetCount); err != nil {
		return fmt.Errorf("统计新库 identity_users 失败: %w", err)
	}
	if legacyCount != targetCount {
		return fmt.Errorf("行数不一致：老库 %d，新库 %d", legacyCount, targetCount)
	}

	// 金额合计：老库是 DECIMAL，新库是 BIGINT 分。用 ParseDecimalCents 逐个
	// 转换不现实（要读全表），改为在 SQL 层把 DECIMAL 转分再求和——
	// `ROUND(x * 100)` 在 MySQL 的 DECIMAL 运算下是精确的（DECIMAL 不是浮点），
	// 这与 Go 侧的定点解析结果一致。
	var legacyCents float64
	if err := legacy.QueryRowContext(ctx,
		"SELECT COALESCE(SUM(ROUND(total_sales_amount * 100)), 0) FROM `users`").Scan(&legacyCents); err != nil {
		return fmt.Errorf("统计老库累计消费失败: %w", err)
	}
	var targetCents int64
	if err := target.QueryRowContext(ctx,
		"SELECT COALESCE(SUM(total_sales_cents), 0) FROM identity_users").Scan(&targetCents); err != nil {
		return fmt.Errorf("统计新库累计消费失败: %w", err)
	}
	if int64(legacyCents) != targetCents {
		return fmt.Errorf("累计消费合计不一致：老库 %d 分，新库 %d 分（差 %d）",
			int64(legacyCents), targetCents, targetCents-int64(legacyCents))
	}
	return nil
}

// accountFor 按「email → phone → 兜底」给出登录账号。
func accountFor(email, phone *string, id uint64) string {
	if email != nil && *email != "" {
		return *email
	}
	if phone != nil && *phone != "" {
		return *phone
	}
	return fmt.Sprintf("legacy#%d", id)
}

// maskPhone 生成脱敏手机号（与 identity.MaskPhoneNumber 同口径：前 3 后 4）。
func maskPhone(phone *string) *string {
	if phone == nil {
		return nil
	}
	p := *phone
	if len(p) < 7 {
		// 过短的号码不做「前 3 后 4」——那会把整串都露出来。
		return &p
	}
	m := p[:3] + "****" + p[len(p)-4:]
	return &m
}

// ── 小工具 ────────────────────────────────────────────────────────────

func nullStr(ns sql.NullString) *string {
	if !ns.Valid || strings.TrimSpace(ns.String) == "" {
		return nil
	}
	s := ns.String
	return &s
}

func nullInt(ni sql.NullInt64) *int64 {
	if !ni.Valid {
		return nil
	}
	v := ni.Int64
	return &v
}

// nullTime 把可空时间转 UTC。
func nullTime(nt sql.NullTime) *time.Time {
	if !nt.Valid || nt.Time.IsZero() {
		return nil
	}
	u := LegacyTime(nt.Time)
	return &u
}

// mustTime 取可空时间，无效时用 fallback。
func mustTime(nt sql.NullTime, fallback time.Time) time.Time {
	if !nt.Valid || nt.Time.IsZero() {
		return fallback
	}
	return nt.Time
}
