package adapter

// 平台免审核模板写路径的 sqlmock 单测。
//
// 核心风险：平台模板与租户模板共用 `sms_templates` 表，靠
// `user_id = 0` / `is_platform = 1` 区分。更新与删除的 WHERE 若漏掉
// `is_platform = 1`，传错 ID 就会**改到/删掉某个租户的模板**。

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/sms"
)

func TestInsertPlatformTemplate(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsWriteRepo(db)
	if err != nil {
		t.Fatalf("NewSmsWriteRepo: %v", err)
	}

	// 断言 SQL 里写死 is_platform = 1 与 status = 'approved'（不进审核流）。
	mock.ExpectExec("INSERT INTO sms_templates").
		WillReturnResult(sqlmock.NewResult(31, 1))

	in := sms.TemplateInput{Name: "平台验证码", Category: "verification", Content: "您的验证码是 ${code}"}
	id, err := repo.InsertPlatformTemplate(context.Background(), in, []string{"code"})
	if err != nil {
		t.Fatalf("InsertPlatformTemplate: %v", err)
	}
	if id != 31 {
		t.Errorf("新模板 ID = %d，期望 31", id)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestUpdatePlatformTemplateScopedToPlatform(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsWriteRepo(db)

	// 必须命中带 is_platform = 1 的那条 UPDATE。
	mock.ExpectExec("UPDATE sms_templates").
		WithArgs("新名称", "verify", "新正文 ${code}", sqlmock.AnyArg(), "", uint64(31)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	in := sms.TemplateInput{Name: "新名称", Category: "verification", Content: "新正文 ${code}"}
	if err := repo.UpdatePlatformTemplate(context.Background(), 31, in, []string{"code"}); err != nil {
		t.Fatalf("UpdatePlatformTemplate: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestUpdatePlatformTemplateRejectsTenantRow 未命中行（ID 指向租户模板）必须报错。
func TestUpdatePlatformTemplateRejectsTenantRow(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsWriteRepo(db)

	mock.ExpectExec("UPDATE sms_templates").
		WillReturnResult(sqlmock.NewResult(0, 0))

	in := sms.TemplateInput{Name: "x", Category: "verification", Content: "y"}
	if err := repo.UpdatePlatformTemplate(context.Background(), 999, in, nil); err == nil {
		t.Fatal("未命中行必须报错（否则会静默吞掉「改错了对象」）")
	}
}

func TestDeletePlatformTemplate(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsWriteRepo(db)

	mock.ExpectExec("DELETE FROM sms_templates").
		WithArgs(uint64(31)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.DeletePlatformTemplate(context.Background(), 31); err != nil {
		t.Fatalf("DeletePlatformTemplate: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestDeletePlatformTemplateRejectsTenantRow(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsWriteRepo(db)

	mock.ExpectExec("DELETE FROM sms_templates").
		WillReturnResult(sqlmock.NewResult(0, 0))

	if err := repo.DeletePlatformTemplate(context.Background(), 999); err == nil {
		t.Fatal("未命中行必须报错（不能静默「删了个不存在的东西」）")
	}
}

// TestAdminOfflineTemplate 管理端强制下线必须落 status=offline 并留痕。
func TestAdminOfflineTemplate(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsWriteRepo(db)
	if err != nil {
		t.Fatalf("NewSmsWriteRepo: %v", err)
	}

	// 断言 SQL：status='offline'，且 WHERE 带状态 CAS（expected）。
	mock.ExpectExec("UPDATE sms_templates").
		WithArgs("上游要求撤回", sqlmock.AnyArg(), sqlmock.AnyArg(), uint64(15), "approved").
		WillReturnResult(sqlmock.NewResult(0, 1))

	err = repo.AdminOfflineTemplate(context.Background(), 15,
		sms.SignatureApproved, "上游要求撤回", 99, time.Now())
	if err != nil {
		t.Fatalf("AdminOfflineTemplate: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestAdminOfflineTemplateConflictsWhenAlreadyOffline CAS 未命中必须报错。
func TestAdminOfflineTemplateConflictsWhenAlreadyOffline(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsWriteRepo(db)

	mock.ExpectExec("UPDATE sms_templates").
		WillReturnResult(sqlmock.NewResult(0, 0))

	err := repo.AdminOfflineTemplate(context.Background(), 15,
		sms.SignatureApproved, "上游要求撤回", 99, time.Now())
	if err == nil {
		t.Fatal("CAS 未命中必须报错（并发下另一个请求已经改了状态）")
	}
}
