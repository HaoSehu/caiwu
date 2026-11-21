package adapter

// 供应商**修改**仓储的测试。
//
// # 两类断言，缺一不可
//
//  1. **执行形状**（sqlmock）：语句文本、参数顺序、扫描目标三者一致。
//     `fragmentMatcher` 去掉全部空白后按子串匹配，因此这里要钉住的是
//     「列清单与占位符序列」；
//  2. **语句边界**：UPDATE 不得写 `code` / `created_at`。
//     编码不可修改是领域不变量（服务层已拒绝），SQL 少一列是第二道保证——
//     即使将来有人绕过服务层直接调仓储，也改不到编码。
//
// # 为什么错误路径要单独测
//
// 「行不存在」与「值未变化」在 MySQL 默认 changed-rows 语义下同为 0 行，
// 而前者必须 404、后者必须 200。这条区分只在 `RowsAffected()==0` 的回查
// 分支里成立，正常路径永远走不到——不测就等于没写。

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/upstream"
)

// ── 执行形状 ──

// TestUpstreamUpdateSupplierSQLShape 参数顺序：可空文本走 NullString、状态走 int8、
// updated_at 走非空 NullTime、id 在最后。
func TestUpstreamUpdateSupplierSQLShape(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewUpstreamSupplierRepo(db)
	if err != nil {
		t.Fatalf("构造仓储失败: %v", err)
	}

	contact, notes := "张三", "主供应商"
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	s := &upstream.Supplier{
		ID: 7, Name: "MCloud", Code: "mcloud",
		ContactName: &contact, Website: nil,
		Status: upstream.SupplierDisabled, SortOrder: 3, Notes: &notes,
	}

	mock.ExpectExec("UPDATE upstream_suppliers SET name = ?, contact_name = ?").
		WithArgs(
			"MCloud",
			sql.NullString{String: "张三", Valid: true},
			sql.NullString{}, // contact_phone 未填 → NULL
			sql.NullString{}, // contact_email 未填 → NULL
			sql.NullString{}, // website 未填 → NULL
			int8(0),          // status 停用
			int32(3),
			sql.NullString{String: "主供应商", Valid: true},
			sql.NullTime{Time: now, Valid: true},
			uint64(7),
		).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.Update(context.Background(), s, now); err != nil {
		t.Fatalf("Update: %v", err)
	}
	mustMet(t, mock)
}

// TestUpstreamUpdateSupplierSQLOmitsCode 语句里**不得**出现 code 或 created_at 赋值。
//
// 编码不可修改是领域不变量；SQL 层少一列是第二道保证——即使将来有人绕过
// 服务层直接调仓储，也改不到编码。
//
// 断言对象是**实际执行**的语句（sqlc 生成的 `updateSupplier` 未导出，
// 只能从 sqlmock 的匹配回调里取得），而不是本包的另一份常量副本：
// 比对副本只能证明「两份手写文本一致」，证明不了「真的执行了哪一句」。
func TestUpstreamUpdateSupplierSQLOmitsCode(t *testing.T) {
	executed := executeUpdateAndCaptureSQL(t)

	normalized := upstreamNormalizeSQL(executed)
	for _, forbidden := range []string{"code=?", "created_at=?"} {
		if strings.Contains(normalized, forbidden) {
			t.Fatalf("UPDATE 语句不得包含 %s（编码不可修改、created_at 不重写）: %s", forbidden, normalized)
		}
	}
	if !strings.Contains(normalized, "WHEREid=?") {
		t.Fatalf("UPDATE 必须是按主键定位: %s", normalized)
	}
	if !strings.Contains(normalized, "updated_at=?") {
		t.Fatalf("UPDATE 必须写 updated_at（否则最后修改时间永远不更新）: %s", normalized)
	}
}

// TestUpstreamUpdateSupplierNotFound 0 行且回查不到 → ErrSupplierNotFound。
func TestUpstreamUpdateSupplierNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewUpstreamSupplierRepo(db)
	if err != nil {
		t.Fatalf("构造仓储失败: %v", err)
	}

	mock.ExpectExec("UPDATE upstream_suppliers").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT id, name, code").
		WithArgs(uint64(404)).
		WillReturnError(sql.ErrNoRows)

	err = repo.Update(context.Background(), &upstream.Supplier{
		ID: 404, Name: "MCloud", Code: "mcloud", Status: upstream.SupplierEnabled,
	}, time.Now().UTC())
	if !errors.Is(err, upstream.ErrSupplierNotFound) {
		t.Fatalf("err = %v，期望 ErrSupplierNotFound", err)
	}
	mustMet(t, mock)
}

// TestUpstreamUpdateSupplierUnchangedIsOK 0 行但行仍在 → 幂等成功（不报错）。
func TestUpstreamUpdateSupplierUnchangedIsOK(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewUpstreamSupplierRepo(db)
	if err != nil {
		t.Fatalf("构造仓储失败: %v", err)
	}

	mock.ExpectExec("UPDATE upstream_suppliers").
		WillReturnResult(sqlmock.NewResult(0, 0))
	rows := sqlmock.NewRows([]string{
		"id", "name", "code", "contact_name", "contact_phone", "contact_email", "website",
		"status", "sort_order", "notes", "created_at", "updated_at",
	}).AddRow(7, "MCloud", "mcloud", nil, nil, nil, nil, int8(1), int32(0), nil, nil, nil)
	mock.ExpectQuery("SELECT id, name, code").WithArgs(uint64(7)).WillReturnRows(rows)

	if err := repo.Update(context.Background(), &upstream.Supplier{
		ID: 7, Name: "MCloud", Code: "mcloud", Status: upstream.SupplierEnabled,
	}, time.Now().UTC()); err != nil {
		t.Fatalf("值未变化必须是幂等成功，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestUpstreamUpdateSupplierDuplicateKey 1062 → ErrSupplierCodeTaken（不泄露驱动错误）。
func TestUpstreamUpdateSupplierDuplicateKey(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewUpstreamSupplierRepo(db)
	if err != nil {
		t.Fatalf("构造仓储失败: %v", err)
	}

	mock.ExpectExec("UPDATE upstream_suppliers").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'mcloud' for key 'uk_code'"})

	err = repo.Update(context.Background(), &upstream.Supplier{
		ID: 7, Name: "MCloud", Code: "mcloud", Status: upstream.SupplierEnabled,
	}, time.Now().UTC())
	if !errors.Is(err, upstream.ErrSupplierCodeTaken) {
		t.Fatalf("err = %v，期望 ErrSupplierCodeTaken", err)
	}
	if strings.Contains(err.Error(), "uk_code") {
		t.Fatalf("错误文本不得回显索引名: %v", err)
	}
	mustMet(t, mock)
}

// TestUpstreamUpdateSupplierRejectsBadInput 明显非法入参在触碰 SQL 前拒绝。
func TestUpstreamUpdateSupplierRejectsBadInput(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewUpstreamSupplierRepo(db)
	if err != nil {
		t.Fatalf("构造仓储失败: %v", err)
	}
	ctx := context.Background()

	if err := repo.Update(ctx, nil, time.Now()); err == nil {
		t.Fatal("nil 供应商应报错")
	}
	if err := repo.Update(ctx, &upstream.Supplier{Name: "x", Code: "x"}, time.Now()); err == nil {
		t.Fatal("ID 为 0 应报错")
	}
	if err := repo.Update(ctx, &upstream.Supplier{ID: 7, Name: "x", Code: "x"}, time.Time{}); err == nil {
		t.Fatal("零值 updated_at 应报错（会把最后修改时间落成 0001-01-01）")
	}
	bad := &upstream.Supplier{ID: 7, Name: "x", Code: "x", Status: upstream.SupplierStatus(9)}
	if err := repo.Update(ctx, bad, time.Now()); err == nil {
		t.Fatal("非法状态应报错（不得按 int8 回绕写脏数据）")
	}
	// 以上都必须在发 SQL 之前被拦下：mock 里没有任何期望，多发即失败。
	mustMet(t, mock)
}

// TestUpstreamUpdateSupplierZeroValueRepo 零值适配器报「未初始化」而不是 panic。
func TestUpstreamUpdateSupplierZeroValueRepo(t *testing.T) {
	repo := &UpstreamSupplierRepo{}
	if err := repo.Update(context.Background(), &upstream.Supplier{ID: 1}, time.Now()); !errors.Is(err, errUpstreamAdapterNotReady) {
		t.Fatalf("err = %v，期望 errUpstreamAdapterNotReady", err)
	}
}

// TestUpstreamUpdateSupplierUsesTxScope 事务作用域优先（与其它写路径一致）。
//
// 若消费方已在同一 ctx 上开了事务，本次写入必须走该事务，不能在别人事务
// 中途另开连接提交——否则「改供应商 + 改绑定」这类组合会半途可见。
func TestUpstreamUpdateSupplierUsesTxScope(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewUpstreamSupplierRepo(db)
	if err != nil {
		t.Fatalf("构造仓储失败: %v", err)
	}

	mock.ExpectBegin()
	mock.ExpectExec("UPDATE upstream_suppliers").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("开启事务失败: %v", err)
	}
	ctx := withTxScope(context.Background(), &txScope{tx: tx, q: dbgen.New(tx)})
	if err := repo.Update(ctx, &upstream.Supplier{
		ID: 7, Name: "MCloud", Code: "mcloud", Status: upstream.SupplierEnabled,
	}, time.Now().UTC()); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("提交事务失败: %v", err)
	}
	mustMet(t, mock)
}

// ── 源文件守卫 ──

// upstreamQuerySource 读取 `db/queries/upstream/upstream.sql`。
//
// 用 `runtime.Caller` 定位并向上逐级查找，不假定 cwd 与层级深度
// （与 `ticket_sql_guard_test.go` 的同类做法一致）。
func upstreamQuerySource(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("无法定位测试文件路径")
	}
	dir := filepath.Dir(file)
	for i := 0; i < 6; i++ {
		candidate := filepath.Join(dir, "db", "queries", "upstream", "upstream.sql")
		if _, statErr := os.Stat(candidate); statErr == nil {
			raw, readErr := os.ReadFile(candidate)
			if readErr != nil {
				t.Fatalf("读取查询真源失败: %v", readErr)
			}
			return string(raw)
		}
		dir = filepath.Dir(dir)
	}
	t.Fatal("在上级目录中找不到 db/queries/upstream/upstream.sql")
	return ""
}

// upstreamQueryBlock 取出某个 `-- name: Xxx` 查询的 SQL 正文（去掉注释行）。
func upstreamQueryBlock(t *testing.T, source, name string) string {
	t.Helper()
	marker := "-- name: " + name + " "
	idx := strings.Index(source, marker)
	if idx < 0 {
		t.Fatalf("查询文件里找不到 %s", name)
	}
	rest := source[idx+len(marker):]
	if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
		rest = rest[nl+1:]
	}
	if next := strings.Index(rest, "-- name: "); next >= 0 {
		rest = rest[:next]
	}
	var b strings.Builder
	for _, line := range strings.Split(rest, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	return upstreamNormalizeSQL(b.String())
}

// upstreamNormalizeSQL 去掉全部空白：缩进与换行不影响语义，列清单与占位符序列才是。
//
// # 为什么本文件自带一份，而不是复用 ticket_sql_guard_test.go 的 normalizeSQL
//
// 那份 helper 属于**另一个批次**（ticket 的 SQL 守卫），且当时还是未跟踪文件。
// 借用它的代价是：本批测试一旦进入一个没有 ticket 批次改动的工作树就编译失败
// （实测过：`undefined: normalizeSQL`）。测试包内跨文件复用同包 helper 通常没问题，
// 但「别人尚未提交的文件」不在此列——本批的可验证性不能依赖并发批次是否先落地。
//
// 名字带 upstream 前缀而不是直接叫 normalizeSQL：若将来 ticket 批次的 helper
// 保留同名函数，也不会与本文件冲突（同包重复声明会直接编译失败）。
func upstreamNormalizeSQL(s string) string {
	return strings.Join(strings.Fields(s), "")
}

// TestUpstreamUpdateSupplierSQLMatchesQuerySource 实际执行语句与查询真源逐字一致。
//
// 比较时去掉真源末尾的分号：sqlc 的输入语句带 `;`（给人读），而生成常量
// 不带（mysql 驱动不需要）。除这一个字符外，列清单与占位符序列必须完全相同。
//
// 这条守卫现在挡的是**生成物过期**：有人改了 `db/queries/upstream/upstream.sql`
// 却没跑 `sqlc generate`，运行期执行的仍是旧语句（少一列、参数错位）。
// 它比过去比对「本包保存的常量副本」更接近真实：断言对象是真正下发给驱动的文本。
func TestUpstreamUpdateSupplierSQLMatchesQuerySource(t *testing.T) {
	want := strings.TrimSuffix(upstreamQueryBlock(t, upstreamQuerySource(t), "UpdateSupplier"), ";")
	got := upstreamNormalizeSQL(executeUpdateAndCaptureSQL(t))
	if got != want {
		t.Fatalf("执行的 UPDATE 与 db/queries/upstream/upstream.sql 的 UpdateSupplier 不一致（是否忘了 sqlc generate）；实际=%s 真源=%s",
			got, want)
	}
}

// executeUpdateAndCaptureSQL 跑一次 Update 并返回真正下发的 SQL 文本。
//
// 用自定义匹配器捕获实际语句：sqlc 生成的 `updateSupplier` 常量未导出，
// 而 sqlmock 的匹配回调是唯一能在不改生成物的前提下看到它的接缝。
//
// 返回值已剥掉 sqlc 写在常量首行的 `-- name: Xxx :kind` 注释——那行只给
// 生成器看，不随语句下发语义；不剥掉会让「与查询真源比对」永远差一段注释。
func executeUpdateAndCaptureSQL(t *testing.T) string {
	t.Helper()

	var captured string
	capture := sqlmock.QueryMatcherFunc(func(_, actualSQL string) error {
		captured = actualSQL
		return nil
	})
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(capture))
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	repo, err := NewUpstreamSupplierRepo(db)
	if err != nil {
		t.Fatalf("构造仓储失败: %v", err)
	}
	mock.ExpectExec("UPDATE").WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.Update(context.Background(), &upstream.Supplier{
		ID: 7, Name: "MCloud", Code: "mcloud", Status: upstream.SupplierEnabled,
	}, time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if captured == "" {
		t.Fatal("没有捕获到执行的 SQL")
	}
	mustMet(t, mock)
	return stripSQLCNameHeader(captured)
}

// stripSQLCNameHeader 去掉 sqlc 常量首行的 `-- name: Xxx :kind` 注释。
func stripSQLCNameHeader(sqlText string) string {
	sqlText = strings.TrimSpace(sqlText)
	if strings.HasPrefix(sqlText, "-- name:") {
		if nl := strings.IndexByte(sqlText, '\n'); nl >= 0 {
			return sqlText[nl+1:]
		}
		return ""
	}
	return sqlText
}
