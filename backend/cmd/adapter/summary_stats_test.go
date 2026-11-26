package adapter

// 六个 summary 端点的 sqlmock 单测。
//
// 共同风险：这些查询都用条件聚合，列名与**取值类型**极易写错（是整型还是
// 字符串枚举、列叫 campaign_id 还是 coupon_campaign_id）。写错不报错，
// 计数恒为 0——管理端显示「没有数据」，看起来像正常空状态。

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/identity"
	"caiwu/reconstruction/internal/sms"
	"caiwu/reconstruction/internal/upstream"
)

// ── 券 ──────────────────────────────────────────────────────────────────

func TestCouponSummary(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewBillingCouponRepo(db)
	if err != nil {
		t.Fatalf("NewBillingCouponRepo: %v", err)
	}

	mock.ExpectQuery("FROM billing_coupons").
		WillReturnRows(sqlmock.NewRows([]string{
			"total", "total_enabled", "expired", "disabled", "public_total", "private_total",
		}).AddRow(int64(20), int64(15), int64(3), int64(5), int64(12), int64(8)))
	mock.ExpectQuery("FROM billing_user_coupons WHERE used_at IS NOT NULL").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(int64(42)))

	got, err := repo.CouponSummary(context.Background(), time.Now())
	if err != nil {
		t.Fatalf("CouponSummary: %v", err)
	}
	if got.Total != 20 || got.Disabled != 5 || got.Expired != 3 {
		t.Errorf("基础计数错误: %+v", got)
	}
	// active = enabled - expired（互斥口径）
	if got.Active != 12 {
		t.Errorf("active = %d，期望 15-3=12", got.Active)
	}
	if got.PublicTotal != 12 || got.PrivateTotal != 8 || got.TotalUsed != 42 {
		t.Errorf("分布/使用数错误: %+v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestCouponSummaryActiveNotNegative 脏数据（expired > enabled）不得出现负数。
func TestCouponSummaryActiveNotNegative(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingCouponRepo(db)

	mock.ExpectQuery("FROM billing_coupons").
		WillReturnRows(sqlmock.NewRows([]string{
			"total", "total_enabled", "expired", "disabled", "public_total", "private_total",
		}).AddRow(int64(5), int64(2), int64(4), int64(3), int64(0), int64(0)))
	mock.ExpectQuery("FROM billing_user_coupons").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(int64(0)))

	got, err := repo.CouponSummary(context.Background(), time.Now())
	if err != nil {
		t.Fatalf("CouponSummary: %v", err)
	}
	if got.Active != 0 {
		t.Errorf("active 不应为负，实际 %d", got.Active)
	}
}

func TestCouponCampaignSummary(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingCouponRepo(db)

	mock.ExpectQuery("FROM billing_coupon_campaigns").
		WillReturnRows(sqlmock.NewRows([]string{"total", "active", "disabled", "generated_today"}).
			AddRow(int64(10), int64(7), int64(3), int64(15)))

	got, err := repo.CouponCampaignSummary(context.Background(), time.Now())
	if err != nil {
		t.Fatalf("CouponCampaignSummary: %v", err)
	}
	if got.Total != 10 || got.Active != 7 || got.Disabled != 3 || got.GeneratedToday != 15 {
		t.Errorf("活动计数错误: %+v", got)
	}
}

// ── 实名 ────────────────────────────────────────────────────────────────

func TestVerificationStats(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityAdminOpsRepo(db)
	if err != nil {
		t.Fatalf("NewIdentityAdminOpsRepo: %v", err)
	}

	mock.ExpectQuery("FROM identity_users").
		WillReturnRows(sqlmock.NewRows([]string{"total", "verified", "pending", "failed", "unbound"}).
			AddRow(int64(100), int64(60), int64(8), int64(2), int64(30)))

	got, err := repo.VerificationStats(context.Background())
	if err != nil {
		t.Fatalf("VerificationStats: %v", err)
	}
	want := identity.VerificationStats{Total: 100, Verified: 60, Pending: 8, Failed: 2, Unbound: 30}
	if got != want {
		t.Errorf("实名计数 = %+v，期望 %+v", got, want)
	}
}

func TestVerificationStatsDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityAdminOpsRepo(db)
	boom := errors.New("boom")
	mock.ExpectQuery("FROM identity_users").WillReturnError(boom)

	if _, err := repo.VerificationStats(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("DB 故障应透传原因，实际 %v", err)
	}
}

// ── 供应商 ──────────────────────────────────────────────────────────────

func TestSupplierStats(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewUpstreamSupplierRepo(db)
	if err != nil {
		t.Fatalf("NewUpstreamSupplierRepo: %v", err)
	}

	mock.ExpectQuery("FROM upstream_suppliers").
		WillReturnRows(sqlmock.NewRows([]string{"total", "active", "inactive"}).
			AddRow(int64(8), int64(6), int64(2)))

	got, err := repo.SupplierStats(context.Background())
	if err != nil {
		t.Fatalf("SupplierStats: %v", err)
	}
	want := upstream.SupplierStats{Total: 8, Active: 6, Inactive: 2}
	if got != want {
		t.Errorf("供应商计数 = %+v，期望 %+v", got, want)
	}
}

// ── 短信签名 / 模板 ─────────────────────────────────────────────────────

func TestSmsSignatureStats(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsAdminReadRepo(db)
	if err != nil {
		t.Fatalf("NewSmsAdminReadRepo: %v", err)
	}

	mock.ExpectQuery("FROM sms_signatures").
		WillReturnRows(sqlmock.NewRows([]string{"pending", "approved", "rejected", "offline"}).
			AddRow(int64(4), int64(20), int64(2), int64(1)))

	got, err := repo.SignatureStats(context.Background())
	if err != nil {
		t.Fatalf("SignatureStats: %v", err)
	}
	want := sms.SmsAuditStats{Pending: 4, Approved: 20, Rejected: 2, Offline: 1}
	if got != want {
		t.Errorf("签名计数 = %+v，期望 %+v", got, want)
	}
}

func TestSmsTemplateStats(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)

	// 模板统计必须带 is_platform = 0 过滤：平台模板免审核，混入会让队列永不清零。
	mock.ExpectQuery("FROM sms_templates WHERE is_platform = 0").
		WillReturnRows(sqlmock.NewRows([]string{"pending", "approved", "rejected", "offline"}).
			AddRow(int64(6), int64(30), int64(3), int64(0)))

	got, err := repo.TemplateStats(context.Background())
	if err != nil {
		t.Fatalf("TemplateStats: %v", err)
	}
	want := sms.SmsAuditStats{Pending: 6, Approved: 30, Rejected: 3, Offline: 0}
	if got != want {
		t.Errorf("模板计数 = %+v，期望 %+v", got, want)
	}
}

// TestSummaryStatsNilRepos 零值仓储一律 fail-closed。
func TestSummaryStatsNilRepos(t *testing.T) {
	var c *BillingCouponRepo
	if _, err := c.CouponSummary(context.Background(), time.Now()); err == nil {
		t.Error("nil 券仓储必须报错")
	}
	var i *IdentityAdminOpsRepo
	if _, err := i.VerificationStats(context.Background()); err == nil {
		t.Error("nil 实名仓储必须报错")
	}
	var u *UpstreamSupplierRepo
	if _, err := u.SupplierStats(context.Background()); err == nil {
		t.Error("nil 供应商仓储必须报错")
	}
	var s *SmsAdminReadRepo
	if _, err := s.SignatureStats(context.Background()); err == nil {
		t.Error("nil 短信仓储必须报错")
	}
}

var _ = billing.CouponSummary{}
