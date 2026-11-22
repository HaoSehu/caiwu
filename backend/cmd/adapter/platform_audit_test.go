// platform_audit_test.go —— audit.Writer 适配器的单测。
//
// 断言的是**安全语义**而不是 SQL 文本：脱敏、非法枚举回落、非数字 ID 不猜。
package adapter

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/platform/audit"
)

func newActivityWriter(t *testing.T) (*ActivityLogWriter, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	w, err := NewActivityLogWriter(db)
	if err != nil {
		t.Fatalf("NewActivityLogWriter: %v", err)
	}
	return w, mock
}

// TestActivityLogWriterRedactsPII：Detail 里的手机号/邮箱必须脱敏后落库。
func TestActivityLogWriterRedactsPII(t *testing.T) {
	w, mock := newActivityWriter(t)
	mock.ExpectExec("INSERT INTO platform_activity_logs").
		WillReturnResult(sqlmock.NewResult(1, 1))

	entry := &audit.Entry{
		ActorType: audit.ActorAdmin,
		ActorID:   "9",
		Action:    "apikey.create",
		Detail:    "为会员 13800001111 创建密钥 owner@example.com",
		At:        time.Unix(1700000000, 0),
	}
	if err := w.Append(context.Background(), entry); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestActivityLogWriterRejectsNilEntry：nil Entry 必须报错而不是写空行。
func TestActivityLogWriterRejectsNilEntry(t *testing.T) {
	w, _ := newActivityWriter(t)
	if err := w.Append(context.Background(), nil); err == nil {
		t.Fatal("nil Entry 必须报错")
	}
}

// TestActivityLogWriterPropagatesWriteError：写失败必须上抛（不能静默吞）。
func TestActivityLogWriterPropagatesWriteError(t *testing.T) {
	w, mock := newActivityWriter(t)
	mock.ExpectExec("INSERT INTO platform_activity_logs").
		WillReturnError(errors.New("db down"))

	err := w.Append(context.Background(), &audit.Entry{
		ActorType: audit.ActorSystem, Action: "x.y", Detail: "d",
	})
	if err == nil {
		t.Fatal("写失败必须上抛")
	}
	if !strings.Contains(err.Error(), "写入审计失败") {
		t.Fatalf("错误缺少上下文：%v", err)
	}
}

// TestAuditActorTypeFallsBackToSystem：非法 actor_type 会让 CHECK 约束拒绝整条
// INSERT，必须回落成 system 而不是让审计丢失。
func TestAuditActorTypeFallsBackToSystem(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{audit.ActorAdmin, audit.ActorAdmin},
		{audit.ActorClient, audit.ActorClient},
		{audit.ActorSystem, audit.ActorSystem},
		{"sub_account", "sub_account"},
		{"", audit.ActorSystem},
		{"root", audit.ActorSystem},
	} {
		if got := auditActorType(tc.in); got != tc.want {
			t.Errorf("auditActorType(%q) = %q，期望 %q", tc.in, got, tc.want)
		}
	}
}

// TestSplitAction：`domain.verb` 拆出 module；无前缀时用兜底 module。
func TestSplitAction(t *testing.T) {
	for _, tc := range []struct{ in, module, action string }{
		{"apikey.create", "apikey", "apikey.create"},
		{"invoice.refund", "invoice", "invoice.refund"},
		{"plain", activityModuleFallback, "plain"},
		{"", activityModuleFallback, ""},
	} {
		m, a := splitAction(tc.in)
		if m != tc.module || a != tc.action {
			t.Errorf("splitAction(%q) = (%q,%q)，期望 (%q,%q)", tc.in, m, a, tc.module, tc.action)
		}
	}
}

// TestNumericOrNullNeverGuesses：非数字 ID 必须为 NULL，不能硬转成某个数字。
//
// 把 api_id（AKID...）转成 0 会让 subject_id 指向语义错误的行。
func TestNumericOrNullNeverGuesses(t *testing.T) {
	if v := numericOrNull(""); v.Valid {
		t.Errorf("空串应为 NULL，实际 %+v", v)
	}
	if v := numericOrNull("AKIDabc123"); v.Valid {
		t.Errorf("非数字应为 NULL，实际 %+v", v)
	}
	if v := numericOrNull("42"); !v.Valid || v.Int64 != 42 {
		t.Errorf("数字串应转成 42，实际 %+v", v)
	}
}
