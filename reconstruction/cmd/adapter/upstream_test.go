package adapter

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/upstream"
)

// ─────────────────────────────────────────────────────────────
// 构造与 fail-closed
// ─────────────────────────────────────────────────────────────

// TestUpstreamReposRejectNilDB 两个构造函数都必须拒绝 nil DB。
func TestUpstreamReposRejectNilDB(t *testing.T) {
	if _, err := NewUpstreamSupplierRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造供应商适配器")
	}
	if _, err := NewUpstreamBindingRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造绑定适配器")
	}
}

// TestUpstreamReposZeroValueReturnsError 零值适配器必须报错而不是 panic。
//
// panic 在 HTTP handler 里会变成 500，把「忘了注入」伪装成「服务端 bug」。
func TestUpstreamReposZeroValueReturnsError(t *testing.T) {
	ctx := context.Background()
	supplier := &UpstreamSupplierRepo{}
	binding := &UpstreamBindingRepo{}

	if _, err := supplier.GetByID(ctx, 1); !errors.Is(err, errUpstreamAdapterNotReady) {
		t.Fatalf("供应商 GetByID 应返回未初始化错误，实际 %v", err)
	}
	if _, err := supplier.LookupSupplier(ctx, 1); !errors.Is(err, errUpstreamAdapterNotReady) {
		t.Fatalf("LookupSupplier 应返回未初始化错误，实际 %v", err)
	}
	if _, err := supplier.GetByCode(ctx, "a"); !errors.Is(err, errUpstreamAdapterNotReady) {
		t.Fatalf("供应商 GetByCode 应返回未初始化错误，实际 %v", err)
	}
	if _, err := supplier.List(ctx, upstream.SupplierFilter{}, 10, 0); !errors.Is(err, errUpstreamAdapterNotReady) {
		t.Fatalf("供应商 List 应返回未初始化错误，实际 %v", err)
	}
	if _, err := supplier.Count(ctx, upstream.SupplierFilter{}); !errors.Is(err, errUpstreamAdapterNotReady) {
		t.Fatalf("供应商 Count 应返回未初始化错误，实际 %v", err)
	}

	if _, err := binding.GetByID(ctx, 1); !errors.Is(err, errUpstreamAdapterNotReady) {
		t.Fatalf("绑定 GetByID 应返回未初始化错误，实际 %v", err)
	}
	if _, err := binding.ListBySupplier(ctx, 1); !errors.Is(err, errUpstreamAdapterNotReady) {
		t.Fatalf("绑定 ListBySupplier 应返回未初始化错误，实际 %v", err)
	}
	if _, err := binding.ListEnabledBindingsBySupplier(ctx, 1); !errors.Is(err, errUpstreamAdapterNotReady) {
		t.Fatalf("ListEnabledBindingsBySupplier 应返回未初始化错误，实际 %v", err)
	}
	if _, err := binding.FindByTriple(ctx, 1, 2, "production"); !errors.Is(err, errUpstreamAdapterNotReady) {
		t.Fatalf("绑定 FindByTriple 应返回未初始化错误，实际 %v", err)
	}
	if err := binding.Insert(ctx, &upstream.SupplierPluginBinding{}); !errors.Is(err, errUpstreamAdapterNotReady) {
		t.Fatalf("绑定 Insert 应返回未初始化错误，实际 %v", err)
	}
	if err := binding.UpdateStatus(ctx, 1, upstream.BindingEnabled, nil, time.Now()); !errors.Is(err, errUpstreamAdapterNotReady) {
		t.Fatalf("绑定 UpdateStatus 应返回未初始化错误，实际 %v", err)
	}
	if err := binding.RecordCheck(ctx, 1, upstream.CheckSuccess, nil, time.Now()); !errors.Is(err, errUpstreamAdapterNotReady) {
		t.Fatalf("绑定 RecordCheck 应返回未初始化错误，实际 %v", err)
	}
}

// TestUpstreamInsertRejectsNilModel nil 模型必须在触碰 SQL 前拒绝。
//
// ready() 先于 nil 判断会掩盖两种错误，这里刻意用一个「装配完整但 DB 不可用」
// 的适配器：nil 应该在调用驱动之前就被拦下。
func TestUpstreamInsertRejectsNilModel(t *testing.T) {
	r := &UpstreamBindingRepo{store: upstreamStore{
		db: &sql.DB{}, // 占位：只用于让 ready() 通过，不应被真正使用
		q:  &dbgen.Queries{},
	}}
	if err := r.Insert(context.Background(), nil); err == nil {
		t.Fatal("nil 绑定应报错")
	}
}

// ─────────────────────────────────────────────────────────────
// 行 → 域模型
// ─────────────────────────────────────────────────────────────

// TestUpSupplierFromRowMapsAllColumns 字段必须逐一搬运，NULL 保持 nil。
func TestUpSupplierFromRowMapsAllColumns(t *testing.T) {
	created := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	updated := created.Add(time.Hour)
	row := &dbgen.UpstreamSupplier{
		ID:           7,
		Name:         "供应商甲",
		Code:         "acme",
		ContactName:  sql.NullString{String: "张三", Valid: true},
		ContactPhone: sql.NullString{String: "13800000000", Valid: true},
		ContactEmail: sql.NullString{String: "a@b.co", Valid: true},
		Website:      sql.NullString{String: "https://b.co", Valid: true},
		Status:       1,
		SortOrder:    12,
		Notes:        sql.NullString{String: "备注", Valid: true},
		CreatedAt:    sql.NullTime{Time: created, Valid: true},
		UpdatedAt:    sql.NullTime{Time: updated, Valid: true},
	}
	got, err := upSupplierFromRow(row)
	if err != nil {
		t.Fatalf("转换失败: %v", err)
	}
	if got.ID != 7 || got.Name != "供应商甲" || got.Code != "acme" ||
		got.SortOrder != 12 || got.Status != upstream.SupplierEnabled {
		t.Fatalf("标量字段搬运错误: %+v", got)
	}
	if got.ContactName == nil || *got.ContactName != "张三" ||
		got.ContactPhone == nil || *got.ContactPhone != "13800000000" ||
		got.ContactEmail == nil || *got.ContactEmail != "a@b.co" ||
		got.Website == nil || *got.Website != "https://b.co" ||
		got.Notes == nil || *got.Notes != "备注" {
		t.Fatalf("可空字符串搬运错误: %+v", got)
	}
	if got.CreatedAt == nil || !got.CreatedAt.Equal(created) ||
		got.UpdatedAt == nil || !got.UpdatedAt.Equal(updated) {
		t.Fatalf("时间字段搬运错误: %+v", got)
	}

	// NULL 必须保持 nil（不能伪造成空串/零值时间）。
	empty, err := upSupplierFromRow(&dbgen.UpstreamSupplier{ID: 8, Status: 0})
	if err != nil {
		t.Fatalf("转换失败: %v", err)
	}
	if empty.ContactName != nil || empty.ContactPhone != nil || empty.ContactEmail != nil ||
		empty.Website != nil || empty.Notes != nil ||
		empty.CreatedAt != nil || empty.UpdatedAt != nil {
		t.Fatalf("NULL 列应保持 nil: %+v", empty)
	}
	if empty.Status != upstream.SupplierDisabled {
		t.Fatalf("status=0 应映射为停用，实际 %v", empty.Status)
	}
}

// TestUpSupplierFromRowRejectsInvalidStatus CHECK(status IN (0,1)) 之外的値是数据异常。
func TestUpSupplierFromRowRejectsInvalidStatus(t *testing.T) {
	if _, err := upSupplierFromRow(&dbgen.UpstreamSupplier{ID: 1, Status: 7}); err == nil {
		t.Fatal("非法状态应报错而不是默认成停用")
	}
}

// TestUpBindingFromDetailRowMapsAllColumns 详情的 18 列逐一搬运。
func TestUpBindingFromDetailRowMapsAllColumns(t *testing.T) {
	checked := time.Date(2026, 11, 17, 9, 30, 0, 0, time.UTC)
	created := checked.Add(-time.Hour)
	row := &dbgen.GetBindingByIDRow{
		ID:              3,
		SupplierID:      7,
		PluginID:        11,
		ProviderKey:     "prov-x",
		Environment:     "production",
		Status:          1,
		Priority:        50,
		BaseUrl:         sql.NullString{String: "https://api.x", Valid: true},
		AccountName:     sql.NullString{String: "acc", Valid: true},
		ConfigJson:      rawPtr(`{"legacy_supplier_code":"acme"}`),
		HasSecretJson:   rawPtr(`{"api_key":true}`),
		LastCheckedAt:   sql.NullTime{Time: checked, Valid: true},
		LastCheckStatus: sql.NullString{String: "success", Valid: true},
		LastCheckError:  sql.NullString{},
		CreatedBy:       sql.NullInt64{Int64: 99, Valid: true},
		UpdatedBy:       sql.NullInt64{},
		CreatedAt:       sql.NullTime{Time: created, Valid: true},
		UpdatedAt:       sql.NullTime{Time: checked, Valid: true},
	}
	got, err := upBindingFromDetailRow(row)
	if err != nil {
		t.Fatalf("转换失败: %v", err)
	}
	if got.ID != 3 || got.SupplierID != 7 || got.PluginID != 11 ||
		got.ProviderKey != "prov-x" || got.Environment != "production" ||
		got.Priority != 50 || got.Status != upstream.BindingEnabled {
		t.Fatalf("标量字段搬运错误: %+v", got)
	}
	if got.BaseURL == nil || *got.BaseURL != "https://api.x" ||
		got.AccountName == nil || *got.AccountName != "acc" {
		t.Fatalf("可空字符串搬运错误: %+v", got)
	}
	if string(got.ConfigJSON) != `{"legacy_supplier_code":"acme"}` ||
		string(got.HasSecretJSON) != `{"api_key":true}` {
		t.Fatalf("JSON 列搬运错误: %+v", got)
	}
	if got.LastCheckedAt == nil || !got.LastCheckedAt.Equal(checked) {
		t.Fatalf("last_checked_at 搬运错误: %+v", got)
	}
	if got.LastCheckStatus == nil || *got.LastCheckStatus != "success" || got.LastCheckError != nil {
		t.Fatalf("检查结果搬运错误: %+v", got)
	}
	if got.CreatedBy == nil || *got.CreatedBy != 99 || got.UpdatedBy != nil {
		t.Fatalf("审计字段搬运错误: %+v", got)
	}
	// 读取查询有意不选 secret_json：恒为 nil 是设计，不是遗漏。
	if got.SecretEncrypted != nil {
		t.Fatalf("读取路径不应返回密文: %+v", got)
	}
	if got.HasSecret() {
		// 「配没配」只能看 has_secret_json 投影，不能靠密文是否拿到。
		t.Fatal("读取路径没有密文，HasSecret 必须为 false")
	}
}

// TestUpBindingFromDetailRowRejectsNegativeAuditID 负的审计 ID 是数据异常。
func TestUpBindingFromDetailRowRejectsNegativeAuditID(t *testing.T) {
	if _, err := upBindingFromDetailRow(&dbgen.GetBindingByIDRow{
		ID: 1, Status: 1, CreatedBy: sql.NullInt64{Int64: -1, Valid: true},
	}); err == nil {
		t.Fatal("负的 created_by 应报错")
	}
}

// TestUpBindingFromEnabledRowLeavesAuditNil 运行时选路行不含审计字段。
func TestUpBindingFromEnabledRowLeavesAuditNil(t *testing.T) {
	got, err := upBindingFromEnabledRow(&dbgen.ListEnabledBindingsBySupplierRow{
		ID: 1, SupplierID: 2, PluginID: 3, ProviderKey: "p", Environment: "production", Status: 1,
	})
	if err != nil {
		t.Fatalf("转换失败: %v", err)
	}
	if got.CreatedBy != nil || got.UpdatedBy != nil {
		t.Fatalf("选路行不应带审计字段: %+v", got)
	}
}

// TestUpBindingFromListRowMapsColumns 列表行与详情行共用同一组装点。
func TestUpBindingFromListRowMapsColumns(t *testing.T) {
	got, err := upBindingFromListRow(&dbgen.ListBindingsBySupplierRow{
		ID: 1, SupplierID: 2, PluginID: 3, ProviderKey: "p", Environment: "sandbox",
		Status: 0, Priority: 7,
		CreatedBy: sql.NullInt64{Int64: 5, Valid: true},
	})
	if err != nil {
		t.Fatalf("转换失败: %v", err)
	}
	if got.Status != upstream.BindingDisabled || got.Priority != 7 ||
		got.CreatedBy == nil || *got.CreatedBy != 5 {
		t.Fatalf("列表行搬运错误: %+v", got)
	}
}

// TestUpBindingModelCopiesJSON JSON 必须是深拷贝，避免调用方原地改写 sqlc 行的字节。

// upFakeResult 是 sql.Result 的替身，用于不连 DB 验证 requireAffected 的分支。
type upFakeResult struct {
	affected int64
	err      error
}

func (r upFakeResult) LastInsertId() (int64, error) { return 0, nil }

func (r upFakeResult) RowsAffected() (int64, error) { return r.affected, r.err }

// TestUpstreamRequireAffected 0 行必须区分「幂等重放」与「行不存在」。
//
// MySQL 默认返回 changed rows：同一状态重放会得到 0。这里不连 DB：
//   - affected > 0 → 直接成功；
//   - affected = 0 且适配器未注入 DB → 回查失败的错误要原样上抛（不能吞成 nil）；
//   - RowsAffected 报错 → 必须包装上抛。
func TestUpstreamRequireAffected(t *testing.T) {
	r := &UpstreamBindingRepo{}

	if err := r.requireAffected(context.Background(), 1, upFakeResult{affected: 1}); err != nil {
		t.Fatalf("有受影响行应成功: %v", err)
	}
	err := r.requireAffected(context.Background(), 1, upFakeResult{affected: 0})
	if !errors.Is(err, errUpstreamAdapterNotReady) {
		t.Fatalf("0 行回查失败时应上抛回查错误，实际 %v", err)
	}
	err = r.requireAffected(context.Background(), 1, upFakeResult{err: errors.New("boom")})
	if err == nil {
		t.Fatal("RowsAffected 报错必须上抛")
	}
}

// TestUpstreamExecutorPrefersTxScope 手写 SQL 也必须走调用方事务。
func TestUpstreamExecutorPrefersTxScope(t *testing.T) {
	db := &sql.DB{}
	s := &upstreamStore{db: db}
	if got := s.executor(context.Background()); got != upstreamExecer(db) {
		t.Fatal("无事务作用域时应返回 *sql.DB")
	}
	// 作用域里没有 tx 时回落到 DB（不能返回 nil 后 panic）。
	if got := s.executor(withTxScope(context.Background(), &txScope{})); got != upstreamExecer(db) {
		t.Fatal("作用域缺少 tx 时应回落到 DB")
	}
	tx := &sql.Tx{}
	if got := s.executor(withTxScope(context.Background(), &txScope{tx: tx})); got != upstreamExecer(tx) {
		t.Fatal("事务内手写 SQL 必须走事务，否则会另开连接提交")
	}
}
func TestUpBindingModelCopiesJSON(t *testing.T) {
	src := json.RawMessage(`{"a":1}`)
	got, err := upBindingModel(1, 2, 3, "p", "production", 1, 0,
		nil, nil, src, src, nil, nil, nil, sql.NullInt64{}, sql.NullInt64{}, nil, nil)
	if err != nil {
		t.Fatalf("转换失败: %v", err)
	}
	src[2] = 'z'
	if string(got.ConfigJSON) != `{"a":1}` || string(got.HasSecretJSON) != `{"a":1}` {
		t.Fatalf("JSON 未深拷贝: config=%s has=%s", got.ConfigJSON, got.HasSecretJSON)
	}
}

// ─────────────────────────────────────────────────────────────
// 可空列互转
// ─────────────────────────────────────────────────────────────

// TestUpStringPtrToNull NULL 与空串必须区分。
func TestUpStringPtrToNull(t *testing.T) {
	if v := upStringPtrToNull(nil); v.Valid {
		t.Fatal("nil 应转成 SQL NULL")
	}
	empty := ""
	v := upStringPtrToNull(&empty)
	if !v.Valid || v.String != "" {
		t.Fatalf("空串应保留为有效值，实际 %+v", v)
	}
	if got := upNullToStringPtr(v); got == nil || *got != "" {
		t.Fatal("有效空串应回转成非 nil 空串")
	}
	if got := upNullToStringPtr(sql.NullString{}); got != nil {
		t.Fatal("NULL 应回转成 nil")
	}
}

// TestUpUint64PtrToNullRejectsOverflow 超过 int64 上限的 ID 不能被静默截断。
func TestUpUint64PtrToNullRejectsOverflow(t *testing.T) {
	if _, err := upUint64PtrToNull(nil); err != nil {
		t.Fatalf("nil 不应报错: %v", err)
	}
	ok := uint64(42)
	got, err := upUint64PtrToNull(&ok)
	if err != nil || !got.Valid || got.Int64 != 42 {
		t.Fatalf("正常值转换错误: %+v, %v", got, err)
	}
	huge := ^uint64(0)
	if _, err := upUint64PtrToNull(&huge); err == nil {
		t.Fatal("超 int64 上限应报错")
	}
}

// TestUpNullToUint64PtrRejectsNegative 无符号列出现负数说明数据被绕过约束改写。
func TestUpNullToUint64PtrRejectsNegative(t *testing.T) {
	if _, err := upNullToUint64Ptr(sql.NullInt64{Int64: -1, Valid: true}); err == nil {
		t.Fatal("负值应报错")
	}
	got, err := upNullToUint64Ptr(sql.NullInt64{})
	if err != nil || got != nil {
		t.Fatal("NULL 应转为 nil")
	}
}

// TestUpNullToTimePtrPreservesUTC 时间只搬运、不做时区换算。
func TestUpNullToTimePtrPreservesUTC(t *testing.T) {
	want := time.Date(2026, 11, 17, 1, 2, 3, 0, time.UTC)
	got := upNullToTimePtr(sql.NullTime{Time: want, Valid: true})
	if got == nil || !got.Equal(want) || got.Location() != time.UTC {
		t.Fatalf("时间搬运错误: %v", got)
	}
	if upNullToTimePtr(sql.NullTime{}) != nil {
		t.Fatal("NULL 时间应保持 nil")
	}
}

// ─────────────────────────────────────────────────────────────
// 过滤条件：List / Count 必须共用同一段 WHERE
// ─────────────────────────────────────────────────────────────

// TestUpstreamSupplierWhereSharedBetweenListAndCount 域契约要求两者同一套条件。
//
// 这里直接断言两者由同一个函数生成——SQL 常量本身不带 WHERE，拼装点唯一。
func TestUpstreamSupplierWhereSharedBetweenListAndCount(t *testing.T) {
	if strings.Contains(upstreamSelectSupplierSQL, "WHERE") ||
		strings.Contains(upstreamCountSupplierSQL, "WHERE") {
		t.Fatal("WHERE 必须由 upstreamSupplierWhere 统一生成，不能写死在任一常量里")
	}
	status := upstream.SupplierEnabled
	whereSQL, args := upstreamSupplierWhere(upstream.SupplierFilter{Keyword: "acme", Status: &status})
	if !strings.Contains(whereSQL, "name LIKE ?") ||
		!strings.Contains(whereSQL, "code LIKE ?") ||
		!strings.Contains(whereSQL, "contact_name LIKE ?") ||
		!strings.Contains(whereSQL, "status = ?") {
		t.Fatalf("WHERE 条件缺失: %s", whereSQL)
	}
	// keyword 三个占位 + status 一个。
	if len(args) != 4 {
		t.Fatalf("参数个数不符: %d", len(args))
	}
	if args[3] != int64(1) {
		t.Fatalf("状态参数应为 int64(1)，实际 %T %v", args[3], args[3])
	}
}

// TestUpstreamSupplierWhereEmptyFilter 无条件时不能生成「WHERE」空壳。
func TestUpstreamSupplierWhereEmptyFilter(t *testing.T) {
	whereSQL, args := upstreamSupplierWhere(upstream.SupplierFilter{})
	if whereSQL != "" || args != nil {
		t.Fatalf("无过滤条件应返回空 WHERE，实际 %q / %v", whereSQL, args)
	}
}

// TestUpstreamSupplierWhereStatusZeroIsAFilter 0（停用）是有效筛选，不能被当成「不筛选」。
func TestUpstreamSupplierWhereStatusZeroIsAFilter(t *testing.T) {
	disabled := upstream.SupplierDisabled
	whereSQL, args := upstreamSupplierWhere(upstream.SupplierFilter{Status: &disabled})
	if !strings.Contains(whereSQL, "status = ?") || len(args) != 1 || args[0] != int64(0) {
		t.Fatalf("停用筛选丢失: %q / %v", whereSQL, args)
	}
}

// TestUpstreamSupplierWhereTrimsKeyword 纯空白关键字等于没有筛选。
func TestUpstreamSupplierWhereTrimsKeyword(t *testing.T) {
	whereSQL, _ := upstreamSupplierWhere(upstream.SupplierFilter{Keyword: "   "})
	if whereSQL != "" {
		t.Fatalf("纯空白关键字不应生成条件: %q", whereSQL)
	}
}

// TestUpstreamEscapeLike 通配符必须按字面量匹配，转义符自身先转义。
func TestUpstreamEscapeLike(t *testing.T) {
	cases := map[string]string{
		"abc":   "abc",
		"a%b":   "a!%b",
		"a_b":   "a!_b",
		"a!b":   "a!!b",
		"%_!":   "!%!_!!",
		"a\\%b": "a\\!%b", // 反斜杠不是转义符，不处理
	}
	for in, want := range cases {
		if got := upstreamEscapeLike(in); got != want {
			t.Fatalf("转义 %q 得到 %q，期望 %q", in, got, want)
		}
	}
}

// TestUpstreamEscapeCharAvoidsBackslash 反斜杠转义在 NO_BACKSLASH_ESCAPES 下失效。
func TestUpstreamEscapeCharAvoidsBackslash(t *testing.T) {
	if upstreamLikeEscapeChar == `\` {
		t.Fatal("LIKE 转义符不能用反斜杠：NO_BACKSLASH_ESCAPES 下 ESCAPE '\\' 会解析失败")
	}
}

// ─────────────────────────────────────────────────────────────
// SQL 形状与错误映射
// ─────────────────────────────────────────────────────────────

// TestUpstreamSelectColumnsMatchGenerated 手写列清单必须与 sqlc 生成物逐字一致。
func TestUpstreamSelectColumnsMatchGenerated(t *testing.T) {
	if !strings.Contains(upstreamSelectBindingByTripleSQL, upstreamBindingSelectColumns) {
		t.Fatal("FindByTriple 必须复用同一份列清单")
	}
	// 「secret_json」是「has_secret_json」的子串，必须按列名精确比对。
	for _, col := range strings.Split(upstreamBindingSelectColumns, ",") {
		if strings.TrimSpace(col) == "secret_json" {
			t.Fatal("列清单不得选 secret_json（密文不进读取路径）")
		}
	}
	for _, col := range []string{"supplier_id", "plugin_id", "environment", "priority", "has_secret_json", "last_check_error"} {
		if !strings.Contains(upstreamBindingSelectColumns, col) {
			t.Fatalf("列清单缺少 %q", col)
		}
	}
	if !strings.Contains(upstreamSelectSupplierSQL, "sort_order") ||
		strings.Contains(upstreamSelectSupplierSQL, "notes") {
		t.Fatal("供应商列表列清单应与 sqlc ListSuppliers 一致（不含 notes）")
	}
}

// TestUpstreamUpdateStatusSQLWritesUpdatedBy 审计字段不能被 sqlc 版本静默丢掉。
func TestUpstreamUpdateStatusSQLWritesUpdatedBy(t *testing.T) {
	if !strings.Contains(upstreamUpdateBindingStatusSQL, "updated_by = ?") {
		t.Fatal("UpdateStatus 必须写 updated_by（否则操作人丢失）")
	}
	if !strings.Contains(upstreamUpdateBindingStatusSQL, "updated_at = ?") {
		t.Fatal("UpdateStatus 必须显式写 updated_at")
	}
}

// TestUpstreamRecordCheckSQLShape 检查结果三列 + 主键。
func TestUpstreamRecordCheckSQLShape(t *testing.T) {
	for _, col := range []string{"last_checked_at = ?", "last_check_status = ?", "last_check_error = ?"} {
		if !strings.Contains(upstreamRecordBindingCheckSQL, col) {
			t.Fatalf("RecordCheck SQL 缺少 %q", col)
		}
	}
	// 只允许 last_check_status 这个列名；裸 `status = ?` 会改绑定的启停状态。
	if strings.Contains(upstreamRecordBindingCheckSQL, "\nSET status = ?") ||
		strings.Contains(upstreamRecordBindingCheckSQL, ", status = ?") {
		t.Fatal("检查失败只记录，不得改绑定的 status（upstream.sql:158-159）")
	}
}

// TestIsForeignKeyViolation 只有 MySQL 1452 才算「供应商不存在」。
func TestIsForeignKeyViolation(t *testing.T) {
	if !isForeignKeyViolation(&mysql.MySQLError{Number: 1452}) {
		t.Fatal("1452 应识别为外键失败")
	}
	if isForeignKeyViolation(&mysql.MySQLError{Number: 1062}) {
		t.Fatal("1062（唯一键）不应识别为外键失败")
	}
	if isForeignKeyViolation(errors.New("boom")) || isForeignKeyViolation(nil) {
		t.Fatal("普通错误与 nil 都不应识别为外键失败")
	}
}

// ─────────────────────────────────────────────────────────────
// 事务作用域
// ─────────────────────────────────────────────────────────────

// TestUpstreamQueriesPrefersTxScope 事务内必须用事务的 Queries。
//
// 域接口没有 InTx，但消费方可能已在 ctx 上开启事务；忽略作用域会让本域的读写
// 在别人事务中途另开连接提交，破坏原子性。
func TestUpstreamQueriesPrefersTxScope(t *testing.T) {
	s := &upstreamStore{q: nil}
	if got := s.queries(context.Background()); got != nil {
		t.Fatal("无事务作用域时应返回外部 Queries（此处为 nil）")
	}
	inner := &dbgen.Queries{}
	ctx := withTxScope(context.Background(), &txScope{q: inner})
	if got := s.queries(ctx); got != inner {
		t.Fatal("事务内应返回作用域里的 Queries")
	}
}

// TestUpstreamQueriesFallsBackWhenScopeHasNilQueries 不完整的作用域不能把查询打空。
func TestUpstreamQueriesFallsBackWhenScopeHasNilQueries(t *testing.T) {
	outer := &dbgen.Queries{}
	s := &upstreamStore{q: outer}
	ctx := withTxScope(context.Background(), &txScope{})
	if got := s.queries(ctx); got != outer {
		t.Fatal("作用域里没有 Queries 时应回落到外部 Queries，否则会 nil panic")
	}
}
