package archive

// 归档批次领域层测试：状态归一化、用例层 fail-closed、错误出口。
//
// # 这份测试要钉死的四件事
//
//  1. **状态归一化必须 fail-closed**：未知状态 → failed，绝不显示成
//     published/staged。未知状态若被显示成「可用」，运维会据此决定
//     「可以删源数据」，而那是不可逆动作。
//  2. **sha256 为空不得默认通过**：没校验过的归档不是「无需校验」。
//  3. **行数必须精确相等**：多一行同样是归档物被换过的证据。
//  4. **「读不到归档物」与「校验不通过」是两种结果**：前者 error，
//     后者 ok=false。混在一起会掩盖故障类型。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 夹具 ──────────────────────────────────────────────────────────

var testNow = time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)

// fakeRepo 是内存仓储。
type fakeRepo struct {
	batches map[string]BatchRecord
	list    []BatchRecord
	listErr error
	cntErr  error
	getErr  error
	// lastQuery 记录最后一次 List 的筛选条件（断言 channel 透传）。
	lastQuery BatchQuery
	lastLimit int
	lastOff   int
}

func (f *fakeRepo) List(_ context.Context, q BatchQuery, limit, offset int) ([]BatchRecord, error) {
	f.lastQuery, f.lastLimit, f.lastOff = q, limit, offset
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.list, nil
}

func (f *fakeRepo) Count(_ context.Context, q BatchQuery) (int, error) {
	f.lastQuery = q
	if f.cntErr != nil {
		return 0, f.cntErr
	}
	return len(f.list), nil
}

func (f *fakeRepo) Get(_ context.Context, id string) (BatchRecord, error) {
	if f.getErr != nil {
		return BatchRecord{}, f.getErr
	}
	b, ok := f.batches[id]
	if !ok {
		return BatchRecord{}, ErrBatchNotFound
	}
	return b, nil
}

// fakeReader 是内存归档物读取器。
type fakeReader struct {
	info    ArtifactInfo
	infoErr error
	sample  Sample
	smpErr  error
	// lastPath 记录读取路径（断言「取的是批次里的 object_path」）。
	lastPath  string
	lastLimit int
}

func (f *fakeReader) Inspect(_ context.Context, path string) (ArtifactInfo, error) {
	f.lastPath = path
	return f.info, f.infoErr
}

func (f *fakeReader) ReadSample(_ context.Context, path string, limit int) (Sample, error) {
	f.lastPath, f.lastLimit = path, limit
	return f.sample, f.smpErr
}

// newTestService 构造带固定时钟的服务。
func newTestService(t *testing.T, repo *fakeRepo, reader *fakeReader) *Service {
	t.Helper()
	svc, err := NewService(repo, reader, func() time.Time { return testNow })
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

// goodBatch 返回一个各字段自洽的健康批次。
func goodBatch(id string) BatchRecord {
	return BatchRecord{
		ID:           id,
		Channel:      "platform_activity_logs",
		Status:       BatchStatusPublished,
		CreatedAt:    testNow.Add(-24 * time.Hour),
		RowCount:     120,
		ManifestHash: strings.Repeat("a1", 32),
		ObjectPath:   "/var/archives/" + id + ".ndjson",
	}
}

// ── 状态归一化 ────────────────────────────────────────────────────

// TestNormalizeBatchStatusKnownValues 历史状态必须映射到明确语义。
func TestNormalizeBatchStatusKnownValues(t *testing.T) {
	cases := []struct {
		raw  string
		want BatchStatus
	}{
		{"completed", BatchStatusPublished},
		{"planned", BatchStatusStaged},
		{"staging", BatchStatusStaged},
		{"verified", BatchStatusVerified},
		{"published", BatchStatusPublished},
		// purging：源数据正在删，但归档物仍完整 → 仍是 published。
		// 映射成 failed 会让恢复校验被误判为「批次不可用」。
		{"purging", BatchStatusPublished},
		{"purged", BatchStatusPurged},
		{"failed", BatchStatusFailed},
		{"needs_recovery", BatchStatusFailed},
	}
	for _, c := range cases {
		if got := NormalizeBatchStatus(c.raw); got != c.want {
			t.Errorf("NormalizeBatchStatus(%q) = %q，期望 %q", c.raw, got, c.want)
		}
	}
}

// TestNormalizeBatchStatusUnknownFailsClosed 未知状态一律 failed。
//
// 这条是安全属性：库里出现契约外状态（升级新增 / 手工改库写错）时，
// 界面必须显示成「需要人工处置」，而不是最像的那个可用状态。
func TestNormalizeBatchStatusUnknownFailsClosed(t *testing.T) {
	for _, raw := range []string{"", "running", "PUBLISHED", "archived", " ", "成功"} {
		if got := NormalizeBatchStatus(raw); got != BatchStatusFailed {
			t.Errorf("未知状态 %q 必须归一为 failed，实际 %q", raw, got)
		}
	}
}

// TestBatchStatusValidClosedSet 5 态闭集。
func TestBatchStatusValidClosedSet(t *testing.T) {
	for _, s := range []BatchStatus{
		BatchStatusStaged, BatchStatusVerified, BatchStatusPublished,
		BatchStatusPurged, BatchStatusFailed,
	} {
		if !s.Valid() {
			t.Errorf("%q 应在闭集内", s)
		}
	}
	for _, s := range []BatchStatus{"", "done", "needs_recovery"} {
		if s.Valid() {
			t.Errorf("%q 不应在闭集内", s)
		}
	}
}

// ── 构造器 fail-closed ────────────────────────────────────────────

// TestNewServiceRejectsNilDeps 缺依赖必须启动期失败。
func TestNewServiceRejectsNilDeps(t *testing.T) {
	if _, err := NewService(nil, &fakeReader{}, nil); err == nil {
		t.Error("repo 为 nil 必须报错")
	}
	if _, err := NewService(&fakeRepo{}, nil, nil); err == nil {
		t.Error("reader 为 nil 必须报错")
	}
	if _, err := NewService(&fakeRepo{}, &fakeReader{}, nil); err != nil {
		t.Errorf("clock 为 nil 应回退 time.Now，实际 %v", err)
	}
}

// TestNewHandlerRejectsNilDeps HTTP 层同样 fail-closed。
func TestNewHandlerRejectsNilDeps(t *testing.T) {
	if _, err := NewHandler(Deps{}); err == nil {
		t.Error("Service 为 nil 必须报错")
	}
	svc := newTestService(t, &fakeRepo{}, &fakeReader{})
	if _, err := NewHandler(Deps{Service: svc}); err == nil {
		t.Error("ClaimsFrom 为 nil 必须报错")
	}
}

// ── 列表 ──────────────────────────────────────────────────────────

// TestListPassesFiltersAndPaging 筛选与分页必须原样透传到仓储。
func TestListPassesFiltersAndPaging(t *testing.T) {
	repo := &fakeRepo{list: []BatchRecord{goodBatch("AB-1")}}
	svc := newTestService(t, repo, &fakeReader{})

	page, err := svc.List(context.Background(), BatchQuery{Channel: "platform_activity_logs"}, 50, 100)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if page.Total != 1 || len(page.Items) != 1 {
		t.Fatalf("分页结果错误：total=%d items=%d", page.Total, len(page.Items))
	}
	if repo.lastQuery.Channel != "platform_activity_logs" {
		t.Errorf("channel 未透传: %q", repo.lastQuery.Channel)
	}
	if repo.lastLimit != 50 || repo.lastOff != 100 {
		t.Errorf("limit/offset 错误: %d/%d", repo.lastLimit, repo.lastOff)
	}
}

// TestListDefendsAgainstZeroLimit limit<=0 必须回退默认值而不是传 0 给 SQL。
func TestListDefendsAgainstZeroLimit(t *testing.T) {
	repo := &fakeRepo{}
	svc := newTestService(t, repo, &fakeReader{})
	if _, err := svc.List(context.Background(), BatchQuery{}, 0, -5); err != nil {
		t.Fatalf("List: %v", err)
	}
	if repo.lastLimit != 20 {
		t.Errorf("limit 应回退 20，实际 %d", repo.lastLimit)
	}
	if repo.lastOff != 0 {
		t.Errorf("负 offset 应归零，实际 %d", repo.lastOff)
	}
}

// TestListPropagatesRepoError 仓储故障必须冒泡（不得返回空页伪装「没有数据」）。
func TestListPropagatesRepoError(t *testing.T) {
	boom := errors.New("db down")
	svc := newTestService(t, &fakeRepo{listErr: boom}, &fakeReader{})
	if _, err := svc.List(context.Background(), BatchQuery{}, 10, 0); err == nil {
		t.Fatal("仓储故障必须返回 error")
	}

	svc = newTestService(t, &fakeRepo{cntErr: boom}, &fakeReader{})
	if _, err := svc.List(context.Background(), BatchQuery{}, 10, 0); err == nil {
		t.Fatal("计数故障必须返回 error")
	}
}

// ── 抽样 ──────────────────────────────────────────────────────────

// TestSampleUsesBatchObjectPath 抽样必须读批次里记录的 object_path。
func TestSampleUsesBatchObjectPath(t *testing.T) {
	b := goodBatch("AB-9")
	repo := &fakeRepo{batches: map[string]BatchRecord{b.ID: b}}
	reader := &fakeReader{sample: Sample{Rows: []map[string]any{{"id": 1}}, Truncated: true}}
	svc := newTestService(t, repo, reader)

	got, err := svc.Sample(context.Background(), b.ID, 10)
	if err != nil {
		t.Fatalf("Sample: %v", err)
	}
	if !got.Truncated || len(got.Rows) != 1 {
		t.Errorf("抽样结果错误: %+v", got)
	}
	if reader.lastPath != b.ObjectPath {
		t.Errorf("读取路径应为 %q，实际 %q", b.ObjectPath, reader.lastPath)
	}
	if reader.lastLimit != 10 {
		t.Errorf("limit 未透传: %d", reader.lastLimit)
	}
}

// TestSampleValidatesLimit 越界 limit 必须 422 语义（errs 校验错误）。
func TestSampleValidatesLimit(t *testing.T) {
	b := goodBatch("AB-9")
	svc := newTestService(t, &fakeRepo{batches: map[string]BatchRecord{b.ID: b}}, &fakeReader{})
	for _, limit := range []int{0, -1, SampleMaxLimit + 1} {
		_, err := svc.Sample(context.Background(), b.ID, limit)
		e := errs.As(err)
		if e == nil || e.Code != errs.CodePLTValidationFailed {
			t.Errorf("limit=%d 应返回 PLT_VALIDATION_FAILED，实际 %v", limit, err)
		}
	}
}

// TestSampleNotFound 批次不存在 → ErrBatchNotFound。
func TestSampleNotFoundService(t *testing.T) {
	svc := newTestService(t, &fakeRepo{}, &fakeReader{})
	if _, err := svc.Sample(context.Background(), "AB-none", 10); !errors.Is(err, ErrBatchNotFound) {
		t.Fatalf("应返回 ErrBatchNotFound，实际 %v", err)
	}
}

// TestSampleEmptyObjectPath 未记录路径的批次不得去读 ""（会打开当前目录）。
func TestSampleEmptyObjectPath(t *testing.T) {
	b := goodBatch("AB-1")
	b.ObjectPath = ""
	repo := &fakeRepo{batches: map[string]BatchRecord{b.ID: b}}
	reader := &fakeReader{}
	svc := newTestService(t, repo, reader)

	_, err := svc.Sample(context.Background(), b.ID, 10)
	if !errors.Is(err, ErrArtifactUnavailable) {
		t.Fatalf("应返回 ErrArtifactUnavailable，实际 %v", err)
	}
	if reader.lastPath != "" {
		t.Error("不得用空路径调用读取器")
	}
}

// TestSampleReaderErrorIsUnavailable 读取失败 → ErrArtifactUnavailable（不是 ok=false）。
func TestSampleReaderErrorIsUnavailable(t *testing.T) {
	b := goodBatch("AB-1")
	repo := &fakeRepo{batches: map[string]BatchRecord{b.ID: b}}
	reader := &fakeReader{smpErr: errors.New("permission denied")}
	svc := newTestService(t, repo, reader)

	_, err := svc.Sample(context.Background(), b.ID, 10)
	if !errors.Is(err, ErrArtifactUnavailable) {
		t.Fatalf("应返回 ErrArtifactUnavailable，实际 %v", err)
	}
}

// ── 恢复校验 ──────────────────────────────────────────────────────

// TestCheckRestoreHealthy 全部一致时 ok=true 且无 errors。
func TestCheckRestoreHealthy(t *testing.T) {
	b := goodBatch("AB-1")
	repo := &fakeRepo{batches: map[string]BatchRecord{b.ID: b}}
	reader := &fakeReader{info: ArtifactInfo{
		SizeBytes: 1024, SHA256: b.ManifestHash, Rows: b.RowCount}}
	svc := newTestService(t, repo, reader)

	res, err := svc.CheckRestore(context.Background(), b.ID)
	if err != nil {
		t.Fatalf("CheckRestore: %v", err)
	}
	if !res.OK {
		t.Fatalf("健康批次应通过，errors=%v", res.Errors)
	}
	if len(res.Errors) != 0 {
		t.Errorf("通过的批次不应有 errors: %v", res.Errors)
	}
	if len(res.Tables) != 1 || !res.Tables[0].OK ||
		res.Tables[0].Name != b.Channel ||
		res.Tables[0].ExpectedRows != b.RowCount ||
		res.Tables[0].ActualRows != b.RowCount {
		t.Errorf("逐表结果错误: %+v", res.Tables)
	}
	if res.CheckedAt != testNow.UTC() {
		t.Errorf("checked_at 应取注入时钟，实际 %v", res.CheckedAt)
	}
	if res.Checksum != b.ManifestHash || res.ExpectedChecksum != b.ManifestHash {
		t.Errorf("校验和字段错误: %+v", res)
	}
}

// TestCheckRestoreChecksumMismatch **fail-closed 的核心用例**：
// sha256 不一致必须 ok=false，且 errors 非空、说明「不匹配」而不是「零命中」。
func TestCheckRestoreChecksumMismatch(t *testing.T) {
	b := goodBatch("AB-1")
	repo := &fakeRepo{batches: map[string]BatchRecord{b.ID: b}}
	reader := &fakeReader{info: ArtifactInfo{
		SHA256: strings.Repeat("ff", 32), Rows: b.RowCount}}
	svc := newTestService(t, repo, reader)

	res, err := svc.CheckRestore(context.Background(), b.ID)
	if err != nil {
		t.Fatalf("有结论的失败不应返回 error: %v", err)
	}
	if res.OK {
		t.Fatal("sha256 不匹配必须 ok=false")
	}
	if len(res.Errors) == 0 {
		t.Fatal("ok=false 时 errors 不得为空（否则运维无从处置）")
	}
	if !strings.Contains(res.Errors[0], "sha256") {
		t.Errorf("errors 应说明是 sha256 不匹配: %v", res.Errors)
	}
	if res.Checksum != strings.Repeat("ff", 32) {
		t.Errorf("应回显实际校验和: %q", res.Checksum)
	}
	if res.Tables[0].OK {
		t.Error("逐表结论也应为 false")
	}
}

// TestCheckRestoreMissingRecordedChecksum 记录为空 = 从未校验，不得默认通过。
func TestCheckRestoreMissingRecordedChecksum(t *testing.T) {
	b := goodBatch("AB-1")
	b.ManifestHash = ""
	repo := &fakeRepo{batches: map[string]BatchRecord{b.ID: b}}
	reader := &fakeReader{info: ArtifactInfo{SHA256: strings.Repeat("a1", 32), Rows: b.RowCount}}
	svc := newTestService(t, repo, reader)

	res, err := svc.CheckRestore(context.Background(), b.ID)
	if err != nil {
		t.Fatalf("CheckRestore: %v", err)
	}
	if res.OK {
		t.Fatal("无记录校验和时必须 ok=false")
	}
	if len(res.Errors) == 0 {
		t.Fatal("必须给出原因")
	}
}

// TestCheckRestoreRowCountMismatch 行数不等必须失败，且**多一行也算**。
func TestCheckRestoreRowCountMismatch(t *testing.T) {
	for _, actual := range []int64{119, 121} {
		b := goodBatch("AB-1")
		repo := &fakeRepo{batches: map[string]BatchRecord{b.ID: b}}
		reader := &fakeReader{info: ArtifactInfo{SHA256: b.ManifestHash, Rows: actual}}
		svc := newTestService(t, repo, reader)

		res, err := svc.CheckRestore(context.Background(), b.ID)
		if err != nil {
			t.Fatalf("CheckRestore: %v", err)
		}
		if res.OK {
			t.Fatalf("行数 %d ≠ %d 必须 ok=false", actual, b.RowCount)
		}
		if res.Tables[0].ActualRows != actual {
			t.Errorf("应回显实际行数 %d，实际 %d", actual, res.Tables[0].ActualRows)
		}
	}
}

// TestCheckRestoreChecksumCaseInsensitive 大小写不同的十六进制摘要视为一致。
//
// 库里是 CHAR(64)，历史数据可能存大写；按字节比较会产生代价最高的误报
// （运维会去重新导出，而归档其实完好）。
func TestCheckRestoreChecksumCaseInsensitive(t *testing.T) {
	b := goodBatch("AB-1")
	b.ManifestHash = strings.ToUpper(b.ManifestHash)
	repo := &fakeRepo{batches: map[string]BatchRecord{b.ID: b}}
	reader := &fakeReader{info: ArtifactInfo{
		SHA256: strings.ToLower(b.ManifestHash), Rows: b.RowCount}}
	svc := newTestService(t, repo, reader)

	res, err := svc.CheckRestore(context.Background(), b.ID)
	if err != nil {
		t.Fatalf("CheckRestore: %v", err)
	}
	if !res.OK {
		t.Fatalf("大小写差异不应判失败，errors=%v", res.Errors)
	}
}

// TestCheckRestoreArtifactUnreadable 读不到归档物 → error（不是 ok=false）。
func TestCheckRestoreArtifactUnreadable(t *testing.T) {
	b := goodBatch("AB-1")
	repo := &fakeRepo{batches: map[string]BatchRecord{b.ID: b}}
	reader := &fakeReader{infoErr: errors.New("no such file")}
	svc := newTestService(t, repo, reader)

	_, err := svc.CheckRestore(context.Background(), b.ID)
	if !errors.Is(err, ErrArtifactUnavailable) {
		t.Fatalf("应返回 ErrArtifactUnavailable，实际 %v", err)
	}
	if errs.As(err) != nil {
		t.Error("读不到归档物不是业务错误码，不应包装成 errs.Error")
	}
}

// TestCheckRestoreNotFound 批次不存在 → ErrBatchNotFound（handler 映射 404）。
func TestCheckRestoreNotFound(t *testing.T) {
	svc := newTestService(t, &fakeRepo{}, &fakeReader{})
	if _, err := svc.CheckRestore(context.Background(), "AB-none"); !errors.Is(err, ErrBatchNotFound) {
		t.Fatalf("应返回 ErrBatchNotFound，实际 %v", err)
	}
}

// TestCheckRestoreRepoErrorWrapped 仓储故障必须带上下文冒泡。
func TestCheckRestoreRepoErrorWrapped(t *testing.T) {
	boom := errors.New("db down")
	svc := newTestService(t, &fakeRepo{getErr: boom}, &fakeReader{})
	_, err := svc.CheckRestore(context.Background(), "AB-1")
	if !errors.Is(err, boom) {
		t.Fatalf("应保留原始错误，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "归档批次") {
		t.Errorf("错误应带上下文: %v", err)
	}
}

// TestEqualFoldHex 边界：长度不同、非十六进制字符、大小写混合。
//
// **只折叠 A–F**，不调用 strings.EqualFold：后者会做完整的 Unicode 折叠，
// 对「只可能是十六进制的摘要」来说既慢又宽（`Ｇ` 全角字母也会被折叠）。
// 非十六进制字符原样比较，因此 "g1" ≠ "G1"——这类值本来就不该出现，
// 判成不匹配（fail-closed）比猜它相等更安全。
func TestEqualFoldHex(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"abc", "ABC", true},
		{"abc", "abd", false},
		{"abc", "ab", false},
		{"", "", true},
		{"g1", "G1", false}, // 非十六进制字符不折叠
		{"aF09", "Af09", true},
	}
	for _, c := range cases {
		if got := equalFoldHex(c.a, c.b); got != c.want {
			t.Errorf("equalFoldHex(%q,%q)=%v，期望 %v", c.a, c.b, got, c.want)
		}
	}
}
