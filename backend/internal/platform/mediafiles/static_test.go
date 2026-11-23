// static_test.go —— 媒体读取服务的安全不变量。
//
// 重点是**路径穿越**：这是静态文件服务最容易被忽略的提权面
// （`/media/../etc/passwd` 若被 filepath.Join 解析后再交给 ServeFile，
// 就等于把整个磁盘读权限给了匿名请求方）。
package mediafiles

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"
)

func newStaticFixture(t *testing.T) (*StaticHandler, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "ticket", "20260101")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.jpg"), []byte("JPEGDATA"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	h, err := NewStaticHandler(StaticDeps{Root: root})
	if err != nil {
		t.Fatalf("NewStaticHandler: %v", err)
	}
	if h == nil {
		t.Fatal("配置了 root 时不应返回 nil")
	}
	return h, root
}

// TestStaticServesFile：正常路径返回内容与 MIME。
func TestStaticServesFile(t *testing.T) {
	h, _ := newStaticFixture(t)
	r := chi.NewRouter()
	h.Mount(r)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/ticket/20260101/a.jpg", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（body=%s）", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "JPEGDATA" {
		t.Fatalf("内容不对：%q", rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("Content-Type = %q，期望 image/jpeg", ct)
	}
	if nosniff := rec.Header().Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Fatalf("必须带 nosniff，实际 %q", nosniff)
	}
}

// TestStaticRejectsPathTraversal：所有穿越形态都必须 404，且读不到根外文件。
func TestStaticRejectsPathTraversal(t *testing.T) {
	h, root := newStaticFixture(t)
	// 在 root 之外放一个「机密」文件，确认穿越被挡住。
	secret := filepath.Join(filepath.Dir(root), "secret.txt")
	if err := os.WriteFile(secret, []byte("TOP SECRET"), 0o644); err != nil {
		t.Fatalf("write secret: %v", err)
	}
	defer func() { _ = os.Remove(secret) }()

	r := chi.NewRouter()
	h.Mount(r)

	for _, p := range []string{
		"/media/../secret.txt",
		"/media/ticket/../../secret.txt",
		"/media/./ticket/20260101/a.jpg", // 含 `.` 段
		"/media/.hidden/x.jpg",           // 隐藏段
		// 注意：`//` 形式的空段不会被测到——chi/net-http 会先把它规范化成
		// `/media/ticket/...`，到达 handler 时已是合法路径。空段防护仍在
		// safeRelPath 里（见 TestSafeRelPath），只是不经过路由层。
	} {
		t.Run(p, func(t *testing.T) {
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("穿越/可疑路径必须 404，实际 %d（body=%s）", rec.Code, rec.Body.String())
			}
			if rec.Body.String() == "TOP SECRET" {
				t.Fatal("越权读到了根外文件")
			}
		})
	}
}

// TestStaticDirectoryIs404：目录不列表。
func TestStaticDirectoryIs404(t *testing.T) {
	h, _ := newStaticFixture(t)
	r := chi.NewRouter()
	h.Mount(r)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/ticket/20260101", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("目录请求必须 404，实际 %d", rec.Code)
	}
}

// TestStaticMissingFileIs404：不存在的文件 404。
func TestStaticMissingFileIs404(t *testing.T) {
	h, _ := newStaticFixture(t)
	r := chi.NewRouter()
	h.Mount(r)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/ticket/20260101/nope.jpg", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("不存在的文件必须 404，实际 %d", rec.Code)
	}
}

// TestNewStaticHandlerEmptyRootReturnsNil：未配置 root 时返回 nil（不挂载）。
func TestNewStaticHandlerEmptyRootReturnsNil(t *testing.T) {
	h, err := NewStaticHandler(StaticDeps{Root: "  "})
	if err != nil {
		t.Fatalf("空 root 不应报错: %v", err)
	}
	if h != nil {
		t.Fatal("空 root 应返回 nil（调用方据此不挂载路由）")
	}
}

// TestSafeRelPath：安全路径判定的边界。
func TestSafeRelPath(t *testing.T) {
	ok := []string{"ticket/20260101/a.jpg", "a/b/c.png"}
	bad := []string{"/abs/x", "../x", "a/../b", "a//b", ".hidden/x", "a/.b", ""}
	for _, p := range ok {
		if !safeRelPath(p) {
			t.Errorf("%q 应判为安全", p)
		}
	}
	for _, p := range bad {
		if safeRelPath(p) {
			t.Errorf("%q 应判为不安全", p)
		}
	}
}

// TestContentTypeForWhitelist：白名单外一律 octet-stream（配合 nosniff）。
func TestContentTypeForWhitelist(t *testing.T) {
	cases := map[string]string{
		"a.jpg": "image/jpeg", "a.PNG": "image/png",
		"a.webp": "image/webp", "a.pdf": "application/pdf",
		"a.html": "application/octet-stream",
		"a.js":   "application/octet-stream",
		"a.sh":   "application/octet-stream",
	}
	for name, want := range cases {
		if got := contentTypeFor(name); got != want {
			t.Errorf("contentTypeFor(%q) = %q，期望 %q", name, got, want)
		}
	}
}
