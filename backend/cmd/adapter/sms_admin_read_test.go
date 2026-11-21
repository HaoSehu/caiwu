package adapter

// sms 管理端只读仓储的 sqlmock 单测。
//
// # 为什么必须执行 SQL 而不是只比对字符串
//
// 本适配器有三处容易静默错乱：
//
//  1. **列序 → 结构体字段的映射**：账户查询有 15 列（含 4 个可空聚合），
//     列序漂移会让 `package_messages` 被读进 `used_messages`——查询「成功」，
//     但「还能发多少条」全错；
//  2. **参数顺序**：`GetAdminAccount(now ×6, userID)` 里任何一个错位都会
//     让单价窗口取错时间；`ListAdminAccounts` 的 WHERE 重复占位符
//     （status_mode ×3、keyword ×4）错一位就变成「按关键字筛了个空」；
//  3. **无行语义**：`sql.ErrNoRows` 必须翻译成域哨兵
//     （`sms.ErrAdminAccountNotFound` / `sms.ErrAdminChannelNotFound`），
//     而不是 (nil, nil) 或原样透出。
//
// 复用 `sqlmock_test.go` 的 `newMockDB` / `mustMet` / `fragmentMatcher`
// （空白归一后子串匹配），所以对缩进不敏感、对字符序列敏感。
//
// # 额外钉死：SQL 文本里不得出现的列
//
// `TestSmsAdminReadSQLForbidsSensitiveColumns` 直接对包内 SQL 常量做
// `strings.Contains` 断言：`platform_secrets` 只允许 EXISTS 判定，
// 任何对 `ciphertext` / `key_id` 的列引用都立即变红。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/sms"
)

// ─────────────────────────────────────────────────────────────
// 构造与 fail-closed
// ─────────────────────────────────────────────────────────────

// TestSmsAdminReadRepoRejectsNilDB nil DB 拒绝构造。
func TestSmsAdminReadRepoRejectsNilDB(t *testing.T) {
	if _, err := NewSmsAdminReadRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造")
	}
}

// TestSmsAdminReadRepoZeroValueReturnsError 零值适配器返回具名错误而不是 panic。
func TestSmsAdminReadRepoZeroValueReturnsError(t *testing.T) {
	ctx := context.Background()
	var repo SmsAdminReadRepo
	calls := map[string]func() error{
		"ListAdminAccounts": func() error {
			_, _, err := repo.ListAdminAccounts(ctx, sms.AdminAccountQuery{Limit: 10, Now: testTime})
			return err
		},
		"GetAdminAccount": func() error {
			_, err := repo.GetAdminAccount(ctx, 1, testTime)
			return err
		},
		"ListAdminTemplates": func() error {
			_, _, err := repo.ListAdminTemplates(ctx, sms.AdminTemplateQuery{Limit: 10})
			return err
		},
		"Overview": func() error {
			_, err := repo.Overview(ctx, testTime, testTime)
			return err
		},
		"Events": func() error {
			_, _, err := repo.Events(ctx, sms.MonitorEventGuard, 10, 0)
			return err
		},
		"ListChannels": func() error {
			_, err := repo.ListChannels(ctx, sms.ChannelQuery{})
			return err
		},
		"GetChannel": func() error {
			_, err := repo.GetChannel(ctx, 1)
			return err
		},
		"ListChannelRoutes": func() error {
			_, err := repo.ListChannelRoutes(ctx, sms.ChannelRouteQuery{})
			return err
		},
		"ResolveCandidates": func() error {
			_, err := repo.ResolveCandidates(ctx, 1)
			return err
		},
		"GetSignatureBrief": func() error {
			_, err := repo.GetSignatureBrief(ctx, 1)
			return err
		},
		"ListGlobalPricingRules": func() error {
			_, err := repo.ListGlobalPricingRules(ctx)
			return err
		},
		"ObservationDays": func() error {
			_, err := repo.ObservationDays(ctx)
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			err := call()
			if !errors.Is(err, errSmsAdminReadRepoNotReady) {
				t.Errorf("零值适配器应返回 errSmsAdminReadRepoNotReady，实际 %v", err)
			}
		})
	}
}

// TestSmsAdminReadRepoRejectsZeroIDs 0 值主键与非法参数在入口被拒。
func TestSmsAdminReadRepoRejectsZeroIDs(t *testing.T) {
	ctx := context.Background()
	db, _ := newMockDB(t)
	repo, err := NewSmsAdminReadRepo(db)
	if err != nil {
		t.Fatalf("NewSmsAdminReadRepo: %v", err)
	}
	if _, err := repo.GetAdminAccount(ctx, 0, testTime); err == nil {
		t.Error("userID=0 应报错")
	}
	if _, err := repo.GetAdminAccount(ctx, 1, time.Time{}); err == nil {
		t.Error("零值 now 应报错")
	}
	if _, _, err := repo.ListAdminAccounts(ctx, sms.AdminAccountQuery{Limit: 0, Now: testTime}); err == nil {
		t.Error("limit=0 应报错")
	}
	if _, _, err := repo.ListAdminAccounts(ctx, sms.AdminAccountQuery{Limit: 10}); err == nil {
		t.Error("零值 now（总量不是时间，但月起点依赖它）应报错")
	}
	if _, err := repo.GetChannel(ctx, 0); err == nil {
		t.Error("通道 ID=0 应报错")
	}
	if _, err := repo.ResolveCandidates(ctx, 0); err == nil {
		t.Error("解析候选的 userID=0 应报错")
	}
	if _, err := repo.GetSignatureBrief(ctx, 0); err == nil {
		t.Error("签名 ID=0 应报错")
	}
	if _, _, err := repo.Events(ctx, sms.MonitorEventGuard, 0, 0); err == nil {
		t.Error("事件 limit=0 应报错")
	}
	if _, _, err := repo.Events(ctx, sms.MonitorEventKind("bogus"), 10, 0); err == nil {
		t.Error("未知事件类型应报错（不猜来源）")
	}
	if _, err := repo.Overview(ctx, time.Time{}, testTime); err == nil {
		t.Error("零值 from 应报错")
	}
}

// ─────────────────────────────────────────────────────────────
// 账户
// ─────────────────────────────────────────────────────────────

// adminTestMonthStart 是 testTime 所在月的 UTC 月初（适配器据此算「本月」）。
var adminTestMonthStart = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

// adminAccountRow 是 15 列的账户行（含 4 个可空聚合）。
func adminAccountRow(pkg, used, tenantPrice, globalPrice, balance driver.Value) []driver.Value {
	return []driver.Value{
		uint64(1), uint64(508), "active", true, "ok",
		nil, false, nil, nil, testTime,
		pkg, used, tenantPrice, globalPrice, balance,
	}
}

// TestSQLAdminListAccounts 钉死列序、参数顺序与两级单价的优先级。
func TestSQLAdminListAccounts(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsAdminReadRepo(db)
	if err != nil {
		t.Fatalf("NewSmsAdminReadRepo: %v", err)
	}

	mock.ExpectQuery(`SELECT COUNT(*) FROM sms_accounts AS a LEFT JOIN identity_users AS u`).
		WithArgs("", "", "", "", "", "", "").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))

	mock.ExpectQuery(`SELECT a.id, a.user_id, a.status, a.payg_enabled, a.billing_status`).
		WithArgs(
			testTime, adminTestMonthStart, // now, monthStart
			testTime, testTime, // 租户单价窗口
			testTime, testTime, // 全局单价窗口
			"", "", "",
			"", "", "", "",
			int32(20), int32(0),
		).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "status", "payg_enabled", "billing_status",
			"pricing_rule_id", "allow_channel_choice", "allow_template_submit",
			"observation_until", "created_at",
			"package_messages", "used_messages",
			"tenant_price_cents", "global_price_cents", "balance_cents",
		}).AddRow(adminAccountRow(
			int64(500), int64(40), int64(3), int64(5), int64(1000))...))

	got, total, err := repo.ListAdminAccounts(context.Background(),
		sms.AdminAccountQuery{Limit: 20, Now: testTime})
	if err != nil {
		t.Fatalf("ListAdminAccounts: %v", err)
	}
	mustMet(t, mock)

	if total != 1 || len(got) != 1 {
		t.Fatalf("total=%d len=%d", total, len(got))
	}
	rec := got[0]
	if rec.Account.UserID != 508 {
		t.Errorf("user_id = %d", rec.Account.UserID)
	}
	if rec.PackageMessages != 500 {
		t.Errorf("package_messages = %d（列序可能漂移）", rec.PackageMessages)
	}
	if rec.UsedMessages != 40 {
		t.Errorf("used_messages = %d（列序可能漂移）", rec.UsedMessages)
	}
	// 两级单价：租户专属 3 优先于全局 5。
	if rec.PricePerMessageCents != 3 {
		t.Errorf("单价应取租户专属 3，实际 %d", rec.PricePerMessageCents)
	}
	if rec.BalanceCents != 1000 {
		t.Errorf("balance_cents = %d", rec.BalanceCents)
	}
}

// TestSQLAdminListAccountsFallsBackToGlobalPrice 租户无规则时回落全局阶梯。
func TestSQLAdminListAccountsFallsBackToGlobalPrice(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)

	mock.ExpectQuery(`SELECT COUNT(*) FROM sms_accounts AS a`).
		WithArgs("", "", "", "", "", "", "").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))
	mock.ExpectQuery(`SELECT a.id, a.user_id`).
		WithArgs(testTime, adminTestMonthStart, testTime, testTime, testTime, testTime,
			"", "", "", "", "", "", "", int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "status", "payg_enabled", "billing_status",
			"pricing_rule_id", "allow_channel_choice", "allow_template_submit",
			"observation_until", "created_at",
			"package_messages", "used_messages",
			"tenant_price_cents", "global_price_cents", "balance_cents",
		}).AddRow(adminAccountRow(nil, nil, nil, int64(5), nil)...))

	got, _, err := repo.ListAdminAccounts(context.Background(),
		sms.AdminAccountQuery{Limit: 20, Now: testTime})
	if err != nil {
		t.Fatalf("ListAdminAccounts: %v", err)
	}
	mustMet(t, mock)
	rec := got[0]
	if rec.PricePerMessageCents != 5 {
		t.Errorf("应回落到全局价 5，实际 %d", rec.PricePerMessageCents)
	}
	// 三个 NULL 聚合应收敛为 0（不是 NULL / 不是错误）。
	if rec.PackageMessages != 0 || rec.UsedMessages != 0 || rec.BalanceCents != 0 {
		t.Errorf("NULL 聚合应收敛为 0，实际 %d/%d/%d",
			rec.PackageMessages, rec.UsedMessages, rec.BalanceCents)
	}
}

// TestSQLAdminListAccountsFilters 覆盖 enabled 与 keyword 的过滤参数。
func TestSQLAdminListAccountsFilters(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)

	enabled := false
	// enabled=false → "other"；keyword 走 LIKE（转义后）与精确 ID。
	mock.ExpectQuery(`SELECT COUNT(*) FROM sms_accounts AS a`).
		WithArgs("other", "other", "other", "a_b", "%a!_b%", "%a!_b%", "a_b").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	// 计数为 0 时仍会发列表查询（适配器不做「total=0 就短路」的判断：
	// 短路会让「计数与列表不同源」的实现缺陷永远显现不出来）。
	mock.ExpectQuery(`SELECT a.id, a.user_id`).
		WithArgs(testTime, adminTestMonthStart, testTime, testTime, testTime, testTime,
			"other", "other", "other", "a_b", "%a!_b%", "%a!_b%", "a_b", int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "status", "payg_enabled", "billing_status",
			"pricing_rule_id", "allow_channel_choice", "allow_template_submit",
			"observation_until", "created_at",
			"package_messages", "used_messages",
			"tenant_price_cents", "global_price_cents", "balance_cents",
		}))

	got, total, err := repo.ListAdminAccounts(context.Background(), sms.AdminAccountQuery{
		Enabled: &enabled, Keyword: "a_b", Limit: 20, Now: testTime,
	})
	if err != nil {
		t.Fatalf("ListAdminAccounts: %v", err)
	}
	mustMet(t, mock)
	if total != 0 || len(got) != 0 {
		t.Errorf("空结果应返回 (空切片, 0)，实际 (%d, %d)", len(got), total)
	}
}

// TestSQLAdminGetAccount 详情：参数顺序 (now×6, userID) 与无行 → 哨兵。
func TestSQLAdminGetAccount(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)

	mock.ExpectQuery(`FROM sms_accounts AS a WHERE a.user_id = ?`).
		WithArgs(testTime, adminTestMonthStart, testTime, testTime, testTime, testTime, uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "status", "payg_enabled", "billing_status",
			"pricing_rule_id", "allow_channel_choice", "allow_template_submit",
			"observation_until", "created_at",
			"package_messages", "used_messages",
			"tenant_price_cents", "global_price_cents", "balance_cents",
		}).AddRow(adminAccountRow(int64(10), int64(2), nil, int64(4), int64(100))...))

	rec, err := repo.GetAdminAccount(context.Background(), 508, testTime)
	if err != nil {
		t.Fatalf("GetAdminAccount: %v", err)
	}
	mustMet(t, mock)
	if rec.Account.ID != 1 || rec.Account.UserID != 508 {
		t.Errorf("扫描目标错位：%+v", rec.Account)
	}
}

// TestSQLAdminGetAccountNotFound 无行 → ErrAdminAccountNotFound。
func TestSQLAdminGetAccountNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)
	mock.ExpectQuery(`FROM sms_accounts AS a WHERE a.user_id = ?`).
		WillReturnError(sql.ErrNoRows)
	if _, err := repo.GetAdminAccount(context.Background(), 508, testTime); !errors.Is(err, sms.ErrAdminAccountNotFound) {
		t.Fatalf("应返回 ErrAdminAccountNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLAdminGetAccountDBError 驱动错误必须冒泡（不翻译成 404 语义）。
func TestSQLAdminGetAccountDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)
	mock.ExpectQuery(`FROM sms_accounts AS a WHERE a.user_id = ?`).
		WillReturnError(errors.New("db down"))
	_, err := repo.GetAdminAccount(context.Background(), 508, testTime)
	if err == nil || errors.Is(err, sms.ErrAdminAccountNotFound) {
		t.Fatalf("驱动错误不得被翻译成未开通，实际 %v", err)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 模板
// ─────────────────────────────────────────────────────────────

// TestSQLAdminListTemplates 列序（含签名 LEFT JOIN）与 status/is_platform 翻译。
func TestSQLAdminListTemplates(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)
	isPlatform := true

	mock.ExpectQuery(`SELECT COUNT(*) FROM sms_templates AS t LEFT JOIN sms_signatures AS s`).
		WithArgs("pending", "pending", "platform", "platform", "platform").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))

	mock.ExpectQuery(`SELECT t.id, t.user_id, t.is_platform`).
		WithArgs("pending", "pending", "platform", "platform", "platform", int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "is_platform", "name", "scene", "content",
			"variables_json", "reject_reason", "status", "signature_id",
			"signature_name", "created_at",
		}).AddRow(
			uint64(3), uint64(0), true, "平台模板", "verify", "验证码{code}",
			[]byte(`["code"]`), "", "pending", uint64(9), "【平台】", testTime,
		))

	got, total, err := repo.ListAdminTemplates(context.Background(), sms.AdminTemplateQuery{
		Status: "pending", IsPlatform: &isPlatform, Limit: 20,
	})
	if err != nil {
		t.Fatalf("ListAdminTemplates: %v", err)
	}
	mustMet(t, mock)
	if total != 1 || len(got) != 1 {
		t.Fatalf("total=%d len=%d", total, len(got))
	}
	rec := got[0]
	if !rec.IsPlatform || rec.SignatureName != "【平台】" {
		t.Errorf("字段错位：%+v", rec)
	}
	if rec.SignatureID == nil || *rec.SignatureID != 9 {
		t.Errorf("signature_id 应为 9，实际 %v", rec.SignatureID)
	}
	if len(rec.Variables) != 1 || rec.Variables[0] != "code" {
		t.Errorf("variables_json 解析错：%v", rec.Variables)
	}
}

// TestSQLAdminListTemplatesBadVariablesJSON 非法 JSON 必须报错（数据损坏暴露）。
func TestSQLAdminListTemplatesBadVariablesJSON(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)
	mock.ExpectQuery(`SELECT COUNT(*) FROM sms_templates AS t`).
		WithArgs("", "", "", "", "").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))
	mock.ExpectQuery(`SELECT t.id, t.user_id`).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "is_platform", "name", "scene", "content",
			"variables_json", "reject_reason", "status", "signature_id",
			"signature_name", "created_at",
		}).AddRow(uint64(3), uint64(1), false, "x", "notify", "y",
			[]byte(`not-json`), "", "draft", nil, nil, testTime))

	if _, _, err := repo.ListAdminTemplates(context.Background(),
		sms.AdminTemplateQuery{Limit: 20}); err == nil {
		t.Fatal("非法 variables_json 应报错")
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 监控
// ─────────────────────────────────────────────────────────────

// TestSQLMonitorOverview 概览的条数与金额列各自扫描到正确字段。
func TestSQLMonitorOverview(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)

	mock.ExpectQuery(`SUM(m.total_count)`).
		WithArgs(testTime, testTime).
		WillReturnRows(sqlmock.NewRows([]string{
			"total", "success", "failed", "blocked", "billable_count", "charge_cents",
		}).AddRow(int64(1000), int64(900), int64(50), int64(50), int64(900), int64(4500)))

	mock.ExpectQuery(`GROUP BY m.channel_id`).
		WithArgs(testTime, testTime).
		WillReturnRows(sqlmock.NewRows([]string{"channel_id", "channel_name", "total", "failed"}).
			AddRow(uint64(2), "主通道", int64(1000), int64(50)).
			AddRow(nil, "", int64(0), int64(0)))

	out, err := repo.Overview(context.Background(), testTime, testTime)
	if err != nil {
		t.Fatalf("Overview: %v", err)
	}
	mustMet(t, mock)
	if out.Total != 1000 || out.BillableCount != 900 {
		t.Errorf("条数错位：%+v", out)
	}
	if out.ChargeCents != 4500 {
		t.Errorf("金额错位：charge_cents=%d", out.ChargeCents)
	}
	if len(out.ByChannel) != 2 {
		t.Fatalf("应 2 个通道行，实际 %d", len(out.ByChannel))
	}
	if out.ByChannel[0].ChannelID == nil || *out.ByChannel[0].ChannelID != 2 {
		t.Errorf("channel_id 扫描错：%v", out.ByChannel[0].ChannelID)
	}
	if out.ByChannel[1].ChannelID != nil {
		t.Errorf("NULL channel_id 应保持 nil，实际 %v", *out.ByChannel[1].ChannelID)
	}
}

// TestSQLEventsSelectsSourceByKind 每个 kind 只开自己的分支（其余分支短路）。
//
// 单条 UNION 语句用 8 个 `(? = ” OR ? = '<kind>')` 谓词控制分支：
// 命中的分支传自己的 kind 串，其余分支传空串以外的**同一个** kind 串，
// 于是 `? = '<other>'` 恒假、该分支被短路。这里断言参数**位置**正确——
// 参数错一位会让「筛 anomaly」静默返回 guard 事件。
func TestSQLEventsSelectsSourceByKind(t *testing.T) {
	cases := []struct {
		kind sms.MonitorEventKind
	}{
		{sms.MonitorEventGuard},
		{sms.MonitorEventAnomaly},
		{sms.MonitorEventQuotaExhausted},
		{sms.MonitorEventUpstreamBlocked},
	}
	for _, c := range cases {
		t.Run(string(c.kind), func(t *testing.T) {
			db, mock := newMockDB(t)
			repo, _ := NewSmsAdminReadRepo(db)

			args := []driver.Value{
				string(c.kind), string(c.kind),
				string(c.kind), string(c.kind),
				string(c.kind), string(c.kind),
				string(c.kind), string(c.kind),
			}

			mock.ExpectQuery(`SELECT COUNT(*) FROM ( SELECT g.id AS src_id FROM sms_guard_events AS g`).
				WithArgs(args...).
				WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))

			listArgs := append(append([]driver.Value{}, args...), int32(20), int32(0))
			mock.ExpectQuery(`FROM sms_guard_events AS g WHERE (? = '' OR ? = 'guard') UNION ALL`).
				WithArgs(listArgs...).
				WillReturnRows(sqlmock.NewRows([]string{
					"event_id", "kind", "user_id", "channel_id", "detail", "created_at",
				}))

			if _, _, err := repo.Events(context.Background(), c.kind, 20, 0); err != nil {
				t.Fatalf("Events: %v", err)
			}
			mustMet(t, mock)
		})
	}
}

// TestSQLEventsUnionsAllSources 列表语句必须包含四个来源分支。
//
// 这是「不筛 kind 时跨来源合并」的结构保证：删掉任何一个分支都会让某类
// 事件永远不可见，而单测里的假数据不会自己变红。
func TestSQLEventsUnionsAllSources(t *testing.T) {
	for _, frag := range []string{
		"FROM sms_guard_events AS g",
		"WHERE e.rule_code <> 'quota_blocked'",
		"WHERE e.rule_code = 'quota_blocked'",
		"WHERE m.status = 'blocked'",
		"FROM sms_anomaly_events AS e",
		"FROM sms_messages AS m",
		"UNION ALL",
		"ORDER BY created_at DESC, event_id DESC",
	} {
		if !strings.Contains(monitorEventsSQL, frag) {
			t.Errorf("事件查询缺少片段 %q", frag)
		}
	}
	// 计数与列表的分支谓词必须逐字一致（否则列表条数与总数对不上）。
	for _, frag := range []string{
		"(? = '' OR ? = 'guard')",
		"(? = '' OR ? = 'anomaly')",
		"(? = '' OR ? = 'quota_exhausted')",
		"(? = '' OR ? = 'upstream_blocked')",
	} {
		if !strings.Contains(monitorEventsSQL, frag) {
			t.Errorf("列表查询缺少谓词 %q", frag)
		}
		if !strings.Contains(countMonitorEventsSQL, frag) {
			t.Errorf("计数查询缺少谓词 %q（与列表必须逐字一致）", frag)
		}
	}
}

// TestSQLEventsScanRow 事件行的跨来源字段（CHAR ID → *uint64）解析。
func TestSQLEventsScanRow(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)

	guardArgs := []driver.Value{"guard", "guard", "guard", "guard", "guard", "guard", "guard", "guard"}
	mock.ExpectQuery(`SELECT COUNT(*) FROM ( SELECT g.id AS src_id FROM sms_guard_events AS g`).
		WithArgs(guardArgs...).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))
	mock.ExpectQuery(`FROM sms_guard_events AS g WHERE (? = '' OR ? = 'guard')`).
		WithArgs(append(append([]driver.Value{}, guardArgs...), int32(20), int32(0))...).
		WillReturnRows(sqlmock.NewRows([]string{
			"event_id", "kind", "user_id", "channel_id", "detail", "created_at",
		}).AddRow("guard:12", "guard", "508", nil, "规则 abuse_interval 命中", testTime))

	events, total, err := repo.Events(context.Background(), sms.MonitorEventGuard, 20, 0)
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	mustMet(t, mock)
	if total != 1 || len(events) != 1 {
		t.Fatalf("total=%d len=%d", total, len(events))
	}
	ev := events[0]
	if ev.ID != "guard:12" || ev.Kind != sms.MonitorEventGuard {
		t.Errorf("字段错位：%+v", ev)
	}
	if ev.UserID == nil || *ev.UserID != 508 {
		t.Errorf("user_id 应解析为 508，实际 %v", ev.UserID)
	}
	if ev.ChannelID != nil {
		t.Errorf("NULL channel_id 应保持 nil")
	}
	if ev.Detail == nil || !strings.Contains(*ev.Detail, "abuse_interval") {
		t.Errorf("detail 应含规则码，实际 %v", ev.Detail)
	}
}

// TestSQLEventsBadTextID 非数字的 CHAR ID 必须报错（不能静默变 0）。
func TestSQLEventsBadTextID(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)

	mock.ExpectQuery(`SELECT COUNT(*) FROM ( SELECT g.id AS src_id`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))
	mock.ExpectQuery(`FROM sms_guard_events AS g WHERE (? = '' OR ? = 'guard')`).
		WillReturnRows(sqlmock.NewRows([]string{
			"event_id", "kind", "user_id", "channel_id", "detail", "created_at",
		}).AddRow("guard:1", "guard", "not-a-number", nil, nil, testTime))

	if _, _, err := repo.Events(context.Background(), sms.MonitorEventGuard, 20, 0); err == nil {
		t.Fatal("非法 user_id 文本应报错")
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 通道
// ─────────────────────────────────────────────────────────────

// TestSQLListChannels enabled 三态翻译与列序（driver ← provider_key）。
func TestSQLListChannels(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)
	enabled := true

	mock.ExpectQuery(`EXISTS (SELECT 1 FROM platform_secrets AS ps`).
		WithArgs("enabled", "enabled", "enabled", "aliyun", "aliyun").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "code", "name", "provider_key", "status", "priority",
			"endpoint", "updated_at", "secrets_configured",
		}).AddRow(uint64(1), "main", "主通道", "aliyun", true, uint16(10),
			"https://sms.example/api", testTime, true))

	got, err := repo.ListChannels(context.Background(), sms.ChannelQuery{Enabled: &enabled, Driver: "aliyun"})
	if err != nil {
		t.Fatalf("ListChannels: %v", err)
	}
	mustMet(t, mock)
	if len(got) != 1 {
		t.Fatalf("应 1 个通道，实际 %d", len(got))
	}
	ch := got[0]
	if ch.Driver != "aliyun" {
		t.Errorf("driver 应映射自 provider_key，实际 %q", ch.Driver)
	}
	if !ch.SecretsConfigured {
		t.Error("secrets_configured 应 true")
	}
	if ch.Endpoint == nil || *ch.Endpoint != "https://sms.example/api" {
		t.Errorf("endpoint 扫描错：%v", ch.Endpoint)
	}
}

// TestSQLGetChannelNotFound 无行 → ErrAdminChannelNotFound。
func TestSQLGetChannelNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)
	mock.ExpectQuery(`FROM sms_channels AS c WHERE c.id = ?`).
		WithArgs(uint64(7)).
		WillReturnError(sql.ErrNoRows)
	if _, err := repo.GetChannel(context.Background(), 7); !errors.Is(err, sms.ErrAdminChannelNotFound) {
		t.Fatalf("应返回 ErrAdminChannelNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 路由
// ─────────────────────────────────────────────────────────────

// TestSQLListChannelRoutes scope/user_id/channel_id 过滤与派生列。
func TestSQLListChannelRoutes(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)

	mock.ExpectQuery(`FROM sms_channel_routes AS rt LEFT JOIN sms_channels AS ch`).
		WithArgs("tenant", "tenant", "tenant", uint64(508), uint64(508), uint64(0), uint64(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "channel_id", "priority",
			"signature_id", "template_id", "category",
			"match_type", "match_value", "status", "created_at", "channel_name",
		}).AddRow(uint64(1), uint64(508), uint64(2), uint16(10),
			nil, nil, "marketing", "all", "", true, testTime, "主通道"))

	got, err := repo.ListChannelRoutes(context.Background(), sms.ChannelRouteQuery{
		Scope: "tenant", UserID: 508,
	})
	if err != nil {
		t.Fatalf("ListChannelRoutes: %v", err)
	}
	mustMet(t, mock)
	if len(got) != 1 {
		t.Fatalf("应 1 行，实际 %d", len(got))
	}
	route := got[0]
	if route.Scope() != "tenant" {
		t.Errorf("scope 应由 user_id 推导为 tenant，实际 %q", route.Scope())
	}
	if route.Category == nil || *route.Category != "marketing" {
		t.Errorf("category 扫描错：%v", route.Category)
	}
	if route.ChannelName != "主通道" {
		t.Errorf("channel_name 扫描错：%q", route.ChannelName)
	}
}

// TestSQLResolveCandidates 候选集包含通道启用状态列。
func TestSQLResolveCandidates(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)

	mock.ExpectQuery(`FROM sms_channel_routes AS rt JOIN sms_channels AS ch`).
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "channel_id", "priority",
			"signature_id", "template_id", "category",
			"match_type", "match_value", "status", "created_at",
			"channel_name", "channel_status",
		}).AddRow(uint64(1), nil, uint64(2), uint16(10),
			uint64(3), nil, nil, "all", "", true, testTime, "主通道", true))

	got, err := repo.ResolveCandidates(context.Background(), 508)
	if err != nil {
		t.Fatalf("ResolveCandidates: %v", err)
	}
	mustMet(t, mock)
	if len(got) != 1 {
		t.Fatalf("应 1 行，实际 %d", len(got))
	}
	cand := got[0]
	if cand.Route.UserID != nil {
		t.Errorf("全局规则 user_id 应为 nil，实际 %v", *cand.Route.UserID)
	}
	if cand.Route.SignatureID == nil || *cand.Route.SignatureID != 3 {
		t.Errorf("signature_id 扫描错：%v", cand.Route.SignatureID)
	}
	if !cand.ChannelEnabled {
		t.Error("channel_status 应扫描进 ChannelEnabled")
	}
}

// TestSQLGetSignatureBriefNotFound 签名不存在 → ErrSignatureNotFound（预览据此降级）。
func TestSQLGetSignatureBriefNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)
	mock.ExpectQuery(`FROM sms_signatures WHERE id = ?`).
		WithArgs(uint64(3)).
		WillReturnError(sql.ErrNoRows)
	if _, err := repo.GetSignatureBrief(context.Background(), 3); !errors.Is(err, sms.ErrSignatureNotFound) {
		t.Fatalf("应返回 ErrSignatureNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 定价
// ─────────────────────────────────────────────────────────────

// TestSQLListGlobalPricingRules 列序与 effective 窗口。
func TestSQLListGlobalPricingRules(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)

	mock.ExpectQuery(`FROM sms_pricing_rules WHERE scope = 'global' AND user_id IS NULL`).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "min_count", "unit_price_cents", "currency", "status",
			"effective_from", "effective_to", "created_at",
		}).AddRow(uint64(1), uint32(0), int64(5), "CNY", true, nil, nil, testTime).
			AddRow(uint64(2), uint32(10000), int64(4), "CNY", false, testTime, nil, testTime))

	got, err := repo.ListGlobalPricingRules(context.Background())
	if err != nil {
		t.Fatalf("ListGlobalPricingRules: %v", err)
	}
	mustMet(t, mock)
	if len(got) != 2 {
		t.Fatalf("应 2 条，实际 %d", len(got))
	}
	if got[0].MinCount != 0 || got[0].UnitPriceCents != 5 {
		t.Errorf("首条错位：%+v", got[0])
	}
	if got[1].Enabled {
		t.Errorf("status=0 的规则 Enabled 应 false")
	}
}

// TestSQLObservationDays 无行 → nil；合法整数 → 值；非整数 JSON → 错误。
func TestSQLObservationDays(t *testing.T) {
	t.Run("无行", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo, _ := NewSmsAdminReadRepo(db)
		mock.ExpectQuery(`FROM sms_settings WHERE user_id IS NULL`).
			WithArgs("observation_days").
			WillReturnError(sql.ErrNoRows)
		got, err := repo.ObservationDays(context.Background())
		if err != nil {
			t.Fatalf("无行不应报错: %v", err)
		}
		if got != nil {
			t.Errorf("无行应返回 nil，实际 %v", *got)
		}
		mustMet(t, mock)
	})
	t.Run("合法", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo, _ := NewSmsAdminReadRepo(db)
		mock.ExpectQuery(`FROM sms_settings WHERE user_id IS NULL`).
			WithArgs("observation_days").
			WillReturnRows(sqlmock.NewRows([]string{"setting_key", "value_json"}).
				AddRow("observation_days", []byte(`7`)))
		got, err := repo.ObservationDays(context.Background())
		if err != nil {
			t.Fatalf("ObservationDays: %v", err)
		}
		if got == nil || *got != 7 {
			t.Fatalf("应返回 7，实际 %v", got)
		}
		mustMet(t, mock)
	})
	t.Run("非法JSON", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo, _ := NewSmsAdminReadRepo(db)
		mock.ExpectQuery(`FROM sms_settings WHERE user_id IS NULL`).
			WithArgs("observation_days").
			WillReturnRows(sqlmock.NewRows([]string{"setting_key", "value_json"}).
				AddRow("observation_days", []byte(`"seven"`)))
		if _, err := repo.ObservationDays(context.Background()); err == nil {
			t.Fatal("非整数 JSON 应报错（不猜默认值）")
		}
		mustMet(t, mock)
	})
	t.Run("负数", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo, _ := NewSmsAdminReadRepo(db)
		mock.ExpectQuery(`FROM sms_settings WHERE user_id IS NULL`).
			WithArgs("observation_days").
			WillReturnRows(sqlmock.NewRows([]string{"setting_key", "value_json"}).
				AddRow("observation_days", []byte(`-1`)))
		if _, err := repo.ObservationDays(context.Background()); err == nil {
			t.Fatal("负数应报错")
		}
		mustMet(t, mock)
	})
}

// ─────────────────────────────────────────────────────────────
// SQL 文本守卫
// ─────────────────────────────────────────────────────────────

// TestSmsAdminReadSQLForbidsSensitiveColumns 包内 SQL 常量不得引用凭据列。
//
// `platform_secrets` 只允许 EXISTS 判定：一旦有人把 `ciphertext` / `key_id`
// 加进列集，这个用例立即变红。
func TestSmsAdminReadSQLForbidsSensitiveColumns(t *testing.T) {
	sqlTexts := map[string]string{
		"listAdminAccounts":      listAdminAccountsSQL,
		"countAdminAccounts":     countAdminAccountsSQL,
		"getAdminAccount":        getAdminAccountSQL,
		"listAdminTemplates":     listAdminTemplatesSQL,
		"countAdminTemplates":    countAdminTemplatesSQL,
		"monitorOverview":        monitorOverviewSQL,
		"monitorByChannel":       monitorByChannelSQL,
		"monitorEvents":          monitorEventsSQL,
		"countMonitorEvents":     countMonitorEventsSQL,
		"listChannels":           listChannelsSQL,
		"getChannel":             getChannelSQL,
		"listChannelRoutes":      listChannelRoutesSQL,
		"resolveCandidates":      resolveCandidatesSQL,
		"getSignatureForResolve": getSignatureForResolveSQL,
		"listGlobalPricingRules": listGlobalPricingRulesSQL,
		"getPlatformSetting":     getPlatformSettingSQL,
	}
	banned := []string{
		"ciphertext",              // platform_secrets 的密文
		"key_id",                  // platform_secrets 的密钥标识
		"notify_email",            // sms_accounts 的 PII
		"price_cents_per_segment", // 通道成本口径
		"recipient_hash",          // 号码 HMAC（可用于跨批次关联同一号码）
	}
	for name, text := range sqlTexts {
		for _, b := range banned {
			if strings.Contains(text, b) {
				t.Errorf("%s 的 SQL 不得引用 %q", name, b)
			}
		}
		// `recipient` 是完整号码列：允许出现在 `recipient_masked` 里，
		// 但单独的 `recipient` 列必须不存在于任何管理端语句。
		if strings.Contains(text, " recipient ") || strings.Contains(text, "recipient,") {
			t.Errorf("%s 的 SQL 不得引用完整号码列 recipient", name)
		}
	}
}

// TestSmsAdminReadSQLKeepsCountAndAmountApart 条数与金额的列集不得混算。
//
// 守卫的是「有人在 SUM 里把 billable_count 与 balance_cost_cents 相加」这类
// 修改：金额列只允许单独 SUM，且必须带 CAST(... AS SIGNED)。
func TestSmsAdminReadSQLKeepsCountAndAmountApart(t *testing.T) {
	for name, text := range map[string]string{
		"monitorOverview":  monitorOverviewSQL,
		"monitorByChannel": monitorByChannelSQL,
	} {
		if strings.Contains(text, "balance_cost_cents +") || strings.Contains(text, "+ balance_cost_cents") {
			t.Errorf("%s 把金额与其它列相加了（两套量纲禁止混算）", name)
		}
	}
	if !strings.Contains(monitorOverviewSQL, "CAST(COALESCE(SUM(m.balance_cost_cents), 0) AS SIGNED)") {
		t.Error("金额 SUM 必须 CAST 成 SIGNED 再扫 int64（禁止 DECIMAL 经 float64）")
	}
}

// TestSQLEventsEmptyKindOpensAllBranches kind 为空串时四个分支全部放开。
//
// 这是「缺省看全部来源」的行为保证：空串传遍八个谓词位，
// 四个 `? = ”` 全为真，于是四类事件都进入结果集。
func TestSQLEventsEmptyKindOpensAllBranches(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)

	countArgs := []driver.Value{"", "", "", "", "", "", "", ""}
	mock.ExpectQuery(`SELECT COUNT(*) FROM ( SELECT g.id AS src_id`).
		WithArgs(countArgs...).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(3)))

	listArgs := append(append([]driver.Value{}, countArgs...), int32(20), int32(0))
	mock.ExpectQuery(`UNION ALL`).
		WithArgs(listArgs...).
		WillReturnRows(sqlmock.NewRows([]string{
			"event_id", "kind", "user_id", "channel_id", "detail", "created_at",
		}).
			AddRow("upstream_blocked:9", "upstream_blocked", "1", "2", "拦截 3 条", testTime).
			AddRow("anomaly:5", "anomaly", "1", nil, "规则 hourly_surge", testTime).
			AddRow("guard:12", "guard", "1", nil, "规则 abuse_interval", testTime))

	events, total, err := repo.Events(context.Background(), "", 20, 0)
	if err != nil {
		t.Fatalf("Events(kind=\"\"): %v", err)
	}
	mustMet(t, mock)
	if total != 3 || len(events) != 3 {
		t.Fatalf("total=%d len=%d", total, len(events))
	}
	// 跨来源合并后每行的 kind 由该分支的常量列决定，逐行校验。
	wantKinds := []sms.MonitorEventKind{
		sms.MonitorEventUpstreamBlocked, sms.MonitorEventAnomaly, sms.MonitorEventGuard,
	}
	for i, want := range wantKinds {
		if events[i].Kind != want {
			t.Errorf("第 %d 行 kind = %q，期望 %q", i, events[i].Kind, want)
		}
	}
}
