package adapter

// 批量刷新服务状态适配器的 SQL 执行测试。
//
// 断言对象是**接缝**（适配器 ↔ database/sql）：SQL 片段 + 参数顺序 +
// 扫描目标。这块最容易「静默出错」的地方：
//
//  1. **归属校验漏 user_id 条件**：只按 id 查会让运营能刷新**别人的**服务
//     （越权），而日志里完全看不出来；
//  2. **把「不属于」当故障**：sql.ErrNoRows 若被当成 DB 错误返回，
//     运营会看到 500 而不是「这 3 个 ID 不属于该会员」；
//  3. **去重键查错状态**：查未完成任务时漏掉 `status IN ('pending','running')`，
//     已完成的旧任务会被复用，运营点刷新后拿到一个早就结束的任务 ID；
//  4. **payload 参数顺序错位**：kind / payload / dedupe_key / creator_type /
//     creator_id 五列互换后类型大多兼容（除 payload 是 []byte），
//     写进库里的内容是错的但不会报错；
//  5. **插入撞唯一键被当成 500**：并发下第二次点击会失败，而正确行为是
//     回查并复用既有任务。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/identity"
)

// 固定时刻：断言 payload 里的 requested_at 用的是应用层时钟。
var refreshAt = time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

// assertOwnedSQLFragment 是归属校验语句的片段。
const assertOwnedSQLFragment = `SELECT id
FROM catalog_services
WHERE id = ? AND user_id = ?`

// findActiveRefreshSQLFragment 是「查未完成同键任务」的片段。
const findActiveRefreshSQLFragment = `SELECT id
FROM platform_background_tasks
WHERE kind = ? AND dedupe_key = ? AND status IN ('pending','running')
LIMIT 1`

// insertRefreshSQLFragment 是插入任务的片段（列顺序是断言重点）。
const insertRefreshSQLFragment = `INSERT INTO platform_background_tasks
  (kind, payload_json, dedupe_key, created_by_type, created_by_id)
VALUES (?, ?, ?, ?, ?)`

// TestSQLAssertServicesOwnedBy 混合情形：两个属于、一个不属于。
func TestSQLAssertServicesOwnedBy(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityServiceStatusRefreshRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(assertOwnedSQLFragment).
		WithArgs(uint64(11), uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(11)))
	mock.ExpectQuery(assertOwnedSQLFragment).
		WithArgs(uint64(99), uint64(508)).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(assertOwnedSQLFragment).
		WithArgs(uint64(12), uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(12)))

	notOwned, err := repo.AssertServicesOwnedBy(context.Background(), 508, []uint64{11, 99, 12})
	if err != nil {
		t.Fatalf("AssertServicesOwnedBy: %v", err)
	}
	mustMet(t, mock)
	if len(notOwned) != 1 || notOwned[0] != 99 {
		t.Errorf("应只有 99 不属于该会员，实际 %v", notOwned)
	}
}

// TestSQLAssertServicesOwnedByDBError 数据库故障必须冒泡（不是当成「不属于」）。
func TestSQLAssertServicesOwnedByDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityServiceStatusRefreshRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(assertOwnedSQLFragment).
		WillReturnError(errors.New("connection refused"))
	if _, err := repo.AssertServicesOwnedBy(context.Background(), 508, []uint64{11}); err == nil {
		t.Fatal("DB 故障应冒泡（不得当成「不属于该会员」）")
	}
}

// TestSQLAssertServicesOwnedByRejectsZeroUser 会员 ID 为 0 必须入口拒绝。
func TestSQLAssertServicesOwnedByRejectsZeroUser(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityServiceStatusRefreshRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AssertServicesOwnedBy(context.Background(), 0, []uint64{11}); err == nil {
		t.Fatal("userID=0 应被拒绝")
	}
	mustMet(t, mock)
}

// TestSQLEnqueueNewTask 首次登记：查无 → 插入 → 返回新 ID + created=true。
func TestSQLEnqueueNewTask(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityServiceStatusRefreshRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	const key = "abcdef0123456789abcdef0123456789"
	mock.ExpectQuery(findActiveRefreshSQLFragment).
		WithArgs("service_status_refresh", key).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectExec(insertRefreshSQLFragment).
		WithArgs("service_status_refresh", sqlmock.AnyArg(), key, "admin",
			sql.NullInt64{Int64: 1, Valid: true}).
		WillReturnResult(sqlmock.NewResult(77, 1))

	id, created, err := repo.Enqueue(context.Background(), identity.ServiceStatusRefreshInput{
		UserID: 508, ServiceIDs: []uint64{11, 12}, AdminID: 1,
		DedupeKey: key, At: refreshAt,
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	mustMet(t, mock)
	if id != 77 || !created {
		t.Errorf("期望 id=77 created=true，实际 %d/%v", id, created)
	}
}

// TestSQLEnqueueReusesActiveTask 已有未完成任务 → 复用，不插入。
func TestSQLEnqueueReusesActiveTask(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityServiceStatusRefreshRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	const key = "abcdef0123456789abcdef0123456789"
	mock.ExpectQuery(findActiveRefreshSQLFragment).
		WithArgs("service_status_refresh", key).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(55)))

	id, created, err := repo.Enqueue(context.Background(), identity.ServiceStatusRefreshInput{
		UserID: 508, ServiceIDs: []uint64{11}, AdminID: 1,
		DedupeKey: key, At: refreshAt,
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	mustMet(t, mock)
	if id != 55 || created {
		t.Errorf("期望复用 id=55 created=false，实际 %d/%v", id, created)
	}
}

// TestSQLEnqueueDuplicateRetries 插入撞唯一键 → 回查并复用（不是 500）。
func TestSQLEnqueueDuplicateRetries(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityServiceStatusRefreshRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	const key = "abcdef0123456789abcdef0123456789"
	mock.ExpectQuery(findActiveRefreshSQLFragment).
		WithArgs("service_status_refresh", key).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectExec(insertRefreshSQLFragment).
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry"})
	mock.ExpectQuery(findActiveRefreshSQLFragment).
		WithArgs("service_status_refresh", key).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(88)))

	id, created, err := repo.Enqueue(context.Background(), identity.ServiceStatusRefreshInput{
		UserID: 508, ServiceIDs: []uint64{11}, AdminID: 1,
		DedupeKey: key, At: refreshAt,
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	mustMet(t, mock)
	if id != 88 || created {
		t.Errorf("并发冲突后应复用 id=88，实际 %d/%v", id, created)
	}
}

// TestSQLEnqueueDuplicateVanished 撞键后回查落空 → 报错（不能返回 0）。
func TestSQLEnqueueDuplicateVanished(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityServiceStatusRefreshRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	const key = "abcdef0123456789abcdef0123456789"
	mock.ExpectQuery(findActiveRefreshSQLFragment).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectExec(insertRefreshSQLFragment).
		WillReturnError(&mysql.MySQLError{Number: 1062})
	mock.ExpectQuery(findActiveRefreshSQLFragment).
		WillReturnError(sql.ErrNoRows)

	if _, _, err := repo.Enqueue(context.Background(), identity.ServiceStatusRefreshInput{
		UserID: 508, ServiceIDs: []uint64{11}, AdminID: 1,
		DedupeKey: key, At: refreshAt,
	}); err == nil {
		t.Fatal("回查落空应报错（不得静默返回任务 ID 0）")
	}
}

// TestSQLEnqueueQueryError 查未完成任务失败必须冒泡。
func TestSQLEnqueueQueryError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityServiceStatusRefreshRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(findActiveRefreshSQLFragment).WillReturnError(errors.New("boom"))
	if _, _, err := repo.Enqueue(context.Background(), identity.ServiceStatusRefreshInput{
		UserID: 508, ServiceIDs: []uint64{11}, AdminID: 1,
		DedupeKey: "k", At: refreshAt,
	}); err == nil {
		t.Fatal("DB 故障应冒泡")
	}
}

// TestSQLEnqueuePayloadShape payload 必须只含三样、且 requested_at 是 UTC。
//
// 分两步：先用 sqlmock 钉住参数个数与列顺序，再直接单测 buildRefreshPayload
// 的内容——两件事混在一个 mock 里会让「为什么红了」变得难查。
func TestSQLEnqueuePayloadShape(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityServiceStatusRefreshRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	const key = "abcdef0123456789abcdef0123456789"
	mock.ExpectQuery(findActiveRefreshSQLFragment).WillReturnError(sql.ErrNoRows)
	mock.ExpectExec(insertRefreshSQLFragment).
		WithArgs("service_status_refresh", sqlmock.AnyArg(), key, "admin", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(2, 1))

	if _, _, err := repo.Enqueue(context.Background(), identity.ServiceStatusRefreshInput{
		UserID: 508, ServiceIDs: []uint64{11, 12}, AdminID: 3,
		DedupeKey: key, At: refreshAt,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	mustMet(t, mock)

	// payload 形状直接单测（不依赖 sqlmock 的实参捕获）。
	raw, perr := buildRefreshPayload(identity.ServiceStatusRefreshInput{
		UserID: 508, ServiceIDs: []uint64{11, 12},
		AdminID: 3, DedupeKey: key, At: refreshAt,
	})
	if perr != nil {
		t.Fatalf("buildRefreshPayload: %v", perr)
	}
	var parsed struct {
		UserID      uint64   `json:"user_id"`
		ServiceIDs  []uint64 `json:"service_ids"`
		RequestedAt string   `json:"requested_at"`
	}
	if uerr := json.Unmarshal(raw, &parsed); uerr != nil {
		t.Fatalf("payload 不是合法 JSON: %v", uerr)
	}
	if parsed.UserID != 508 || len(parsed.ServiceIDs) != 2 || parsed.ServiceIDs[0] != 11 {
		t.Errorf("payload 内容不符：%+v", parsed)
	}
	if parsed.RequestedAt != refreshAt.Format(time.RFC3339) {
		t.Errorf("requested_at 期望 %s，实际 %s",
			refreshAt.Format(time.RFC3339), parsed.RequestedAt)
	}
	// 不得含管理员 ID（它在 created_by_id 列，重复放一份是多余的泄露面）。
	if containsJSONKey(raw, "admin_id") {
		t.Errorf("payload 不应含 admin_id：%s", raw)
	}
}

// containsJSONKey 报告 JSON 对象里是否有指定键（测试用小工具）。
func containsJSONKey(raw []byte, key string) bool {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return false
	}
	_, ok := m[key]
	return ok
}

// TestSQLEnqueueRejectsBadInput 入口校验：0 会员 / 0 管理员 / 空服务 / 空去重键。
func TestSQLEnqueueRejectsBadInput(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityServiceStatusRefreshRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		in   identity.ServiceStatusRefreshInput
	}{
		{"会员 ID 0", identity.ServiceStatusRefreshInput{
			ServiceIDs: []uint64{11}, AdminID: 1, DedupeKey: "k", At: refreshAt}},
		{"管理员 ID 0", identity.ServiceStatusRefreshInput{
			UserID: 508, ServiceIDs: []uint64{11}, DedupeKey: "k", At: refreshAt}},
		{"服务列表空", identity.ServiceStatusRefreshInput{
			UserID: 508, AdminID: 1, DedupeKey: "k", At: refreshAt}},
		{"去重键空", identity.ServiceStatusRefreshInput{
			UserID: 508, ServiceIDs: []uint64{11}, AdminID: 1, At: refreshAt}},
	}
	for _, tc := range cases {
		if _, _, err := repo.Enqueue(context.Background(), tc.in); err == nil {
			t.Errorf("%s 应被拒绝", tc.name)
		}
	}
	mustMet(t, mock)
}

// TestSQLRefreshRepoNilDB 未注入 DB 的适配器必须报装配错误。
func TestSQLRefreshRepoNilDB(t *testing.T) {
	if _, err := NewIdentityServiceStatusRefreshRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造")
	}
	var repo *IdentityServiceStatusRefreshRepo
	if _, err := repo.AssertServicesOwnedBy(context.Background(), 508, []uint64{11}); err == nil {
		t.Error("零值适配器应报错")
	}
	if _, _, err := repo.Enqueue(context.Background(), identity.ServiceStatusRefreshInput{}); err == nil {
		t.Error("零值适配器 Enqueue 应报错")
	}
}

// TestRefreshSQLFragmentsMatchImplementation 实现常量与测试片段对齐。
func TestRefreshSQLFragmentsMatchImplementation(t *testing.T) {
	checks := []struct{ name, impl, frag string }{
		{"归属校验", identityAssertServiceOwnedSQL, assertOwnedSQLFragment},
		{"未完成任务查询", identityFindActiveRefreshTaskSQL, findActiveRefreshSQLFragment},
		{"插入任务", identityInsertRefreshTaskSQL, insertRefreshSQLFragment},
	}
	for _, c := range checks {
		if normalizeSQL(c.impl) != normalizeSQL(c.frag) {
			t.Errorf("%s：实现与测试片段不一致\n实现: %s\n片段: %s",
				c.name, normalizeSQL(c.impl), normalizeSQL(c.frag))
		}
	}
}
