package adapter

// 管理端短信签名/模板单条详情的 sqlmock 单测。
//
// 核心风险：详情如果误用「按租户过滤」的查询（GetOwned），跨租户打开会
// 返回 404，审核页点进去直接空白。这里断言 Manage 版查询**不带 user_id**。

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/sms"
)

func TestAdminSignatureDetail(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsSignatureRepo(db)
	if err != nil {
		t.Fatalf("NewSmsSignatureRepo: %v", err)
	}

	// 查询文本必须不含 user_id 过滤（跨租户读取）。
	mock.ExpectQuery("FROM sms_signatures").
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "is_platform", "name", "normalized_name", "status",
			"channel_type", "sign_type", "remark", "reject_reason",
			"provider_sign_id", "provider_sign_name", "provider_status",
			"is_default", "usage_count", "submitted_at", "reviewed_at", "created_at",
		}).AddRow(uint64(42), uint64(7), 0, "【示例】", "示例", "approved",
			"enterprise", "app", "资质说明", "",
			"SIG_9001", "示例", "approved",
			1, int64(120), nil, nil, time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)))

	got, err := repo.GetForAdmin(context.Background(), 42)
	if err != nil {
		t.Fatalf("GetForAdmin: %v", err)
	}
	if got.Signature.ID != 42 || got.Signature.UserID != 7 {
		t.Errorf("ID/归属扫描错误: %+v", got.Signature)
	}
	if got.Signature.ProviderSignID != "SIG_9001" {
		t.Errorf("上游签名 ID 未正确读取: %q", got.Signature.ProviderSignID)
	}
	if got.Signature.UsageCount != 120 || !got.Signature.IsDefault {
		t.Errorf("展示字段错误: %+v", got.Signature)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminSignatureDetailNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsSignatureRepo(db)

	mock.ExpectQuery("FROM sms_signatures").
		WithArgs(uint64(999)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))

	if _, err := repo.GetForAdmin(context.Background(), 999); err == nil {
		t.Fatal("不存在的签名必须返回错误（不能是 nil 记录）")
	}
}

func TestAdminSignatureDetailZeroID(t *testing.T) {
	db, _ := newMockDB(t)
	repo, _ := NewSmsSignatureRepo(db)
	if _, err := repo.GetForAdmin(context.Background(), 0); err == nil {
		t.Fatal("零 ID 必须报错")
	}
}

func TestAdminTemplateDetail(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsAdminReadRepo(db)
	if err != nil {
		t.Fatalf("NewSmsAdminReadRepo: %v", err)
	}

	mock.ExpectQuery("FROM sms_templates AS t").
		WithArgs(uint64(15)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "is_platform", "name", "scene", "content",
			"variables_json", "reject_reason", "status", "signature_id",
			"signature_name", "created_at",
		}).AddRow(uint64(15), uint64(7), 0, "验证码模板", "verification",
			"您的验证码是 ${code}", []byte(`["code"]`), "", "pending",
			uint64(42), "示例", time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)))

	got, err := repo.GetForAdminTemplate(context.Background(), 15)
	if err != nil {
		t.Fatalf("GetForAdminTemplate: %v", err)
	}
	if got.ID != 15 || got.IsPlatform {
		t.Errorf("模板归属扫描错误: %+v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminTemplateDetailNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)

	mock.ExpectQuery("FROM sms_templates AS t").
		WithArgs(uint64(404)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))

	if _, err := repo.GetForAdminTemplate(context.Background(), 404); !errors.Is(err, sms.ErrTemplateNotFound) {
		t.Fatalf("不存在的模板必须返回 ErrTemplateNotFound，实际 %v", err)
	}
}

func TestAdminDetailDBError(t *testing.T) {
	db, mock := newMockDB(t)
	sigRepo, _ := NewSmsSignatureRepo(db)
	readRepo, _ := NewSmsAdminReadRepo(db)

	boom := errors.New("boom")
	mock.ExpectQuery("FROM sms_signatures").WithArgs(uint64(1)).WillReturnError(boom)
	if _, err := sigRepo.GetForAdmin(context.Background(), 1); !errors.Is(err, boom) {
		t.Fatalf("签名 DB 故障应透传，实际 %v", err)
	}

	mock.ExpectQuery("FROM sms_templates AS t").WithArgs(uint64(1)).WillReturnError(boom)
	if _, err := readRepo.GetForAdminTemplate(context.Background(), 1); !errors.Is(err, boom) {
		t.Fatalf("模板 DB 故障应透传，实际 %v", err)
	}
}

// ── 账户详情扩展 ────────────────────────────────────────────────────────

// TestAccountDetailExtra 四块扩展必须各自正确扫描。
func TestAccountDetailExtra(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsAdminReadRepo(db)
	if err != nil {
		t.Fatalf("NewSmsAdminReadRepo: %v", err)
	}

	// 1) 防刷 + 智能检查
	mock.ExpectQuery("FROM sms_accounts").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows([]string{
			"anti_abuse_enabled", "interval_seconds", "phone_hour_limit",
			"phone_day_limit", "account_day_limit", "smart_check_enabled", "overrides",
		}).AddRow(true, int64(30), int64(5), int64(10), int64(0), true, []byte(`{"rate":2}`)))

	// 2) 资源包
	mock.ExpectQuery("FROM sms_resource_packs").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows([]string{
			"package_no", "name", "remaining_count", "expires_at", "status",
		}).
			AddRow("PKG001", "千条包", int64(800), time.Now().Add(24*time.Hour), "active").
			AddRow("PKG002", "旧包", int64(100), time.Now().Add(-24*time.Hour), "active"))

	// 3) 最近扣费
	mock.ExpectQuery("FROM sms_payg_charges").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows([]string{
			"message_id", "quantity", "amount_cents", "status", "created_at",
		}).AddRow("SMS2026112500001", int64(100), int64(5000), "charged",
			time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)))

	got, err := repo.AccountDetailExtra(context.Background(), 7)
	if err != nil {
		t.Fatalf("AccountDetailExtra: %v", err)
	}
	if !got.AntiAbuse.Enabled || got.AntiAbuse.IntervalSec != 30 {
		t.Errorf("防刷配置错误: %+v", got.AntiAbuse)
	}
	if !got.SmartCheck.Enabled || len(got.SmartCheck.Overrides) == 0 {
		t.Errorf("智能检查配置错误: %+v", got.SmartCheck)
	}
	if len(got.Packages) != 2 {
		t.Fatalf("应有 2 个资源包，实际 %d", len(got.Packages))
	}
	// 可用判据：状态 active + 未过期 + 有剩余，三者缺一不可。
	if !got.Packages[0].Usable {
		t.Error("未过期且有剩余的包应可用")
	}
	if got.Packages[1].Usable {
		t.Error("已过期但 status 仍为 active 的包**不可用**（后台任务可能还没翻状态）")
	}
	if len(got.RecentCharges) != 1 || got.RecentCharges[0].AmountCents != 5000 {
		t.Errorf("扣费记录错误: %+v", got.RecentCharges)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestAccountDetailExtraNoAccountRow 账户行不存在时不报错（详情页仍能打开）。
func TestAccountDetailExtraNoAccountRow(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)

	mock.ExpectQuery("FROM sms_accounts").WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{
			"a", "b", "c", "d", "e", "f", "g",
		}))
	mock.ExpectQuery("FROM sms_resource_packs").WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"p", "n", "r", "e", "s"}))
	mock.ExpectQuery("FROM sms_payg_charges").WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"m", "q", "a", "s", "c"}))

	got, err := repo.AccountDetailExtra(context.Background(), 9)
	if err != nil {
		t.Fatalf("账户行缺失不应报错: %v", err)
	}
	if got.AntiAbuse.Enabled {
		t.Error("无账户行时防刷配置应为零值")
	}
	if got.Packages == nil || got.RecentCharges == nil {
		t.Error("空集合应返回空切片而不是 nil")
	}
}

// TestAccountDetailExtraRejectsZeroUser 零用户 ID 直接拒绝。
func TestAccountDetailExtraRejectsZeroUser(t *testing.T) {
	db, _ := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)
	if _, err := repo.AccountDetailExtra(context.Background(), 0); err == nil {
		t.Fatal("零用户 ID 必须报错")
	}
}
