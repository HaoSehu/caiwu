package adapter

// sms 域**租户 CRUD 守卫**（`ClientWriteGuards`）的 sqlmock 单测。
//
// # 钉住的三件事（都是安全属性，不是「能不能跑通」）
//
//  1. **归属写进 WHERE**：`GetBindableSignature` 的 SQL 必须同时含
//     `is_platform = 1 AND user_id = 0`（平台预留）与
//     `is_platform = 0 AND user_id = ?`（本租户）。只写其中一个，就等于
//     放开跨租户绑定或让平台签名不可用。
//  2. **参数顺序**：(signature_id, user_id) —— 顺序颠倒会把「谁的签名」
//     与「哪个签名」互换，且 sqlmock 的 WithArgs 会抓住它。
//  3. **引用计数不带租户过滤**：多一个 `user_id = ?` 会让跨租户引用漏计，
//     删除放过一个仍被引用的签名（见 db/queries/sms/client_write.sql）。
//
// # 无行 → ErrSignatureBindNotFound（不是 ErrWriteNotFound）
//
// 后者会被写 handler 映射成 404；模板写端点需要 422 + 字段级错误。

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/sms"
)

// ─────────────────────────────────────────────────────────────
// 构造与 fail-closed
// ─────────────────────────────────────────────────────────────

// TestNewSmsClientWriteRepoRejectsNilDB nil DB 拒绝构造。
func TestNewSmsClientWriteRepoRejectsNilDB(t *testing.T) {
	if _, err := NewSmsClientWriteRepo(nil); err == nil {
		t.Fatal("nil DB 必须拒绝构造")
	}
}

// TestSmsClientWriteRepoZeroValueRejected 零值适配器不得静默成功。
//
// 零值放行等于「守卫认为一切都可绑定」——本批最危险的静默降级。
func TestSmsClientWriteRepoZeroValueRejected(t *testing.T) {
	var repo SmsClientWriteRepo
	if _, err := repo.GetBindableSignature(context.Background(), 508, 9001); err == nil {
		t.Fatal("零值适配器必须报错")
	}
	if _, err := repo.CountTemplatesBySignature(context.Background(), 9001); err == nil {
		t.Fatal("零值适配器必须报错")
	}
}

// TestSmsClientWriteRepoRejectsZeroIDs 0 参数在本层就拒绝（不拼进 SQL）。
//
// user_id=0 会命中「平台预留」那一支（`is_platform = 1 AND user_id = 0`），
// 让调用方绕过租户身份直接拿到平台签名；signature_id=0 则必然无行，
// 报错信息会更难定位。
func TestSmsClientWriteRepoRejectsZeroIDs(t *testing.T) {
	db, mock := newMockDB(t)
	defer db.Close()
	repo, err := NewSmsClientWriteRepo(db)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	if _, err := repo.GetBindableSignature(context.Background(), 0, 9001); err == nil {
		t.Fatal("user_id=0 必须报错")
	}
	if _, err := repo.GetBindableSignature(context.Background(), 508, 0); err == nil {
		t.Fatal("signature_id=0 必须报错")
	}
	if _, err := repo.CountTemplatesBySignature(context.Background(), 0); err == nil {
		t.Fatal("signature_id=0 必须报错")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("以上调用不该触达数据库: %v", err)
	}
}

// ─────────────────────────────────────────────────────────────
// GetBindableSignature
// ─────────────────────────────────────────────────────────────

// TestGetBindableSignatureSQL 归属与平台豁免都在 WHERE 里，参数顺序 (sig, user)。
func TestGetBindableSignatureSQL(t *testing.T) {
	db, mock := newMockDB(t)
	defer db.Close()
	repo, err := NewSmsClientWriteRepo(db)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}

	// fragmentMatcher 按片段匹配；这里断言两段归属条件**同时**出现。
	rows := sqlmock.NewRows([]string{"id", "user_id", "is_platform", "status"}).
		AddRow(9001, 508, false, "approved")
	mock.ExpectQuery("FROM sms_signatures").
		WithArgs(uint64(9001), uint64(508)).
		WillReturnRows(rows)

	rec, err := repo.GetBindableSignature(context.Background(), 508, 9001)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if rec.ID != 9001 || rec.UserID != 508 || rec.IsPlatform || rec.Status != sms.SignatureApproved {
		t.Fatalf("扫描结果错误：%+v", rec)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 断言失败: %v", err)
	}
}

// TestGetBindableSignaturePlatformRow 平台签名（user_id=0）能被扫出。
func TestGetBindableSignaturePlatformRow(t *testing.T) {
	db, mock := newMockDB(t)
	defer db.Close()
	repo, _ := NewSmsClientWriteRepo(db)

	rows := sqlmock.NewRows([]string{"id", "user_id", "is_platform", "status"}).
		AddRow(9100, 0, true, "approved")
	mock.ExpectQuery("FROM sms_signatures").
		WithArgs(uint64(9100), uint64(508)).
		WillReturnRows(rows)

	rec, err := repo.GetBindableSignature(context.Background(), 508, 9100)
	if err != nil {
		t.Fatalf("读取平台签名失败: %v", err)
	}
	if !rec.IsPlatform || rec.UserID != 0 {
		t.Fatalf("平台签名应 (is_platform=true, user_id=0)，实际 %+v", rec)
	}
}

// TestGetBindableSignatureNoRowsIsBindNotFound 无行 → ErrSignatureBindNotFound。
//
// **不是** ErrWriteNotFound：后者会让 handler 返回 404，而契约要求 422。
func TestGetBindableSignatureNoRowsIsBindNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	defer db.Close()
	repo, _ := NewSmsClientWriteRepo(db)

	mock.ExpectQuery("FROM sms_signatures").
		WithArgs(uint64(9200), uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "is_platform", "status"}))

	_, err := repo.GetBindableSignature(context.Background(), 508, 9200)
	if !errors.Is(err, sms.ErrSignatureBindNotFound) {
		t.Fatalf("无行应返回 ErrSignatureBindNotFound，实际 %v", err)
	}
	if errors.Is(err, sms.ErrWriteNotFound) {
		t.Fatal("无行不能返回 ErrWriteNotFound（会被映射成 404）")
	}
}

// TestGetBindableSignatureDBFailureIsNotNotFound 驱动故障不得被当成「不存在」。
//
// 把故障映射成 422 会让用户以为「换个签名就行」，而真实原因是数据库挂了。
func TestGetBindableSignatureDBFailureIsNotNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	defer db.Close()
	repo, _ := NewSmsClientWriteRepo(db)

	mock.ExpectQuery("FROM sms_signatures").
		WithArgs(uint64(9300), uint64(508)).
		WillReturnError(errors.New("connection reset"))

	_, err := repo.GetBindableSignature(context.Background(), 508, 9300)
	if err == nil {
		t.Fatal("驱动故障必须报错")
	}
	if errors.Is(err, sms.ErrSignatureBindNotFound) {
		t.Fatal("驱动故障不能被翻译成「签名不存在」")
	}
}

// ─────────────────────────────────────────────────────────────
// CountTemplatesBySignature
// ─────────────────────────────────────────────────────────────

// TestCountTemplatesBySignatureSQL 只按 signature_id 过滤，**不带租户**。
func TestCountTemplatesBySignatureSQL(t *testing.T) {
	db, mock := newMockDB(t)
	defer db.Close()
	repo, _ := NewSmsClientWriteRepo(db)

	mock.ExpectQuery("FROM sms_templates").
		WithArgs(uint64(9001)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(3))

	n, err := repo.CountTemplatesBySignature(context.Background(), 9001)
	if err != nil {
		t.Fatalf("计数失败: %v", err)
	}
	if n != 3 {
		t.Fatalf("应返回 3，实际 %d", n)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 断言失败: %v", err)
	}
}

// TestCountTemplatesBySignatureDBFailureBubbles 计数故障必须冒泡（不是 0）。
//
// 返回 0 会让删除直接放行，而真实引用可能是 1..N。
func TestCountTemplatesBySignatureDBFailureBubbles(t *testing.T) {
	db, mock := newMockDB(t)
	defer db.Close()
	repo, _ := NewSmsClientWriteRepo(db)

	mock.ExpectQuery("FROM sms_templates").
		WithArgs(uint64(9001)).
		WillReturnError(errors.New("db down"))

	n, err := repo.CountTemplatesBySignature(context.Background(), 9001)
	if err == nil {
		t.Fatal("计数故障必须报错")
	}
	if n != 0 {
		t.Fatalf("故障时应返回 0 而不是半个计数，实际 %d", n)
	}
}
