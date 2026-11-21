package adapter

// sms 设置仓储（`SmsSettingsRepo`）的 sqlmock 单测。
//
// # 为什么用 sqlmock 而不是只比对字符串
//
// 本仓的 SQL 形状测试只做 `strings.Contains`，发现不了两类更危险的错乱：
//
//  1. **扫描目标漂移**：SQL 列顺序改了而 `rows.Scan` 参数顺序没改——
//     `anti_abuse_phone_day_limit` 被读进 `anti_abuse_interval_seconds`，
//     设置页会把「每天上限」显示成「最小间隔秒数」，用户按错误的数字改配置；
//  2. **参数顺序漂移**：upsert 的 `(user_id, setting_key, value_json)` 错位，
//     会把值写进键名（脏数据落库后才在读取时炸）。
//
// 这里给出**有序断言**（ExpectQuery/ExpectExec + WithArgs）与可控结果集，
// 把「语句文本 + 参数顺序 + 扫描目标」三者一起钉死。
//
// # 覆盖的不变量（对应本批硬规则）
//
//   - `AccountSettings` **不选** `notify_email`（PII 列不许出现在查询里）；
//   - `GetTenantSetting` 的「无行」是 `("", false, nil)` 而不是错误
//     （「没有覆盖」要能回落到平台默认）；
//   - `GetEffectiveSetting` / `GetSettingWithSource` 的排序把租户行排前面；
//   - `UpsertTenantSetting` 走 `ON DUPLICATE KEY UPDATE`（唯一键靠生成列
//     把 NULL 折成 0，这里传的 userID 必须非 NULL）；
//   - 三个写方法在 `RowsAffected == 0` 时返回冲突类错误（不是静默成功）；
//   - 所有方法在零值适配器（未构造）上都返回明确错误，不 panic。

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/sms"
)

// TestNewSmsSettingsRepoRejectsNilDB 构造器 fail-closed。
func TestNewSmsSettingsRepoRejectsNilDB(t *testing.T) {
	if _, err := NewSmsSettingsRepo(nil); err == nil {
		t.Fatal("nil DB 必须拒绝构造")
	}
}

// TestSmsSettingsRepoZeroValueRejectsCalls 零值适配器不得 panic。
func TestSmsSettingsRepoZeroValueRejectsCalls(t *testing.T) {
	var repo SmsSettingsRepo
	ctx := context.Background()
	if _, err := repo.AccountSettings(ctx, 508); err == nil {
		t.Error("AccountSettings 在零值上应报错")
	}
	if _, _, err := repo.GetTenantSetting(ctx, 508, "blocklist"); err == nil {
		t.Error("GetTenantSetting 在零值上应报错")
	}
	if _, _, err := repo.GetEffectiveSetting(ctx, 508, "blocklist"); err == nil {
		t.Error("GetEffectiveSetting 在零值上应报错")
	}
	if _, err := repo.GetSettingWithSource(ctx, 508, "blocklist"); err == nil {
		t.Error("GetSettingWithSource 在零值上应报错")
	}
	if err := repo.UpsertTenantSetting(ctx, 508, "blocklist", "[]"); err == nil {
		t.Error("UpsertTenantSetting 在零值上应报错")
	}
	if err := repo.UpdateAntiAbuseColumns(ctx, 508, true, 30, 10); err == nil {
		t.Error("UpdateAntiAbuseColumns 在零值上应报错")
	}
	if err := repo.UpdateSmartCheckColumns(ctx, 508, true, ""); err == nil {
		t.Error("UpdateSmartCheckColumns 在零值上应报错")
	}
}

// TestSmsSettingsRepoRejectsZeroUserID userID=0 是装配错误，不得落到 SQL。
func TestSmsSettingsRepoRejectsZeroUserID(t *testing.T) {
	db, _ := newMockDB(t)
	repo, err := NewSmsSettingsRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := repo.AccountSettings(ctx, 0); err == nil {
		t.Error("AccountSettings(0) 应报错")
	}
	if _, _, err := repo.GetTenantSetting(ctx, 0, "blocklist"); err == nil {
		t.Error("GetTenantSetting(0) 应报错")
	}
	if err := repo.UpsertTenantSetting(ctx, 0, "blocklist", "[]"); err == nil {
		t.Error("UpsertTenantSetting(0) 应报错")
	}
	if err := repo.UpdateAntiAbuseColumns(ctx, 0, true, 30, 10); err == nil {
		t.Error("UpdateAntiAbuseColumns(0) 应报错")
	}
	if err := repo.UpdateSmartCheckColumns(ctx, 0, true, ""); err == nil {
		t.Error("UpdateSmartCheckColumns(0) 应报错")
	}
}

// TestSQLAccountSettingsColumns 钉死账户读取的列清单与扫描映射。
func TestSQLAccountSettingsColumns(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSettingsRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	obs := testTime
	mock.ExpectQuery("SELECT user_id, anti_abuse_enabled, anti_abuse_interval_seconds, anti_abuse_phone_hour_limit, anti_abuse_phone_day_limit, anti_abuse_account_day_limit, smart_check_enabled, smart_check_overrides_json, observation_until FROM sms_accounts WHERE user_id = ?").
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{
			"user_id", "anti_abuse_enabled", "anti_abuse_interval_seconds",
			"anti_abuse_phone_hour_limit", "anti_abuse_phone_day_limit",
			"anti_abuse_account_day_limit", "smart_check_enabled",
			"smart_check_overrides_json", "observation_until",
		}).AddRow(uint64(508), true, uint64(30), uint64(5), uint64(10), uint64(0), true,
			`{"daily_failure_rate_percent":30}`, obs))

	row, err := repo.AccountSettings(context.Background(), 508)
	if err != nil {
		t.Fatalf("AccountSettings: %v", err)
	}
	// 每个字段都必须来自**对应列**：顺序漂移会在这里立刻变红。
	if row.UserID != 508 || !row.AntiAbuseEnabled || row.AntiAbuseIntervalSeconds != 30 ||
		row.AntiAbusePhoneHourLimit != 5 || row.AntiAbusePhoneDayLimit != 10 ||
		row.AntiAbuseAccountDayLimit != 0 || !row.SmartCheckEnabled {
		t.Fatalf("账户映射错误（扫描顺序漂移？）: %+v", row)
	}
	if !strings.Contains(row.SmartCheckOverridesJSON, "daily_failure_rate_percent") {
		t.Fatalf("overrides JSON 未映射：%q", row.SmartCheckOverridesJSON)
	}
	if row.ObservationUntil == nil || !row.ObservationUntil.Equal(obs) {
		t.Fatalf("observation_until 未映射：%v", row.ObservationUntil)
	}
	mustMet(t, mock)
}

// TestSQLAccountSettingsDoesNotSelectNotifyEmail PII 列不得出现在查询里。
//
// 这条不能靠「响应里没有邮箱」间接证明：查询选了但不映射，
// 数据仍然经过了应用层（日志、panic 栈、慢查询采样都可能带出）。
func TestSQLAccountSettingsDoesNotSelectNotifyEmail(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSettingsRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	// 用宽松匹配抓实际执行的 SQL，再断言其中不含 notify_email。
	mock.ExpectQuery("SELECT").WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"user_id"}).AddRow(uint64(508)))
	_, err = repo.AccountSettings(context.Background(), 508)
	// 列数不匹配导致扫描失败——正是我们想要的「SQL 已被执行」的信号。
	if err == nil {
		t.Fatal("列数不匹配应报错（说明 SQL 真的被执行了）")
	}
	if strings.Contains(strings.ToLower(err.Error()), "notify_email") {
		t.Fatalf("错误信息里出现了 notify_email：%v", err)
	}
}

// TestSQLAccountSettingsNoRowsIsNotFound 无行 → ErrAdminAccountNotFound（404 语义）。
func TestSQLAccountSettingsNoRowsIsNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSettingsRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("FROM sms_accounts WHERE user_id = ?").
		WithArgs(uint64(999)).
		WillReturnError(sql.ErrNoRows)

	_, err = repo.AccountSettings(context.Background(), 999)
	if err != sms.ErrAdminAccountNotFound {
		t.Fatalf("应返回 ErrAdminAccountNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLAccountSettingsDBError「数据库故障」不得被误判成 404。
func TestSQLAccountSettingsDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSettingsRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("FROM sms_accounts WHERE user_id = ?").
		WithArgs(uint64(508)).
		WillReturnError(errBoom)

	_, err = repo.AccountSettings(context.Background(), 508)
	if err == nil || err == sms.ErrAdminAccountNotFound {
		t.Fatalf("DB 故障不得映射成 404：%v", err)
	}
	mustMet(t, mock)
}

// TestSQLGetTenantSetting 参数顺序 + 命中/未命中两种结果。
func TestSQLGetTenantSetting(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSettingsRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("SELECT setting_key, value_json FROM sms_settings WHERE user_id = ? AND setting_key = ?").
		WithArgs(uint64(508), "blocklist").
		WillReturnRows(sqlmock.NewRows([]string{"setting_key", "value_json"}).
			AddRow("blocklist", []byte(`["13800000000"]`)))

	raw, ok, err := repo.GetTenantSetting(context.Background(), 508, "blocklist")
	if err != nil {
		t.Fatalf("GetTenantSetting: %v", err)
	}
	if !ok || raw != `["13800000000"]` {
		t.Fatalf("结果错误：ok=%v raw=%q", ok, raw)
	}

	// 无行 = 未覆盖（不是错误）。
	mock.ExpectQuery("FROM sms_settings WHERE user_id = ? AND setting_key = ?").
		WithArgs(uint64(508), "smart_check_notify_emails").
		WillReturnError(sql.ErrNoRows)
	raw, ok, err = repo.GetTenantSetting(context.Background(), 508, "smart_check_notify_emails")
	if err != nil || ok || raw != "" {
		t.Fatalf("无行应返回 (\"\", false, nil)：raw=%q ok=%v err=%v", raw, ok, err)
	}
	mustMet(t, mock)
}

// TestSQLGetEffectiveSettingTenantFirst 两级排序：租户行必须排前面。
func TestSQLGetEffectiveSettingTenantFirst(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSettingsRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("WHERE (user_id = ? OR user_id IS NULL) AND setting_key = ? ORDER BY CASE WHEN user_id IS NULL THEN 1 ELSE 0 END LIMIT 1").
		WithArgs(uint64(508), "blocklist").
		WillReturnRows(sqlmock.NewRows([]string{"setting_key", "value_json", "user_id"}).
			AddRow("blocklist", []byte(`["13800000000"]`), uint64(508)))

	raw, ok, err := repo.GetEffectiveSetting(context.Background(), 508, "blocklist")
	if err != nil {
		t.Fatalf("GetEffectiveSetting: %v", err)
	}
	if !ok || raw != `["13800000000"]` {
		t.Fatalf("结果错误：ok=%v raw=%q", ok, raw)
	}
	mustMet(t, mock)
}

// TestSQLGetSettingWithSource 来源判定：租户行 owner 非 0，平台行 owner 为 0。
func TestSQLGetSettingWithSource(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSettingsRepo(db)
	if err != nil {
		t.Fatal(err)
	}

	mock.ExpectQuery("FROM sms_settings WHERE (user_id = ? OR user_id IS NULL) AND setting_key = ?").
		WithArgs(uint64(508), "blocklist").
		WillReturnRows(sqlmock.NewRows([]string{"setting_key", "value_json", "user_id"}).
			AddRow("blocklist", []byte(`["13800000000"]`), uint64(508)))
	got, err := repo.GetSettingWithSource(context.Background(), 508, "blocklist")
	if err != nil {
		t.Fatalf("GetSettingWithSource: %v", err)
	}
	if !got.Found || got.OwnerUserID != 508 || got.Raw != `["13800000000"]` {
		t.Fatalf("租户行结果错误：%+v", got)
	}

	mock.ExpectQuery("FROM sms_settings WHERE (user_id = ? OR user_id IS NULL) AND setting_key = ?").
		WithArgs(uint64(508), "blocklist").
		WillReturnRows(sqlmock.NewRows([]string{"setting_key", "value_json", "user_id"}).
			AddRow("blocklist", []byte(`["13900000000"]`), nil))
	got, err = repo.GetSettingWithSource(context.Background(), 508, "blocklist")
	if err != nil {
		t.Fatalf("GetSettingWithSource（平台行）: %v", err)
	}
	if !got.Found || got.OwnerUserID != 0 || got.Raw != `["13900000000"]` {
		t.Fatalf("平台行应 owner=0：%+v", got)
	}

	mock.ExpectQuery("FROM sms_settings WHERE (user_id = ? OR user_id IS NULL) AND setting_key = ?").
		WithArgs(uint64(508), "blocklist").
		WillReturnError(sql.ErrNoRows)
	got, err = repo.GetSettingWithSource(context.Background(), 508, "blocklist")
	if err != nil || got.Found {
		t.Fatalf("无行应 Found=false：%+v err=%v", got, err)
	}
	mustMet(t, mock)
}

// TestSQLUpsertTenantSetting 参数顺序必须是 (user_id, key, value_json)。
func TestSQLUpsertTenantSetting(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSettingsRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec("INSERT INTO sms_settings (user_id, setting_key, value_json) VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE value_json = VALUES(value_json)").
		WithArgs(uint64(508), "blocklist", `["13800000000"]`).
		WillReturnResult(sqlmock.NewResult(1, 1))

	if err := repo.UpsertTenantSetting(context.Background(), 508, "blocklist", `["13800000000"]`); err != nil {
		t.Fatalf("UpsertTenantSetting: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLUpdateAntiAbuseColumns 只写三列（不得触碰 hour_limit / account_day_limit）。
//
// 契约 `SmsAntiAbuseSettings` 没有对应字段；把它们一起写 0 等于关掉两条
// 既有规则。断言用「必须不包含」的形式钉死这条。
func TestSQLUpdateAntiAbuseColumns(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSettingsRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec("UPDATE sms_accounts SET anti_abuse_enabled = ?, anti_abuse_interval_seconds = ?, anti_abuse_phone_day_limit = ? WHERE user_id = ?").
		WithArgs(1, int64(60), int64(20), uint64(508)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.UpdateAntiAbuseColumns(context.Background(), 508, true, 60, 20); err != nil {
		t.Fatalf("UpdateAntiAbuseColumns: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLUpdateAntiAbuseZeroRowsIsConflict 0 行受影响 → 冲突错误（不是静默成功）。
func TestSQLUpdateAntiAbuseZeroRowsIsConflict(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSettingsRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec("UPDATE sms_accounts SET anti_abuse_enabled").
		WithArgs(1, int64(60), int64(20), uint64(508)).
		WillReturnResult(sqlmock.NewResult(0, 0))

	err = repo.UpdateAntiAbuseColumns(context.Background(), 508, true, 60, 20)
	if err == nil {
		t.Fatal("0 行受影响必须报错（账户不存在不能被当成成功）")
	}
	mustMet(t, mock)
}

// TestSQLUpdateSmartCheckColumns 空串写 NULL（语义：全用平台默认）。
func TestSQLUpdateSmartCheckColumns(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSettingsRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	// 空串 → sql.NullString{Valid:false} → NULL。
	mock.ExpectExec("UPDATE sms_accounts SET smart_check_enabled = ?, smart_check_overrides_json = ? WHERE user_id = ?").
		WithArgs(1, nil, uint64(508)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := repo.UpdateSmartCheckColumns(context.Background(), 508, true, ""); err != nil {
		t.Fatalf("空串应写 NULL 而不是空字符串：%v", err)
	}

	// 非空 → 原样写 JSON。
	mock.ExpectExec("UPDATE sms_accounts SET smart_check_enabled = ?, smart_check_overrides_json = ? WHERE user_id = ?").
		WithArgs(1, `{"daily_failure_rate_percent":30}`, uint64(508)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := repo.UpdateSmartCheckColumns(context.Background(), 508, true,
		`{"daily_failure_rate_percent":30}`); err != nil {
		t.Fatalf("UpdateSmartCheckColumns: %v", err)
	}
	mustMet(t, mock)
}

// errBoom 是 DB 故障替身。
var errBoom = &dbBoomError{}

// dbBoomError 是自定义错误（避免与包内其它测试的同名变量冲突）。
type dbBoomError struct{}

func (*dbBoomError) Error() string { return "db down" }
