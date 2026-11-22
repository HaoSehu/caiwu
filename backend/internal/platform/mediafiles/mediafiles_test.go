package mediafiles

// 媒体上传端点的测试（域 + HTTP）。
//
// # 这份测试要钉死的五件事
//
//  1. **未接入必须是 501，绝不能是 200 + 伪造的 MediaFile**：
//     伪造成功会让运营以为文件已可被文章引用，而对象根本不存在。
//  2. **参数错误优先于 501**：非法分组 / 空文件 / 超限 / 非 multipart 必须是
//     422，否则客户端会去找运维而不是改请求。
//  3. 缺 claims → 401；client 令牌 → 403；主体非正整数 → 403（不回退到 0）。
//  4. 20 MiB 边界：恰好上限通过、上限 + 1 字节拒绝。
//  5. 成功路径（注入桩存储）：201 + Location + 契约字段齐全。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 夹具 ──────────────────────────────────────────────────────────

// fakeStorage 是 Storage 的内存实现。
type fakeStorage struct {
	file *File
	err  error

	calls int
	last  Upload
}

func (f *fakeStorage) StoreMedia(_ context.Context, in Upload) (*File, error) {
	f.calls++
	f.last = in
	if f.err != nil {
		return nil, f.err
	}
	if f.file != nil {
		return f.file, nil
	}
	return &File{
		ID:          11,
		URL:         "/uploads/content/20261121/cover.png",
		Filename:    "cover.png",
		SizeBytes:   in.SizeBytes,
		ContentType: in.ContentType,
		Kind:        "image",
		Group:       groupPtr(in.Group),
		Driver:      "local",
		CreatedAt:   time.Date(2026, 11, 21, 9, 30, 0, 0, time.UTC),
	}, nil
}

// groupPtr 把非空分组转成指针（空串 → nil，与域语义一致）。
func groupPtr(g string) *string {
	if g == "" {
		return nil
	}
	return &g
}

// adminClaims 返回固定管理端身份访问器。
func adminClaims() func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "42", Type: authz.TypAdmin, ID: "jti-a"}, true
	}
}

// clientClaims 返回会员端身份访问器（用于 403 用例）。
func clientClaims() func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "508", Type: authz.TypClient, ID: "jti-c"}, true
	}
}

// newRouter 构造只含本域路由的 router。
func newRouter(t *testing.T, storage Storage, claims func(context.Context) (*authz.Claims, bool),
) chi.Router {
	t.Helper()
	svc, err := NewService(ServiceDeps{Storage: storage})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	h, err := NewHandler(Deps{Service: svc, ClaimsFrom: claims})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return h.Routes()
}

// multipartBody 构造一次 multipart 上传请求体。
//
// group 为空串时不写该字段（模拟「客户端没传」）。
func multipartBody(t *testing.T, filename string, data []byte, group string) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fw, err := w.CreateFormFile(formFieldFile, filename)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatalf("写文件字段: %v", err)
	}
	if group != "" {
		if err := w.WriteField(formFieldGroup, group); err != nil {
			t.Fatalf("写分组字段: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("关闭 multipart writer: %v", err)
	}
	return &buf, w.FormDataContentType()
}

// upload 执行一次上传请求。
func upload(r chi.Router, contentType string, body *bytes.Buffer) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/admin/media_files", body)
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// decodeBody 解析响应体。
func decodeBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("响应不是合法 JSON: %v\n%s", err, body)
	}
	return m
}

// problemCode 取 problem+json 的 code，并核对 HTTP 状态码与 Content-Type。
func problemCode(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) string {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("状态码应为 %d，实际 %d（body=%s）", wantStatus, rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Errorf("Content-Type 应为 problem+json，实际 %q", ct)
	}
	body := decodeBody(t, rec.Body.Bytes())
	code, ok := body["code"].(string)
	if !ok {
		t.Fatalf("problem 响应缺 code 字段: %s", rec.Body.String())
	}
	return code
}

// pngBytes 是一段可被 `http.DetectContentType` 认成 image/png 的最小字节序列。
//
// 8 字节魔数足够：DetectContentType 只看前 512 字节的签名。
var pngBytes = []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0}

// ── 构造器 ────────────────────────────────────────────────────────

// TestConstructorsFailClosed 所有依赖必须注入（Storage 也不例外）。
//
// 「部署没有存储」由注入 501 适配器表达，不是通过传 nil——见 ServiceDeps 注释。
func TestConstructorsFailClosed(t *testing.T) {
	if _, err := NewService(ServiceDeps{}); err == nil {
		t.Fatal("Storage 为 nil 时必须报错（fail-closed）")
	}
	svc, err := NewService(ServiceDeps{Storage: &fakeStorage{}})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if _, err := NewHandler(Deps{ClaimsFrom: adminClaims()}); err == nil {
		t.Fatal("Service 为 nil 时必须报错")
	}
	if _, err := NewHandler(Deps{Service: svc}); err == nil {
		t.Fatal("ClaimsFrom 为 nil 时必须报错")
	}
}

// TestStorageWired StorageWired 如实报告。
func TestStorageWired(t *testing.T) {
	svc, err := NewService(ServiceDeps{Storage: &fakeStorage{}})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if !svc.StorageWired() {
		t.Error("有存储时 StorageWired 应为 true")
	}
	var zero Service
	if zero.StorageWired() {
		t.Error("零值 Service 的 StorageWired 应为 false")
	}
}

// TestZeroValueServiceRejects 零值服务报错而不是 panic。
func TestZeroValueServiceRejects(t *testing.T) {
	var svc Service
	if _, err := svc.Upload(context.Background(), Upload{}); err == nil {
		t.Fatal("零值 Service 必须报错")
	}
}

// notWiredStorage 模拟「部署没有存储」：StoreMedia 恒返回 501。
//
// 这是装配层注入的适配器（`adapter.MediaUploadRepo`）在测试里的等价物。
type notWiredStorage struct {
	calls int
}

func (s *notWiredStorage) StoreMedia(context.Context, Upload) (*File, error) {
	s.calls++
	return nil, NotWiredError()
}

// ── 501：未接入 ───────────────────────────────────────────────────

// TestUploadNotWiredIs501 合法请求 + 501 存储 → 501，detail 写明缺什么。
//
// **这是本域最重要的一条**：200 + 伪造记录会让运营以为文件已可引用。
func TestUploadNotWiredIs501(t *testing.T) {
	storage := &notWiredStorage{}
	r := newRouter(t, storage, adminClaims())
	body, ct := multipartBody(t, "cover.png", pngBytes, "content")
	rec := upload(r, ct, body)
	code := problemCode(t, rec, http.StatusNotImplemented)
	if code != "PLT_NOT_IMPLEMENTED" {
		t.Fatalf("错误码应为 PLT_NOT_IMPLEMENTED，实际 %q", code)
	}
	detail, _ := decodeBody(t, rec.Body.Bytes())["detail"].(string)
	if !strings.Contains(detail, "尚未接入") {
		t.Errorf("detail 必须写明未接入，实际 %q", detail)
	}
	if !strings.Contains(detail, "存储") {
		t.Errorf("detail 必须指出缺的是存储适配器，实际 %q", detail)
	}
	if storage.calls != 1 {
		t.Errorf("合法请求应到达存储（由它决定 501），实际调用 %d 次", storage.calls)
	}
}

// TestNotWiredErrorIsRecognizable 501 错误带哨兵，可被 errors.Is 识别。
func TestNotWiredErrorIsRecognizable(t *testing.T) {
	err := NotWiredError()
	e := errs.As(err)
	if e == nil {
		t.Fatalf("NotWiredError 必须是 *errs.Error，实际 %T", err)
	}
	if e.Code != errs.CodePLTNotImplemented {
		t.Errorf("错误码应为 PLT_NOT_IMPLEMENTED，实际 %q", e.Code)
	}
	if !errors.Is(err, ErrStorageNotWired) {
		t.Error("必须能用 errors.Is(err, ErrStorageNotWired) 识别")
	}
}

// ── 参数校验（422，优先于 501）────────────────────────────────────

// TestUploadValidationBeforeNotWired 参数非法时即使无存储也必须是 422。
func TestUploadValidationBeforeNotWired(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		// group 为空串表示不写该字段。
		group string
	}{
		{"空文件", nil, "content"},
		{"分组含空白", pngBytes, "brand assets"},
		{"分组含控制字符", pngBytes, "brand\tassets"},
		{"分组超长", pngBytes, strings.Repeat("a", MaxGroupLen+1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			storage := &notWiredStorage{}
			r := newRouter(t, storage, adminClaims())
			body, ct := multipartBody(t, "cover.png", tc.data, tc.group)
			rec := upload(r, ct, body)
			code := problemCode(t, rec, http.StatusUnprocessableEntity)
			if code != "PLT_VALIDATION_FAILED" {
				t.Fatalf("错误码应为 PLT_VALIDATION_FAILED，实际 %q", code)
			}
			if storage.calls != 0 {
				t.Errorf("参数非法时不得进入存储（否则可能写出半个对象），实际 %d 次", storage.calls)
			}
		})
	}
}

// TestUploadNonMultipartIs422 非 multipart 请求 → 422（不是 501）。
func TestUploadNonMultipartIs422(t *testing.T) {
	r := newRouter(t, &notWiredStorage{}, adminClaims())
	rec := upload(r, "application/json", bytes.NewBufferString(`{"file":"x"}`))
	problemCode(t, rec, http.StatusUnprocessableEntity)
}

// TestUploadMissingFileFieldIs422 multipart 但没有 file 字段 → 422。
func TestUploadMissingFileFieldIs422(t *testing.T) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if err := w.WriteField(formFieldGroup, "content"); err != nil {
		t.Fatalf("WriteField: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	r := newRouter(t, &notWiredStorage{}, adminClaims())
	rec := upload(r, w.FormDataContentType(), &buf)
	problemCode(t, rec, http.StatusUnprocessableEntity)
}

// TestUploadTooLargeIs422 超过 20 MiB → 422（且不进入存储）。
func TestUploadTooLargeIs422(t *testing.T) {
	storage := &fakeStorage{}
	r := newRouter(t, storage, adminClaims())
	// 上限 + 1 字节。
	data := make([]byte, MaxUploadBytes+1)
	body, ct := multipartBody(t, "big.bin", data, "content")
	rec := upload(r, ct, body)
	problemCode(t, rec, http.StatusUnprocessableEntity)
	if storage.calls != 0 {
		t.Errorf("超限文件不得进入存储，实际调用 %d 次", storage.calls)
	}
}

// ── 成功路径（注入桩存储）──────────────────────────────────────────

// TestUploadSuccess 201 + Location + 契约字段齐全。
func TestUploadSuccess(t *testing.T) {
	storage := &fakeStorage{}
	r := newRouter(t, storage, adminClaims())
	body, ct := multipartBody(t, "cover.png", pngBytes, "content")
	rec := upload(r, ct, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("状态码应为 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	// Location 指向集合：契约只有 `/admin/media_files`（列表 GET + 上传 POST），
	// 没有 `/{id}` 子路径。拼 `/<id>` 会给出恒 404 的死链（见 writeCreated 注释）。
	if loc := rec.Header().Get("Location"); loc != "/api/v1/admin/media_files" {
		t.Fatalf("Location 应指向集合（契约无单媒体 GET），实际 %q", loc)
	}
	bodyJSON := decodeBody(t, rec.Body.Bytes())
	if bodyJSON["code"] != float64(0) {
		t.Fatalf("信封 code 应为 0，实际 %v", bodyJSON["code"])
	}
	data, ok := bodyJSON["data"].(map[string]any)
	if !ok {
		t.Fatalf("data 应为对象，实际 %T", bodyJSON["data"])
	}
	for _, field := range []string{
		"id", "url", "filename", "size_bytes", "content_type",
		"kind", "group", "driver", "created_at",
	} {
		if _, has := data[field]; !has {
			t.Errorf("响应缺字段 %q", field)
		}
	}
	if data["id"] != "11" {
		t.Errorf("id 应为字符串 \"11\"，实际 %v（%T）", data["id"], data["id"])
	}
	if data["size_bytes"] != float64(len(pngBytes)) {
		t.Errorf("size_bytes 应为 %d，实际 %v", len(pngBytes), data["size_bytes"])
	}
	if data["content_type"] != "image/png" {
		t.Errorf("content_type 应为嗅探结果 image/png，实际 %v", data["content_type"])
	}
	if data["group"] != "content" {
		t.Errorf("group 应为 content，实际 %v", data["group"])
	}
	// 存储收到的输入必须与请求一致（含嗅探结果与服务端计算的体积）。
	if storage.last.Actor != 42 {
		t.Errorf("Actor 应为 42，实际 %d", storage.last.Actor)
	}
	if storage.last.ContentType != "image/png" {
		t.Errorf("传给存储的 ContentType 应为嗅探结果，实际 %q", storage.last.ContentType)
	}
	if storage.last.SizeBytes != int64(len(pngBytes)) {
		t.Errorf("传给存储的 SizeBytes 应为 %d，实际 %d", len(pngBytes), storage.last.SizeBytes)
	}
}

// TestUploadExactLimitPasses 恰好 20 MiB 必须通过（边界不能提前 1 字节拒绝）。
func TestUploadExactLimitPasses(t *testing.T) {
	storage := &fakeStorage{}
	r := newRouter(t, storage, adminClaims())
	data := make([]byte, MaxUploadBytes)
	body, ct := multipartBody(t, "exact.bin", data, "")
	rec := upload(r, ct, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("恰好 %d 字节应通过，实际 %d（body=%s）",
			MaxUploadBytes, rec.Code, rec.Body.String())
	}
	if storage.calls != 1 {
		t.Errorf("存储应被调用一次，实际 %d", storage.calls)
	}
	// 未传 group 时，存储收到的 Group 必须是空串（由实现落列默认值）。
	if storage.last.Group != "" {
		t.Errorf("未传分组时应为空串，实际 %q", storage.last.Group)
	}
}

// TestUploadFilenamesSanitized 经真实 multipart 的文件名清洗：路径穿越、Windows 路径。
func TestUploadFilenamesSanitized(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"../../etc/passwd", "passwd"},
		{`C:\Users\x\cover.png`, "cover.png"},
		{"/absolute/path/cover.png", "cover.png"},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			storage := &fakeStorage{}
			r := newRouter(t, storage, adminClaims())
			body, ct := multipartBody(t, tc.raw, pngBytes, "content")
			rec := upload(r, ct, body)
			if rec.Code != http.StatusCreated {
				t.Fatalf("状态码应为 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
			}
			if storage.last.Filename != tc.want {
				t.Errorf("文件名清洗结果应为 %q，实际 %q", tc.want, storage.last.Filename)
			}
		})
	}
}

// TestSanitizeFilenameEdgeCases 直接驱动纯函数：控制字符、空名、`.`/`..`。
//
// 不经过 multipart：`multipart.Writer` 自己会拒绝含 NUL 或空文件名的
// 字段（`mime.FormatMediaType` 丢弃空参数），那样测到的是标准库而不是
// 我们的清洗逻辑。而真实链路上，这些值可能来自被改写的 `filename*`
// 参数或将来的直传接口。
func TestSanitizeFilenameEdgeCases(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"cover\x00.png", "cover.png"},
		{"cover\n.png", "cover.png"},
		{"", "upload.img"},
		{".", "upload.img"},
		{"..", "upload.img"},
		{"/", "upload.img"},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			if got := sanitizeFilename(tc.raw, "image/png"); got != tc.want {
				t.Errorf("清洗结果应为 %q，实际 %q", tc.want, got)
			}
		})
	}
}

// TestUploadStorageErrorIs500 存储故障（非业务错误）→ 500，且不含内部原文。
func TestUploadStorageErrorIs500(t *testing.T) {
	// 用普通 error 才能走到 500 分支：*errs.Error 会被原样上抛。
	storage := &fakeStorage{err: errors.New("disk full: /var/uploads")}
	r := newRouter(t, storage, adminClaims())
	body, ct := multipartBody(t, "cover.png", pngBytes, "content")
	rec := upload(r, ct, body)
	code := problemCode(t, rec, http.StatusInternalServerError)
	if code != "PLT_INTERNAL" {
		t.Fatalf("错误码应为 PLT_INTERNAL，实际 %q", code)
	}
	if strings.Contains(rec.Body.String(), "/var/uploads") {
		t.Fatal("响应体不得包含内部故障原文")
	}
}

// TestUploadStorageBusinessErrorPropagates 存储返回 *errs.Error（如分组非法）→ 原样上抛。
func TestUploadStorageBusinessErrorPropagates(t *testing.T) {
	storage := &fakeStorage{err: errs.New(errs.CodePLTValidationFailed, "分组不存在")}
	r := newRouter(t, storage, adminClaims())
	body, ct := multipartBody(t, "cover.png", pngBytes, "content")
	rec := upload(r, ct, body)
	code := problemCode(t, rec, http.StatusUnprocessableEntity)
	if code != "PLT_VALIDATION_FAILED" {
		t.Fatalf("错误码应为 PLT_VALIDATION_FAILED，实际 %q", code)
	}
}

// TestUploadStorageNilResultIs500 存储返回 (nil, nil) → 500（违约）。
func TestUploadStorageNilResultIs500(t *testing.T) {
	r := newRouter(t, nilResultStorage{}, adminClaims())
	body, ct := multipartBody(t, "cover.png", pngBytes, "content")
	rec := upload(r, ct, body)
	problemCode(t, rec, http.StatusInternalServerError)
}

// nilResultStorage 是「StoreMedia 返回 (nil, nil)」的违约实现。
type nilResultStorage struct{}

func (nilResultStorage) StoreMedia(context.Context, Upload) (*File, error) { return nil, nil }

// TestUploadStorageIncompleteResultIs500 返回缺 URL 的记录 → 500（无法被引用）。
func TestUploadStorageIncompleteResultIs500(t *testing.T) {
	storage := &fakeStorage{file: &File{ID: 11, Filename: "cover.png"}} // URL 缺失
	r := newRouter(t, storage, adminClaims())
	body, ct := multipartBody(t, "cover.png", pngBytes, "content")
	rec := upload(r, ct, body)
	problemCode(t, rec, http.StatusInternalServerError)
}

// TestUploadDTOFillsDefaults 实现未回传体积 / 类型时用已知事实补齐。
func TestUploadDTOFillsDefaults(t *testing.T) {
	storage := &fakeStorage{file: &File{
		ID: 11, URL: "/uploads/a.png", Filename: "a.png",
		// SizeBytes / ContentType / Kind 均缺省
	}}
	r := newRouter(t, storage, adminClaims())
	body, ct := multipartBody(t, "cover.png", pngBytes, "content")
	rec := upload(r, ct, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("状态码应为 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	data := decodeBody(t, rec.Body.Bytes())["data"].(map[string]any)
	if data["size_bytes"] != float64(len(pngBytes)) {
		t.Errorf("缺省体积应回填实际字节数，实际 %v", data["size_bytes"])
	}
	if data["content_type"] != "image/png" {
		t.Errorf("缺省类型应回填嗅探结果，实际 %v", data["content_type"])
	}
	if data["kind"] != "other" {
		t.Errorf("缺省 kind 应为 other，实际 %v", data["kind"])
	}
}

// ── 身份 ──────────────────────────────────────────────────────────

// TestRequiresAdminClaims 缺 claims → 401；client 令牌 → 403；坏主体 → 403。
func TestRequiresAdminClaims(t *testing.T) {
	t.Run("缺 claims 返回 401", func(t *testing.T) {
		r := newRouter(t, &fakeStorage{}, func(context.Context) (*authz.Claims, bool) { return nil, false })
		body, ct := multipartBody(t, "a.png", pngBytes, "")
		code := problemCode(t, upload(r, ct, body), http.StatusUnauthorized)
		if code != "IDN_UNAUTHENTICATED" {
			t.Fatalf("错误码应为 IDN_UNAUTHENTICATED，实际 %q", code)
		}
	})
	t.Run("client 令牌返回 403", func(t *testing.T) {
		storage := &fakeStorage{}
		r := newRouter(t, storage, clientClaims())
		body, ct := multipartBody(t, "a.png", pngBytes, "")
		code := problemCode(t, upload(r, ct, body), http.StatusForbidden)
		if code != "IDN_FORBIDDEN" {
			t.Fatalf("错误码应为 IDN_FORBIDDEN，实际 %q", code)
		}
		if storage.calls != 0 {
			t.Error("会员端令牌不得进入存储")
		}
	})
	t.Run("主体非数字返回 403", func(t *testing.T) {
		bad := func(context.Context) (*authz.Claims, bool) {
			return &authz.Claims{Subject: "not-a-number", Type: authz.TypAdmin, ID: "jti"}, true
		}
		r := newRouter(t, &fakeStorage{}, bad)
		body, ct := multipartBody(t, "a.png", pngBytes, "")
		code := problemCode(t, upload(r, ct, body), http.StatusForbidden)
		if code != "IDN_FORBIDDEN" {
			t.Fatalf("错误码应为 IDN_FORBIDDEN，实际 %q", code)
		}
	})
	t.Run("主体为 0 返回 403", func(t *testing.T) {
		bad := func(context.Context) (*authz.Claims, bool) {
			return &authz.Claims{Subject: "0", Type: authz.TypAdmin, ID: "jti"}, true
		}
		r := newRouter(t, &fakeStorage{}, bad)
		body, ct := multipartBody(t, "a.png", pngBytes, "")
		problemCode(t, upload(r, ct, body), http.StatusForbidden)
	})
}

// TestMethodNotAllowed 非 POST → 405。
func TestMethodNotAllowed(t *testing.T) {
	r := newRouter(t, &fakeStorage{}, adminClaims())
	req := httptest.NewRequest(http.MethodGet, "/admin/media_files", http.NoBody)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET 应为 405，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// ── 纯函数 ────────────────────────────────────────────────────────

// TestValidateGroup 分组规则：空串允许；空白/控制字符/路径穿越/超长拒绝。
//
// 分组会拼进上传目录，字符集必须收窄到安全集（字母/数字/-/_），
// 否则 `../` 可让文件写出媒体根（路径穿越）。
func TestValidateGroup(t *testing.T) {
	if err := validateGroup(""); err != nil {
		t.Errorf("空串应允许（表示未指定），实际 %v", err)
	}
	if err := validateGroup("content"); err != nil {
		t.Errorf("合法分组应通过，实际 %v", err)
	}
	if err := validateGroup("brand-assets_2"); err != nil {
		t.Errorf("连字符/下划线数字应通过，实际 %v", err)
	}
	if err := validateGroup("brand assets"); err == nil {
		t.Error("含空白必须拒绝")
	}
	if err := validateGroup("brand\nassets"); err == nil {
		t.Error("含控制字符必须拒绝")
	}
	// 路径穿越：`..`、`/`、`\`、`.` 都必须拒绝。
	for _, evil := range []string{"..", "../etc", "a/b", `a\b`, ".", "a.b", "group/../../x"} {
		if err := validateGroup(evil); err == nil {
			t.Errorf("分组 %q 含路径字符必须拒绝（防目录穿越）", evil)
		}
	}
	if err := validateGroup(strings.Repeat("a", MaxGroupLen+1)); err == nil {
		t.Error("超长必须拒绝（按字符计）")
	}
	if err := validateGroup(strings.Repeat("a", MaxGroupLen)); err != nil {
		t.Errorf("恰好 %d 个字符应通过，实际 %v", MaxGroupLen, err)
	}
}

// TestSanitizeFilenameTruncates 超长文件名按字符截断到列宽。
func TestSanitizeFilenameTruncates(t *testing.T) {
	long := strings.Repeat("a", 300) + ".png"
	got := sanitizeFilename(long, "image/png")
	if n := len([]rune(got)); n != maxFilenameLen {
		t.Fatalf("截断后应恰好 %d 字符，实际 %d", maxFilenameLen, n)
	}
}
