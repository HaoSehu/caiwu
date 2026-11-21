package logquery

// 本文件是「运行日志查询」的管理端 HTTP 层（2 个端点）。
//
// # 路由（相对 /api/v1）
//
//	GET /admin/logs/{channel}           运行日志分页（adminListLogs）
//	GET /admin/log_summaries/{channel}  日志摘要（adminGetLogSummary）
//
// 两条都挂管理端组（装配层套 `requireAuth(admin)` + `captureClaims`）。
//
// # 身份边界
//
// 身份**只**来自 claims。缺 claims → 401；令牌端不是 admin → 403。
// 本层不解析主体 ID：两个端点都是只读，没有「谁查的」这个落库需求
// （将来若加审计，应写 `platform_activity_logs`，那时再取 ID）。
//
// 权限码（契约描述里的 `log.manage`）**未校验**：Go 侧没有权限码常量表，
// `authz.RequireScope` 至今零调用（全仓同款缺口，已记入 coordinatorTodo）。
//
// # 响应口径（本文件最重要的决策）
//
// **校验参数，然后如实 501。**
//
//   - 参数非法（未知 channel / 未知 level / from 晚于 to / 分页越界）→ 422。
//     这些是客户端能纠正的问题，不该被「未接入」掩盖；
//   - 参数合法但能力未接入 → **501 + PLT_NOT_IMPLEMENTED**，detail 写明
//     缺哪张表。**绝不**返回 200 + 空列表——那会让运维得出「最近没有日志」
//     这个虚假结论（而真相是「我们从来没存过日志」）。
//
// 顺序刻意是「先校验、后 501」：反过来的话，一个拼错 channel 的请求会得到
// 「尚未接入」，客户端会去找运维而不是改参数。
//
// # 为什么两个端点的 501 文案不同
//
// 列表缺的是「带 level/message/context 的日志行」，摘要缺的是「按 level
// 分组的维度」。同一句话会让排查的人以为两者缺同一张表。

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// Deps 是 HTTP 层的依赖。
//
// 只有 ClaimsFrom：本域**没有**服务层与仓储（见 model.go 文件头）。
// 保留 Deps 结构是为了与其它平台域（alerts / settings / dashboard ...）
// 的装配形状一致，协调者在 `buildHandlers` 里用同一套 nil 判断。
type Deps struct {
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是运行日志查询的 2 个管理端端点。
type Handler struct {
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 handler；ClaimsFrom 为 nil 即拒绝（fail-closed）。
//
// 没有其它依赖可缺：本域不持有仓储，因此构造失败只有一种原因。
func NewHandler(deps Deps) (*Handler, error) {
	if deps.ClaimsFrom == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"logquery: ClaimsFrom 不能为 nil（否则无法验证管理端身份）")
	}
	return &Handler{claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdmin 注册 2 条管理端路由。
//
// 路径与 `apiRoutes` 表**必须**一致（装配期 `verifyRouteTable` 会比对）。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/logs/{channel}", h.list)
	r.Get("/admin/log_summaries/{channel}", h.summary)
}

// Routes 返回只含本域路由的子路由器（测试用）。
//
// **不要**与 MountAdmin 同时挂到同一个 router 上（chi 会因重复路径 panic）。
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountAdmin(r)
	return r
}

// ── 端点 ──────────────────────────────────────────────────────────

// list 处理 GET /admin/logs/{channel}。
//
// 顺序：鉴权 → channel → 分页 → from/to → level → 范围 → 501。
func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	channel, err := pathChannel(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	// 排序白名单为空：契约只声明了 page / page_size / from / to / level，
	// 排序字段由未来 SQL 决定。传 sort 会被 ParsePage 拒绝（422），
	// 这比静默忽略好——「我按时间倒序了」不该是一个猜测。
	if _, perr := httpx.ParsePage(r, httpx.DefaultPageSize, nil); perr != nil {
		errs.WriteProblem(w, r, perr)
		return
	}
	from, to, terr := parseTimeRange(r)
	if terr != nil {
		errs.WriteProblem(w, r, terr)
		return
	}
	level, lerr := ParseLevel(r.URL.Query().Get("level"))
	if lerr != nil {
		errs.WriteProblem(w, r, lerr)
		return
	}
	q := Query{Channel: channel, From: from, To: to, Level: level}
	if verr := q.Validate(); verr != nil {
		errs.WriteProblem(w, r, verr)
		return
	}

	// 参数全部合法 → 如实报告能力缺口。
	h.writeNotImplemented(w, r, NotWiredError(channel))
}

// summary 处理 GET /admin/log_summaries/{channel}。
func (h *Handler) summary(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	channel, err := pathChannel(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	// 契约的 from/to 是 `format: date`（按日），与列表端点的 date-time 不同。
	from, to, terr := parseDateRange(r)
	if terr != nil {
		errs.WriteProblem(w, r, terr)
		return
	}
	q := SummaryQuery{Channel: channel, From: from, To: to}
	if verr := q.Validate(); verr != nil {
		errs.WriteProblem(w, r, verr)
		return
	}
	h.writeNotImplemented(w, r, SummaryNotWiredError(channel))
}

// writeNotImplemented 写 501 + PLT_NOT_IMPLEMENTED。
//
// 只在本文件内使用：它把「未接入」这件事收敛到一个出口，避免某个端点
// 将来误写成 200 空列表。detail 保留具体原因（501 不是 5xx 内部错误，
// 泄露「缺哪张表」不是安全问题，反而是可操作的信息）。
func (h *Handler) writeNotImplemented(w http.ResponseWriter, r *http.Request, cause error) {
	errs.WriteProblem(w, r, errs.New(errs.CodePLTNotImplemented, cause.Error()))
}

// ── 身份 ──────────────────────────────────────────────────────────

// requireAdmin 校验当前请求来自管理端令牌。
//
// 返回 false 时已写出错误响应，调用方直接 return。
func (h *Handler) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	c, ok := h.claimsFrom(r.Context())
	if !ok || c == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息"))
		return false
	}
	if err := authz.RequireType(c, authz.TypAdmin); err != nil {
		errs.WriteProblem(w, r, err)
		return false
	}
	return true
}

// ── 参数 ──────────────────────────────────────────────────────────

// pathChannel 取并校验路径里的 `{channel}`。
//
// 空值按 422 处理（契约里是必填路径参数；空段通常是路由拼错，
// 不是「资源不存在」）。超长直接拒绝：channel 是 9 个固定短词之一，
// 一个 1KB 的路径段只可能是探测流量。
func pathChannel(r *http.Request) (Channel, error) {
	return ParseChannel(chi.URLParam(r, "channel"))
}

// parseTimeRange 解析列表端点的 `?from=` / `?to=`（RFC3339）。
//
// 空串表示不限。非法格式 422 而不是忽略——见 ParseLevel 的同类理由。
func parseTimeRange(r *http.Request) (from, to *time.Time, err error) {
	q := r.URL.Query()
	if v := strings.TrimSpace(q.Get("from")); v != "" {
		t, perr := time.Parse(time.RFC3339, v)
		if perr != nil {
			return nil, nil, invalid("from", "from 不是合法的 RFC3339 时间")
		}
		from = &t
	}
	if v := strings.TrimSpace(q.Get("to")); v != "" {
		t, perr := time.Parse(time.RFC3339, v)
		if perr != nil {
			return nil, nil, invalid("to", "to 不是合法的 RFC3339 时间")
		}
		to = &t
	}
	return from, to, nil
}

// parseDateRange 解析摘要端点的 `?from=` / `?to=`（`YYYY-MM-DD`，UTC 零点）。
//
// 与列表端点分开：契约里摘要用 `format: date`。共用一个解析器会让
// 「传了 date-time 给 date 端点」变成静默截断，而两边的边界语义不同。
func parseDateRange(r *http.Request) (from, to *time.Time, err error) {
	q := r.URL.Query()
	const layout = "2006-01-02"
	if v := strings.TrimSpace(q.Get("from")); v != "" {
		t, perr := time.Parse(layout, v)
		if perr != nil {
			return nil, nil, invalid("from", "from 必须是 YYYY-MM-DD 格式的日期")
		}
		from = &t
	}
	if v := strings.TrimSpace(q.Get("to")); v != "" {
		t, perr := time.Parse(layout, v)
		if perr != nil {
			return nil, nil, invalid("to", "to 必须是 YYYY-MM-DD 格式的日期")
		}
		to = &t
	}
	return from, to, nil
}
