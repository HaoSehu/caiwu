package backup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

type fakeVerifier struct {
	sum string
	err error
}

func (f *fakeVerifier) Sum(context.Context, string) (string, error) { return f.sum, f.err }

type fakeRestorer struct {
	rep Report
	err error
}

func (f *fakeRestorer) RestoreToTemp(context.Context, Artifact) (Report, error) {
	return f.rep, f.err
}

type fakeAuditor struct {
	calls int
	err   error
	last  Report
}

func (f *fakeAuditor) RecordDrill(_ context.Context, r *Report) error {
	f.calls++
	if r != nil {
		f.last = *r
	}
	return f.err
}

func okArtifact() Artifact {
	return Artifact{Path: "/backup/db.sql", SizeBytes: 1024, SHA256: "abc123"}
}

func newMgr(t *testing.T, v Verifier, r Restorer, a Auditor) *Manager {
	t.Helper()
	m, err := New(v, r, a, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return m
}

// TestDrillPasses 全部一致的演练应成功并留痕。
func TestDrillPasses(t *testing.T) {
	aud := &fakeAuditor{}
	rep := Report{Tables: []TableCheck{
		{Table: "invoices", Expected: 3093, Actual: 3093, ChecksumOK: true},
		{Table: "orders", Expected: 558, Actual: 558, ChecksumOK: true},
	}}
	m := newMgr(t, &fakeVerifier{sum: "abc123"}, &fakeRestorer{rep: rep}, aud)

	got, err := m.Drill(context.Background(), okArtifact())
	if err != nil {
		t.Fatalf("Drill: %v", err)
	}
	if !got.OK() {
		t.Fatal("报告应 OK")
	}
	if aud.calls != 1 {
		t.Fatalf("应留痕 1 次，实际 %d", aud.calls)
	}
}

// TestDrillFailsOnChecksumMismatch sha256 不匹配必须失败，且仍然留痕。
func TestDrillFailsOnChecksumMismatch(t *testing.T) {
	aud := &fakeAuditor{}
	m := newMgr(t, &fakeVerifier{sum: "different"}, &fakeRestorer{}, aud)

	_, err := m.Drill(context.Background(), okArtifact())
	if err == nil {
		t.Fatal("sha256 不匹配应失败")
	}
	if !strings.Contains(err.Error(), "sha256 不匹配") {
		t.Errorf("错误应指明原因: %v", err)
	}
	if aud.calls != 1 {
		t.Error("失败的演练同样必须留痕")
	}
}

// TestDrillFailsOnEmptyRecordedSum 未记录 sha256 不得默认通过。
func TestDrillFailsOnEmptyRecordedSum(t *testing.T) {
	a := okArtifact()
	a.SHA256 = ""
	m := newMgr(t, &fakeVerifier{sum: "anything"}, &fakeRestorer{}, &fakeAuditor{})
	if err := m.Verify(context.Background(), a); err == nil {
		t.Fatal("未记录 sha256 应失败（不得默认通过）")
	}
}

// TestDrillFailsOnRowCountMismatch 行数不一致 = 备份不可用。
func TestDrillFailsOnRowCountMismatch(t *testing.T) {
	aud := &fakeAuditor{}
	rep := Report{Tables: []TableCheck{
		{Table: "invoices", Expected: 3093, Actual: 3092, ChecksumOK: true},
	}}
	m := newMgr(t, &fakeVerifier{sum: "abc123"}, &fakeRestorer{rep: rep}, aud)

	got, err := m.Drill(context.Background(), okArtifact())
	if err == nil {
		t.Fatal("行数不一致应失败")
	}
	if !strings.Contains(err.Error(), "备份不可用") {
		t.Errorf("错误文案应明确「备份不可用」: %v", err)
	}
	if len(got.Mismatches()) != 1 {
		t.Errorf("应报出 1 张不一致的表，实际 %d", len(got.Mismatches()))
	}
	if aud.calls != 1 {
		t.Error("必须留痕")
	}
}

// TestDrillFailsOnChecksumColumnMismatch 金额校验和不一致也算失败。
func TestDrillFailsOnChecksumColumnMismatch(t *testing.T) {
	rep := Report{Tables: []TableCheck{
		{Table: "finance_ledger_entries", Expected: 733, Actual: 733, ChecksumOK: false},
	}}
	m := newMgr(t, &fakeVerifier{sum: "abc123"}, &fakeRestorer{rep: rep}, &fakeAuditor{})
	if _, err := m.Drill(context.Background(), okArtifact()); err == nil {
		t.Fatal("校验和不一致应失败（金额可能被截断）")
	}
}

// TestEmptyReportIsFailure 没有任何表被比对，等于没做演练。
func TestEmptyReportIsFailure(t *testing.T) {
	m := newMgr(t, &fakeVerifier{sum: "abc123"}, &fakeRestorer{rep: Report{}}, &fakeAuditor{})
	if _, err := m.Drill(context.Background(), okArtifact()); err == nil {
		t.Fatal("空报告（没比对任何表）必须视为失败")
	}
}

// TestRestoreErrorPropagates 恢复失败必须上报且留痕。
func TestRestoreErrorPropagates(t *testing.T) {
	aud := &fakeAuditor{}
	m := newMgr(t, &fakeVerifier{sum: "abc123"},
		&fakeRestorer{err: errors.New("temp db unavailable")}, aud)
	if _, err := m.Drill(context.Background(), okArtifact()); err == nil {
		t.Fatal("恢复失败应上报")
	}
	if aud.calls != 1 {
		t.Error("必须留痕")
	}
}

// TestAuditFailurePropagates 留痕失败不得静默吞掉。
func TestAuditFailurePropagates(t *testing.T) {
	aud := &fakeAuditor{err: errors.New("audit db down")}
	rep := Report{Tables: []TableCheck{{Table: "t", Expected: 1, Actual: 1, ChecksumOK: true}}}
	m := newMgr(t, &fakeVerifier{sum: "abc123"}, &fakeRestorer{rep: rep}, aud)
	if _, err := m.Drill(context.Background(), okArtifact()); err == nil {
		t.Fatal("留痕失败应上报")
	}
}

// TestNewRequiresAllDeps 三个依赖缺一不可（尤其 Restorer——缺它就是旧系统的缺陷）。
func TestNewRequiresAllDeps(t *testing.T) {
	v := &fakeVerifier{}
	r := &fakeRestorer{}
	a := &fakeAuditor{}

	cases := []struct {
		name string
		v    Verifier
		r    Restorer
		a    Auditor
	}{
		{"缺 Verifier", nil, r, a},
		{"缺 Restorer", v, nil, a},
		{"缺 Auditor", v, r, nil},
	}
	for _, tc := range cases {
		if _, err := New(tc.v, tc.r, tc.a, nil); err == nil {
			t.Errorf("%s 应报错", tc.name)
		}
	}
}

// TestSumReader 覆盖真实 sha256 计算。
func TestSumReader(t *testing.T) {
	got, err := SumReader(strings.NewReader("hello"))
	if err != nil {
		t.Fatal(err)
	}
	// echo -n hello | sha256sum
	const want = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
	if got != want {
		t.Fatalf("sha256(\"hello\") = %s，期望 %s", got, want)
	}
}

// TestClockInjected 可注入时钟。
func TestClockInjected(t *testing.T) {
	fixed := time.Date(2026, 11, 16, 3, 0, 0, 0, time.UTC)
	rep := Report{Tables: []TableCheck{{Table: "t", Expected: 1, Actual: 1, ChecksumOK: true}}}
	m, err := New(&fakeVerifier{sum: "abc123"}, &fakeRestorer{rep: rep}, &fakeAuditor{},
		func() time.Time { return fixed })
	if err != nil {
		t.Fatal(err)
	}
	got, derr := m.Drill(context.Background(), okArtifact())
	if derr != nil {
		t.Fatal(derr)
	}
	if !got.RestoredAt.Equal(fixed) {
		t.Errorf("RestoredAt = %v，期望 %v", got.RestoredAt, fixed)
	}
}

// TestTempDBPrefixGuard 临时库名必须强制带 `caiwu_drill_` 前缀（红线：绝不碰生产库）。
//
// 这是备份恢复最危险的地方：一旦目标库名写错，DROP DATABASE 会抹掉生产数据。
// 用强制前缀做编译期可见的安全边界。
func TestTempDBPrefixGuard(t *testing.T) {
	// 合法形态
	ok := tempDBPrefix + "1234567890"
	if !strings.HasPrefix(ok, tempDBPrefix) {
		t.Fatal("前缀判断失效")
	}
	if !tempDBNamePattern.MatchString(ok) {
		t.Error("临时库名格式应合法")
	}

	// 非法形态必须被拒
	for _, bad := range []string{"idc", "caiwu", "prod_db", tempDBPrefix + "x; DROP DATABASE idc", "caiwu drill"} {
		if ok := strings.HasPrefix(bad, tempDBPrefix) && tempDBNamePattern.MatchString(bad); ok {
			t.Errorf("%q 不应被接受为临时库名", bad)
		}
	}
}

// TestMySQLRestorerValidate 配置缺失必须在执行任何 SQL 前失败。
func TestMySQLRestorerValidate(t *testing.T) {
	m := &MySQLRestorer{} // 全空
	if err := m.validate(Artifact{Path: "/tmp/x.sql"}); err == nil {
		t.Fatal("AdminDSN 为空应报错")
	}

	m.AdminDSN = "u:p@tcp(h:3306)/"
	if err := m.validate(Artifact{Path: "/tmp/x.sql"}); err == nil {
		t.Fatal("表清单为空应报错（空清单等于没演练）")
	}

	m.Tables = []string{"invoices"}
	if err := m.validate(Artifact{Path: "/nonexistent/path.sql"}); err == nil {
		t.Fatal("备份文件不存在应报错")
	}
}

// TestSourceDBNameFallback DSN 无库名时回退到 idc（旧库名）。
func TestSourceDBNameFallback(t *testing.T) {
	cases := []struct{ dsn, want string }{
		{"u:p@tcp(h:3306)/idc", "idc"},
		{"u:p@tcp(h:3306)/idc?parseTime=true", "idc"},
		{"u:p@tcp(h:3306)/", "idc"},
		{"u:p@tcp(h:3306)", "idc"},
	}
	for _, tc := range cases {
		m := &MySQLRestorer{AdminDSN: tc.dsn}
		if got := m.sourceDBName(); got != tc.want {
			t.Errorf("sourceDBName(%q) = %q，期望 %q", tc.dsn, got, tc.want)
		}
	}
}

// TestCountRowsRejectsInjection 库名/表名含非字母数字时必须拒绝（防 SQL 注入）。
func TestCountRowsRejectsInjection(t *testing.T) {
	m := &MySQLRestorer{AdminDSN: "u:p@tcp(h:3306)/"}
	if _, err := m.countRows(context.Background(), "idc; DROP DATABASE x", "t"); err == nil {
		t.Fatal("库名含分号必须被拒")
	}
	if _, err := m.countRows(context.Background(), "idc", "t`; DROP TABLE x; --"); err == nil {
		t.Fatal("表名含反引号必须被拒")
	}
}

// TestFileVerifierSumsRealFile FileVerifier 必须有直接测试（ENGINEERING §4.2）。
//
// 之前它 0% 覆盖——所有校验测试都用 fakeVerifier 替身，
// 生产实现「打开文件 + 算 sha256」从未被验证过。
func TestFileVerifierSumsRealFile(t *testing.T) {
	dir := t.TempDir()
	p := dir + "/dump.sql"
	content := []byte("CREATE TABLE t (id INT);\n")
	if err := os.WriteFile(p, content, 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := FileVerifier{}.Sum(context.Background(), p)
	if err != nil {
		t.Fatalf("Sum: %v", err)
	}
	// 与 SumReader 的结果必须一致（同一份内容）
	want, err := SumReader(bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("sha256 = %s，期望 %s", got, want)
	}
}

// TestFileVerifierMissingFile 不存在的文件必须报错（不能返回空摘要当成通过）。
func TestFileVerifierMissingFile(t *testing.T) {
	_, err := FileVerifier{}.Sum(context.Background(), t.TempDir()+"/nope.sql")
	if err == nil {
		t.Fatal("不存在的文件应报错")
	}
}

// TestMySQLRestorerImportDumpMissingBinary mysql 客户端路径无效时必须报错。
//
// 这是 `importDump` 的可测部分：不需要真实 MySQL，只验证「调起客户端失败时向上暴露」。
func TestMySQLRestorerImportDumpMissingBinary(t *testing.T) {
	m := &MySQLRestorer{AdminDSN: "u:p@tcp(127.0.0.1:1)/", MysqlBin: "/nonexistent/mysql-binary"}
	err := m.importDump(context.Background(), "/dev/null", "caiwu_drill_x")
	if err == nil {
		t.Fatal("客户端不存在时应报错")
	}
}

// TestMySQLRestorerRestoreRejectsBadArtifact RestoreToTemp 的前置校验必须工作。
func TestMySQLRestorerRestoreRejectsBadArtifact(t *testing.T) {
	m := &MySQLRestorer{AdminDSN: "u:p@tcp(127.0.0.1:1)/", Tables: []string{"invoices"}}
	if _, err := m.RestoreToTemp(context.Background(), Artifact{Path: "/nonexistent.sql"}); err == nil {
		t.Fatal("备份文件不存在时 RestoreToTemp 应报错（且不得触碰数据库）")
	}
}
