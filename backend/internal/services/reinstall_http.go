package services

// 重装系统两个端点的 HTTP 层：
//
//	GET  /client/services/{id}/reinstall_options    clientListServiceReinstallOptions
//	POST /client/services/{id}/reinstallations      clientCreateServiceReinstallation
//
// # 为什么不并入 http.go 的 MountClient
//
// 与 power_http.go / vnc_nat_http.go 同一理由：`cmd/api/routes.go` 的
// `apiRoutes` 表是路由的**唯一清单**，装配后 `verifyRouteTable` 用 chi.Walk
// 双向核对，漂移即启动期 panic。本批硬规则禁止改 `cmd/api/routes.go`，因此
// 两条新路由放进独立的 `MountClientReinstall`：协调者把两条表行补进
// `apiRoutes`（wired=true）并调用本方法后即可上线。在此之前若误挂进
// `MountClient`，进程会在启动期 panic。
//
// # 状态码口径（取自契约）
//
//	GET  reinstall_options  200 / 404 / 502 / 503
//	POST reinstallations    202 / 404 / 409 / 422 / 502 / 503
//
//   - 404：服务不存在 / 不属于当前会员（越权与不存在同形，不泄露存在性）；
//   - 409：服务状态不允许重装 / 同服务已有控制台动作在执行；
//   - 422：image_id 非法、提交了上游不支持的字段（root_password/ssh_key_id）、
//     缺 Idempotency-Key、上游拒绝请求；
//   - 502：上游不可达（网络/超时/5xx/响应不合约定）；
//   - 503：服务没有上游插件目标（缺绑定或 base_url）；
//   - 500：凭据取不到、证据链写入失败等**我方**问题。
//
// 502/503 的码值复用 power_http.go 的 `CodeSVCUpstreamNotConfigured` /
// `CodeSVCUpstreamUnavailable`：同域同语义必须同码，否则前端要按端点分支。

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
	"caiwu/reconstruction/internal/platform/plugincall"
)

// reinstallBodyLimit 是执行重装的请求体上限（三个短字段）。
const reinstallBodyLimit int64 = 8 << 10

// ReinstallHandlerDeps 是这两个端点 handler 的依赖集合。
//
// 全部必填（fail-closed）：缺任一项都属于装配错误。
type ReinstallHandlerDeps struct {
	Options    *ReinstallOptionsUseCase
	Reinstall  *ReinstallUseCase
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// ReinstallHandler 承载重装系统的两个端点。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewReinstallHandler 构造。
type ReinstallHandler struct {
	options    *ReinstallOptionsUseCase
	reinstall  *ReinstallUseCase
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
	// resolver 决定「本次操作的归属用户」从哪来（JWT 或 HMAC）。
	// nil 时回落 claimsFrom（会员端默认）。
	resolver      UserResolver
}

// NewReinstallHandler 构造。
func NewReinstallHandler(deps ReinstallHandlerDeps) (*ReinstallHandler, error) {
	switch {
	case deps.Options == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.Options 不能为 nil（handler 装配缺失）")
	case deps.Reinstall == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.Reinstall 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.ClaimsFrom 不能为 nil（handler 装配缺失）")
	}
	return &ReinstallHandler{
		options:    deps.Options,
		reinstall:  deps.Reinstall,
		resolver:      ClaimsUserResolver(deps.ClaimsFrom),
		claimsFrom: deps.ClaimsFrom,
	}, nil
}

// MountClientReinstall 注册重装路由（装配层负责套 requireAuth(client)）。
//
// 与 `MountClient` 分开的理由见文件头。
func (h *ReinstallHandler) MountClientReinstall(r chi.Router) {
	r.Get("/client/services/{id}/reinstall_options", h.handleListReinstallOptions)
	r.Post("/client/services/{id}/reinstallations", h.handleCreateReinstallation)
}

// ── 可重装镜像 ─────────────────────────────────────────────────────────

// osImageDTO 是契约 `OsImage` 的对外表示。
//
// `version` / `arch` 用 `omitempty`：契约里它们不是 required，上游没给时
// 不应输出空串（前端会把 "" 当成「这个镜像没有版本」并渲染成空白标签）。
type osImageDTO struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Family  string `json:"family"`
	Version string `json:"version,omitempty"`
	Arch    string `json:"arch,omitempty"`
}

// newOsImageDTO 映射单个镜像。
func newOsImageDTO(img *OsImage) osImageDTO {
	return osImageDTO{
		ID:      img.ID,
		Name:    img.Name,
		Family:  img.Family,
		Version: img.Version,
		Arch:    img.Arch,
	}
}

// handleListReinstallOptions 返回可重装镜像列表。
func (h *ReinstallHandler) handleListReinstallOptions(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	images, err := h.options.List(r.Context(), id, userID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	out := make([]osImageDTO, 0, len(images))
	for i := range images {
		out = append(out, newOsImageDTO(&images[i]))
	}
	// 契约响应形状是 `{data: [...]}`。成功信封 `{code,message,data}` 已由
	// WriteJSON 提供，这里直接给数组——**不要再套一层 data**（会变成
	// `{"data":{"data":[...]}}`，见 http.go 文件头的响应约定）。
	httpx.WriteJSON(w, http.StatusOK, out)
}

// ── 执行重装 ───────────────────────────────────────────────────────────

// createReinstallRequest 是 POST /client/services/{id}/reinstallations 的请求体。
//
// `ImageID` 用值类型并显式判空：契约 required，缺字段与空串都该 422。
// `RootPassword` / `SSHKeyID` 收下后由域层**显式拒绝**（上游协议不支持），
// 而不是在 DTO 层裁剪——`httpx.DecodeJSON` 拒绝未知字段，若把这两个字段
// 从结构体里去掉，客户端提交它们会得到「请求体格式错误」这种指向错误的提示。
type createReinstallRequest struct {
	ImageID      string  `json:"image_id"`
	RootPassword string  `json:"root_password"`
	SSHKeyID     *string `json:"ssh_key_id"`
}

// handleCreateReinstallation 执行重装。
func (h *ReinstallHandler) handleCreateReinstallation(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	// 幂等键先于 body 校验：缺键是破坏性写操作的第一道门，
	// 让它先于任何业务解析失败，可以避免「body 有问题时提示看不出缺键」。
	key, err := idempotencyKey(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var body createReinstallRequest
	if derr := httpx.DecodeJSON(w, r, &body, reinstallBodyLimit); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}

	op, err := h.reinstall.Execute(r.Context(), &ReinstallInput{
		ServiceID:      id,
		UserID:         userID,
		ImageID:        body.ImageID,
		RootPassword:   body.RootPassword,
		SSHKeyID:       body.SSHKeyID,
		IdempotencyKey: key,
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.Accepted(w, newOperatingDTO(op))
}

// ── 身份 ───────────────────────────────────────────────────────────────

// clientUserID 从 claims 解析当前会员 ID（与 http.go 共用同一实现）。
//
// 复用包级 `requireClientUserID` 而不是再写一份：身份解析的分叉就是越权面
// （见该函数的注释）。
func (h *ReinstallHandler) clientUserID(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	// 开放端在挂载时把解析器注入 context（只影响本次请求，
	// 不会把 client 端连带切成 HMAC 身份）。
	if res := resolverFrom(r.Context()); res != nil {
		return res(w, r)
	}
	if h.resolver != nil {
		return h.resolver(w, r)
	}
	return requireClientUserID(w, r, h.claimsFrom)
}

// ── 错误映射 ───────────────────────────────────────────────────────────

// writeError 把用例错误映射为 RFC 9457 problem+json。
//
// 顺序即优先级，与 `PowerHandler.writeError` 完全一致（重装属于同一类
// 控制台动作，状态码口径不能分叉）。
func (h *ReinstallHandler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrActionInProgress):
		errs.WriteProblem(w, r, errStateConflict("该服务已有控制台动作在执行，请稍后再试"))
	case errors.Is(err, ErrUpstreamNotConfigured),
		errors.Is(err, plugincall.ErrPluginNotConfigured):
		writeProblemWithStatus(w, r,
			errs.New(CodeSVCUpstreamNotConfigured,
				"该服务未配置可用的上游插件（缺少上游绑定或 base_url），请联系运维核对").
				WithCause(err),
			http.StatusServiceUnavailable, "上游插件未配置")
	case errors.Is(err, plugincall.ErrUpstreamUnavailable):
		writeProblemWithStatus(w, r,
			errs.New(CodeSVCUpstreamUnavailable,
				"上游插件暂不可达（网络/超时/上游 5xx），请稍后重试").
				WithCause(err),
			http.StatusBadGateway, "上游插件不可达")
	case errors.Is(err, plugincall.ErrUpstreamRejected):
		errs.WriteProblem(w, r,
			errs.New(errs.CodePLTValidationFailed,
				"上游插件拒绝了请求（通常为镜像不可用或实例状态不匹配）").WithCause(err))
	case errors.Is(err, plugincall.ErrCredentialUnavailable):
		// 凭据解密失败是**我方**配置问题：对外 500 且不外泄细节。
		errs.WriteProblem(w, r,
			errs.New(errs.CodePLTInternal, "上游凭据不可用").WithCause(err))
	default:
		// 域哨兵（ErrServiceNotFound / ErrNotOwned → 404）与已登记业务错误。
		errs.WriteProblem(w, r, translateErr(err))
	}
}
