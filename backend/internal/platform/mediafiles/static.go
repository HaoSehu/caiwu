// 媒体文件的**读取**服务：`GET /media/{group}/{date}/{name}`。
//
// # 为什么需要它
//
// 上传端把 `url` 记为 `MEDIA_BASE_URL + "/" + relPath`（见 LocalMediaStore.store）。
// 未配置 `MEDIA_BASE_URL` 时 `url` 是站内相对路径（`/ticket/20260101/x.jpg`），
// 期望由前端按当前站点拼接——但**后端此前没有任何静态文件服务**，nginx 模板里
// 也没有对应的 location。结果是「上传成功、列表里有记录、点开 404」。
//
// # 为什么不由 nginx 直接 alias
//
// 两种做法都对，本仓选 Go 侧实现，理由是：
//   - 路径契约（`<group>/<date>/<name>`）与上传端写在同一个仓库里，
//     改路径时一处改、另一处自动跟随；nginx 的 alias 要跟着改配置。
//   - 鉴权/审计将来若要加（例如私有分组），在 handler 里加一行比改 nginx 容易。
//
// 若部署更愿意用 nginx（大文件、X-Accel-Redirect 场景更优），把本路由的
// 前缀交给 nginx `location` 即可，本 handler 可以保留也可不挂——两者不冲突，
// 只是同一个路径只能由一方服务。
//
// # 安全
//
//   - **路径穿越防护**：拼接后必须仍在媒体根目录之内（`pathWithinRoot`）。
//   - **只读**：只响应 GET / HEAD。
//   - **目录不列表**：请求落到目录时直接 404，不暴露文件清单。
//   - **不猜 MIME**：扩展名与 MIME 的映射在上传端已固定（classifyUpload），
//     这里按扩展名给 Content-Type，避免「浏览器把 .txt 当 HTML 执行」。
package mediafiles

import (
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
)

// StaticPrefix 是媒体读取路由的前缀（相对 `/api/v1`）。
//
// **放在 `/api/v1` 之下**而不是站点根：本仓所有路由都在这个前缀下，
// 静态文件也一样便于统一走同一套中间件（RequestID / 访问日志 / 限流）。
const StaticPrefix = "/media"

// StaticDeps 是静态文件服务的依赖。
type StaticDeps struct {
	// Root 是媒体根目录（绝对路径，与上传端同一个 root）。
	Root string
}

// StaticHandler 提供媒体文件读取。
type StaticHandler struct {
	root string
}

// NewStaticHandler 构造。
//
// Root 为空时返回 nil, nil（调用方据此不挂载路由）：未配置媒体目录的
// 部署本来就没有文件可读，挂一个必然 404 的路由没有意义。
func NewStaticHandler(deps StaticDeps) (*StaticHandler, error) {
	root := strings.TrimSpace(deps.Root)
	if root == "" {
		return nil, nil
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, errs.New(errs.CodePLTInternal,
			"mediafiles: 媒体根目录不是合法路径").WithCause(err)
	}
	return &StaticHandler{root: abs}, nil
}

// Mount 注册读取路由。
//
// 用 `/*` 通配：组名与日期段都是单段，但文件名可能在子目录里（将来的分组
// 迁移可能引入更深层级），通配比逐段枚举更稳。
func (h *StaticHandler) Mount(r chi.Router) {
	// 只注册 GET：**chi 会自动为它挂 HEAD**，显式再注册 HEAD 会产生
	// 第二条路由 `HEAD /media/*`，而路由表里只有 GET 那条——
	// `verifyRouteTable` 会以「已注册但不在 apiRoutes 表中」在启动期 panic。
	r.Get(StaticPrefix+"/*", h.serve)
}

// serve 返回文件内容。
func (h *StaticHandler) serve(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(chi.URLParam(r, "*"), "/")
	if rel == "" {
		h.notFound(w, r)
		return
	}
	// 拒绝可疑片段（`..`、隐藏文件、绝对路径）：即便后面的 pathWithinRoot
	// 也能挡住，先在这里给出最小的拒绝面，避免 `filepath.Join` 解析掉 `..`
	// 后恰好落在同一目录内（例如 `a/../a/x` 是合法的，但它没有正当用途）。
	if !safeRelPath(rel) {
		h.notFound(w, r)
		return
	}

	abs := filepath.Join(h.root, filepath.FromSlash(rel))
	// 最后一道闸：拼接后必须在根目录之内。
	if !pathWithinRoot(h.root, abs) {
		slog.WarnContext(r.Context(), "媒体读取路径越出根目录",
			slog.String("path", rel))
		h.notFound(w, r)
		return
	}

	info, err := os.Stat(abs)
	if err != nil || info.IsDir() {
		// 目录不列表：直接 404，不暴露文件清单。
		h.notFound(w, r)
		return
	}

	f, err := os.Open(abs)
	if err != nil {
		h.notFound(w, r)
		return
	}
	defer func() { _ = f.Close() }()

	if ct := contentTypeFor(abs); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	// 内容不变（文件名是随机的，同名必同内容）：允许长缓存。
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	// nosniff：防止浏览器把图片当脚本执行。
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}

// notFound 统一 404（不区分「不存在」与「越权/非法」，避免探测）。
func (h *StaticHandler) notFound(w http.ResponseWriter, r *http.Request) {
	errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "文件不存在"))
}

// safeRelPath 判断相对路径是否安全：非空、无 `..` 段、非绝对、无隐藏段。
func safeRelPath(rel string) bool {
	if strings.HasPrefix(rel, "/") || filepath.IsAbs(rel) {
		return false
	}
	for _, seg := range strings.Split(rel, "/") {
		switch {
		case seg == "" || seg == "." || seg == "..":
			return false
		case strings.HasPrefix(seg, "."):
			// 隐藏文件（.env / .git）永远不该通过媒体服务暴露。
			return false
		}
	}
	return true
}

// contentTypeFor 按扩展名返回 MIME。
//
// **只认白名单**：上传端 classifyUpload 只允许图片与少量文档；
// 白名单外的扩展名返回空串，让浏览器按 `application/octet-stream` 处理
// （配合 nosniff，不会被当成 HTML/JS 执行）。
func contentTypeFor(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".svg":
		// SVG 可含脚本：必须显式声明并配合 nosniff，且不允许内联执行。
		// 若将来要放开内联，需先加 CSP。
		return "image/svg+xml"
	case ".pdf":
		return "application/pdf"
	case ".txt":
		return "text/plain; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}

// pathWithinRoot 判断 target 是否在 root 之内（与 adapter 的同名函数同语义）。
func pathWithinRoot(root, target string) bool {
	rc := filepath.Clean(root)
	tc := filepath.Clean(target)
	if tc == rc {
		return true
	}
	return strings.HasPrefix(tc, rc+string(filepath.Separator))
}
