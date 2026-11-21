package adapter

// sms 域账户与签名仓储的 sqlmock 单测。
//
// # 为什么必须执行 SQL 而不是只比对字符串
//
// 适配器在这里做三件容易静默错乱的事：
//
//  1. **列序 → 结构体字段的映射**：`sms_signatures` 有 18 列，
//     若生成物改了列序而扫描/映射没跟上，`provider_sign_id` 会被读进
//     `provider_sign_name`——查询「成功」，但展示与发送可用性全错。
//  2. **参数顺序**：`GetSmsSignatureOwned(id, user_id)` 写反 → 越权查询
//     返回他人签名；`SumSmsPackageAvailable(user_id, expires_at)` 写反 →
//     聚合出一个荒谬的余量。
//  3. **无行语义**：`sql.ErrNoRows` 必须翻译成域哨兵
//     （`sms.ErrAccountNotFound` / `sms.ErrSignatureNotFound`），
//     而不是 (nil, nil) 或原样透出。
//
// 用 sqlmock 的 `WithArgs` + `NewRows` 把「语句形状 + 参数顺序 + 扫描目标」
// 三者一起钉死；SQL 匹配用 `sqlmock_test.go` 的 fragmentMatcher
// （空白归一后子串匹配），不受缩进差异影响。
//
// # 覆盖的重点
//
//   - 列表/计数的「按租户」与「全站」两条路径分别走对应语句
//   - 签名详情的归属参数顺序 (id, user_id)
//   - 状态过滤用 NULLIF 空串表达「不过滤」
//   - 单价解析的两级回落（租户无行 → 全局；两级都无行 → 0）
//   - 现金账户无行 → 余额 0（不是错误），查询故障 → 错误冒泡
//   - 会员摘要只选 phone_masked，且 DTO 前再过一次 MaskPhone
//   - 零值适配器返回具名错误而不是 panic

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/sms"
)

// ─────────────────────────────────────────────────────────────
// 构造与 fail-closed
// ─────────────────────────────────────────────────────────────

func TestSmsRepos_RejectNilDB(t *testing.T) {
	if _, err := NewSmsAccountRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造账户仓储")
	}
	if _, err := NewSmsBalanceRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造余额读取器")
	}
	if _, err := NewSmsSignatureRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造签名仓储")
	}
	if _, err := NewSmsUserBriefRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造会员摘要仓储")
	}
}

func TestSmsRepos_ZeroValueReturnsError(t *testing.T) {
	ctx := context.Background()

	var acc SmsAccountRepo
	if _, err := acc.GetByUser(ctx, 508); !errors.Is(err, errSmsAccountRepoNotReady) {
		t.Errorf("GetByUser err = %v", err)
	}
	if _, err := acc.PackageSummary(ctx, 508, testTime); !errors.Is(err, errSmsAccountRepoNotReady) {
		t.Errorf("PackageSummary err = %v", err)
	}
	if _, err := acc.MonthPaygUsage(ctx, 508, testTime); !errors.Is(err, errSmsAccountRepoNotReady) {
		t.Errorf("MonthPaygUsage err = %v", err)
	}
	if _, err := acc.ResolveUnitPriceCents(ctx, 508, 1, testTime); !errors.Is(err, errSmsAccountRepoNotReady) {
		t.Errorf("ResolveUnitPriceCents err = %v", err)
	}

	var bal SmsBalanceRepo
	if _, err := bal.AvailableCents(ctx, 508); !errors.Is(err, errSmsBalanceRepoNotReady) {
		t.Errorf("AvailableCents err = %v", err)
	}

	var sig SmsSignatureRepo
	if _, err := sig.List(ctx, sms.SignatureQuery{Limit: 10}); !errors.Is(err, errSmsSignatureRepoNotReady) {
		t.Errorf("List err = %v", err)
	}
	if _, err := sig.Count(ctx, sms.SignatureQuery{}); !errors.Is(err, errSmsSignatureRepoNotReady) {
		t.Errorf("Count err = %v", err)
	}
	if _, err := sig.GetOwned(ctx, 508, 1); !errors.Is(err, errSmsSignatureRepoNotReady) {
		t.Errorf("GetOwned err = %v", err)
	}

	var brief SmsUserBriefRepo
	if _, err := brief.GetBriefs(ctx, []uint64{1}); !errors.Is(err, errSmsUserBriefRepoNotReady) {
		t.Errorf("GetBriefs err = %v", err)
	}
}

func TestSmsRepos_RejectZeroIDs(t *testing.T) {
	ctx := context.Background()
	db, _ := newMockDB(t)

	acc, err := NewSmsAccountRepo(db)
	if err != nil {
		t.Fatalf("NewSmsAccountRepo: %v", err)
	}
	if _, err := acc.GetByUser(ctx, 0); err == nil {
		t.Error("userID=0 应报错")
	}
	if _, err := acc.ResolveUnitPriceCents(ctx, 508, 0, testTime); err == nil {
		t.Error("quantity=0 应报错")
	}

	sig, err := NewSmsSignatureRepo(db)
	if err != nil {
		t.Fatalf("NewSmsSignatureRepo: %v", err)
	}
	if _, err := sig.List(ctx, sms.SignatureQuery{Limit: 0}); err == nil {
		t.Error("limit=0 应报错")
	}
	if _, err := sig.GetOwned(ctx, 0, 1); err == nil {
		t.Error("userID=0 应报错")
	}
	if _, err := sig.GetOwned(ctx, 508, 0); err == nil {
		t.Error("signatureID=0 应报错")
	}

	brief, err := NewSmsUserBriefRepo(db)
	if err != nil {
		t.Fatalf("NewSmsUserBriefRepo: %v", err)
	}
	if _, err := brief.GetBriefs(ctx, []uint64{0}); err == nil {
		t.Error("摘要查询含 userID=0 应报错")
	}
}

func TestSmsUserBriefRepo_EmptyInputNoSQL(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsUserBriefRepo(db)
	if err != nil {
		t.Fatalf("NewSmsUserBriefRepo: %v", err)
	}
	out, err := repo.GetBriefs(context.Background(), nil)
	if err != nil {
		t.Fatalf("GetBriefs: %v", err)
	}
	if out == nil || len(out) != 0 {
		t.Fatalf("空输入应返回空 map，实际 %v", out)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("空输入不应发 SQL: %v", err)
	}
}

// ─────────────────────────────────────────────────────────────
// 账户
// ─────────────────────────────────────────────────────────────

func smsAccountColumns() []string {
	return []string{
		"id", "user_id", "status", "payg_enabled", "billing_status", "pricing_rule_id",
		"allow_channel_choice", "allow_template_submit", "observation_until", "created_at",
	}
}

func TestSmsAccountRepo_GetByUser(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsAccountRepo(db)
	if err != nil {
		t.Fatalf("NewSmsAccountRepo: %v", err)
	}

	observed := testTime.Add(48 * time.Hour)
	rows := sqlmock.NewRows(smsAccountColumns()).AddRow(
		uint64(7), uint64(508), "active", true, "ok", int64(31),
		false, nil, observed, testTime,
	)
	mock.ExpectQuery("FROM sms_accounts WHERE user_id = ?").WithArgs(uint64(508)).WillReturnRows(rows)

	acc, err := repo.GetByUser(context.Background(), 508)
	if err != nil {
		t.Fatalf("GetByUser: %v", err)
	}
	if acc.ID != 7 || acc.UserID != 508 || acc.Status != sms.AccountStatusActive ||
		!acc.PaygEnabled || acc.BillingStatus != sms.BillingStatusOK {
		t.Fatalf("标量字段映射错误：%+v", acc)
	}
	if acc.PricingRuleID == nil || *acc.PricingRuleID != 31 {
		t.Fatalf("pricing_rule_id = %v，期望 31", acc.PricingRuleID)
	}
	if acc.AllowTemplateSubmit != nil {
		t.Fatalf("NULL 的 allow_template_submit 应保持 nil，实际 %v", *acc.AllowTemplateSubmit)
	}
	if acc.ObservationUntil == nil || !acc.ObservationUntil.Equal(observed) {
		t.Fatalf("observation_until = %v，期望 %v", acc.ObservationUntil, observed)
	}
	mustMet(t, mock)
}

func TestSmsAccountRepo_GetByUserNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsAccountRepo(db)
	if err != nil {
		t.Fatalf("NewSmsAccountRepo: %v", err)
	}
	mock.ExpectQuery("FROM sms_accounts").WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows(smsAccountColumns()))

	acc, err := repo.GetByUser(context.Background(), 508)
	if !errors.Is(err, sms.ErrAccountNotFound) {
		t.Fatalf("无行应返回 ErrAccountNotFound，实际 acc=%v err=%v", acc, err)
	}
	if acc != nil {
		t.Fatalf("无行不得返回非 nil 账户：%+v", acc)
	}
	mustMet(t, mock)
}

func TestSmsAccountRepo_GetByUserDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsAccountRepo(db)
	if err != nil {
		t.Fatalf("NewSmsAccountRepo: %v", err)
	}
	mock.ExpectQuery("FROM sms_accounts").WithArgs(uint64(508)).
		WillReturnError(errors.New("db down"))

	acc, err := repo.GetByUser(context.Background(), 508)
	if err == nil || errors.Is(err, sms.ErrAccountNotFound) {
		t.Fatalf("DB 故障必须是普通错误（不得伪装成未开通）：acc=%v err=%v", acc, err)
	}
	mustMet(t, mock)
}

func TestSmsAccountRepo_PackageSummary(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsAccountRepo(db)
	if err != nil {
		t.Fatalf("NewSmsAccountRepo: %v", err)
	}

	// CAST(... AS SIGNED) 后驱动给出 int64。
	mock.ExpectQuery("FROM sms_resource_packs WHERE user_id = ?").
		WithArgs(uint64(508), testTime).
		WillReturnRows(sqlmock.NewRows([]string{"available_remaining"}).AddRow(int64(840)))

	sum, err := repo.PackageSummary(context.Background(), 508, testTime)
	if err != nil {
		t.Fatalf("PackageSummary: %v", err)
	}
	if sum.AvailableRemaining != 840 {
		t.Fatalf("可用余量 = %d，期望 840", sum.AvailableRemaining)
	}
	mustMet(t, mock)
}

func TestSmsAccountRepo_PackageSummaryError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsAccountRepo(db)
	if err != nil {
		t.Fatalf("NewSmsAccountRepo: %v", err)
	}
	mock.ExpectQuery("FROM sms_resource_packs").WithArgs(uint64(508), testTime).
		WillReturnError(errors.New("db down"))

	if _, err := repo.PackageSummary(context.Background(), 508, testTime); err == nil {
		t.Fatal("DB 故障必须冒泡")
	}
	mustMet(t, mock)
}

func TestSmsAccountRepo_MonthPaygUsage(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsAccountRepo(db)
	if err != nil {
		t.Fatalf("NewSmsAccountRepo: %v", err)
	}

	monthStart := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	mock.ExpectQuery("FROM sms_payg_charges WHERE user_id = ?").
		WithArgs(uint64(508), monthStart).
		WillReturnRows(sqlmock.NewRows([]string{"used_messages"}).AddRow(int64(321)))

	used, err := repo.MonthPaygUsage(context.Background(), 508, monthStart)
	if err != nil {
		t.Fatalf("MonthPaygUsage: %v", err)
	}
	if used != 321 {
		t.Fatalf("本月条数 = %d，期望 321", used)
	}
	mustMet(t, mock)
}

func TestSmsAccountRepo_ResolveUnitPrice_TenantWins(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsAccountRepo(db)
	if err != nil {
		t.Fatalf("NewSmsAccountRepo: %v", err)
	}

	mock.ExpectQuery("FROM sms_pricing_rules WHERE scope = 'tenant'").
		WithArgs(sql.NullInt64{Int64: 508, Valid: true}, uint32(1),
			sql.NullTime{Time: testTime, Valid: true}, sql.NullTime{Time: testTime, Valid: true}).
		WillReturnRows(sqlmock.NewRows([]string{"unit_price_cents"}).AddRow(int64(4)))

	price, err := repo.ResolveUnitPriceCents(context.Background(), 508, 1, testTime)
	if err != nil {
		t.Fatalf("ResolveUnitPriceCents: %v", err)
	}
	if price != 4 {
		t.Fatalf("单价 = %d，期望 4（租户专属优先）", price)
	}
	// 租户命中时**不得**再查全局。
	mustMet(t, mock)
}

func TestSmsAccountRepo_ResolveUnitPrice_FallsBackToGlobal(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsAccountRepo(db)
	if err != nil {
		t.Fatalf("NewSmsAccountRepo: %v", err)
	}

	mock.ExpectQuery("FROM sms_pricing_rules WHERE scope = 'tenant'").
		WillReturnRows(sqlmock.NewRows([]string{"unit_price_cents"}))
	mock.ExpectQuery("FROM sms_pricing_rules WHERE scope = 'global'").
		WithArgs(uint32(1), sql.NullTime{Time: testTime, Valid: true}, sql.NullTime{Time: testTime, Valid: true}).
		WillReturnRows(sqlmock.NewRows([]string{"unit_price_cents"}).AddRow(int64(6)))

	price, err := repo.ResolveUnitPriceCents(context.Background(), 508, 1, testTime)
	if err != nil {
		t.Fatalf("ResolveUnitPriceCents: %v", err)
	}
	if price != 6 {
		t.Fatalf("单价 = %d，期望 6（回落全局）", price)
	}
	mustMet(t, mock)
}

func TestSmsAccountRepo_ResolveUnitPrice_NoRuleMeansZero(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsAccountRepo(db)
	if err != nil {
		t.Fatalf("NewSmsAccountRepo: %v", err)
	}

	mock.ExpectQuery("FROM sms_pricing_rules WHERE scope = 'tenant'").
		WillReturnRows(sqlmock.NewRows([]string{"unit_price_cents"}))
	mock.ExpectQuery("FROM sms_pricing_rules WHERE scope = 'global'").
		WillReturnRows(sqlmock.NewRows([]string{"unit_price_cents"}))

	price, err := repo.ResolveUnitPriceCents(context.Background(), 508, 1, testTime)
	if err != nil {
		t.Fatalf("未配置价格不是故障：%v", err)
	}
	if price != 0 {
		t.Fatalf("无规则时单价应为 0，实际 %d", price)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 余额
// ─────────────────────────────────────────────────────────────

func TestSmsBalanceRepo_AvailableCents(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsBalanceRepo(db)
	if err != nil {
		t.Fatalf("NewSmsBalanceRepo: %v", err)
	}

	mock.ExpectQuery("FROM finance_accounts WHERE user_id = ? AND currency = ?").
		WithArgs(uint64(508), "CNY").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "currency", "available_cents", "frozen_cents", "version", "created_at", "updated_at",
		}).AddRow(uint64(1), uint64(508), "CNY", int64(12_345), int64(0), uint64(3), testTime, testTime))

	cents, err := repo.AvailableCents(context.Background(), 508)
	if err != nil {
		t.Fatalf("AvailableCents: %v", err)
	}
	if cents != 12_345 {
		t.Fatalf("余额 = %d，期望 12345", cents)
	}
	mustMet(t, mock)
}

func TestSmsBalanceRepo_NoAccountMeansZero(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsBalanceRepo(db)
	if err != nil {
		t.Fatalf("NewSmsBalanceRepo: %v", err)
	}
	mock.ExpectQuery("FROM finance_accounts").WithArgs(uint64(508), "CNY").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "currency", "available_cents", "frozen_cents", "version", "created_at", "updated_at",
		}))

	cents, err := repo.AvailableCents(context.Background(), 508)
	if err != nil {
		t.Fatalf("无账户不应是错误：%v", err)
	}
	if cents != 0 {
		t.Fatalf("无账户时余额应为 0，实际 %d", cents)
	}
	mustMet(t, mock)
}

func TestSmsBalanceRepo_ErrorBubbles(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsBalanceRepo(db)
	if err != nil {
		t.Fatalf("NewSmsBalanceRepo: %v", err)
	}
	mock.ExpectQuery("FROM finance_accounts").WithArgs(uint64(508), "CNY").
		WillReturnError(errors.New("db down"))

	if _, err := repo.AvailableCents(context.Background(), 508); err == nil {
		t.Fatal("DB 故障必须冒泡（不得吞成 0）")
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 签名
// ─────────────────────────────────────────────────────────────

func smsSignatureColumns() []string {
	return []string{
		"id", "user_id", "is_platform", "name", "normalized_name", "status",
		"channel_type", "sign_type", "remark", "reject_reason",
		"provider_sign_id", "provider_sign_name", "provider_status",
		"is_default", "usage_count", "submitted_at", "reviewed_at", "created_at",
	}
}

// smsSignatureRowValues 返回一行签名（每列取值互不相同，列序漂移会当场暴露）。
func smsSignatureRowValues() []driver.Value {
	return []driver.Value{
		uint64(101), uint64(508), false, "某某科技", "某某科技", "approved",
		"enterprise", "website", "营业执照", "",
		"PS-1", "上游签名", "approved",
		true, uint32(42), testTime, testTime, testTime,
	}
}

func TestSmsSignatureRepo_ListByUser(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSignatureRepo(db)
	if err != nil {
		t.Fatalf("NewSmsSignatureRepo: %v", err)
	}

	mock.ExpectQuery("FROM sms_signatures WHERE user_id = ? AND is_platform = 0").
		WithArgs(uint64(508), nil, int32(15), int32(0)).
		WillReturnRows(sqlmock.NewRows(smsSignatureColumns()).AddRow(smsSignatureRowValues()...))

	uid := uint64(508)
	out, err := repo.List(context.Background(), sms.SignatureQuery{UserID: &uid, Limit: 15})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("应返回 1 行，实际 %d", len(out))
	}
	sig := out[0]
	if sig.ID != 101 || sig.UserID != 508 || sig.IsPlatform {
		t.Fatalf("标识字段错误：%+v", sig)
	}
	if sig.Name != "某某科技" || sig.NormalizedName != "某某科技" {
		t.Fatalf("名称字段错位（检查列序）：%+v", sig)
	}
	if sig.Status != sms.SignatureApproved || sig.ChannelType != "enterprise" || sig.SignType != "website" {
		t.Fatalf("状态/类型字段错位：%+v", sig)
	}
	if sig.ProviderSignID != "PS-1" || sig.ProviderSignName != "上游签名" || sig.ProviderStatus != "approved" {
		t.Fatalf("上游字段错位：%+v", sig)
	}
	if !sig.IsDefault || sig.UsageCount != 42 {
		t.Fatalf("默认/用量字段错位：%+v", sig)
	}
	if sig.SubmittedAt == nil || sig.ReviewedAt == nil || sig.CreatedAt == nil {
		t.Fatalf("时间字段应为非 nil：%+v", sig)
	}
	mustMet(t, mock)
}

func TestSmsSignatureRepo_ListByUserWithStatus(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSignatureRepo(db)
	if err != nil {
		t.Fatalf("NewSmsSignatureRepo: %v", err)
	}

	mock.ExpectQuery("AND status = COALESCE(?, status)").
		WithArgs(uint64(508), "pending", int32(20), int32(20)).
		WillReturnRows(sqlmock.NewRows(smsSignatureColumns()))

	uid := uint64(508)
	st := sms.SignaturePending
	if _, err := repo.List(context.Background(), sms.SignatureQuery{UserID: &uid, Status: &st, Limit: 20, Offset: 20}); err != nil {
		t.Fatalf("List: %v", err)
	}
	mustMet(t, mock)
}

func TestSmsSignatureRepo_ListAdmin(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSignatureRepo(db)
	if err != nil {
		t.Fatalf("NewSmsSignatureRepo: %v", err)
	}

	mock.ExpectQuery("ORDER BY CASE WHEN sig.status = 'pending' THEN 0 ELSE 1 END").
		WithArgs(nil, int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(smsSignatureColumns()).AddRow(smsSignatureRowValues()...))

	out, err := repo.List(context.Background(), sms.SignatureQuery{Limit: 20})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(out) != 1 || out[0].ID != 101 {
		t.Fatalf("管理端列表映射错误：%+v", out)
	}
	mustMet(t, mock)
}

func TestSmsSignatureRepo_CountPathsMatchList(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSignatureRepo(db)
	if err != nil {
		t.Fatalf("NewSmsSignatureRepo: %v", err)
	}

	// 按租户：与列表同 WHERE（含 is_platform = 0）。
	uid := uint64(508)
	mock.ExpectQuery("SELECT COUNT(*) FROM sms_signatures WHERE user_id = ? AND is_platform = 0").
		WithArgs(uint64(508), nil).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(2)))
	total, err := repo.Count(context.Background(), sms.SignatureQuery{UserID: &uid})
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if total != 2 {
		t.Fatalf("total = %d，期望 2", total)
	}

	// 全站：不带 is_platform 条件。
	mock.ExpectQuery("SELECT COUNT(*) FROM sms_signatures AS sig").
		WithArgs(nil).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(9)))
	total, err = repo.Count(context.Background(), sms.SignatureQuery{})
	if err != nil {
		t.Fatalf("Count(admin): %v", err)
	}
	if total != 9 {
		t.Fatalf("total = %d，期望 9", total)
	}
	mustMet(t, mock)
}

func TestSmsSignatureRepo_GetOwned(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSignatureRepo(db)
	if err != nil {
		t.Fatalf("NewSmsSignatureRepo: %v", err)
	}

	// 参数顺序必须是 (id, user_id)——写反会越权命中他人行。
	mock.ExpectQuery("FROM sms_signatures WHERE id = ? AND user_id = ? AND is_platform = 0").
		WithArgs(uint64(101), uint64(508)).
		WillReturnRows(sqlmock.NewRows(smsSignatureColumns()).AddRow(smsSignatureRowValues()...))

	sig, err := repo.GetOwned(context.Background(), 508, 101)
	if err != nil {
		t.Fatalf("GetOwned: %v", err)
	}
	if sig.ID != 101 || sig.UserID != 508 {
		t.Fatalf("归属字段错误：%+v", sig)
	}
	mustMet(t, mock)
}

func TestSmsSignatureRepo_GetOwnedNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSignatureRepo(db)
	if err != nil {
		t.Fatalf("NewSmsSignatureRepo: %v", err)
	}
	mock.ExpectQuery("FROM sms_signatures WHERE id = ?").
		WithArgs(uint64(999), uint64(508)).
		WillReturnRows(sqlmock.NewRows(smsSignatureColumns()))

	sig, err := repo.GetOwned(context.Background(), 508, 999)
	if !errors.Is(err, sms.ErrSignatureNotFound) {
		t.Fatalf("无行应返回 ErrSignatureNotFound，实际 %v", err)
	}
	if sig != nil {
		t.Fatalf("无行不得返回非 nil：%+v", sig)
	}
	mustMet(t, mock)
}

func TestSmsSignatureRepo_GetOwnedErrorBubbles(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSignatureRepo(db)
	if err != nil {
		t.Fatalf("NewSmsSignatureRepo: %v", err)
	}
	mock.ExpectQuery("FROM sms_signatures WHERE id = ?").
		WithArgs(uint64(101), uint64(508)).
		WillReturnError(errors.New("db down"))

	if _, err := repo.GetOwned(context.Background(), 508, 101); err == nil ||
		errors.Is(err, sms.ErrSignatureNotFound) {
		t.Fatalf("DB 故障不得伪装成不存在，实际 %v", err)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 会员摘要
// ─────────────────────────────────────────────────────────────

func TestSmsUserBriefRepo_ChattyPhoneIsMasked(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsUserBriefRepo(db)
	if err != nil {
		t.Fatalf("NewSmsUserBriefRepo: %v", err)
	}

	// 库里的脱敏列被脏数据写成完整号码：适配器必须再过一次 MaskPhone。
	mock.ExpectQuery("SELECT id, account, display_name, phone_masked, customer_type FROM identity_users WHERE id IN").
		WithArgs(uint64(508), uint64(509)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "account", "display_name", "phone_masked", "customer_type"}).
			AddRow(uint64(508), "buyer", "买家", "13800005678", "personal").
			AddRow(uint64(509), "other", "另一位", nil, "enterprise"))

	out, err := repo.GetBriefs(context.Background(), []uint64{508, 509})
	if err != nil {
		t.Fatalf("GetBriefs: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("应返回 2 条摘要，实际 %d", len(out))
	}
	if out[508].PhoneMasked != "138****5678" {
		t.Fatalf("完整号码未被脱敏：%q", out[508].PhoneMasked)
	}
	if out[509].PhoneMasked != "" {
		t.Fatalf("NULL 手机号应为空串，实际 %q", out[509].PhoneMasked)
	}
	if out[508].Account != "buyer" || out[508].CustomerType != "personal" {
		t.Fatalf("摘要字段映射错误：%+v", out[508])
	}
	mustMet(t, mock)
}

func TestSmsUserBriefRepo_ErrorBubbles(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsUserBriefRepo(db)
	if err != nil {
		t.Fatalf("NewSmsUserBriefRepo: %v", err)
	}
	mock.ExpectQuery("FROM identity_users").WithArgs(uint64(508)).
		WillReturnError(errors.New("db down"))
	if _, err := repo.GetBriefs(context.Background(), []uint64{508}); err == nil {
		t.Fatal("DB 故障必须冒泡")
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 小工具
// ─────────────────────────────────────────────────────────────

func TestSmsNullInt64ToUint64Ptr(t *testing.T) {
	if v := smsNullInt64ToUint64Ptr(sql.NullInt64{}); v != nil {
		t.Errorf("NULL 应转 nil，实际 %v", *v)
	}
	if v := smsNullInt64ToUint64Ptr(sql.NullInt64{Int64: 0, Valid: true}); v != nil {
		t.Errorf("0 应转 nil（0 不是合法主键），实际 %v", *v)
	}
	if v := smsNullInt64ToUint64Ptr(sql.NullInt64{Int64: 31, Valid: true}); v == nil || *v != 31 {
		t.Errorf("31 应转 *uint64(31)，实际 %v", v)
	}
}

func TestSmsQueries_UsesTxScope(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSignatureRepo(db)
	if err != nil {
		t.Fatalf("NewSmsSignatureRepo: %v", err)
	}

	// 事务作用域里的 Queries 必须是执行面：期望建立在**事务连接**上。
	// 若适配器绕过作用域去查连接池，sqlmock 会因为「语句发生在 tx 外」而失败。
	mock.ExpectBegin()
	mock.ExpectQuery("FROM sms_signatures WHERE id = ?").
		WithArgs(uint64(101), uint64(508)).
		WillReturnRows(sqlmock.NewRows(smsSignatureColumns()).AddRow(smsSignatureRowValues()...))
	mock.ExpectCommit()

	ctx := context.Background()
	err = func() error {
		tx, berr := db.BeginTx(ctx, nil)
		if berr != nil {
			return berr
		}
		scoped := withTxScope(ctx, &txScope{tx: tx, q: dbgen.New(tx)})
		if _, gerr := repo.GetOwned(scoped, 508, 101); gerr != nil {
			_ = tx.Rollback()
			return gerr
		}
		return tx.Commit()
	}()
	if err != nil {
		t.Fatalf("GetOwned（带作用域）: %v", err)
	}
	mustMet(t, mock)
}

func TestSmsStatusParam(t *testing.T) {
	if got := smsStatusParam(nil); got.Valid {
		t.Errorf("nil 状态应转 NULL（COALESCE 后不过滤），实际 %+v", got)
	}
	st := sms.SignaturePending
	got := smsStatusParam(&st)
	if !got.Valid || got.String != "pending" {
		t.Errorf("pending 应原样传递，实际 %+v", got)
	}
}

// 保证 sql 包在纯测试构建里也被使用（driver 类型断言）。
var _ driver.Value = ""
var _ = strings.TrimSpace
