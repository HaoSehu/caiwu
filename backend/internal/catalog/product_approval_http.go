package catalog

// 商品发布审批端点的传输层（通过 / 驳回，2 条）。
//
// # 路由（相对 `/api/v1`）
//
//	POST /admin/product_approvals/{id}/approve  审批通过（204）
//	POST /admin/product_approvals/{id}/reject   审批驳回（204）
//
// # 为什么单独一个 Handler
//
// 与 `admin_extra.go` / `admin_write.go` / `release_write_http.go` 同一先例：
// `http.go` 的 `Deps` 不扩字段，本批用独立的 `ProductApprovalHandler`，由装配层
// 挂到同一棵 chi 路由树上。后续批次可并入 `Handler`，届时只搬方法、不改行为。
//
// # 状态码为什么是 204
//
// 契约对两条端点都声明 `'204'`（无 body）。这与发布/回滚的 202 + body 不同，
// 是契约的刻意区分：审批决策的**唯一结果**是审批行与发布包状态各推进一格，
// 运营在列表里立刻能看到新状态；返回 body 反而会诱导客户端把「审批」当成
// 「查询 + 修改」的一次往返。
//
// # 鉴权
//
// 装配层已套 `requireAuth(admin)`；handler 内的 `requireAdminActor` 是第二道
// 校验（与 `release_write_http.go` 一致），用于拒绝错误类型的令牌。
// 操作人 ID 从 claims 取并写进 `decided_by` 与发布事件账本——**解析失败一律
// 403，不回退到 0**：`decided_by = 0` 在审计里会被读成一个不存在的管理员。
//
// # 请求体为什么必须存在
//
// 契约把两条端点的 requestBody 都声明为 `required: true`，`comment` 也是
// required。空 body 会让 `httpx.DecodeJSON` 返回 422（「请求体为空或不是完整
// JSON」），这是正确的：一次没有意见的审批在事后无从解释。

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// productApprovalMaxBodyBytes 是两条端点的请求体上限（64 KiB）。
//
// 契约的 comment 上限是 1000 字符，即使全用 4 字节 UTF-8 也只有 4 KiB；
// 64 KiB 留足 JSON 转义空间，同时挡住明显畸形的请求。
const productApprovalMaxBodyBytes = 64 << 10

// ProductApprovalDeps 是审批端点的依赖集合，任一为 nil 即拒绝构造。
type ProductApprovalDeps struct {
	Approvals  *ProductApprovalService
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// ProductApprovalHandler 是 2 条审批端点的 HTTP 处理器。
//
// 零值不可用，必须以 `NewProductApprovalHandler` 构造。
type ProductApprovalHandler struct {
	approvals  *ProductApprovalService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewProductApprovalHandler 构造处理器；任一依赖为 nil 即拒绝（fail-closed）。
func NewProductApprovalHandler(deps ProductApprovalDeps) (*ProductApprovalHandler, error) {
	switch {
	case deps.Approvals == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: ProductApprovalDeps.Approvals 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: ProductApprovalDeps.ClaimsFrom 不能为 nil（handler 装配缺失）")
	}
	return &ProductApprovalHandler{approvals: deps.Approvals, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdminProductApprovals 注册 2 条管理端审批路由（装配层负责套
// `requireAuth(admin)`）。
func (h *ProductApprovalHandler) MountAdminProductApprovals(r chi.Router) {
	r.Post("/admin/product_approvals/{id}/approve", h.handleAdminApproveProductRelease)
	r.Post("/admin/product_approvals/{id}/reject", h.handleAdminRejectProductRelease)
}

// handleAdminApproveProductRelease 审批通过（POST .../{id}/approve）。
func (h *ProductApprovalHandler) handleAdminApproveProductRelease(w http.ResponseWriter, r *http.Request) {
	actorID, err := h.requireAdminActor(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	in, derr := decodeApprovalDecideInput(w, r, id, actorID)
	if derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	if _, err := h.approvals.Approve(r.Context(), in); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// handleAdminRejectProductRelease 审批驳回（POST .../{id}/reject）。
func (h *ProductApprovalHandler) handleAdminRejectProductRelease(w http.ResponseWriter, r *http.Request) {
	actorID, err := h.requireAdminActor(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	in, derr := decodeApprovalDecideInput(w, r, id, actorID)
	if derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	if _, err := h.approvals.Reject(r.Context(), in); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// ── 鉴权 ──

// requireAdminActor 校验管理端令牌并取出操作人 ID。
//
// 与 `release_write_http.go` 的 `requireAdminActor` 同名同义，但**刻意不共用**：
// 那个是 `ReleaseWriteHandler` 的方法，把它的接收者抽成自由函数会改动既有
// 文件；重复这 10 行比跨文件重构的风险低。行为口径必须一致：令牌类型不对
// → 403；主体不是正整数 → 403；**不回退到 0**。
func (h *ProductApprovalHandler) requireAdminActor(ctx context.Context) (uint64, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return 0, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	if err := authz.RequireType(c, authz.TypAdmin); err != nil {
		return 0, err
	}
	id, err := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if err != nil || id == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "令牌主体无法识别")
	}
	return id, nil
}

// ── 请求体 ──

// productApprovalDecideRequest 是两条端点共用的请求体。
//
// 契约的 `comment` 在两条端点里都是 `required`，但 OpenAPI 的 required 只约束
// 「键必须出现」，空串在 JSON schema 里是合法值（approve 没有 minLength）。
// 因此这里用普通 string：approve 允许空串，reject 的 minLength 5 由域层拦。
type productApprovalDecideRequest struct {
	Comment string `json:"comment"`
}

// decodeApprovalDecideInput 解析请求体并组装决策输入。
//
// 路径 ID 与操作人由调用方先解析好再传进来：这样「路径非法」与「体非法」
// 的错误顺序是固定的（先路径后体），与其它管理端 handler 一致。
func decodeApprovalDecideInput(w http.ResponseWriter, r *http.Request, approvalID, actorID uint64) (ApprovalDecideInput, error) {
	var req productApprovalDecideRequest
	if derr := httpx.DecodeJSON(w, r, &req, productApprovalMaxBodyBytes); derr != nil {
		return ApprovalDecideInput{}, derr
	}
	return ApprovalDecideInput{
		ApprovalID: approvalID,
		ActorID:    actorID,
		Comment:    req.Comment,
	}, nil
}
