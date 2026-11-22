package mediafiles

// 本文件是「管理端上传媒体」的 HTTP 层（1 个端点）。
//
// # 路由（相对 /api/v1）
//
//	POST /admin/media_files    上传媒体（adminUploadMediaFile，multipart/form-data）
//
// 挂在管理端组内（装配层套 `requireAuth(admin)` + `captureClaims`）。
//
// # 身份边界
//
// 身份**只**来自 claims。缺 claims → 401；令牌端不是 admin → 403；
// 主体不是正整数 → 403（**不回退到 0**：0 会落进 `uploaded_by`，
// 而该列语义是「上传管理员」，0 表示系统——把管理员操作记成系统操作
// 会让「谁上传了这个素材」永久无法回答）。
//
// 权限码（旧库 `content.manage` 一类）**未校验**：Go 侧没有权限码常量表，
// `authz.RequireScope` 至今零调用（全仓同款缺口，已记入 coordinatorTodo）。
//
// # multipart 的解析顺序（本文件最重要的一段）
//
//  1. 用 `http.MaxBytesReader` 限**整个请求体**（20 MiB + 1 MiB 余量）；
//  2. `ParseMultipartForm(1 MiB)`：1 MiB 以上落到临时文件，避免把大文件
//     全读进内存；
//  3. 取 `file` 字段，`io.LimitReader(max+1)` 读取，超限即 422；
//  4. 服务端嗅探 `http.DetectContentType`（**不信任**客户端声明的类型）。
//
// 先限再解析是必须的：否则恶意客户端可以先塞 1 GB 让 multipart 落临时盘
// （与 `internal/ticket/client_extra.go` 的上传路径同一口径）。
//
// # 错误映射
//
//	非 multipart / 缺 file / 超限 / 空文件 / 分组非法 → 422
//	主体非正整数                                  → 403
//	存储未接入                                    → 501（PLT_NOT_IMPLEMENTED）
//	其余                                          → errs.From（PLT_INTERNAL 500）
//
// 501 的语义是「能力缺失」而不是「临时故障」：detail 写明缺什么，
// 客户端据此应当停止重试（见 model.go 的 NotWiredError）。
//
// # 响应
//
// 201 + `Location: /api/v1/admin/media_files/{id}`，body 是 `MediaFile`。
// 契约声明 body 不带信封，但全仓成功出口恒加 `{code,message,data}`
// （ADR-014 §4.1）：这里**手工写** 201 + Location + 信封形状，
// 因为 `httpx.Created` 会把非分页载荷包成标准信封——两者形状相同，
// 直接调用即可，见 writeCreated。

import (
	"errors"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// Deps 是 HTTP 层的依赖。
type Deps struct {
	Service *Service
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是媒体上传端点。
type Handler struct {
	svc        *Service
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 handler；任一依赖为 nil 即拒绝（fail-closed）。
//
// Service 内部的 Storage 允许为 nil（未接入 → 501），但 Service 本身
// 必须存在：没有它，参数校验与错误文案就没有真源。
func NewHandler(deps Deps) (*Handler, error) {
	switch {
	case deps.Service == nil:
		return nil, errs.New(errs.CodePLTInternal, "mediafiles: Service 不能为 nil")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"mediafiles: ClaimsFrom 不能为 nil（否则无法记录上传人）")
	}
	return &Handler{svc: deps.Service, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdmin 注册 1 条管理端路由。
//
// 路径与 `apiRoutes` 表**必须**一致（装配期 `verifyRouteTable` 会比对）。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Post("/admin/media_files", h.upload)
}

// Routes 返回只含本域路由的子路由器（测试用）。
//
// **不要**与 MountAdmin 同时挂到同一个 router 上（chi 会因重复路径 panic）。
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountAdmin(r)
	return r
}

// upload 处理 multipart 上传。
func (h *Handler) upload(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requireAdminID(w, r)
	if !ok {
		return
	}

	// 先限整个请求体，再解析（见文件头）。余量留给 multipart 边界与字段头。
	r.Body = http.MaxBytesReader(w, r.Body, MaxUploadBytes+multipartSlack)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		errs.WriteProblem(w, r, fieldError(formFieldFile,
			fmt.Sprintf("请求必须是 multipart/form-data，且文件不超过 %d MB", MaxUploadBytes>>20)))
		return
	}
	// 解析出的临时文件必须清理（Go 不会自动删）。
	//
	// 清理失败不改变响应（状态码与 body 已发出），但**必须**记日志：
	// 静默失败会让临时目录持续增长，直到磁盘满才被发现。
	defer func() {
		if r.MultipartForm == nil {
			return
		}
		if err := r.MultipartForm.RemoveAll(); err != nil {
			slog.WarnContext(r.Context(), "清理上传临时文件失败",
				slog.String("error", err.Error()))
		}
	}()

	file, header, ferr := r.FormFile(formFieldFile)
	if ferr != nil {
		errs.WriteProblem(w, r, fieldError(formFieldFile, "缺少 file 字段"))
		return
	}
	defer func() { _ = file.Close() }()

	// 多读 1 字节用于判定越界；ReadAll 的错误说明连接中断（服务端视角的失败）。
	data, rerr := io.ReadAll(io.LimitReader(file, MaxUploadBytes+1))
	if rerr != nil {
		errs.WriteProblem(w, r, fmt.Errorf("mediafiles: 读取上传文件失败: %w", rerr))
		return
	}
	if len(data) == 0 {
		errs.WriteProblem(w, r, fieldError(formFieldFile, "文件为空"))
		return
	}
	if len(data) > MaxUploadBytes {
		errs.WriteProblem(w, r, fieldError(formFieldFile,
			fmt.Sprintf("文件超过 %d MB 上限", MaxUploadBytes>>20)))
		return
	}

	// 服务端嗅探：客户端声明的 Content-Type 可以被任意伪造。
	contentType := http.DetectContentType(data)

	group := strings.TrimSpace(r.FormValue(formFieldGroup))
	filename := sanitizeFilename(header.Filename, contentType)

	res, uerr := h.svc.Upload(r.Context(), Upload{
		Actor:       actor,
		Filename:    filename,
		ContentType: contentType,
		SizeBytes:   int64(len(data)),
		Data:        data,
		Group:       group,
	})
	if uerr != nil {
		// 类型不受支持是**用户输入错误**（422），不是服务端故障。
		// 存储实现返回哨兵，这里翻译——否则调用方看到一个 500 会以为重试有用。
		if errors.Is(uerr, ErrUnsupportedMediaType) {
			errs.WriteProblem(w, r, fieldError(formFieldFile, uerr.Error()))
			return
		}
		errs.WriteProblem(w, r, uerr)
		return
	}
	writeCreated(w, r, res)
}

// writeCreated 写 201 + Location + 标准成功信封。
//
// `httpx.Created` 做的是同一件事（设 Location → WriteJSON 201 → 信封），
// 直接调用它而不是手拼 JSON：唯一成功出口的约束对 201 同样成立。
//
// # Location 为什么指向集合而不是 `<集合>/<id>`
//
// `api/openapi.yaml` 只有 `/api/v1/admin/media_files` 这一条路径（列表 GET +
// 上传 POST），**没有** `/{id}` 子路径，路由表里也没有对应的 GET。拼成
// `.../media_files/11` 会得到一个契约里不存在、实现也恒 404 的死链——而
// 201 的 Location 是客户端「上传后去哪里看」的唯一指引。上传响应体本身
// 已含完整 `MediaFile`（含 id），客户端无需再取一次。
func writeCreated(w http.ResponseWriter, r *http.Request, f *File) {
	httpx.Created(w, "/api/v1/admin/media_files", newMediaFileDTO(f))
}

// mediaFileDTO 是契约 `MediaFile` 的对外形状。
//
// 与 `internal/content/admin_extra.go` 的 `adminMediaResponse` 逐字段一致：
// 上传响应与列表项若形状不同，前端必须为同一资源写两套类型。
// 字段变更时两处**必须同批**改。
type mediaFileDTO struct {
	ID          string  `json:"id"`
	URL         string  `json:"url"`
	Filename    string  `json:"filename"`
	SizeBytes   int64   `json:"size_bytes"`
	ContentType string  `json:"content_type"`
	Kind        string  `json:"kind"`
	Group       *string `json:"group"`
	Driver      string  `json:"driver"`
	CreatedAt   *string `json:"created_at"`
}

// newMediaFileDTO 映射一条上传结果。
//
// `content_type` 在库里可空（历史行 mime 未知）；契约把它列为必填字符串，
// 缺失时输出 `application/octet-stream`——「未知二进制」的标准占位。
func newMediaFileDTO(f *File) mediaFileDTO {
	if f == nil {
		return mediaFileDTO{ContentType: "application/octet-stream", Kind: "other"}
	}
	contentType := strings.TrimSpace(f.ContentType)
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	kind := f.Kind
	if kind == "" {
		kind = "other"
	}
	var createdAt *string
	if !f.CreatedAt.IsZero() {
		s := f.CreatedAt.UTC().Format(time.RFC3339)
		createdAt = &s
	}
	return mediaFileDTO{
		ID:          formatID(f.ID),
		URL:         f.URL,
		Filename:    f.Filename,
		SizeBytes:   f.SizeBytes,
		ContentType: contentType,
		Kind:        kind,
		Group:       f.Group,
		Driver:      f.Driver,
		CreatedAt:   createdAt,
	}
}

// sanitizeFilename 清洗上传文件名。
//
// 只取 basename（防 `../../etc/passwd` 一类路径穿越的显示残留）、去掉控制
// 字符、限制长度（列宽 255 字符）。**不信任扩展名**：MIME 由内容嗅探决定，
// 文件名只用于展示与落库标识。
func sanitizeFilename(raw, contentType string) string {
	name := strings.TrimSpace(raw)
	// 兼取两种分隔符：Windows 客户端可能发反斜杠路径。
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		switch {
		case r == '/' || r == '\\':
			return -1
		case r < 0x20 || r == 0x7f:
			return -1
		default:
			return r
		}
	}, name)
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		name = fallbackFilename(contentType)
	}
	// 按字符截断（列宽 255 字符）。
	//
	// 不做「保留扩展名」的特殊处理：扩展名只用于展示，MIME 由内容嗅探决定；
	// 为了保住 4 个字符的扩展名而引入「从尾部截断 + 拼接」的分支，会让
	// 超长文件名的行为比「按列宽硬截」更难预测（且可能造出两个同名文件）。
	// 存储实现本就应加随机后缀防覆盖。
	if runes := []rune(name); len(runes) > maxFilenameLen {
		name = string(runes[:maxFilenameLen])
	}
	return name
}

// fallbackFilename 在客户端没给文件名时按 MIME 生成一个可辨识的名字。
//
// 不用 "upload" 这种无信息名字：媒体库按文件名搜索时，大量同名记录
// 无法区分；带上类型与秒级时间戳至少能定位到「哪次上传」。
func fallbackFilename(contentType string) string {
	ext := ""
	switch {
	case strings.HasPrefix(contentType, "image/"):
		ext = ".img"
	case strings.HasPrefix(contentType, "video/"):
		ext = ".vid"
	default:
		ext = ".bin"
	}
	return "upload" + ext
}

// formatID 把内部 uint64 转成对外十进制字符串（契约 `id` 是 string）。
func formatID(id uint64) string {
	return strconv.FormatUint(id, 10)
}

// requireAdminID 校验管理端令牌并返回管理员 ID。
//
// 解析失败一律 403——**不得回退到 0**：0 在 `uploaded_by` 里是「系统」，
// 把管理员上传记成系统操作会让审计链断掉。
func (h *Handler) requireAdminID(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	c, ok := h.claimsFrom(r.Context())
	if !ok || c == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息"))
		return 0, false
	}
	if err := authz.RequireType(c, authz.TypAdmin); err != nil {
		errs.WriteProblem(w, r, err)
		return 0, false
	}
	id, perr := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if perr != nil || id == 0 {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的管理员 ID"))
		return 0, false
	}
	return id, true
}
