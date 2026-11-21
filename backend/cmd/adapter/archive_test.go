package adapter

// 归档适配器测试：sqlmock 断言（列集 / 参数顺序 / 扫描目标）+ 真实文件读取。
//
// # 两类断言
//
//  1. **sqlmock**：钉死 SQL 文本形状与参数顺序。列表的两条分支
//     （不带/带 channel）各自断言，因为它们的 WHERE 必须与各自 Count 一致。
//  2. **真实文件**：`ArchiveArtifact` 不打 DB，用 t.TempDir 造真文件。
//     这类断言必须走真实 IO——sha256 / 行数 / truncated 的正确性全在
//     「读完文件的边界处」，mock 掉 reader 就等于不测。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/platform/archive"
)

// ── 仓储 ──────────────────────────────────────────────────────────

// mustArchiveRepo 构造仓储；构造失败即测试失败（沿用 sqlmock_test.go 的 must* 风格）。
func mustArchiveRepo(t *testing.T, db *sql.DB) *ArchiveRepo {
	t.Helper()
	repo, err := NewArchiveRepo(db)
	if err != nil {
		t.Fatalf("NewArchiveRepo: %v", err)
	}
	return repo
}

// archiveRowColumns 是 List 查询的列集（顺序与 SELECT 一致）。
func archiveRowColumns() []string {
	return []string{
		"id", "batch_no", "source_table", "source_rows",
		"sha256", "object_path", "status", "created_at",
	}
}

// archiveRowValues 返回一行批次值。
//
// 各字段刻意取不同的可辨识值：列序漂移时断言会当场失败。
func archiveRowValues() []driver.Value {
	return []driver.Value{
		uint64(7), "AB-20261121-0001", "platform_activity_logs", uint64(1200),
		strings.Repeat("a1", 32), "/var/archives/AB-20261121-0001.ndjson",
		"completed", time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC),
	}
}

// TestArchiveRepoListNoChannel 不带 channel：走不带 WHERE 的语句。
func TestArchiveRepoListNoChannel(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewArchiveRepo(db)
	if err != nil {
		t.Fatalf("NewArchiveRepo: %v", err)
	}

	mock.ExpectQuery(`SELECT id, batch_no, source_table, source_rows, sha256, object_path, status, created_at
FROM platform_archive_batches
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?`).
		WithArgs(int32(25), int32(50)).
		WillReturnRows(sqlmock.NewRows(archiveRowColumns()).AddRow(archiveRowValues()...))

	got, err := repo.List(context.Background(), archive.BatchQuery{}, 25, 50)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("应返回 1 行，实际 %d", len(got))
	}
	b := got[0]
	if b.ID != "AB-20261121-0001" || b.Channel != "platform_activity_logs" ||
		b.RowCount != 1200 || b.ManifestHash != strings.Repeat("a1", 32) ||
		b.ObjectPath != "/var/archives/AB-20261121-0001.ndjson" ||
		b.Status != archive.BatchStatusPublished {
		t.Errorf("行映射错误: %+v", b)
	}
	if !b.CreatedAt.Equal(time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)) {
		t.Errorf("created_at 错误: %v", b.CreatedAt)
	}
	mustMet(t, mock)
}

// TestArchiveRepoListWithChannel 带 channel：走带 WHERE 的语句，参数顺序 (channel, limit, offset)。
func TestArchiveRepoListWithChannel(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustArchiveRepo(t, db)

	mock.ExpectQuery(`SELECT id, batch_no, source_table, source_rows, sha256, object_path, status, created_at
FROM platform_archive_batches
WHERE source_table = ?
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?`).
		WithArgs("platform_activity_logs", int32(10), int32(0)).
		WillReturnRows(sqlmock.NewRows(archiveRowColumns()))

	got, err := repo.List(context.Background(), archive.BatchQuery{Channel: "platform_activity_logs"}, 10, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("空结果应为 0 行，实际 %d", len(got))
	}
	mustMet(t, mock)
}

// TestArchiveRepoListRejectsNonPositiveLimit limit<=0 必须拒绝而不是发 `LIMIT 0`。
func TestArchiveRepoListRejectsNonPositiveLimit(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustArchiveRepo(t, db)
	if _, err := repo.List(context.Background(), archive.BatchQuery{}, 0, 0); err == nil {
		t.Fatal("limit=0 必须报错")
	}
	mustMet(t, mock)
}

// TestArchiveRepoCountWhereMatchesList 计数语句的 WHERE 必须与 List 逐字一致。
func TestArchiveRepoCountWhereMatchesList(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustArchiveRepo(t, db)

	mock.ExpectQuery(`SELECT COUNT(*) FROM platform_archive_batches`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(3)))
	n, err := repo.Count(context.Background(), archive.BatchQuery{})
	if err != nil || n != 3 {
		t.Fatalf("Count: n=%d err=%v", n, err)
	}

	mock.ExpectQuery(`SELECT COUNT(*) FROM platform_archive_batches WHERE source_table = ?`).
		WithArgs("x").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))
	n, err = repo.Count(context.Background(), archive.BatchQuery{Channel: "x"})
	if err != nil || n != 1 {
		t.Fatalf("Count(channel): n=%d err=%v", n, err)
	}
	mustMet(t, mock)
}

// TestArchiveRepoGetByBatchNo 按 batch_no 取；列序与扫描一致。
func TestArchiveRepoGetByBatchNo(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustArchiveRepo(t, db)

	mock.ExpectQuery(`SELECT id, batch_no, source_table, source_rows, sha256, object_path, status, created_at
FROM platform_archive_batches
WHERE batch_no = ?`).
		WithArgs("AB-20261121-0001").
		WillReturnRows(sqlmock.NewRows(archiveRowColumns()).AddRow(archiveRowValues()...))

	b, err := repo.Get(context.Background(), "AB-20261121-0001")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if b.ID != "AB-20261121-0001" || b.RowCount != 1200 {
		t.Errorf("映射错误: %+v", b)
	}
	mustMet(t, mock)
}

// TestArchiveRepoGetEmptyIDSkipsQuery 空批次号不发查询（避免命中历史空行）。
func TestArchiveRepoGetEmptyIDSkipsQuery(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustArchiveRepo(t, db)
	_, err := repo.Get(context.Background(), "   ")
	if !errors.Is(err, archive.ErrBatchNotFound) {
		t.Fatalf("空 ID 应返回 ErrBatchNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestArchiveRepoGetNotFound sql.ErrNoRows → ErrBatchNotFound（handler 映射 404）。
func TestArchiveRepoGetNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustArchiveRepo(t, db)

	mock.ExpectQuery(`SELECT id, batch_no`).
		WithArgs("AB-none").
		WillReturnRows(sqlmock.NewRows(archiveRowColumns()))

	_, err := repo.Get(context.Background(), "AB-none")
	if !errors.Is(err, archive.ErrBatchNotFound) {
		t.Fatalf("应返回 ErrBatchNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestArchiveRepoGetDBErrorWrapped 非 ErrNoRows 的故障必须带上下文冒泡。
func TestArchiveRepoGetDBErrorWrapped(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustArchiveRepo(t, db)

	boom := errors.New("connection reset")
	mock.ExpectQuery(`SELECT id, batch_no`).WithArgs("AB-1").WillReturnError(boom)

	_, err := repo.Get(context.Background(), "AB-1")
	if !errors.Is(err, boom) {
		t.Fatalf("应保留原始错误，实际 %v", err)
	}
	if errors.Is(err, archive.ErrBatchNotFound) {
		t.Error("DB 故障不得被映射成「不存在」")
	}
	mustMet(t, mock)
}

// TestArchiveRepoNilDBRejected 构造器 fail-closed。
func TestArchiveRepoNilDBRejected(t *testing.T) {
	if _, err := NewArchiveRepo(nil); err == nil {
		t.Fatal("nil DB 必须拒绝")
	}
}

// TestArchiveRepoZeroValueNotReady 绕过构造函数的零值不得 panic。
func TestArchiveRepoZeroValueNotReady(t *testing.T) {
	var repo ArchiveRepo
	if _, err := repo.List(context.Background(), archive.BatchQuery{}, 1, 0); err == nil {
		t.Error("零值 List 应报未初始化")
	}
	if _, err := repo.Count(context.Background(), archive.BatchQuery{}); err == nil {
		t.Error("零值 Count 应报未初始化")
	}
	if _, err := repo.Get(context.Background(), "AB-1"); err == nil {
		t.Error("零值 Get 应报未初始化")
	}
}

// TestArchiveRepoStatusNormalized 库里的历史状态在适配器层就归一。
func TestArchiveRepoStatusNormalized(t *testing.T) {
	cases := map[string]archive.BatchStatus{
		"completed":      archive.BatchStatusPublished,
		"planned":        archive.BatchStatusStaged,
		"purging":        archive.BatchStatusPublished,
		"needs_recovery": archive.BatchStatusFailed,
		"what_is_this":   archive.BatchStatusFailed,
	}
	for raw, want := range cases {
		db, mock := newMockDB(t)
		repo := mustArchiveRepo(t, db)
		vals := archiveRowValues()
		vals[6] = raw
		mock.ExpectQuery(`SELECT id, batch_no`).WithArgs("AB-1").
			WillReturnRows(sqlmock.NewRows(archiveRowColumns()).AddRow(vals...))
		b, err := repo.Get(context.Background(), "AB-1")
		if err != nil {
			t.Fatalf("Get(%q): %v", raw, err)
		}
		if b.Status != want {
			t.Errorf("状态 %q 应归一为 %q，实际 %q", raw, want, b.Status)
		}
		mustMet(t, mock)
	}
}

// ── 冷存储读取器 ──────────────────────────────────────────────────

// writeArtifact 在临时目录写一个归档文件并返回路径。
func writeArtifact(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "AB-1.ndjson")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("写归档物失败: %v", err)
	}
	return path
}

// TestArchiveArtifactInspect 行数 / 字节数 / sha256 三件事一次读出。
func TestArchiveArtifactInspect(t *testing.T) {
	// 3 条记录 + 1 个空行（末尾换行产生的空行不计）
	content := `{"id":1,"action":"a"}
{"id":2,"action":"b"}

{"id":3,"action":"c"}
`
	path := writeArtifact(t, content)
	a := NewArchiveArtifact()
	info, err := a.Inspect(context.Background(), path)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if info.Rows != 3 {
		t.Errorf("行数应为 3（空行不计），实际 %d", info.Rows)
	}
	if info.SizeBytes != int64(len(content)) {
		t.Errorf("字节数应为 %d，实际 %d", len(content), info.SizeBytes)
	}
	// 与外部 `sha256sum` 同算法的已知向量：空文件
	empty := writeArtifact(t, "")
	info2, err := a.Inspect(context.Background(), empty)
	if err != nil {
		t.Fatalf("Inspect(empty): %v", err)
	}
	const emptySHA = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	if info2.SHA256 != emptySHA {
		t.Errorf("空文件 sha256 错误: %s", info2.SHA256)
	}
	if info2.Rows != 0 {
		t.Errorf("空文件行数应为 0，实际 %d", info2.Rows)
	}
}

// TestArchiveArtifactInspectMissingFile 不存在 → error。
func TestArchiveArtifactInspectMissingFile(t *testing.T) {
	a := NewArchiveArtifact()
	_, err := a.Inspect(context.Background(), filepath.Join(t.TempDir(), "nope.ndjson"))
	if err == nil {
		t.Fatal("不存在的文件必须报错")
	}
}

// TestArchiveArtifactRejectsDirectory 目录不是普通文件，必须拒绝。
func TestArchiveArtifactRejectsDirectory(t *testing.T) {
	a := NewArchiveArtifact()
	_, err := a.Inspect(context.Background(), t.TempDir())
	if err == nil {
		t.Fatal("目录必须被拒绝")
	}
	if !strings.Contains(err.Error(), "普通文件") {
		t.Errorf("错误应说明不是普通文件: %v", err)
	}
}

// TestArchiveArtifactReadSample 读前 N 行并正确判定 truncated。
func TestArchiveArtifactReadSample(t *testing.T) {
	content := `{"id":1}
{"id":2}
{"id":3}
`
	path := writeArtifact(t, content)
	a := NewArchiveArtifact()

	// 读 2 行：还有第 3 行 → truncated
	s, err := a.ReadSample(context.Background(), path, 2)
	if err != nil {
		t.Fatalf("ReadSample: %v", err)
	}
	if len(s.Rows) != 2 || !s.Truncated {
		t.Errorf("读 2 行应 truncated=true，实际 %d/%v", len(s.Rows), s.Truncated)
	}

	// 读 3 行：刚好读完 → 不 truncated
	s, err = a.ReadSample(context.Background(), path, 3)
	if err != nil {
		t.Fatalf("ReadSample: %v", err)
	}
	if len(s.Rows) != 3 || s.Truncated {
		t.Errorf("读 3 行应 truncated=false，实际 %d/%v", len(s.Rows), s.Truncated)
	}

	// 读 100 行：少于请求 → 不 truncated
	s, err = a.ReadSample(context.Background(), path, 100)
	if err != nil {
		t.Fatalf("ReadSample: %v", err)
	}
	if len(s.Rows) != 3 || s.Truncated {
		t.Errorf("读 100 行应返回 3 行且 truncated=false，实际 %d/%v", len(s.Rows), s.Truncated)
	}
}

// TestArchiveArtifactReadSampleKeepsBigIntPrecision 大整数不得被 float64 改值。
//
// 归档行里可能有 uint64 主键（> 2^53），默认 json.Unmarshal 会静默改值——
// 排障时看到的 ID 与库里不一致，会把排查引向错误方向。
func TestArchiveArtifactReadSampleKeepsBigIntPrecision(t *testing.T) {
	path := writeArtifact(t, `{"id":9007199254740993}`+"\n")
	a := NewArchiveArtifact()
	s, err := a.ReadSample(context.Background(), path, 1)
	if err != nil {
		t.Fatalf("ReadSample: %v", err)
	}
	if len(s.Rows) != 1 {
		t.Fatalf("应读到 1 行，实际 %d", len(s.Rows))
	}
	// 用 json.Number 解码，序列化回字符串时保持原值。
	got, ok := s.Rows[0]["id"].(interface{ String() string })
	if !ok {
		t.Fatalf("id 应解码为 json.Number，实际 %T", s.Rows[0]["id"])
	}
	if got.String() != "9007199254740993" {
		t.Errorf("大整数精度丢失: %s", got.String())
	}
}

// TestArchiveArtifactReadSampleRejectsInvalidJSON 非法 JSON 行必须报错（带行号）。
func TestArchiveArtifactReadSampleRejectsInvalidJSON(t *testing.T) {
	path := writeArtifact(t, `{"id":1}
not-json
`)
	a := NewArchiveArtifact()
	if _, err := a.ReadSample(context.Background(), path, 10); err == nil {
		t.Fatal("非法 JSON 必须报错")
	} else if !strings.Contains(err.Error(), "第 2 条") {
		t.Errorf("错误应指出行号: %v", err)
	}
}

// TestArchiveArtifactReadSampleRejectsNonObject 顶层不是对象也必须报错。
func TestArchiveArtifactReadSampleRejectsNonObject(t *testing.T) {
	path := writeArtifact(t, "[1,2,3]\n")
	a := NewArchiveArtifact()
	if _, err := a.ReadSample(context.Background(), path, 10); err == nil {
		t.Fatal("顶层数组不是记录行，必须报错")
	}
}

// TestArchiveArtifactReadSampleRejectsBadLimit limit<=0 必须拒绝。
func TestArchiveArtifactReadSampleRejectsBadLimit(t *testing.T) {
	path := writeArtifact(t, "{}\n")
	a := NewArchiveArtifact()
	if _, err := a.ReadSample(context.Background(), path, 0); err == nil {
		t.Fatal("limit=0 必须报错")
	}
}

// TestArchiveArtifactHonorsContextCancel 取消后长读必须尽快返回。
func TestArchiveArtifactHonorsContextCancel(t *testing.T) {
	// 造一个足够多行的文件，然后立刻取消。
	var sb strings.Builder
	for i := 0; i < 20000; i++ {
		sb.WriteString(`{"id":1}` + "\n")
	}
	path := writeArtifact(t, sb.String())

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 立刻取消

	a := NewArchiveArtifact()
	if _, err := a.Inspect(ctx, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消后应返回 context.Canceled，实际 %v", err)
	}
}

// TestArchiveArtifactCompileAssertion 编译期已断言；这里再跑一次接口赋值，
// 防止将来有人把方法改成指针接收者导致 interface 断言在别处失效。
func TestArchiveArtifactCompileAssertion(_ *testing.T) {
	var _ archive.ArtifactReader = NewArchiveArtifact()
	var _ archive.Repository = (*ArchiveRepo)(nil)
	_ = sql.ErrNoRows
}
