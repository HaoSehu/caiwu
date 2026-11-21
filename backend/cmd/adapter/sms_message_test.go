package adapter

// sms 模板与发送批次只读适配器的 sqlmock 单测。
//
// # 与 sms_package_test.go 的分工
//
// 那个文件覆盖资源包；本文件覆盖模板与批次。断言重心相同：
// **列集 + 参数顺序 + 扫描目标**三者一起钉死。这里额外钉三条本域专属的红线：
//
//  1. **SQL 文本里不得出现完整号码相关列**：`recipient` / `recipient_hash`
//     不得出现在任何客户端查询（`TestSMSRecipientSQLNeverSelectsRawPhone`）；
//  2. **批次查询不得出现敏感列**：`request_snapshot_json` /
//     `provider_message_id` / `content_rendered` 等
//     （`TestSMSMessageSQLNeverSelectsForbiddenColumns`）；
//  3. **归属条件不可丢**：批次/模板详情都必须带 `user_id = ?`，且参数顺序
//     是 (id, userID)——反过来会读他人数据（`TestSQLGetTemplateArgOrder` 等）。
//
// 前两条是纯常量断言（不连库）：它们检查的是**代码里写死的 SQL 文本**，
// 是「未来有人加一列」的守卫；若只在执行路径上测，加列后测试可能仍然全绿
// （因为没人映射它）。两条一起才有意义：常量守卫阻止新增，执行用例证明当前
// 映射正确。
//
// # 与生成物的关系
//
// 本适配器使用手写参数化 SQL（理由见 cmd/adapter/sms_message.go 文件头）。
// ExpectQuery 用片段匹配（fragmentMatcher，见 sqlmock_test.go）：钉的是
// 列集与 WHERE / ORDER BY / LIMIT 的形状，而不是缩进与注释。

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
// 夹具
// ─────────────────────────────────────────────────────────────

// newSMSReadRepo 用 sqlmock 连接池构造适配器。
func newSMSReadRepo(t *testing.T, db *sql.DB) *SMSReadRepo {
	t.Helper()
	r, err := NewSMSReadRepo(db)
	if err != nil {
		t.Fatalf("NewSMSReadRepo: %v", err)
	}
	return r
}

// smsTemplateRowColumns 是模板查询的列名（顺序与 SELECT 一致）。
func smsTemplateRowColumns() []string {
	return []string{
		"id", "user_id", "is_platform", "name", "scene", "content",
		"variables_json", "reject_reason", "status", "created_at",
	}
}

// smsTemplateRowValues 返回一行模板值。
//
// 名称/正文/场景/状态刻意各不相同：列序漂移时断言会当场失败。
func smsTemplateRowValues() []driver.Value {
	return []driver.Value{
		uint64(31), uint64(508), false, "通知模板", "notify", "您的订单已发货",
		[]byte(`["order_no"]`), "", "approved", testTime,
	}
}

// smsMessageRowColumns 是批次查询的列名（顺序与 SELECT 一致）。
func smsMessageRowColumns() []string {
	return []string{
		"id", "message_id", "signature_id", "signature_name_snapshot",
		"template_id", "template_name", "status",
		"total_count", "success_count", "blocked_count", "billable_count",
		"balance_cost_cents", "created_at",
	}
}

// smsMessageRowValues 返回一行批次值。
//
// 三个相邻计数取 10/7/1 且模板/签名 ID 非零：列序漂移与参数错位都会立即暴露。
func smsMessageRowValues() []driver.Value {
	return []driver.Value{
		uint64(101), "SMS261118ABCD1234", int64(7), "【云平台】",
		int64(31), "通知模板", "partial",
		uint32(10), uint32(7), uint32(1), uint32(7),
		uint32(70), testTime,
	}
}

// smsRecipientRowColumns 是号码明细的列名（**不含** recipient / recipient_hash）。
func smsRecipientRowColumns() []string {
	return []string{
		"id", "recipient_masked", "status", "reason_text", "provider_code", "billable_count",
	}
}

// ─────────────────────────────────────────────────────────────
// 构造与 fail-closed
// ─────────────────────────────────────────────────────────────

// TestSMSReadRepoRejectsNilDB 构造函数必须拒绝 nil DB。
func TestSMSReadRepoRejectsNilDB(t *testing.T) {
	if _, err := NewSMSReadRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造 SMSReadRepo")
	}
}

// TestSMSReadRepoZeroValueReturnsError 零值适配器必须报错而不是 panic。
func TestSMSReadRepoZeroValueReturnsError(t *testing.T) {
	ctx := context.Background()
	repo := &SMSReadRepo{}

	if _, _, err := repo.ListTemplates(ctx, sms.TemplateListQuery{UserID: 508, Limit: 20}); !errors.Is(err, errSMSReadRepoNotReady) {
		t.Fatalf("ListTemplates 应返回未初始化错误，实际 %v", err)
	}
	if _, err := repo.ListPlatformTemplates(ctx, 10); !errors.Is(err, errSMSReadRepoNotReady) {
		t.Fatalf("ListPlatformTemplates 应返回未初始化错误，实际 %v", err)
	}
	if _, err := repo.GetTemplate(ctx, 508, 31); !errors.Is(err, errSMSReadRepoNotReady) {
		t.Fatalf("GetTemplate 应返回未初始化错误，实际 %v", err)
	}
	if _, _, err := repo.ListMessages(ctx, sms.MessageListQuery{UserID: 508, Limit: 20}); !errors.Is(err, errSMSReadRepoNotReady) {
		t.Fatalf("ListMessages 应返回未初始化错误，实际 %v", err)
	}
	if _, err := repo.GetMessage(ctx, 508, 101); !errors.Is(err, errSMSReadRepoNotReady) {
		t.Fatalf("GetMessage 应返回未初始化错误，实际 %v", err)
	}
	if _, _, err := repo.ListRecipients(ctx, 101, 20, 0); !errors.Is(err, errSMSReadRepoNotReady) {
		t.Fatalf("ListRecipients 应返回未初始化错误，实际 %v", err)
	}
	if _, err := repo.AggregateMessages(ctx, sms.MessageAggregateQuery{
		UserID: 508, From: testTime.Add(-time.Hour), To: testTime, GroupBy: sms.GroupByDay,
	}); !errors.Is(err, errSMSReadRepoNotReady) {
		t.Fatalf("AggregateMessages 应返回未初始化错误，实际 %v", err)
	}
}

// TestSMSReadRepoRejectsZeroIDs 0 值 ID / 分页参数必须在触库前拒绝。
func TestSMSReadRepoRejectsZeroIDs(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newSMSReadRepo(t, db)
	ctx := context.Background()

	if _, _, err := repo.ListTemplates(ctx, sms.TemplateListQuery{UserID: 0, Limit: 20}); err == nil {
		t.Fatal("ListTemplates userID=0 必须报错")
	}
	if _, err := repo.GetTemplate(ctx, 0, 31); err == nil {
		t.Fatal("GetTemplate userID=0 必须报错")
	}
	if _, err := repo.GetTemplate(ctx, 508, 0); err == nil {
		t.Fatal("GetTemplate id=0 必须报错")
	}
	if _, _, err := repo.ListMessages(ctx, sms.MessageListQuery{UserID: 0, Limit: 20}); err == nil {
		t.Fatal("ListMessages userID=0 必须报错")
	}
	if _, err := repo.GetMessage(ctx, 508, 0); err == nil {
		t.Fatal("GetMessage id=0 必须报错")
	}
	if _, _, err := repo.ListRecipients(ctx, 0, 20, 0); err == nil {
		t.Fatal("ListRecipients batchID=0 必须报错")
	}
	if _, err := repo.AggregateMessages(ctx, sms.MessageAggregateQuery{
		UserID: 0, From: testTime, To: testTime, GroupBy: sms.GroupByDay,
	}); err == nil {
		t.Fatal("AggregateMessages userID=0 必须报错")
	}
	if _, err := repo.AggregateMessages(ctx, sms.MessageAggregateQuery{
		UserID: 508, From: time.Time{}, To: testTime, GroupBy: sms.GroupByDay,
	}); err == nil {
		t.Fatal("AggregateMessages 零值 from 必须报错")
	}
	if _, err := repo.AggregateMessages(ctx, sms.MessageAggregateQuery{
		UserID: 508, From: testTime, To: testTime, GroupBy: "hour",
	}); err == nil {
		t.Fatal("AggregateMessages 不支持的 group_by 必须报错")
	}
	// 以上都在触达 DB 之前返回，未设置期望的 mock 不会报未满足。
}

// ─────────────────────────────────────────────────────────────
// 模板
// ─────────────────────────────────────────────────────────────

// TestSQLListTemplates 钉死列集、排序、参数顺序与扫描映射。
func TestSQLListTemplates(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSMSReadRepo(t, db)

	mock.ExpectQuery("SELECT COUNT(*) FROM sms_templates WHERE user_id = ? AND is_platform = 0 AND (? = '' OR status = ?)").
		WithArgs(uint64(508), "pending", "pending").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))
	mock.ExpectQuery("SELECT id, user_id, is_platform, name, scene, content, variables_json, reject_reason, status, created_at FROM sms_templates WHERE user_id = ? AND is_platform = 0 AND (? = '' OR status = ?) ORDER BY id DESC LIMIT ? OFFSET ?").
		WithArgs(uint64(508), "pending", "pending", int32(20), int32(40)).
		WillReturnRows(sqlmock.NewRows(smsTemplateRowColumns()).AddRow(smsTemplateRowValues()...))

	rows, total, err := repo.ListTemplates(context.Background(), sms.TemplateListQuery{
		UserID: 508, Status: "pending", Limit: 20, Offset: 40,
	})
	if err != nil {
		t.Fatalf("ListTemplates: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("total/len = %d/%d，期望 1/1", total, len(rows))
	}
	rec := rows[0]
	if rec.ID != 31 || rec.UserID != 508 || rec.IsPlatform {
		t.Fatalf("主字段映射错误: %+v", rec)
	}
	if rec.Name != "通知模板" || rec.Scene != "notify" || rec.Content != "您的订单已发货" {
		t.Fatalf("文本列映射错误（列序漂移？）: %+v", rec)
	}
	if rec.Status != "approved" || rec.RejectReason != "" {
		t.Fatalf("状态/驳回原因映射错误: %+v", rec)
	}
	if len(rec.Variables) != 1 || rec.Variables[0] != "order_no" {
		t.Fatalf("variables_json 解析错误: %v", rec.Variables)
	}
	if rec.CreatedAt == nil || !rec.CreatedAt.Equal(testTime) {
		t.Fatalf("created_at 映射错误: %v", rec.CreatedAt)
	}
	mustMet(t, mock)
}

// TestSQLListTemplatesNoFilter 空 status 必须传空串（SQL 走「不过滤」分支）。
func TestSQLListTemplatesNoFilter(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSMSReadRepo(t, db)

	mock.ExpectQuery("SELECT COUNT(*) FROM sms_templates WHERE user_id = ? AND is_platform = 0 AND (? = '' OR status = ?)").
		WithArgs(uint64(508), "", "").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	mock.ExpectQuery("SELECT id, user_id, is_platform, name, scene, content, variables_json, reject_reason, status, created_at FROM sms_templates WHERE user_id = ? AND is_platform = 0 AND (? = '' OR status = ?) ORDER BY id DESC LIMIT ? OFFSET ?").
		WithArgs(uint64(508), "", "", int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(smsTemplateRowColumns()))

	rows, total, err := repo.ListTemplates(context.Background(), sms.TemplateListQuery{UserID: 508, Limit: 20})
	if err != nil {
		t.Fatalf("ListTemplates: %v", err)
	}
	if total != 0 || rows == nil || len(rows) != 0 {
		t.Fatalf("无数据必须返回非 nil 空切片，实际 total=%d rows=%#v", total, rows)
	}
	mustMet(t, mock)
}

// TestSQLListPlatformTemplates 平台模板查询必须带三重条件（is_platform / user_id=0 / approved）。
func TestSQLListPlatformTemplates(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSMSReadRepo(t, db)

	mock.ExpectQuery("SELECT id, user_id, is_platform, name, scene, content, variables_json, reject_reason, status, created_at FROM sms_templates WHERE is_platform = 1 AND user_id = 0 AND status = 'approved' ORDER BY id ASC LIMIT ?").
		WithArgs(int32(21)).
		WillReturnRows(sqlmock.NewRows(smsTemplateRowColumns()).AddRow(
			uint64(1), uint64(0), true, "账单支付", "notify", "您已支付{invoiceid}",
			[]byte(`["invoiceid"]`), "", "approved", testTime,
		))

	rows, err := repo.ListPlatformTemplates(context.Background(), 21)
	if err != nil {
		t.Fatalf("ListPlatformTemplates: %v", err)
	}
	if len(rows) != 1 || !rows[0].IsPlatform || rows[0].UserID != 0 {
		t.Fatalf("平台模板映射错误: %+v", rows)
	}
	mustMet(t, mock)
}

// TestSQLListPlatformTemplatesRejectsBadLimit 非正 limit 在触库前拒绝。
func TestSQLListPlatformTemplatesRejectsBadLimit(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newSMSReadRepo(t, db)

	if _, err := repo.ListPlatformTemplates(context.Background(), 0); err == nil {
		t.Fatal("limit=0 必须报错")
	}
}

// TestSQLGetTemplateArgOrder 详情必须按 (id, userID) 传参，且带 is_platform = 0。
//
// 参数写反会读他人模板：`WHERE id = ? AND user_id = ?` 传成 (userID, id)
// 在多数数据下都能命中一行，错误完全静默。
func TestSQLGetTemplateArgOrder(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSMSReadRepo(t, db)

	mock.ExpectQuery("SELECT id, user_id, is_platform, name, scene, content, variables_json, reject_reason, status, created_at FROM sms_templates WHERE id = ? AND user_id = ? AND is_platform = 0").
		WithArgs(uint64(31), uint64(508)).
		WillReturnRows(sqlmock.NewRows(smsTemplateRowColumns()).AddRow(smsTemplateRowValues()...))

	rec, err := repo.GetTemplate(context.Background(), 508, 31)
	if err != nil {
		t.Fatalf("GetTemplate: %v", err)
	}
	if rec.ID != 31 || rec.UserID != 508 {
		t.Fatalf("主字段映射错误: %+v", rec)
	}
	mustMet(t, mock)
}

// TestSQLGetTemplateNotFound 无行必须返回域哨兵（不是 nil、不是 sql.ErrNoRows）。
func TestSQLGetTemplateNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSMSReadRepo(t, db)

	mock.ExpectQuery("SELECT id, user_id, is_platform, name, scene, content, variables_json, reject_reason, status, created_at FROM sms_templates WHERE id = ? AND user_id = ?").
		WithArgs(uint64(99), uint64(508)).
		WillReturnRows(sqlmock.NewRows(smsTemplateRowColumns()))

	rec, err := repo.GetTemplate(context.Background(), 508, 99)
	if !errors.Is(err, sms.ErrTemplateNotFound) {
		t.Fatalf("无行应返回 ErrTemplateNotFound，实际 %v（rec=%v）", err, rec)
	}
	mustMet(t, mock)
}

// TestSQLGetTemplateMalformedVariables 非法 variables_json 必须显式报错。
func TestSQLGetTemplateMalformedVariables(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSMSReadRepo(t, db)

	mock.ExpectQuery("SELECT id, user_id, is_platform, name, scene, content, variables_json, reject_reason, status, created_at FROM sms_templates WHERE id = ? AND user_id = ?").
		WithArgs(uint64(31), uint64(508)).
		WillReturnRows(sqlmock.NewRows(smsTemplateRowColumns()).AddRow(
			uint64(31), uint64(508), false, "坏模板", "notify", "正文",
			[]byte(`{not-json`), "", "draft", nil,
		))

	_, err := repo.GetTemplate(context.Background(), 508, 31)
	if err == nil {
		t.Fatal("非法 variables_json 必须报错（静默当空列表会让发送页漏填变量）")
	}
	if !strings.Contains(err.Error(), "variables_json") {
		t.Fatalf("错误信息应指明 variables_json，实际 %v", err)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 发送批次
// ─────────────────────────────────────────────────────────────

// TestSQLListMessages 钉死列集、JOIN、过滤参数顺序与扫描映射。
func TestSQLListMessages(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSMSReadRepo(t, db)

	from := testTime.Add(-24 * time.Hour)
	to := testTime
	args := []driver.Value{
		uint64(508), "failed,blocked,unknown", "failed,blocked,unknown",
		from, from, to, to,
	}
	mock.ExpectQuery("SELECT COUNT(*) FROM sms_messages m WHERE m.user_id = ? AND (? = '' OR FIND_IN_SET(m.status, ?)) AND (? IS NULL OR m.created_at >= ?) AND (? IS NULL OR m.created_at <= ?)").
		WithArgs(args...).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))
	mock.ExpectQuery("SELECT m.id, m.message_id, m.signature_id, m.signature_name_snapshot, m.template_id, t.name AS template_name, m.status, m.total_count, m.success_count, m.blocked_count, m.billable_count, m.balance_cost_cents, m.created_at FROM sms_messages m LEFT JOIN sms_templates t ON t.id = m.template_id WHERE m.user_id = ? AND (? = '' OR FIND_IN_SET(m.status, ?)) AND (? IS NULL OR m.created_at >= ?) AND (? IS NULL OR m.created_at <= ?) ORDER BY m.created_at DESC, m.id DESC LIMIT ? OFFSET ?").
		WithArgs(append(args, int32(20), int32(0))...).
		WillReturnRows(sqlmock.NewRows(smsMessageRowColumns()).AddRow(smsMessageRowValues()...))

	rows, total, err := repo.ListMessages(context.Background(), sms.MessageListQuery{
		UserID:   508,
		Statuses: []string{"failed", "blocked", "unknown"},
		From:     &from,
		To:       &to,
		Limit:    20,
	})
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("total/len = %d/%d，期望 1/1", total, len(rows))
	}
	rec := rows[0]
	if rec.ID != 101 || rec.BatchNo != "SMS261118ABCD1234" {
		t.Fatalf("主字段映射错误: %+v", rec)
	}
	if rec.SignatureID == nil || *rec.SignatureID != 7 || rec.SignatureName != "【云平台】" {
		t.Fatalf("签名映射错误: %+v", rec)
	}
	if rec.TemplateID == nil || *rec.TemplateID != 31 || rec.TemplateName == nil || *rec.TemplateName != "通知模板" {
		t.Fatalf("模板映射错误: %+v", rec)
	}
	if rec.Status != "partial" {
		t.Fatalf("状态映射错误: %q", rec.Status)
	}
	// 三个相邻计数：列序漂移只会让它们「看起来对但其实是邻居的值」。
	if rec.RecipientCount != 10 || rec.SuccessCount != 7 || rec.BlockedCount != 1 {
		t.Fatalf("计数映射错误（列序漂移？）: %d/%d/%d",
			rec.RecipientCount, rec.SuccessCount, rec.BlockedCount)
	}
	if rec.BillableCount != 7 || rec.ChargeCents != 70 {
		t.Fatalf("计费映射错误: billable=%d charge=%d", rec.BillableCount, rec.ChargeCents)
	}
	if !rec.CreatedAt.Equal(testTime) {
		t.Fatalf("created_at 映射错误: %v", rec.CreatedAt)
	}
	mustMet(t, mock)
}

// TestSQLListMessagesNoFilter 空过滤：CSV 与时间参数都传零值（nil 时间）。
func TestSQLListMessagesNoFilter(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSMSReadRepo(t, db)

	mock.ExpectQuery("SELECT COUNT(*) FROM sms_messages m WHERE m.user_id = ? AND (? = '' OR FIND_IN_SET(m.status, ?)) AND (? IS NULL OR m.created_at >= ?) AND (? IS NULL OR m.created_at <= ?)").
		WithArgs(uint64(508), "", "", sql.NullTime{}, sql.NullTime{}, sql.NullTime{}, sql.NullTime{}).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	mock.ExpectQuery("SELECT m.id, m.message_id, m.signature_id, m.signature_name_snapshot, m.template_id, t.name AS template_name, m.status, m.total_count, m.success_count, m.blocked_count, m.billable_count, m.balance_cost_cents, m.created_at FROM sms_messages m").
		WithArgs(uint64(508), "", "", sql.NullTime{}, sql.NullTime{}, sql.NullTime{}, sql.NullTime{}, int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(smsMessageRowColumns()))

	rows, total, err := repo.ListMessages(context.Background(), sms.MessageListQuery{UserID: 508, Limit: 20})
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if total != 0 || rows == nil || len(rows) != 0 {
		t.Fatalf("无数据必须返回非 nil 空切片，实际 total=%d rows=%#v", total, rows)
	}
	mustMet(t, mock)
}

// TestSQLListMessagesRejectsUnknownStatus 词表外的状态必须拒绝（防止 FIND_IN_SET 注入语义）。
func TestSQLListMessagesRejectsUnknownStatus(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newSMSReadRepo(t, db)

	_, _, err := repo.ListMessages(context.Background(), sms.MessageListQuery{
		UserID: 508, Statuses: []string{"failed,blocked"}, Limit: 20,
	})
	if err == nil {
		t.Fatal("含逗号的状态值必须被拒绝（FIND_IN_SET 会把它当成两个值）")
	}
}

// TestSQLGetMessageArgOrder 详情必须按 (id, userID) 传参。
func TestSQLGetMessageArgOrder(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSMSReadRepo(t, db)

	mock.ExpectQuery("SELECT m.id, m.message_id, m.signature_id, m.signature_name_snapshot, m.template_id, t.name AS template_name, m.status, m.total_count, m.success_count, m.blocked_count, m.billable_count, m.balance_cost_cents, m.created_at FROM sms_messages m LEFT JOIN sms_templates t ON t.id = m.template_id WHERE m.id = ? AND m.user_id = ?").
		WithArgs(uint64(101), uint64(508)).
		WillReturnRows(sqlmock.NewRows(smsMessageRowColumns()).AddRow(smsMessageRowValues()...))

	rec, err := repo.GetMessage(context.Background(), 508, 101)
	if err != nil {
		t.Fatalf("GetMessage: %v", err)
	}
	if rec.ID != 101 {
		t.Fatalf("主键映射错误: %+v", rec)
	}
	mustMet(t, mock)
}

// TestSQLGetMessageNotFound 无行必须返回域哨兵。
func TestSQLGetMessageNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSMSReadRepo(t, db)

	mock.ExpectQuery("SELECT m.id, m.message_id").
		WithArgs(uint64(999), uint64(508)).
		WillReturnRows(sqlmock.NewRows(smsMessageRowColumns()))

	if _, err := repo.GetMessage(context.Background(), 508, 999); !errors.Is(err, sms.ErrMessageNotFound) {
		t.Fatalf("无行应返回 ErrMessageNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLGetMessageNullTemplateID 直发正文批次（两个 ID 都为 NULL）必须映射为 nil。
func TestSQLGetMessageNullTemplateID(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSMSReadRepo(t, db)

	values := smsMessageRowValues()
	values[2] = nil // signature_id
	values[4] = nil // template_id
	values[5] = nil // template_name
	mock.ExpectQuery("SELECT m.id, m.message_id").
		WithArgs(uint64(102), uint64(508)).
		WillReturnRows(sqlmock.NewRows(smsMessageRowColumns()).AddRow(values...))

	rec, err := repo.GetMessage(context.Background(), 508, 102)
	if err != nil {
		t.Fatalf("GetMessage: %v", err)
	}
	if rec.SignatureID != nil || rec.TemplateID != nil || rec.TemplateName != nil {
		t.Fatalf("NULL ID / 模板名必须映射为 nil，实际 %+v", rec)
	}
	mustMet(t, mock)
}

// TestSQLGetMessageRejectsNegativeID 负的 BIGINT UNSIGNED 属于数据损坏，必须报错。
func TestSQLGetMessageRejectsNegativeID(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSMSReadRepo(t, db)

	values := smsMessageRowValues()
	values[4] = int64(-1) // template_id
	mock.ExpectQuery("SELECT m.id, m.message_id").
		WithArgs(uint64(103), uint64(508)).
		WillReturnRows(sqlmock.NewRows(smsMessageRowColumns()).AddRow(values...))

	if _, err := repo.GetMessage(context.Background(), 508, 103); err == nil {
		t.Fatal("负的 template_id 必须报错（-1 会静默变成 18446744073709551615）")
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 号码明细
// ─────────────────────────────────────────────────────────────

// TestSQLListRecipients 钉死列集（只有 masked）、排序、分页参数与扫描映射。
func TestSQLListRecipients(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSMSReadRepo(t, db)

	mock.ExpectQuery("SELECT COUNT(*) FROM sms_message_recipients WHERE batch_id = ?").
		WithArgs(uint64(101)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))
	mock.ExpectQuery("SELECT id, recipient_masked, status, reason_text, provider_code, billable_count FROM sms_message_recipients WHERE batch_id = ? ORDER BY seq ASC, id ASC LIMIT ? OFFSET ?").
		WithArgs(uint64(101), int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(smsRecipientRowColumns()).AddRow(
			uint64(9001), "138****1234", "success", "", "", uint16(2),
		))

	rows, total, err := repo.ListRecipients(context.Background(), 101, 20, 0)
	if err != nil {
		t.Fatalf("ListRecipients: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("total/len = %d/%d", total, len(rows))
	}
	rec := rows[0]
	if rec.ID != 9001 || rec.PhoneMasked != "138****1234" {
		t.Fatalf("主字段映射错误: %+v", rec)
	}
	if rec.Status != "success" || rec.BillableCount != 2 {
		t.Fatalf("状态/计费映射错误: %+v", rec)
	}
	mustMet(t, mock)
}

// TestSMSRecipientSQLNeverSelectsRawPhone 守卫：适配器里任何收件人查询都不得
// SELECT `recipient` 或 `recipient_hash`。
//
// 检查的是**代码里的 SQL 常量文本**：只在执行路径上测无法阻止「加一列但
// 不映射」的改动（测试仍绿，隐患已埋）。
//
// 只看 `SELECT` 与 `FROM` 之间的列集：表名 `sms_message_recipients` 自带
// "recipient" 前缀，把整条 SQL 拿去匹配会误判。WHERE 子句同理不在检查范围
// （本适配器的 WHERE 只有 batch_id）。
func TestSMSRecipientSQLNeverSelectsRawPhone(t *testing.T) {
	queries := map[string]string{
		"listRecipientsSQL":  listRecipientsSQL,
		"countRecipientsSQL": countRecipientsSQL,
		"recipientColumns":   recipientReadColumns,
	}
	for name, sqlText := range queries {
		cols := selectColumnsOf(t, name, sqlText)
		// 按逗号切列名，逐个精确比对：`recipient_masked` 允许，
		// `recipient` / `recipient_hash` 一律禁止。
		for _, col := range strings.Split(cols, ",") {
			// 去掉换行、AS 别名与空白，只留列表达式本身。
			norm := strings.ToLower(strings.Join(strings.Fields(col), " "))
			norm = strings.TrimSpace(strings.SplitN(norm, " as ", 2)[0])
			switch norm {
			case "recipient", "recipient_hash", "m.recipient", "m.recipient_hash",
				"r.recipient", "r.recipient_hash":
				t.Fatalf("%s 的列集含禁止列 %q：\n%s", name, norm, sqlText)
			}
		}
	}
}

// selectColumnsOf 取出 SQL 里 `SELECT` 与第一个 `FROM` 之间的列清单。
//
// 先把换行/连续空白压成单个空格再定位：常量里的 SQL 是多行拼接，
// `\nFROM` 与 `\n       provider_code` 都不是 `" FROM "`。
//
// 本适配器的查询在 FROM 前没有子查询，因此「第一个 FROM」就是安全边界。
// 若传入的是**裸列清单**常量（如 recipientReadColumns），整段即列集。
//
// 缺 SELECT 与 FROM 且非裸清单时直接 fail 而不是静默跳过——守卫失效比
// 误报更糟。
func selectColumnsOf(t *testing.T, name, sqlText string) string {
	t.Helper()
	flat := strings.Join(strings.Fields(sqlText), " ")
	upper := strings.ToUpper(flat)
	sel := strings.Index(upper, "SELECT ")
	if sel < 0 {
		// 裸列清单：不含任何子句关键字即视为整段列集。
		if strings.Contains(upper, " FROM ") {
			t.Fatalf("%s 有 FROM 但没有 SELECT，片段不完整：\n%s", name, sqlText)
		}
		return flat
	}
	rest := upper[sel+len("SELECT "):]
	from := strings.Index(rest, " FROM ")
	if from < 0 {
		t.Fatalf("%s 找不到 FROM 子句：\n%s", name, sqlText)
	}
	return flat[sel+len("SELECT ") : sel+len("SELECT ")+from]
}

// TestSMSMessageSQLNeverSelectsForbiddenColumns 守卫：批次查询不得出现敏感/内部列。
func TestSMSMessageSQLNeverSelectsForbiddenColumns(t *testing.T) {
	forbidden := []string{
		"request_snapshot_json", "provider_message_id", "content_rendered",
		"idempotency_key", "request_hash", "api_key_id", "ip_address",
		"trace_id", "error_message", "error_code", "settlement_status",
		"unit_price_cents", "consumed_count", "package_consumed",
	}
	queries := map[string]string{
		"listMessagesSQL":         listMessagesSQL,
		"countMessagesSQL":        countMessagesSQL,
		"getMessageSQL":           getMessageSQL,
		"messageReadColumns":      messageReadColumns,
		"aggregateByDaySQL":       aggregateByDaySQL,
		"aggregateByTemplateSQL":  aggregateByTemplateSQL,
		"aggregateBySignatureSQL": aggregateBySignatureSQL,
	}
	for name, sqlText := range queries {
		for _, bad := range forbidden {
			if strings.Contains(sqlText, bad) {
				t.Fatalf("%s 出现禁止列 %q：\n%s", name, bad, sqlText)
			}
		}
	}
}

// TestSMSMessageSQLAlwaysScopesUser 守卫：所有批次查询都必须带 user_id 收敛。
func TestSMSMessageSQLAlwaysScopesUser(t *testing.T) {
	for name, sqlText := range map[string]string{
		"listMessagesSQL":         listMessagesSQL,
		"countMessagesSQL":        countMessagesSQL,
		"getMessageSQL":           getMessageSQL,
		"aggregateByDaySQL":       aggregateByDaySQL,
		"aggregateByTemplateSQL":  aggregateByTemplateSQL,
		"aggregateBySignatureSQL": aggregateBySignatureSQL,
	} {
		if !strings.Contains(sqlText, "user_id = ?") {
			t.Fatalf("%s 缺少 user_id = ? 收敛条件：\n%s", name, sqlText)
		}
	}
}

// TestSMSPlatformTemplateSQLRequiresTripleCondition 平台模板查询必须三重条件齐全。
func TestSMSPlatformTemplateSQLRequiresTripleCondition(t *testing.T) {
	for _, cond := range []string{"is_platform = 1", "user_id = 0", "status = 'approved'"} {
		if !strings.Contains(listPlatformTemplatesSQL, cond) {
			t.Fatalf("平台模板查询缺少条件 %q：\n%s", cond, listPlatformTemplatesSQL)
		}
	}
}

// ─────────────────────────────────────────────────────────────
// 聚合
// ─────────────────────────────────────────────────────────────

// TestSQLAggregateByDay 按天聚合：SQL 形状 + 扫码映射。
func TestSQLAggregateByDay(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSMSReadRepo(t, db)

	mock.ExpectQuery("SELECT DATE_FORMAT(m.created_at, '%Y-%m-%d') AS bucket_key").
		WithArgs(uint64(508), testTime.Add(-24*time.Hour), testTime).
		WillReturnRows(sqlmock.NewRows([]string{
			"bucket_key", "total", "success", "failed", "blocked", "billable_count",
		}).AddRow("2026-11-18", int64(30), int64(25), int64(3), int64(2), int64(25)))

	rows, err := repo.AggregateMessages(context.Background(), sms.MessageAggregateQuery{
		UserID: 508, From: testTime.Add(-24 * time.Hour), To: testTime, GroupBy: sms.GroupByDay,
	})
	if err != nil {
		t.Fatalf("AggregateMessages: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("期望 1 个桶，实际 %d", len(rows))
	}
	b := rows[0]
	if b.Key != "2026-11-18" || b.Total != 30 || b.Success != 25 || b.Failed != 3 ||
		b.Blocked != 2 || b.BillableCount != 25 {
		t.Fatalf("聚合映射错误（列序漂移？）: %+v", b)
	}
	mustMet(t, mock)
}

// TestSQLAggregateByTemplateNullKey 模板聚合：NULL 模板必须归为空串 key（不是 "0"）。
func TestSQLAggregateByTemplateNullKey(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSMSReadRepo(t, db)

	if !strings.Contains(aggregateByTemplateSQL, "COALESCE(CAST(m.template_id AS CHAR), '')") {
		t.Fatalf("模板聚合必须 `COALESCE(CAST(...), '')`（顺序反了会把 NULL 变成 \"0\"）：\n%s",
			aggregateByTemplateSQL)
	}

	mock.ExpectQuery("COALESCE(CAST(m.template_id AS CHAR), '') AS bucket_key").
		WithArgs(uint64(508), testTime, testTime).
		WillReturnRows(sqlmock.NewRows([]string{
			"bucket_key", "total", "success", "failed", "blocked", "billable_count",
		}).AddRow("", int64(5), int64(5), int64(0), int64(0), int64(5)))

	rows, err := repo.AggregateMessages(context.Background(), sms.MessageAggregateQuery{
		UserID: 508, From: testTime, To: testTime, GroupBy: sms.GroupByTemplate,
	})
	if err != nil {
		t.Fatalf("AggregateMessages: %v", err)
	}
	if len(rows) != 1 || rows[0].Key != "" {
		t.Fatalf("NULL 模板必须归为空串 key，实际 %+v", rows)
	}
	mustMet(t, mock)
}

// TestSQLAggregateBySignature SQL 形状：签名聚合必须用签名列与签名排序。
func TestSQLAggregateBySignature(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSMSReadRepo(t, db)

	mock.ExpectQuery("COALESCE(CAST(m.signature_id AS CHAR), '') AS bucket_key").
		WithArgs(uint64(508), testTime, testTime).
		WillReturnRows(sqlmock.NewRows([]string{
			"bucket_key", "total", "success", "failed", "blocked", "billable_count",
		}).AddRow("7", int64(9), int64(9), int64(0), int64(0), int64(9)))

	rows, err := repo.AggregateMessages(context.Background(), sms.MessageAggregateQuery{
		UserID: 508, From: testTime, To: testTime, GroupBy: sms.GroupBySignature,
	})
	if err != nil {
		t.Fatalf("AggregateMessages: %v", err)
	}
	if len(rows) != 1 || rows[0].Key != "7" || rows[0].Total != 9 {
		t.Fatalf("签名聚合映射错误: %+v", rows)
	}
	mustMet(t, mock)
}

// TestSQLAggregatePropagatesError 聚合查询错误必须带上下文冒泡。
func TestSQLAggregatePropagatesError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSMSReadRepo(t, db)

	mock.ExpectQuery("SELECT DATE_FORMAT(m.created_at, '%Y-%m-%d') AS bucket_key").
		WithArgs(uint64(508), testTime, testTime).
		WillReturnError(errors.New("driver: bad connection"))

	_, err := repo.AggregateMessages(context.Background(), sms.MessageAggregateQuery{
		UserID: 508, From: testTime, To: testTime, GroupBy: sms.GroupByDay,
	})
	if err == nil || !strings.Contains(err.Error(), "聚合") {
		t.Fatalf("聚合错误必须带上下文冒泡，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestStatusCSVArg 状态 CSV 拼接的去重与空集行为。
func TestStatusCSVArg(t *testing.T) {
	cases := []struct {
		name    string
		in      []string
		want    string
		wantErr bool
	}{
		{"空集合", nil, "", false},
		{"单值", []string{"failed"}, "failed", false},
		{"多值保序", []string{"failed", "blocked", "unknown"}, "failed,blocked,unknown", false},
		{"去重", []string{"failed", "failed", "blocked"}, "failed,blocked", false},
		{"词表外", []string{"queued"}, "", true},
		{"含逗号", []string{"failed,blocked"}, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := statusCSVArg(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("期望错误，实际 %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("statusCSVArg: %v", err)
			}
			if got != tc.want {
				t.Fatalf("CSV = %q，期望 %q", got, tc.want)
			}
		})
	}
}
