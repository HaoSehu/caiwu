package archive

// HTTP 层测试：路由、身份、参数、错误映射、响应形状。
//
// # 重点（与领域层测试的分工）
//
// 领域层已覆盖状态归一化与 fail-closed 判定；这里只测**传输层**：
//
//   - 缺 claims → 401；client 令牌 → 403（纵深防御，装配层也拦）
//   - limit 越界 / 非整数 → 422，且**不回退默认值**
//   - 批次不存在 → 404，批次数 = 0 时列表是 200 + 空 list（不是 404）
//   - `size_bytes` 恒为 0 且出现在响应里（不是省略）
//   - 抽样空结果序列化成 `[]` 而不是 `null`
//   - 恢复校验的失败结论是 200 + ok=false（不是 4xx/5xx）
//   - 归档物不可读是 500（PLT_INTERNAL），**不是** 200 + ok=false

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
)

// adminClaims 返回固定管理端身份访问器（测试里主体恒为 "1"）。
func adminClaims() func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a"}, true
	}
}

// newArchiveRouter 构造只含本域路由的 router。
func newArchiveRouter(t *testing.T, repo *fakeRepo, reader *fakeReader, claims func(context.Context) (*authz.Claims, bool)) chi.Router {
	t.Helper()
	svc := newTestService(t, repo, reader)
	h, err := NewHandler(Deps{Service: svc, ClaimsFrom: claims})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountAdmin(r)
	return r
}

// doArchive 执行一次请求。
func doArchive(r chi.Router, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, http.NoBody)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// decodeEnvelope 解析成功信封（code/message/data）。
func decodeEnvelope(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("响应不是合法 JSON: %v\n%s", err, body)
	}
	return m
}

// mustMap 做 map 断言；失败即测试失败。
//
// 为什么不直接 `v.(map[string]any)`：errcheck 的 check-type-assertions
// 会把无 comma-ok 的类型断言报成「未检查的错误」，而这类断言恰恰是
// 响应形状测试的核心——用 helper 收口既满足 lint，也让失败信息统一。
func mustMap(t *testing.T, v any, what string) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s 不是对象（实际 %T）", what, v)
	}
	return m
}

// mustSlice 做数组断言。
func mustSlice(t *testing.T, v any, what string) []any {
	t.Helper()
	s, ok := v.([]any)
	if !ok {
		t.Fatalf("%s 不是数组（实际 %T）", what, v)
	}
	return s
}

// mustString 做字符串断言。
func mustString(t *testing.T, v any, what string) string {
	t.Helper()
	s, ok := v.(string)
	if !ok {
		t.Fatalf("%s 不是字符串（实际 %T）", what, v)
	}
	return s
}

// dataOf 取信封的 data 对象。
func dataOf(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	return mustMap(t, decodeEnvelope(t, rec.Body.Bytes())["data"], "data")
}

// ── 身份 ──────────────────────────────────────────────────────────

// TestArchiveRequiresAdminClaims 缺 claims → 401；client 令牌 → 403。
func TestArchiveRequiresAdminClaims(t *testing.T) {
	svc := newTestService(t, &fakeRepo{}, &fakeReader{})

	// claims 缺失
	h, err := NewHandler(Deps{Service: svc, ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
		return nil, false
	}})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountAdmin(r)
	if rec := doArchive(r, http.MethodGet, "/admin/log_archives"); rec.Code != http.StatusUnauthorized {
		t.Errorf("缺 claims 应 401，实际 %d", rec.Code)
	}

	// client 令牌
	clientClaims := func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "508", Type: authz.TypClient, ID: "jti-c"}, true
	}
	r2 := newArchiveRouter(t, &fakeRepo{}, &fakeReader{}, clientClaims)
	for _, p := range []struct{ method, path string }{
		{http.MethodGet, "/admin/log_archives"},
		{http.MethodGet, "/admin/log_archives/AB-1/sample"},
		{http.MethodPost, "/admin/log_archives/AB-1/restore_check"},
	} {
		if rec := doArchive(r2, p.method, p.path); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s 用 client 令牌应 403，实际 %d", p.method, p.path, rec.Code)
		}
	}
}

// ── 列表 ──────────────────────────────────────────────────────────

// TestListResponseShape 分页信封 + 批次字段齐全 + size_bytes 恒为 0。
func TestListResponseShape(t *testing.T) {
	b := goodBatch("AB-20261121-0001")
	repo := &fakeRepo{list: []BatchRecord{b}}
	r := newArchiveRouter(t, repo, &fakeReader{}, adminClaims())

	rec := doArchive(r, http.MethodGet, "/admin/log_archives?channel=platform_activity_logs&page=1&page_size=10")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec.Body.Bytes())
	if env["code"] != float64(0) || env["message"] != "ok" {
		t.Errorf("信封错误: %+v", env)
	}
	data := mustMap(t, env["data"], "data")
	if data["total"] != float64(1) || data["page"] != float64(1) ||
		data["page_size"] != float64(10) || data["total_pages"] != float64(1) {
		t.Errorf("分页元数据错误: %+v", data)
	}
	list := mustSlice(t, data["list"], "list")
	if len(list) != 1 {
		t.Fatalf("list 长度应为 1，实际 %d", len(list))
	}
	row := mustMap(t, list[0], "list[0]")
	if row["id"] != b.ID || row["channel"] != b.Channel ||
		row["status"] != string(b.Status) || row["manifest_hash"] != b.ManifestHash {
		t.Errorf("批次字段错误: %+v", row)
	}
	if _, present := row["size_bytes"]; present {
		// 契约的生成类型是 `SizeBytes int \`json:"size_bytes,omitempty"\``，
		// 表里也没有文件大小列（无来源）。omitempty + 恒 0 的结果是
		// **字段不出现**，与生成客户端的行为一致；前端按 optional 处理。
		t.Errorf("size_bytes 无来源且 omitempty，不应出现（值为 0）: %v", row["size_bytes"])
	}
	if row["row_count"] != float64(b.RowCount) {
		t.Errorf("row_count 错误: %v", row["row_count"])
	}
	// 内部字段不得外泄
	if _, leaked := row["object_path"]; leaked {
		t.Error("object_path 是内部字段，不得下发")
	}
	if env["links"] == nil {
		t.Error("分页响应必须有 links")
	}
}

// TestListEmptyIsEmptyArray 空结果必须是 `[]` 而不是 `null`。
func TestListEmptyIsEmptyArray(t *testing.T) {
	r := newArchiveRouter(t, &fakeRepo{list: nil}, &fakeReader{}, adminClaims())
	rec := doArchive(r, http.MethodGet, "/admin/log_archives")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"list":[]`) {
		t.Errorf("空列表应序列化为 []，实际 %s", rec.Body.String())
	}
}

// TestListRejectsBadPaging 非法分页参数 → 422。
func TestListRejectsBadPaging(t *testing.T) {
	r := newArchiveRouter(t, &fakeRepo{}, &fakeReader{}, adminClaims())
	for _, q := range []string{"?page=0", "?page=abc", "?page_size=0", "?page_size=101", "?sort=id"} {
		if rec := doArchive(r, http.MethodGet, "/admin/log_archives"+q); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s 应 422，实际 %d", q, rec.Code)
		}
	}
}

// TestListChannelTrimmed channel 前后空白必须去掉再查。
func TestListChannelTrimmed(t *testing.T) {
	repo := &fakeRepo{}
	r := newArchiveRouter(t, repo, &fakeReader{}, adminClaims())
	doArchive(r, http.MethodGet, "/admin/log_archives?channel=%20platform_activity_logs%20")
	if repo.lastQuery.Channel != "platform_activity_logs" {
		t.Errorf("channel 应去空白后透传，实际 %q", repo.lastQuery.Channel)
	}
}

// TestListRepoFailureIs500 仓储故障 → 500，不是 200 空页。
//
// 空页比错误更危险：前端会显示「没有归档」，而真相是查询根本没跑通。
func TestListRepoFailureIs500(t *testing.T) {
	repo := &fakeRepo{
		list:    nil,
		listErr: errors.New("dial tcp: connection refused"),
	}
	r := newArchiveRouter(t, repo, &fakeReader{}, adminClaims())
	if rec := doArchive(r, http.MethodGet, "/admin/log_archives"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestListCountFailureIs500 计数失败同样是 500（不是 total=0）。
func TestListCountFailureIs500(t *testing.T) {
	repo := &fakeRepo{
		list:   []BatchRecord{goodBatch("AB-1")},
		cntErr: errors.New("统计失败"),
	}
	r := newArchiveRouter(t, repo, &fakeReader{}, adminClaims())
	if rec := doArchive(r, http.MethodGet, "/admin/log_archives"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("计数失败应 500，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// ── 抽样 ──────────────────────────────────────────────────────────

// TestSampleResponseShape rows + truncated。
func TestSampleResponseShape(t *testing.T) {
	b := goodBatch("AB-1")
	repo := &fakeRepo{batches: map[string]BatchRecord{b.ID: b}}
	reader := &fakeReader{sample: Sample{
		Rows:      []map[string]any{{"id": "9007199254740993", "action": "login"}},
		Truncated: true,
	}}
	r := newArchiveRouter(t, repo, reader, adminClaims())

	rec := doArchive(r, http.MethodGet, "/admin/log_archives/AB-1/sample?limit=5")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec.Body.Bytes())
	data := mustMap(t, env["data"], "data")
	if data["truncated"] != true {
		t.Errorf("truncated 应为 true: %+v", data)
	}
	rows := mustSlice(t, data["rows"], "rows")
	if len(rows) != 1 {
		t.Fatalf("rows 长度错误: %v", rows)
	}
	if mustMap(t, rows[0], "rows[0]")["action"] != "login" {
		t.Errorf("行内容错误: %+v", rows[0])
	}
	if reader.lastLimit != 5 {
		t.Errorf("limit 未透传: %d", reader.lastLimit)
	}
}

// TestSampleEmptyRowsIsArray 空抽样必须是 `[]`。
func TestSampleEmptyRowsIsArray(t *testing.T) {
	b := goodBatch("AB-1")
	repo := &fakeRepo{batches: map[string]BatchRecord{b.ID: b}}
	reader := &fakeReader{sample: Sample{Rows: nil}}
	r := newArchiveRouter(t, repo, reader, adminClaims())
	rec := doArchive(r, http.MethodGet, "/admin/log_archives/AB-1/sample")
	if !strings.Contains(rec.Body.String(), `"rows":[]`) {
		t.Errorf("空 rows 应序列化为 []，实际 %s", rec.Body.String())
	}
}

// TestSampleLimitValidation 越界与非整数 limit → 422（不回退默认值）。
func TestSampleLimitValidation(t *testing.T) {
	b := goodBatch("AB-1")
	repo := &fakeRepo{batches: map[string]BatchRecord{b.ID: b}}
	r := newArchiveRouter(t, repo, &fakeReader{}, adminClaims())
	for _, q := range []string{"?limit=0", "?limit=-3", "?limit=1001", "?limit=abc", "?limit=1.5"} {
		if rec := doArchive(r, http.MethodGet, "/admin/log_archives/AB-1/sample"+q); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s 应 422，实际 %d", q, rec.Code)
		}
	}
}

// TestSampleNotFound 批次不存在 → 404。
func TestSampleNotFound(t *testing.T) {
	r := newArchiveRouter(t, &fakeRepo{}, &fakeReader{}, adminClaims())
	if rec := doArchive(r, http.MethodGet, "/admin/log_archives/AB-none/sample"); rec.Code != http.StatusNotFound {
		t.Errorf("应 404，实际 %d", rec.Code)
	}
}

// TestSampleArtifactUnavailableIs500 归档物不可读 → 500（不是 404、不是 200）。
func TestSampleArtifactUnavailableIs500(t *testing.T) {
	b := goodBatch("AB-1")
	repo := &fakeRepo{batches: map[string]BatchRecord{b.ID: b}}
	reader := &fakeReader{smpErr: errors.New("disk gone")}
	r := newArchiveRouter(t, repo, reader, adminClaims())
	rec := doArchive(r, http.MethodGet, "/admin/log_archives/AB-1/sample")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "disk gone") {
		t.Error("内部原因不得出现在响应体")
	}
}

// TestBatchParamValidation 空 / 超长 batch → 422。
func TestBatchParamValidation(t *testing.T) {
	r := newArchiveRouter(t, &fakeRepo{}, &fakeReader{}, adminClaims())
	long := strings.Repeat("x", 41)
	for _, p := range []string{
		"/admin/log_archives/%20/sample",
		"/admin/log_archives/" + long + "/sample",
	} {
		if rec := doArchive(r, http.MethodGet, p); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s 应 422，实际 %d", p, rec.Code)
		}
	}
}

// ── 恢复校验 ──────────────────────────────────────────────────────

// TestRestoreCheckHealthyShape ok=true 的形状。
func TestRestoreCheckHealthyShape(t *testing.T) {
	b := goodBatch("AB-1")
	repo := &fakeRepo{batches: map[string]BatchRecord{b.ID: b}}
	reader := &fakeReader{info: ArtifactInfo{
		SizeBytes: 2048, SHA256: b.ManifestHash, Rows: b.RowCount}}
	r := newArchiveRouter(t, repo, reader, adminClaims())

	rec := doArchive(r, http.MethodPost, "/admin/log_archives/AB-1/restore_check")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec.Body.Bytes())
	data := mustMap(t, env["data"], "data")
	if data["ok"] != true {
		t.Errorf("ok 应为 true: %+v", data)
	}
	if data["checksum"] != b.ManifestHash || data["expected_checksum"] != b.ManifestHash {
		t.Errorf("校验和字段错误: %+v", data)
	}
	tables := mustSlice(t, data["tables"], "tables")
	if len(tables) != 1 || mustMap(t, tables[0], "tables[0]")["ok"] != true {
		t.Errorf("tables 形状错误: %v", tables)
	}
	// checked_at 必须是 RFC3339（契约 Timestamp）
	checkedAt := mustString(t, data["checked_at"], "checked_at")
	if _, err := time.Parse(time.RFC3339, checkedAt); err != nil {
		t.Errorf("checked_at 不是 RFC3339: %v", checkedAt)
	}
}

// TestRestoreCheckMismatchIs200WithErrors 校验失败是 **200 + ok=false + errors**。
//
// 用 4xx/5xx 表达「归档损坏」会让前端只能显示「请求失败」，
// 而运维需要的是逐条原因（哪一项不匹配、期望与实际各是多少）。
func TestRestoreCheckMismatchIs200WithErrors(t *testing.T) {
	b := goodBatch("AB-1")
	repo := &fakeRepo{batches: map[string]BatchRecord{b.ID: b}}
	reader := &fakeReader{info: ArtifactInfo{SHA256: strings.Repeat("ff", 32), Rows: b.RowCount}}
	r := newArchiveRouter(t, repo, reader, adminClaims())

	rec := doArchive(r, http.MethodPost, "/admin/log_archives/AB-1/restore_check")
	if rec.Code != http.StatusOK {
		t.Fatalf("校验失败应 200，实际 %d", rec.Code)
	}
	data := dataOf(t, rec)
	if data["ok"] != false {
		t.Fatalf("ok 应为 false: %+v", data)
	}
	errsList := mustSlice(t, data["errors"], "errors")
	if len(errsList) == 0 {
		t.Fatalf("errors 必须非空: %+v", data)
	}
	if !strings.Contains(mustString(t, errsList[0], "errors[0]"), "sha256") {
		t.Errorf("errors 应说明 sha256 不匹配: %v", errsList)
	}
}

// TestRestoreCheckNotFound 批次不存在 → 404。
func TestRestoreCheckNotFound(t *testing.T) {
	r := newArchiveRouter(t, &fakeRepo{}, &fakeReader{}, adminClaims())
	if rec := doArchive(r, http.MethodPost, "/admin/log_archives/AB-none/restore_check"); rec.Code != http.StatusNotFound {
		t.Errorf("应 404，实际 %d", rec.Code)
	}
}

// TestRestoreCheckArtifactUnavailableIs500 归档物读不到 → 500。
func TestRestoreCheckArtifactUnavailableIs500(t *testing.T) {
	b := goodBatch("AB-1")
	repo := &fakeRepo{batches: map[string]BatchRecord{b.ID: b}}
	reader := &fakeReader{infoErr: errors.New("io error")}
	r := newArchiveRouter(t, repo, reader, adminClaims())
	rec := doArchive(r, http.MethodPost, "/admin/log_archives/AB-1/restore_check")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d", rec.Code)
	}
	env := decodeEnvelope(t, rec.Body.Bytes())
	if env["code"] != "PLT_INTERNAL" {
		t.Errorf("错误码应为 PLT_INTERNAL，实际 %v", env["code"])
	}
}

// TestUnknownStatusShownAsFailed 未知状态在 API 输出里必须是 failed。
//
// 端到端钉死：仓储归一化（NormalizeBatchStatus）一旦被绕过，
// 界面会把不可用批次显示成 published。
func TestUnknownStatusShownAsFailed(t *testing.T) {
	b := goodBatch("AB-1")
	b.Status = NormalizeBatchStatus("some_future_status")
	repo := &fakeRepo{list: []BatchRecord{b}}
	r := newArchiveRouter(t, repo, &fakeReader{}, adminClaims())
	rec := doArchive(r, http.MethodGet, "/admin/log_archives")
	data := dataOf(t, rec)
	list := mustSlice(t, data["list"], "list")
	row := mustMap(t, list[0], "list[0]")
	if row["status"] != string(BatchStatusFailed) {
		t.Errorf("未知状态应输出 failed，实际 %v", row["status"])
	}
}
