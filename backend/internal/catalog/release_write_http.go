package catalog

// 发布包写端点的传输层（创建 / 发布 / 回滚，3 条）。
//
// # 为什么单独一个文件与 handler
//
// 与 `admin_extra.go` / `admin_write.go` 同一先例：`http.go` 的 `Deps` 不扩
// 字段，本批用独立的 `ReleaseWriteHandler`，由装配层
// `MountAdminProductReleases` 挂到同一棵 chi 路由树上。后续批次可并入
// `Handler`，届时只搬方法、不改行为。
//
// # 路由（相对 `/api/v1`）
//
//	POST /admin/product_releases                    创建发布包（201 + Location）
//	POST /admin/product_releases/{id}/publish        发布（202）
//	POST /admin/product_releases/{id}/rollback       回滚（202）
//
// # 状态码为什么是 202 而不是 200
//
// 契约对 publish / rollback 声明的是 `'202'`（已受理）。这两个动作在真实
// 部署里还会触发缓存失效与实例重载（旧实现 `ReleaseResolver::flush`），
// 即「数据库已切换、边缘未必立即一致」。202 表达的是「状态已切换，但生效
// 传播是异步的」，比 200 诚实：200 会让调用方以为所有节点都已切完。
//
// # 响应形状
//
// 三条端点都返回 `ProductRelease`。发布 / 回滚的契约只写了状态码没写 body，
// 这里**仍然返回发布包**：运营按下按钮后需要立刻看到新的 status 与
// published_at 才能确认操作生效；返回空 body 会逼前端再发一次列表查询，
// 而那次查询可能读到别的管理员紧接着做的改动。
//
// # 鉴权
//
// 装配层已套 `requireAuth(admin)`；handler 内的 `requireAdmin` 是第二道校验
// （与其它管理端 handler 一致），用于拒绝错误类型的令牌。
// 发布 / 回滚额外从 claims 取操作人 ID 写进发布事件账本——**解析失败一律
// 403，不回退到 0**：0 在账本里会被读成「系统发起」，等于给匿名请求伪造
// 一条系统操作记录。

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// releaseWriteLocationPrefix 是新建发布包 201 响应的 Location 前缀。
//
// 契约里没有「按 ID 取单个发布包」的 GET 端点（列表已含全部字段），
// 因此 Location 指向列表本身：语义是「该资源可通过这个集合定位」，
// 比编造一个不存在的路径诚实（与 `attributeSchemaLocationPrefix` 同一先例）。
const releaseWriteLocationPrefix = "/api/v1/admin/product_releases"

// releaseWriteMaxBodyBytes 是三条写端点的请求体上限（1 MiB）。
//
// 略大于 manifest 的 256 KiB 上限：留出 JSON 转义（`\"`、`\uXXXX`）的膨胀
// 空间——一份 200 KiB 的对象转义后可能超过 256 KiB。真正的体积判定在
// 领域层按**解码后**的字节数做，这里只挡明显畸形的请求。
const releaseWriteMaxBodyBytes = 1 << 20

// ReleaseWriteDeps 是发布包写端点的依赖集合，任一为 nil 即拒绝构造。
type ReleaseWriteDeps struct {
	Releases   *ReleaseWriteService
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// ReleaseWriteHandler 是 3 条写端点的 HTTP 处理器。
//
// 零值不可用，必须以 `NewReleaseWriteHandler` 构造。
type ReleaseWriteHandler struct {
	releases   *ReleaseWriteService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewReleaseWriteHandler 构造处理器；任一依赖为 nil 即拒绝（fail-closed）。
func NewReleaseWriteHandler(deps ReleaseWriteDeps) (*ReleaseWriteHandler, error) {
	switch {
	case deps.Releases == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: ReleaseWriteDeps.Releases 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: ReleaseWriteDeps.ClaimsFrom 不能为 nil（handler 装配缺失）")
	}
	return &ReleaseWriteHandler{releases: deps.Releases, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdminProductReleases 注册 3 条管理端发布包写路由（装配层负责套
// `requireAuth(admin)`）。
func (h *ReleaseWriteHandler) MountAdminProductReleases(r chi.Router) {
	r.Post("/admin/product_releases", h.handleAdminCreateProductRelease)
	r.Post("/admin/product_releases/{id}/publish", h.handleAdminPublishProductRelease)
	r.Post("/admin/product_releases/{id}/rollback", h.handleAdminRollbackProductRelease)
}

// ── 创建 ──

// handleAdminCreateProductRelease 创建草稿发布包（POST /admin/product_releases）。
func (h *ReleaseWriteHandler) handleAdminCreateProductRelease(w http.ResponseWriter, r *http.Request) {
	actorID, err := h.requireAdminActor(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	var req releaseCreateRequest
	if derr := httpx.DecodeJSON(w, r, &req, releaseWriteMaxBodyBytes); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	in, err := req.toInput()
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	rel, err := h.releases.Create(r.Context(), actorID, in)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	dto, dtoErr := newAdminReleaseResponse(rel)
	if dtoErr != nil {
		errs.WriteProblem(w, r, dtoErr)
		return
	}
	httpx.Created(w, releaseWriteLocationPrefix+"/"+formatID(rel.ID), dto)
}

// ── 发布 ──

// handleAdminPublishProductRelease 发布已审批版本（POST .../{id}/publish）。
func (h *ReleaseWriteHandler) handleAdminPublishProductRelease(w http.ResponseWriter, r *http.Request) {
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
	var req releasePublishRequest
	if derr := req.decode(w, r); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	in, err := req.toInput()
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	rel, err := h.releases.Publish(r.Context(), actorID, id, in)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	dto, dtoErr := newAdminReleaseResponse(rel)
	if dtoErr != nil {
		errs.WriteProblem(w, r, dtoErr)
		return
	}
	httpx.Accepted(w, dto)
}

// ── 回滚 ──

// handleAdminRollbackProductRelease 回滚到指定版本（POST .../{id}/rollback）。
func (h *ReleaseWriteHandler) handleAdminRollbackProductRelease(w http.ResponseWriter, r *http.Request) {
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
	var req releaseRollbackRequest
	if derr := httpx.DecodeJSON(w, r, &req, releaseWriteMaxBodyBytes); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	rel, err := h.releases.Rollback(r.Context(), actorID, id, req.Reason)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	dto, dtoErr := newAdminReleaseResponse(rel)
	if dtoErr != nil {
		errs.WriteProblem(w, r, dtoErr)
		return
	}
	httpx.Accepted(w, dto)
}

// ── 鉴权 ──

// requireAdminActor 校验管理端令牌并取出操作人 ID。
//
// 两步合一：令牌类型不对 → 403；主体不是正整数 → 403。
// **不回退到 0**：发布事件账本里 actor_id=0 的含义是「系统发起」，
// 匿名或畸形令牌若被写成 0，事后审计会看到一条「系统自动发布」的假记录。
func (h *ReleaseWriteHandler) requireAdminActor(ctx context.Context) (uint64, error) {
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

// releaseCreateRequest 是创建发布包的请求体（契约 `adminCreateProductRelease`）。
type releaseCreateRequest struct {
	// ProductID 是字符串形式的商品 ID（对外 ID 一律十进制字符串）。
	ProductID string `json:"product_id"`
	// Snapshot 是配置快照原文，必填。
	Snapshot json.RawMessage `json:"snapshot"`
	// Note 是可选变更说明。
	Note string `json:"note"`
}

// toInput 把请求体转成领域输入。
func (req releaseCreateRequest) toInput() (ReleaseCreateInput, error) {
	productID, err := parseRequiredID(strings.TrimSpace(req.ProductID), "product_id")
	if err != nil {
		return ReleaseCreateInput{}, err
	}
	return ReleaseCreateInput{
		ProductID: productID,
		Snapshot:  req.Snapshot,
		Note:      req.Note,
	}, nil
}

// releasePublishRequest 是发布请求体（契约 `adminPublishProductRelease`）。
//
// 整个 body 可省略：契约的 requestBody 是 `required: false`。空 body 与
// `{}` 等价（都不配置灰度），因此这里用指针字段并容忍 io.EOF。
type releasePublishRequest struct {
	Rollout *releaseRolloutInput `json:"rollout"`
}

// releaseRolloutInput 是灰度配置（契约 `ReleaseRolloutInput`）。
type releaseRolloutInput struct {
	Strategy         string   `json:"strategy"`
	Percentage       *uint8   `json:"percentage"`
	WhitelistUserIDs []string `json:"whitelist_user_ids"`
}

// toInput 把请求体转成领域输入。
func (req releasePublishRequest) toInput() (ReleasePublishInput, error) {
	if req.Rollout == nil {
		return ReleasePublishInput{}, nil
	}
	rollout, err := req.Rollout.toDomain()
	if err != nil {
		return ReleasePublishInput{}, err
	}
	return ReleasePublishInput{Rollout: rollout}, nil
}

// toDomain 把灰度输入转成领域结构。
func (in releaseRolloutInput) toDomain() (*ReleaseRollout, error) {
	strategy := RolloutStrategy(strings.TrimSpace(in.Strategy))
	out := &ReleaseRollout{Strategy: strategy}
	if in.Percentage != nil {
		// 契约里 percentage 是 0..100 的整数；`*uint8` 让 >255 在解码时就
		// 变成「字段类型不匹配」（422），而 >100 由领域层拦。
		out.Percentage = *in.Percentage
	}
	ids := make([]uint64, 0, len(in.WhitelistUserIDs))
	for _, raw := range in.WhitelistUserIDs {
		id, err := parseRequiredID(strings.TrimSpace(raw), "rollout.whitelist_user_ids")
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	out.WhitelistUserIDs = ids
	return out, nil
}

// releaseRollbackRequest 是回滚请求体（契约 `adminRollbackProductRelease`）。
type releaseRollbackRequest struct {
	Reason string `json:"reason"`
}

// ── 可选请求体 ──

// decodeOptionalJSON 解码**可省略**请求体。
//
// 与 `internal/platform/database/http.go` 的 `decodeOptionalBody` 同一口径，
// 但不泛型化：本包只需要这一个形态，泛型版会让调用点多一层类型实参。
//
// 为什么不能直接用 `httpx.DecodeJSON`：它对空 body 返回「请求体格式错误」
// （io.EOF 被归一成 422），而契约里 publish 的 requestBody 是 required: false。
func (req *releasePublishRequest) decode(w http.ResponseWriter, r *http.Request) error {
	if r.Body == nil || r.ContentLength == 0 {
		return nil
	}
	if r.ContentLength < 0 {
		// chunked：读一个字节判断是否为空 body。
		var probe [1]byte
		n, err := io.ReadFull(r.Body, probe[:])
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return errs.New(errs.CodePLTValidationFailed, "读取请求体失败").WithCause(err)
		}
		if n == 0 {
			return nil
		}
		r.Body = io.NopCloser(io.MultiReader(strings.NewReader(string(probe[:n])), r.Body))
	}
	return httpx.DecodeJSON(w, r, req, releaseWriteMaxBodyBytes)
}
