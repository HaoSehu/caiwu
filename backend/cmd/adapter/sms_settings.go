package adapter

// sms 域**租户设置**（防刷 / 智能检查）的持久化适配器。
//
// # 对应关系
//
//	SmsSettingsRepo → sms.SettingsRepository
//	                （AccountSettings / GetTenantSetting / GetEffectiveSetting /
//	                 UpsertTenantSetting / UpdateAntiAbuseColumns /
//	                 UpdateSmartCheckColumns）
//
// # SQL 来源
//
// 语句登记在 `db/queries/sms/settings.sql`（供协调者统一跑 sqlc generate）。
// 本文件与同批其它适配器一致：用**逐字等价**的手写参数化 SQL，
// 这样在 `db/gen` 重新生成之前代码也能编译与测试；生成物落地后可
// 逐条替换为 `dbgen.Queries` 调用而不改变行为。
//
// # 为什么需要它（`SmsWriteRepo` 已经实现了同一个接口）
//
// `SmsWriteRepo` 是「账户 + 定价 + 签名 + 模板 + 通道 + 发放」的合集，
// 为了让设置端点能在**不构造写仓储**的场景下装配（例如只读降级部署、
// 或后续把设置拆成独立 handler），本文件提供一个只依赖 `sms_settings`
// 与 `sms_accounts` 的窄实现。
//
// 两份实现共享同一份 SQL 语义是刻意接受的重复：它们各自可独立替换
// （生成物 / 手写），而共享类型会让「只想读设置」被迫引入凭据加密等
// 写路径依赖。
//
// # 两级设置
//
// `sms_settings.user_id IS NULL` = 平台默认；非 NULL = 该租户覆盖。
// `GetEffectiveSetting` 用 `ORDER BY CASE WHEN user_id IS NULL THEN 1 ELSE 0 END`
// 把租户行排前面——同 `(setting_key)` 至多两行，取首行即可，
// 避免 UNION 与派生表（sqlc 的 MySQL 引擎解析不了外层别名）。
//
// # 事件列表不在这里
//
// `sms_guard_events` / `sms_anomaly_events` 的只读查询在
// `cmd/adapter/sms_client_event.go`（`SmsClientEventRepo`），
// 它们与设置无关，混进来会让「设置写」与「事件读」被迫共享事务边界。

import (
	"context"
	"database/sql"
	"errors"

	"caiwu/reconstruction/internal/sms"
)

// errSmsSettingsRepoNotReady 是零值适配器被调用时的错误。
var errSmsSettingsRepoNotReady = errors.New(
	"adapter: sms 设置仓储未初始化（请用 NewSmsSettingsRepo 构造）")

// SmsSettingsRepo 实现 `sms.SettingsRepository`。
type SmsSettingsRepo struct {
	db *sql.DB
}

// NewSmsSettingsRepo 构造仓储；nil DB 直接拒绝（fail-closed）。
func NewSmsSettingsRepo(db *sql.DB) (*SmsSettingsRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（SmsSettingsRepo）")
	}
	return &SmsSettingsRepo{db: db}, nil
}

// 编译期断言。
var _ sms.SettingsRepository = (*SmsSettingsRepo)(nil)

// ready 报告适配器是否已构造。
func (r *SmsSettingsRepo) ready() error {
	if r == nil || r.db == nil {
		return errSmsSettingsRepoNotReady
	}
	return nil
}

// AccountSettings 读设置所需的账户列。
//
// 无行时返回 `sms.ErrAdminAccountNotFound`：会员端设置端点对「未开通」
// 与「越权」同形（404），把两种情形在仓储层就折叠成同一个哨兵，
// handler 不会因为它们走了不同的 SQL 分支而给出不同状态码。
//
// `notify_email` **不选**：PII，且数组落点在 sms_settings。
func (r *SmsSettingsRepo) AccountSettings(
	ctx context.Context, userID uint64,
) (*sms.AccountSettingsRow, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errors.New("adapter: 设置查询的 userID 不能为 0")
	}
	const query = `SELECT user_id, anti_abuse_enabled, anti_abuse_interval_seconds,
       anti_abuse_phone_hour_limit, anti_abuse_phone_day_limit,
       anti_abuse_account_day_limit, smart_check_enabled,
       smart_check_overrides_json, observation_until
FROM sms_accounts
WHERE user_id = ?`
	row := &sms.AccountSettingsRow{}
	var overrides sql.NullString
	var observationUntil sql.NullTime
	if err := r.db.QueryRowContext(ctx, query, userID).Scan(
		&row.UserID, &row.AntiAbuseEnabled, &row.AntiAbuseIntervalSeconds,
		&row.AntiAbusePhoneHourLimit, &row.AntiAbusePhoneDayLimit,
		&row.AntiAbuseAccountDayLimit, &row.SmartCheckEnabled,
		&overrides, &observationUntil,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sms.ErrAdminAccountNotFound
		}
		return nil, translateWriteErr(err, nil, "查询账户设置")
	}
	if overrides.Valid {
		row.SmartCheckOverridesJSON = overrides.String
	}
	row.ObservationUntil = smsNullTimeToPtr(observationUntil)
	return row, nil
}

// GetTenantSetting 读租户覆盖设置；无行返回 ("", false, nil)。
//
// 「无行」**不是错误**：它表达「该租户没有覆盖」，调用方要据此回落到
// 平台默认。返回 404 会让「用平台默认」变成一种失败。
func (r *SmsSettingsRepo) GetTenantSetting(
	ctx context.Context, userID uint64, key string,
) (string, bool, error) {
	if err := r.ready(); err != nil {
		return "", false, err
	}
	if userID == 0 {
		return "", false, errors.New("adapter: 设置查询的 userID 不能为 0")
	}
	const query = `SELECT setting_key, value_json
FROM sms_settings
WHERE user_id = ? AND setting_key = ?`
	var gotKey string
	var raw []byte
	if err := r.db.QueryRowContext(ctx, query, userID, key).Scan(&gotKey, &raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false, translateWriteErr(err, nil, "查询租户设置")
	}
	return string(raw), true, nil
}

// GetEffectiveSetting 读租户覆盖 → 平台默认的生效值。
//
// `ORDER BY CASE WHEN user_id IS NULL THEN 1 ELSE 0 END` 让租户行排在前；
// 两行都不存在时返回 ("", false, nil)（= 没有任何配置，调用方用内置默认）。
func (r *SmsSettingsRepo) GetEffectiveSetting(
	ctx context.Context, userID uint64, key string,
) (string, bool, error) {
	if err := r.ready(); err != nil {
		return "", false, err
	}
	if userID == 0 {
		return "", false, errors.New("adapter: 设置查询的 userID 不能为 0")
	}
	const query = `SELECT setting_key, value_json, user_id
FROM sms_settings
WHERE (user_id = ? OR user_id IS NULL) AND setting_key = ?
ORDER BY CASE WHEN user_id IS NULL THEN 1 ELSE 0 END
LIMIT 1`
	var gotKey string
	var raw []byte
	var owner sql.NullInt64
	if err := r.db.QueryRowContext(ctx, query, userID, key).Scan(&gotKey, &raw, &owner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false, translateWriteErr(err, nil, "查询生效设置")
	}
	return string(raw), true, nil
}

// SettingWithSource 是「生效值 + 来源」的一次查询结果。
type SettingWithSource struct {
	// Raw 是 `sms_settings.value_json` 的原文。
	Raw string
	// OwnerUserID 是行所属的租户；0 表示平台行（user_id IS NULL）。
	OwnerUserID uint64
	// Found 报告是否查到行。
	Found bool
}

// GetSettingWithSource 一次查询拿到生效值与来源。
//
// SQL 与 `GetEffectiveSetting` **逐字相同**（`sms_write.sql` 的
// `GetSmsEffectiveSetting`），区别只在扫描时保留 `user_id` 列：
// 该列为 NULL → 平台行（`OwnerUserID = 0`），非 NULL → 该租户的覆盖行。
//
// 本批服务层尚未切换（改接口要动 `internal/sms` 的 `SettingsRepository`，
// 由协调者统一处理）：当前 `readSettingList` 走「先查租户行、再查生效值」
// 的两次往返。方法先落地，让切换时的 diff 只包含调用点。
func (r *SmsSettingsRepo) GetSettingWithSource(
	ctx context.Context, userID uint64, key string,
) (SettingWithSource, error) {
	if err := r.ready(); err != nil {
		return SettingWithSource{}, err
	}
	if userID == 0 {
		return SettingWithSource{}, errors.New("adapter: 设置查询的 userID 不能为 0")
	}
	const query = `SELECT setting_key, value_json, user_id
FROM sms_settings
WHERE (user_id = ? OR user_id IS NULL) AND setting_key = ?
ORDER BY CASE WHEN user_id IS NULL THEN 1 ELSE 0 END
LIMIT 1`
	var gotKey string
	var raw []byte
	var owner sql.NullInt64
	if err := r.db.QueryRowContext(ctx, query, userID, key).Scan(&gotKey, &raw, &owner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SettingWithSource{}, nil
		}
		return SettingWithSource{}, translateWriteErr(err, nil, "查询设置来源")
	}
	out := SettingWithSource{Raw: string(raw), Found: true}
	if owner.Valid && owner.Int64 > 0 {
		out.OwnerUserID = uint64(owner.Int64)
	}
	return out, nil
}

// UpsertTenantSetting 写租户覆盖设置。
//
// 唯一键 `(default_scope_key, setting_key)` 让重复写变成更新；
// 生成列把 `user_id IS NULL` 折叠成 0，所以**平台行不会在这里被误建**：
// 本方法总是传非 NULL 的 userID。
func (r *SmsSettingsRepo) UpsertTenantSetting(
	ctx context.Context, userID uint64, key, valueJSON string,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	if userID == 0 {
		return errors.New("adapter: 设置写入的 userID 不能为 0")
	}
	const query = `INSERT INTO sms_settings (user_id, setting_key, value_json)
VALUES (?, ?, ?)
ON DUPLICATE KEY UPDATE value_json = VALUES(value_json)`
	if _, err := r.db.ExecContext(ctx, query, userID, key, valueJSON); err != nil {
		return translateWriteErr(err, nil, "写租户设置")
	}
	return nil
}

// UpdateAntiAbuseColumns 更新账户上的三个防刷列。
//
// 只写契约里有对应字段的三列：`anti_abuse_phone_hour_limit` 与
// `anti_abuse_account_day_limit` 在 `SmsAntiAbuseSettings` 里没有字段，
// 静默写成 0 会把两条既有规则关掉。
func (r *SmsSettingsRepo) UpdateAntiAbuseColumns(
	ctx context.Context, userID uint64, enabled bool, intervalSeconds, phoneDayLimit int64,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	if userID == 0 {
		return errors.New("adapter: 设置写入的 userID 不能为 0")
	}
	const query = `UPDATE sms_accounts
SET anti_abuse_enabled = ?,
    anti_abuse_interval_seconds = ?,
    anti_abuse_phone_day_limit = ?
WHERE user_id = ?`
	res, err := r.db.ExecContext(ctx, query, boolToInt(enabled), intervalSeconds, phoneDayLimit, userID)
	if err != nil {
		return translateWriteErr(err, nil, "更新防刷设置")
	}
	return requireAffected(res, "更新防刷设置")
}

// UpdateSmartCheckColumns 更新智能检查开关与阈值覆盖 JSON。
//
// `overridesJSON` 为空串时写 NULL（语义：全用平台默认）。
func (r *SmsSettingsRepo) UpdateSmartCheckColumns(
	ctx context.Context, userID uint64, enabled bool, overridesJSON string,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	if userID == 0 {
		return errors.New("adapter: 设置写入的 userID 不能为 0")
	}
	const query = `UPDATE sms_accounts
SET smart_check_enabled = ?, smart_check_overrides_json = ?
WHERE user_id = ?`
	res, err := r.db.ExecContext(ctx, query,
		boolToInt(enabled), smsNullableString(&overridesJSON), userID)
	if err != nil {
		return translateWriteErr(err, nil, "更新智能检查设置")
	}
	return requireAffected(res, "更新智能检查设置")
}
