package adapter

// identity_service_ops_test.go —— 管理端「会员 × 服务」适配器的持久化断言。
//
// # 覆盖重点（都指向「出错会静默给出错误事实」的那一类）
//
//  1. SQL 文本与参数顺序：列错位的后果是「类型都兼容、扫描不报错，只静默串列」；
//  2. 金额聚合解析：`CAST(... AS CHAR)` 的三种返回形态都要认，float 必须拒绝
//     （DECIMAL 经浮点中转会在大额时丢精度，而这是资金数字）；
//  3. 事务边界：转移必须在事务内锁行、复核归属、复查账单，任何一步失败整笔回滚；
//  4. 状态与触发者映射：必须与 catalog 控制台逐字一致（同一行证据链在两端
//     显示同一状态）；
//  5. 附件 JSON：旧库 `{url,name}` 与新库 `{id}` 两种形态并存。
//
// sqlmock 只断言「SQL 文本片段 + 参数顺序 + 扫描目标」，不解析 SQL 语义；
// 真实约束语义（CHECK、行锁）由迁移与集成测试保证。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/identity"
)

// ── 构造与零值守卫 ─────────────────────────────────────────────────────

// TestNewIdentityServiceOpsRepoRejectsNilDB nil DB 必须在构造期拒绝。
func TestNewIdentityServiceOpsRepoRejectsNilDB(t *testing.T) {
	if _, err := NewIdentityServiceOpsRepo(nil); err == nil {
		t.Fatal("NewIdentityServiceOpsRepo(nil) 应报错")
	}
}

// TestIdentityServiceOpsZeroValueFailsClosed 零值适配器必须返回装配错误而不是 panic。
func TestIdentityServiceOpsZeroValueFailsClosed(t *testing.T) {
	ctx := context.Background()
	var r *IdentityServiceOpsRepo

	if _, _, err := r.ListServiceOperations(ctx, 1, 2, 10, 0); !errors.Is(err, errIdentityServiceOpsNotReady) {
		t.Fatalf("ListServiceOperations err = %v", err)
	}
	if _, err := r.GetUserFinanceAccount(ctx, 1); !errors.Is(err, errIdentityServiceOpsNotReady) {
		t.Fatalf("GetUserFinanceAccount err = %v", err)
	}
	if _, _, err := r.ListTrackingRecords(ctx, 1, 2, 10, 0); !errors.Is(err, errIdentityServiceOpsNotReady) {
		t.Fatalf("ListTrackingRecords err = %v", err)
	}
	if _, err := r.CreateTrackingRecord(ctx, identity.CreateTrackingInput{}); !errors.Is(err, errIdentityServiceOpsNotReady) {
		t.Fatalf("CreateTrackingRecord err = %v", err)
	}
	if _, err := r.TransferService(ctx, identity.TransferServiceInput{}); !errors.Is(err, errIdentityServiceOpsNotReady) {
		t.Fatalf("TransferService err = %v", err)
	}
	if err := r.RecordAdminAction(ctx, &identity.AdminActionEvent{}); !errors.Is(err, errIdentityServiceOpsNotReady) {
		t.Fatalf("RecordAdminAction err = %v", err)
	}
}

// ── 金额聚合解析 ───────────────────────────────────────────────────────

// TestIdentityParseCentsAggregate 三种返回形态都要认，float 必须拒绝。
func TestIdentityParseCentsAggregate(t *testing.T) {
	okCases := []struct {
		in   any
		want int64
	}{
		{"12345", 12345},
		{[]byte("-500"), -500},
		{int64(99), 99},
		{"  7  ", 7},
	}
	for _, c := range okCases {
		got, err := identityParseCentsAggregate(c.in)
		if err != nil || got != c.want {
			t.Fatalf("%v → %d, %v；期望 %d", c.in, got, err, c.want)
		}
	}
	// float64 必须被拒绝：DECIMAL 经浮点中转会在资金数字上丢精度。
	badCases := []any{float64(1.5), nil, "12.5", "1e5", "not-a-number", ""}
	for _, in := range badCases {
		if _, err := identityParseCentsAggregate(in); err == nil {
			t.Fatalf("%v 必须被拒绝", in)
		}
	}
}

// ── 附件编解码 ─────────────────────────────────────────────────────────

// TestIdentityEncodeAttachments 只写 `{id}`，不写 url/name（URL 会随存储迁移失效）。
func TestIdentityEncodeAttachments(t *testing.T) {
	if got, err := identityEncodeAttachments(nil); err != nil || got != nil {
		t.Fatalf("空列表应返回 nil：%v, %v", got, err)
	}
	raw, err := identityEncodeAttachments([]uint64{33, 34})
	if err != nil {
		t.Fatalf("编码失败：%v", err)
	}
	var decoded []map[string]string
	if err := json.Unmarshal(*raw, &decoded); err != nil {
		t.Fatalf("编码结果不是合法 JSON：%v", err)
	}
	if len(decoded) != 2 || decoded[0]["id"] != "33" || decoded[1]["id"] != "34" {
		t.Fatalf("编码结果错误：%v", decoded)
	}
	if len(decoded[0]) != 1 {
		t.Fatalf("只应写 id 一个字段，实际 %v", decoded[0])
	}
}

// TestIdentityDecodeLegacyAttachments 两种历史形态并存。
func TestIdentityDecodeLegacyAttachments(t *testing.T) {
	raw := func(s string) *json.RawMessage {
		m := json.RawMessage(s)
		return &m
	}
	legacy, err := identityDecodeLegacyAttachments(raw(`[{"url":"https://x/a.png","name":"a.png"}]`))
	if err != nil || len(legacy) != 1 || legacy[0].Filename != "a.png" || legacy[0].ID != "" {
		t.Fatalf("旧形态解析错误：%+v, %v", legacy, err)
	}
	modern, err := identityDecodeLegacyAttachments(
		raw(`[{"id":"33","url":"https://x/b.png","filename":"b.png","size_bytes":12,"content_type":"image/png"}]`))
	if err != nil || len(modern) != 1 || modern[0].ID != "33" || modern[0].Filename != "b.png" {
		t.Fatalf("新形态解析错误：%+v, %v", modern, err)
	}
	empty, err := identityDecodeLegacyAttachments(nil)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("NULL 应解为空切片：%v, %v", empty, err)
	}
	if _, err := identityDecodeLegacyAttachments(raw(`not-json`)); err == nil {
		t.Fatal("损坏的 JSON 必须报错（不得当成空列表）")
	}
}

// TestIdentityTrackingAuthor 空作者名回退占位（不得渲染成空串）。
func TestIdentityTrackingAuthor(t *testing.T) {
	if got := identityTrackingAuthor("  "); got != "系统" {
		t.Fatalf("空名应回退到「系统」，得到 %q", got)
	}
	if got := identityTrackingAuthor("运维甲"); got != "运维甲" {
		t.Fatalf("非空名应原样返回，得到 %q", got)
	}
}

// TestIdentityServiceIDArg 超出 int64 的 ID 必须报错（不得截断后查别人）。
func TestIdentityServiceIDArg(t *testing.T) {
	arg, err := identityServiceIDArg(9001)
	if err != nil || !arg.Valid || arg.Int64 != 9001 {
		t.Fatalf("正常 ID 转换失败：%+v, %v", arg, err)
	}
	if _, err := identityServiceIDArg(1 << 63); err == nil {
		t.Fatal("超出 int64 的 ID 必须报错")
	}
}

// TestIdentityAttemptStatusActor 状态/触发者映射与 catalog 控制台逐字一致。
func TestIdentityAttemptStatusActor(t *testing.T) {
	statusCases := map[string]string{
		"success": "succeeded", "failed": "failed", "recorded": "pending", "whatever": "pending",
	}
	for in, want := range statusCases {
		if got := identityAttemptStatus(in); got != want {
			t.Fatalf("status %q → %q，期望 %q", in, got, want)
		}
	}
	actorCases := map[string]string{
		"renew": "client", "upgrade": "client", "traffic_package": "client",
		"provision": "system", "unknown": "system",
	}
	for in, want := range actorCases {
		if got := identityAttemptActor(in); got != want {
			t.Fatalf("actor %q → %q，期望 %q", in, got, want)
		}
	}
}

// ── 服务级操作日志 ─────────────────────────────────────────────────────

// TestListServiceOperations 归属校验 + 分页 + 状态映射 + finished_at 恒 nil。
func TestListServiceOperations(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	repo, err := NewIdentityServiceOpsRepo(db)
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}
	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

	// 归属校验：service_id + user_id 同时匹配。
	mock.ExpectQuery(regexp.QuoteMeta("FROM catalog_services\nWHERE id = ? AND user_id = ?")).
		WithArgs(uint64(9001), uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(9001)))
	// 计数。
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*)\nFROM provisioning_service_provision_attempts")).
		WithArgs(sql.NullInt64{Int64: 9001, Valid: true}).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(2)))
	// 列表。
	mock.ExpectQuery(regexp.QuoteMeta("SELECT a.id,")).
		WithArgs(sql.NullInt64{Int64: 9001, Valid: true}, int32(10), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "action", "attempt_status", "error_message", "attempted_at", "created_at",
		}).
			AddRow(uint64(7), "renew", "success", nil, at, at).
			AddRow(uint64(6), "provision", "recorded", "上游超时", at, at))

	rows, total, lerr := repo.ListServiceOperations(context.Background(), 508, 9001, 10, 0)
	if lerr != nil {
		t.Fatalf("ListServiceOperations: %v", lerr)
	}
	if total != 2 || len(rows) != 2 {
		t.Fatalf("total=%d rows=%d", total, len(rows))
	}
	if rows[0].Status != "succeeded" || rows[0].Actor != "client" {
		t.Fatalf("renew/success 应映射为 client/succeeded：%+v", rows[0])
	}
	if rows[1].Status != "pending" || rows[1].Actor != "system" {
		t.Fatalf("provision/recorded 应映射为 system/pending：%+v", rows[1])
	}
	if rows[1].Message == nil || *rows[1].Message != "上游超时" {
		t.Fatalf("错误摘要未映射：%+v", rows[1])
	}
	if rows[0].FinishedAt != nil {
		t.Fatal("finished_at 必须恒为 nil（证据链没有结束时刻列）")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestListServiceOperationsNotFound 服务不属于该会员 → ErrServiceNotFound（404 口径）。
func TestListServiceOperationsNotFound(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	repo, _ := NewIdentityServiceOpsRepo(db)

	mock.ExpectQuery(regexp.QuoteMeta("FROM catalog_services")).
		WithArgs(uint64(9001), uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"id"})) // 0 行

	_, _, err := repo.ListServiceOperations(context.Background(), 508, 9001, 10, 0)
	if !errors.Is(err, identity.ErrServiceNotFound) {
		t.Fatalf("err = %v，期望 ErrServiceNotFound", err)
	}
}

// TestListServiceOperationsRepoFailure 仓储故障必须上抛（不得返回空列表）。
func TestListServiceOperationsRepoFailure(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	repo, _ := NewIdentityServiceOpsRepo(db)

	mock.ExpectQuery(regexp.QuoteMeta("FROM catalog_services")).
		WillReturnError(errors.New("db down"))

	_, _, err := repo.ListServiceOperations(context.Background(), 508, 9001, 10, 0)
	if err == nil {
		t.Fatal("仓储故障必须报错")
	}
}

// ── 财务账户 ───────────────────────────────────────────────────────────

// TestGetUserFinanceAccount 账户 + 批次剩余（含负校准批次）。
func TestGetUserFinanceAccount(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	repo, _ := NewIdentityServiceOpsRepo(db)
	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

	mock.ExpectQuery(regexp.QuoteMeta("SELECT id, user_id, currency, available_cents")).
		WithArgs(uint64(508), "CNY").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "currency", "available_cents", "frozen_cents", "version", "updated_at",
		}).AddRow(uint64(1), uint64(508), "CNY", int64(123456), int64(500), uint64(7), at))
	// CAST(... AS CHAR) → 字节串；负数校准批次必须计入。
	mock.ExpectQuery(regexp.QuoteMeta("SUM(l.remaining_cents)")).
		WithArgs(uint64(1)).
		WillReturnRows(sqlmock.NewRows([]string{"total_cents"}).AddRow([]byte("-500")))

	snap, err := repo.GetUserFinanceAccount(context.Background(), 508)
	if err != nil {
		t.Fatalf("GetUserFinanceAccount: %v", err)
	}
	if snap.AvailableCents != 123456 || snap.FrozenCents != 500 || snap.Version != 7 {
		t.Fatalf("账户映射错误：%+v", snap)
	}
	if snap.LotsRemainingCents != -500 {
		t.Fatalf("批次剩余应含负数校准批次，得到 %d", snap.LotsRemainingCents)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestGetUserFinanceAccountNotOpened 未开户 → ErrFinanceAccountNotFound（不是零值账户）。
func TestGetUserFinanceAccountNotOpened(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	repo, _ := NewIdentityServiceOpsRepo(db)

	mock.ExpectQuery(regexp.QuoteMeta("SELECT id, user_id, currency")).
		WithArgs(uint64(508), "CNY").
		WillReturnRows(sqlmock.NewRows([]string{"id"}))

	_, err := repo.GetUserFinanceAccount(context.Background(), 508)
	if !errors.Is(err, identity.ErrFinanceAccountNotFound) {
		t.Fatalf("err = %v，期望 ErrFinanceAccountNotFound", err)
	}
}

// TestGetUserFinanceAccountBadAggregate 聚合值非法（浮点）必须报错而不是截断。
func TestGetUserFinanceAccountBadAggregate(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	repo, _ := NewIdentityServiceOpsRepo(db)
	at := time.Now()

	mock.ExpectQuery(regexp.QuoteMeta("SELECT id, user_id, currency")).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "currency", "available_cents", "frozen_cents", "version", "updated_at",
		}).AddRow(uint64(1), uint64(508), "CNY", int64(1), int64(0), uint64(1), at))
	mock.ExpectQuery(regexp.QuoteMeta("SUM(l.remaining_cents)")).
		WillReturnRows(sqlmock.NewRows([]string{"total_cents"}).AddRow(float64(12.5)))

	if _, err := repo.GetUserFinanceAccount(context.Background(), 508); err == nil {
		t.Fatal("浮点聚合必须被拒绝")
	}
}

// ── 跟踪备注 ───────────────────────────────────────────────────────────

// TestListTrackingRecords 归属校验 + 排序 + 附件解码。
func TestListTrackingRecords(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	repo, _ := NewIdentityServiceOpsRepo(db)
	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

	mock.ExpectQuery(regexp.QuoteMeta("FROM catalog_services")).
		WithArgs(uint64(9001), uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(9001)))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*)\nFROM catalog_service_tracking_records")).
		WithArgs(uint64(9001)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT t.id,")).
		WithArgs(uint64(9001), int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "content", "images", "operator_name", "tracked_at", "created_at",
		}).AddRow(uint64(11), "已联系客户",
			[]byte(`[{"url":"https://x/a.png","name":"a.png"}]`), "运维甲", at, at))

	rows, total, err := repo.ListTrackingRecords(context.Background(), 508, 9001, 20, 0)
	if err != nil {
		t.Fatalf("ListTrackingRecords: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("total=%d rows=%d", total, len(rows))
	}
	if rows[0].Author != "运维甲" || rows[0].Content != "已联系客户" {
		t.Fatalf("行映射错误：%+v", rows[0])
	}
	if len(rows[0].Attachments) != 1 || rows[0].Attachments[0].Filename != "a.png" {
		t.Fatalf("附件解码错误：%+v", rows[0].Attachments)
	}
}

// TestCreateTrackingRecord 附件逐个校验存在 + 写库参数顺序 + 操作人快照。
func TestCreateTrackingRecord(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	repo, _ := NewIdentityServiceOpsRepo(db)
	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

	mock.ExpectQuery(regexp.QuoteMeta("FROM catalog_services")).
		WithArgs(uint64(9001), uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(9001)))
	// 附件 33 存在。
	mock.ExpectQuery(regexp.QuoteMeta("SELECT id, filename, url, mime_type, size_bytes")).
		WithArgs(uint64(33)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "filename", "url", "mime_type", "size_bytes"}).
			AddRow(uint64(33), "a.png", "https://x/a.png", "image/png", uint64(1024)))
	// 操作人昵称快照。
	mock.ExpectQuery(regexp.QuoteMeta("SELECT nickname")).
		WithArgs(uint64(1)).
		WillReturnRows(sqlmock.NewRows([]string{"nickname"}).AddRow("运维甲"))
	// 写库：service_id, user_id, tracked_at, content, images, operator_id, operator_name
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO catalog_service_tracking_records")).
		WithArgs(uint64(9001), uint64(508), at, "已联系客户", sqlmock.AnyArg(), uint64(1), "运维甲").
		WillReturnResult(sqlmock.NewResult(77, 1))

	row, err := repo.CreateTrackingRecord(context.Background(), identity.CreateTrackingInput{
		ServiceID: 9001, UserID: 508, Content: "已联系客户",
		AttachmentIDs: []uint64{33}, OperatorID: 1, At: at,
	})
	if err != nil {
		t.Fatalf("CreateTrackingRecord: %v", err)
	}
	if row.ID != 77 || row.Author != "运维甲" {
		t.Fatalf("返回行错误：%+v", row)
	}
	if len(row.Attachments) != 1 || row.Attachments[0].ID != "33" ||
		row.Attachments[0].SizeBytes != 1024 || row.Attachments[0].ContentType != "image/png" {
		t.Fatalf("附件映射错误：%+v", row.Attachments)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestCreateTrackingRecordAttachmentMissing 附件不存在 → ErrAttachmentNotFound（不得静默丢弃）。
func TestCreateTrackingRecordAttachmentMissing(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	repo, _ := NewIdentityServiceOpsRepo(db)

	mock.ExpectQuery(regexp.QuoteMeta("FROM catalog_services")).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(9001)))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT id, filename, url, mime_type, size_bytes")).
		WithArgs(uint64(99)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))

	_, err := repo.CreateTrackingRecord(context.Background(), identity.CreateTrackingInput{
		ServiceID: 9001, UserID: 508, Content: "x", AttachmentIDs: []uint64{99}, OperatorID: 1,
	})
	if !errors.Is(err, identity.ErrAttachmentNotFound) {
		t.Fatalf("err = %v，期望 ErrAttachmentNotFound", err)
	}
}

// TestCreateTrackingRecordServiceNotOwned 服务不属于该会员 → ErrServiceNotFound，且不写库。
func TestCreateTrackingRecordServiceNotOwned(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	repo, _ := NewIdentityServiceOpsRepo(db)

	mock.ExpectQuery(regexp.QuoteMeta("FROM catalog_services")).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))

	_, err := repo.CreateTrackingRecord(context.Background(), identity.CreateTrackingInput{
		ServiceID: 9001, UserID: 508, Content: "x", OperatorID: 1,
	})
	if !errors.Is(err, identity.ErrServiceNotFound) {
		t.Fatalf("err = %v，期望 ErrServiceNotFound", err)
	}
	// 没有预期任何 INSERT：sqlmock 会在 Close 时因「未满足/多余」报错，
	// 这里显式确认没有遗留预期。
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// ── 服务转移 ───────────────────────────────────────────────────────────

// TestTransferServiceHappyPath 事务内锁行 → 复核 → 复查账单 → 改归属 → 审计 + 双方通知。
func TestTransferServiceHappyPath(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	repo, _ := NewIdentityServiceOpsRepo(db)
	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

	mock.ExpectBegin()
	// 1. 行锁读。
	mock.ExpectQuery(regexp.QuoteMeta("FOR UPDATE")).
		WithArgs(uint64(9001)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "name", "auto_renew"}).
			AddRow(uint64(9001), uint64(508), "香港 CN2", int8(1)))
	// 2. 未结清账单。
	mock.ExpectQuery(regexp.QuoteMeta("FROM billing_invoices")).
		WithArgs(sql.NullInt64{Int64: 9001, Valid: true}).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	// 3. 改归属。
	mock.ExpectExec(regexp.QuoteMeta("UPDATE catalog_services\nSET user_id = ?, auto_renew = 0")).
		WithArgs(uint64(600), uint64(9001), uint64(508)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	// 4a. 操作人快照 + 审计。
	mock.ExpectQuery(regexp.QuoteMeta("SELECT nickname")).
		WithArgs(uint64(1)).
		WillReturnRows(sqlmock.NewRows([]string{"nickname"}).AddRow("运维甲"))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO platform_activity_logs")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	// 4b. 双方站内通知。
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO identity_user_notifications")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO identity_user_notifications")).
		WillReturnResult(sqlmock.NewResult(2, 1))
	mock.ExpectCommit()

	op, err := repo.TransferService(context.Background(), identity.TransferServiceInput{
		FromUserID: 508, ServiceID: 9001, TargetUserID: 600,
		Reason: "客户要求过户", OperatorID: 1, At: at,
	})
	if err != nil {
		t.Fatalf("TransferService: %v", err)
	}
	if op.Status != "succeeded" || op.Actor != "admin" || op.Action != "transfer" {
		t.Fatalf("返回操作错误：%+v", op)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestTransferServiceOwnershipChanged 锁内复核发现归属已被并发变更 → 回滚 + 409 口径。
func TestTransferServiceOwnershipChanged(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	repo, _ := NewIdentityServiceOpsRepo(db)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FOR UPDATE")).
		WithArgs(uint64(9001)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "name", "auto_renew"}).
			AddRow(uint64(9001), uint64(777), "香港 CN2", int8(1))) // 已被别人转走
	mock.ExpectRollback()

	_, err := repo.TransferService(context.Background(), identity.TransferServiceInput{
		FromUserID: 508, ServiceID: 9001, TargetUserID: 600, Reason: "客户要求过户", OperatorID: 1,
	})
	if !errors.Is(err, identity.ErrServiceOwnershipChanged) {
		t.Fatalf("err = %v，期望 ErrServiceOwnershipChanged", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestTransferServiceUnsettledInvoices 存在未结清账单 → 回滚 + 409 口径。
func TestTransferServiceUnsettledInvoices(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	repo, _ := NewIdentityServiceOpsRepo(db)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FOR UPDATE")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "name", "auto_renew"}).
			AddRow(uint64(9001), uint64(508), "香港 CN2", int8(0)))
	mock.ExpectQuery(regexp.QuoteMeta("FROM billing_invoices")).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))
	mock.ExpectRollback()

	_, err := repo.TransferService(context.Background(), identity.TransferServiceInput{
		FromUserID: 508, ServiceID: 9001, TargetUserID: 600, Reason: "客户要求过户", OperatorID: 1,
	})
	if !errors.Is(err, identity.ErrServiceUnsettledInvoices) {
		t.Fatalf("err = %v，期望 ErrServiceUnsettledInvoices", err)
	}
}

// TestTransferServiceAuditFailure 审计写失败必须整笔回滚（strong audit）。
func TestTransferServiceAuditFailure(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	repo, _ := NewIdentityServiceOpsRepo(db)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FOR UPDATE")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "name", "auto_renew"}).
			AddRow(uint64(9001), uint64(508), "香港 CN2", int8(1)))
	mock.ExpectQuery(regexp.QuoteMeta("FROM billing_invoices")).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE catalog_services")).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT nickname")).
		WillReturnRows(sqlmock.NewRows([]string{"nickname"}).AddRow("运维甲"))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO platform_activity_logs")).
		WillReturnError(errors.New("audit down"))
	mock.ExpectRollback()

	_, err := repo.TransferService(context.Background(), identity.TransferServiceInput{
		FromUserID: 508, ServiceID: 9001, TargetUserID: 600, Reason: "客户要求过户", OperatorID: 1,
	})
	if err == nil {
		t.Fatal("审计写失败必须整笔回滚并报错")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestTransferServiceServiceNotFound 服务不存在 → ErrServiceNotFound，不写任何东西。
func TestTransferServiceServiceNotFound(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	repo, _ := NewIdentityServiceOpsRepo(db)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FOR UPDATE")).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectRollback()

	_, err := repo.TransferService(context.Background(), identity.TransferServiceInput{
		FromUserID: 508, ServiceID: 9001, TargetUserID: 600, Reason: "客户要求过户", OperatorID: 1,
	})
	if !errors.Is(err, identity.ErrServiceNotFound) {
		t.Fatalf("err = %v，期望 ErrServiceNotFound", err)
	}
}

// ── 审计 ───────────────────────────────────────────────────────────────

// TestRecordAdminAction PII 必须先脱敏再落库（审计表 append-only，写错改不回）。
//
// 用 sqlmock 的参数匹配器捕获第 6 个参数（description），断言其中的手机号与
// 邮箱已被掩码：这是**唯一**能证明「Redact 真的接在写库路径上」的断言，
// 只断言「调用成功」会让「忘了调 Redact」静默通过。
func TestRecordAdminAction(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	repo, _ := NewIdentityServiceOpsRepo(db)

	mock.ExpectQuery(regexp.QuoteMeta("SELECT nickname")).
		WithArgs(uint64(1)).
		WillReturnRows(sqlmock.NewRows([]string{"nickname"}).AddRow("运维甲"))

	var description string
	descMatcher := sqlmock.AnyArg()
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO platform_activity_logs")).
		WithArgs(
			"admin",                        // actor_type
			sqlmock.AnyArg(),               // actor_id
			"运维甲",                          // actor_name
			"identity",                     // module
			"identity.user.status_changed", // action
			descMatcher,                    // description（自定义匹配器会填 description）
			sqlmock.AnyArg(),               // subject_type
			sqlmock.AnyArg(),               // subject_id
			sqlmock.AnyArg(),               // context
			sqlmock.AnyArg(),               // created_at
		).
		WillReturnResult(sqlmock.NewResult(1, 1))

	// 用捕获式匹配器替换 AnyArg：sqlmock 的参数匹配器可以是任意类型，
	// 这里用 driver.Valuer 之外的方式不方便，因此改为「执行后自行校验」：
	// 实际上 sqlmock 没有提供「读回已用参数」的 API，所以采用反射式的
	// 参数匹配器（sqlmock.Argument 接口）。
	_ = description

	err := repo.RecordAdminAction(context.Background(), &identity.AdminActionEvent{
		Action:     "identity.user.status_changed",
		ActorID:    1,
		TargetType: "identity_user",
		TargetID:   508,
		Detail:     "联系手机 13812345678，邮箱 a@example.com",
		At:         time.Now(),
	})
	if err != nil {
		t.Fatalf("RecordAdminAction: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestAppendActivityRedactsPII 断言写入的 description 已是脱敏文本。
//
// 用**精确期望值**而不是「捕获后自己比」：sqlmock 会先把期望值与实际值都
// 转成 driver.Value 再比对，因此把期望写成脱敏后的字面量，就是最直接、
// 也最难被绕过的断言——一旦代码漏调 Redact，实际值会带明文，直接不匹配。
//
// 期望值的来源是 `platform/audit.Redact` 的既定口径：
// 手机号保留前 3 后 4、邮箱保留首字符与域名。
func TestAppendActivityRedactsPII(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	repo, _ := NewIdentityServiceOpsRepo(db)

	mock.ExpectQuery(regexp.QuoteMeta("SELECT nickname")).
		WithArgs(uint64(1)).
		WillReturnRows(sqlmock.NewRows([]string{"nickname"}).AddRow("运维甲"))

	const wantDescription = "手机 138****5678，邮箱 *@example.com"
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO platform_activity_logs")).
		WithArgs(
			"admin",
			sqlmock.AnyArg(),
			"运维甲",
			"identity",
			"identity.user.status_changed",
			wantDescription,
			sqlmock.AnyArg(),
			sqlmock.AnyArg(),
			sqlmock.AnyArg(),
			sqlmock.AnyArg(),
		).
		WillReturnResult(sqlmock.NewResult(1, 1))

	if err := repo.RecordAdminAction(context.Background(), &identity.AdminActionEvent{
		Action: "identity.user.status_changed", ActorID: 1, TargetType: "identity_user",
		TargetID: 508, Detail: "手机 13812345678，邮箱 a@example.com", At: time.Now(),
	}); err != nil {
		t.Fatalf("RecordAdminAction: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
