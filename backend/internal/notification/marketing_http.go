package notification

// 营销与场景配置的 HTTP 层（7 条端点，见 marketing.go 的「覆盖端点」）。
//
// # 路由（相对 `/api/v1` 挂载点）
//
//	GET  /admin/message_scenes             adminListMessageScenes
//	POST /admin/message_scenes             adminCreateMessageScene
//	GET  /admin/coupon_campaigns           adminListCouponCampaigns
//	POST /admin/coupon_campaigns           adminCreateCouponCampaign
//	GET  /admin/promotion_ambassadors      adminListPromotionAmbassadors
//	POST /admin/promotion_ambassadors      adminCreatePromotionAmbassador
//	POST /client/messages/{id}/receipt     clientMessageReceipt（HMAC 鉴权）
//
// # 为什么单独一个 Handler
//
// 与 `NoticeHandler` / ticket 的 `ExtraHandler` / billing 的 `AdminExtraHandler`
// 同一先例：本批不允许改 `cmd/api/routes.go`（并行硬约束），而既有
// `Handler.MountAdmin` / `MountClient` 已被占用。`MarketingHandler` 自带三个
// `Mount*`，装配层构造后追加挂载即可（路径不重叠）。
//
// # 身份边界
//
//   - admin 三个端点：claims 缺失 401、令牌端不符 403（`authz.RequireType`）；
//   - receipt 端点：**不读 claims**，归属用户来自 `apauth.OpenIdentityFrom`
//     （HMAC 鉴权中间件写入）。缺失身份说明装配错误（500），不是 401——
//     已通过验签的请求不该再因「没有身份」被拒，那会掩盖装配问题
//     （与 `billing.OpenBillingHandler` 的口径一致）。
//
// # 创建成功的响应
//
// 201 + `Location`（API-DESIGN §1.1）。Location 指向本批能真实访问的最近资源：
// 场景没有单条详情端点，因此指向列表；活动与档位同理。不编造一个会 404 的
// `/message_scenes/{id}`——客户端拿 Location 去 GET 得到 404 比没有 Location 更糟。
//
// # 错误映射
//
// 域哨兵 → problem+json：
//   - `ErrSceneExists` / `ErrAmbassadorNameExists` → 409（IDN_CONFLICT）；
//   - `ErrCouponTemplateNotFound` / `ErrAmbassadorUserNotFound` → 422；
//   - `ErrDeliveryNotFound` → 404（PLT_NOT_FOUND，与「不存在」同形）；
//   - 参数问题 → 422；DB 故障 → 500（`errs.From` 归一）。

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/apauth"
	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// 请求体上限。
//
// 三者都是小 JSON（最多几十个字段），256 KiB 留足余量并挡住畸形请求。
const (
	sceneMaxBodyBytes      = 256 << 10
	campaignMaxBodyBytes   = 256 << 10
	ambassadorMaxBodyBytes = 64 << 10
	receiptMaxBodyBytes    = 64 << 10
)

// Location 前缀（新建资源后的 201 头）。
const (
	sceneLocationPrefix      = "/api/v1/admin/message_scenes"
	campaignLocationPrefix   = "/api/v1/admin/coupon_campaigns"
	ambassadorLocationPrefix = "/api/v1/admin/promotion_ambassadors"
)

// MarketingHandlerDeps 是营销 HTTP 层的依赖集合。
//
// 全部字段**必须非 nil**：缺任何一环都应在启动时失败（fail-closed）。
type MarketingHandlerDeps struct {
	Service    *MarketingService
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// MarketingHandler 是营销与场景配置端点的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 `NewMarketingHandler` 构造。
type MarketingHandler struct {
	svc        *MarketingService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewMarketingHandler 构造 handler；任一依赖为 nil 即拒绝。
func NewMarketingHandler(deps MarketingHandlerDeps) (*MarketingHandler, error) {
	switch {
	case deps.Service == nil:
		return nil, errors.New("notification: MarketingHandlerDeps.Service 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errors.New("notification: MarketingHandlerDeps.ClaimsFrom 不能为 nil（否则无法取当前管理员）")
	}
	return &MarketingHandler{svc: deps.Service, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdminMarketing 注册管理端营销路由（装配层负责套 `requireAuth(admin)`）。
func (h *MarketingHandler) MountAdminMarketing(r chi.Router) {
	r.Get("/admin/message_scenes", h.handleAdminListScenes)
	r.Post("/admin/message_scenes", h.handleAdminCreateScene)
	r.Get("/admin/coupon_campaigns", h.handleAdminListCouponCampaigns)
	r.Post("/admin/coupon_campaigns", h.handleAdminCreateCouponCampaign)
	r.Get("/admin/promotion_ambassadors", h.handleAdminListAmbassadors)
	r.Post("/admin/promotion_ambassadors", h.handleAdminCreateAmbassador)
}

// MountReceipt 注册渠道回执路由（装配层负责套 HMAC 鉴权中间件）。
//
// **不要**把它挂进 `requireAuth(client)` 组：回执来自渠道侧的内部调用，
// 没有 JWT；挂错会让每个真实回调先吃 401。
func (h *MarketingHandler) MountReceipt(r chi.Router) {
	r.Post("/client/messages/{id}/receipt", h.handleMessageReceipt)
}

// Routes 返回包含本 handler 全部路由的子路由器（仅用于测试）。
//
// **不要**与 Mount* 同时挂到同一个 router（chi 会 panic）。
func (h *MarketingHandler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountAdminMarketing(r)
	h.MountReceipt(r)
	return r
}

// ── 管理端列表的公共流程 ────────────────────────────────────────────────

// serveMarketingAdminList 是管理端列表端点的公共流程：
// 鉴权 → 分页 → 解析过滤 → 调服务 → 映射 DTO → 写 {data,meta,links}。
//
// 泛型参数 Q/T/D 分别是查询条件、域条目与响应 DTO；每个端点只提供自己的
// 查询构造与映射函数。抽出来是为了让「鉴权、分页上界、错误出口」只有一份实现
// ——各端点各写一遍时，任何一处漏接 `writeError` 或漏 clampPage 都会变成
// 只在某个端点上出现的 500 / 溢出（同 http.go 的 `serveAdminList` 先例）。
//
// buildQuery 返回 error 而不是让各端点自己先解析过滤：过滤解析失败必须走
// `writeError`（422 problem+json），把这条出口也收进公共流程才不会漏。
func serveMarketingAdminList[Q, T, D any](
	h *MarketingHandler,
	w http.ResponseWriter,
	r *http.Request,
	buildQuery func(*http.Request, httpx.PageRequest) (Q, error),
	list func(context.Context, Q) ([]T, int64, error),
	toDTO func(*T) D,
) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}
	page, err := httpx.ParsePage(r, adminDefaultPageSize, nil)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	page = clampPage(page)

	q, err := buildQuery(r, page)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	items, total, err := list(ctx, q)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	out := make([]D, 0, len(items))
	for i := range items {
		out = append(out, toDTO(&items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, pageTotal(total), out, r))
}

// ── 消息场景 ────────────────────────────────────────────────────────────

// handleAdminListScenes 处理 GET /admin/message_scenes。
//
// 契约只声明 page / page_size 两个参数；`audience` 是**额外**接受的过滤
// （旧系统按受众切页签）。非契约参数被接受而不是拒绝：拒绝会让旧前端的
// 页签切换直接 422，而它带来的信息（只想看 customer 侧）本来就是有用的。
func (h *MarketingHandler) handleAdminListScenes(w http.ResponseWriter, r *http.Request) {
	serveMarketingAdminList(h, w, r, parseSceneListQuery, h.svc.ListScenes, newMessageSceneDTO)
}

// parseSceneListQuery 解析场景列表的过滤条件。
func parseSceneListQuery(r *http.Request, page httpx.PageRequest) (*SceneQuery, error) {
	q := &SceneQuery{Limit: page.Limit(), Offset: page.Offset()}
	if raw := strings.TrimSpace(r.URL.Query().Get("audience")); raw != "" {
		a := Audience(raw)
		if !a.ValidForScene() {
			return nil, invalidField("audience", "只允许 customer / admin")
		}
		q.Audience = &a
	}
	return q, nil
}

// handleAdminCreateScene 处理 POST /admin/message_scenes。
func (h *MarketingHandler) handleAdminCreateScene(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}
	var req messageSceneInput
	if derr := httpx.DecodeJSON(w, r, &req, sceneMaxBodyBytes); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	in, err := req.toCreate()
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	created, err := h.svc.CreateScene(ctx, in)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.Created(w, sceneLocationPrefix, newMessageSceneDTO(created))
}

// ── 发券活动 ────────────────────────────────────────────────────────────

// handleAdminListCouponCampaigns 处理 GET /admin/coupon_campaigns。
func (h *MarketingHandler) handleAdminListCouponCampaigns(w http.ResponseWriter, r *http.Request) {
	serveMarketingAdminList(h, w, r, parseCampaignListQuery,
		h.svc.ListCouponCampaigns, newCouponCampaignDTO)
}

// parseCampaignListQuery 解析活动列表的查询条件（契约只有分页参数）。
func parseCampaignListQuery(_ *http.Request, page httpx.PageRequest) (*CouponCampaignQuery, error) {
	return &CouponCampaignQuery{Limit: page.Limit(), Offset: page.Offset()}, nil
}

// handleAdminCreateCouponCampaign 处理 POST /admin/coupon_campaigns。
func (h *MarketingHandler) handleAdminCreateCouponCampaign(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}
	var req couponCampaignInput
	if derr := httpx.DecodeJSON(w, r, &req, campaignMaxBodyBytes); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	in, err := req.toCreate()
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	created, err := h.svc.CreateCouponCampaign(ctx, in)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.Created(w, campaignLocationPrefix, newCouponCampaignDTO(created))
}

// ── 推广大使 ────────────────────────────────────────────────────────────

// handleAdminListAmbassadors 处理 GET /admin/promotion_ambassadors。
func (h *MarketingHandler) handleAdminListAmbassadors(w http.ResponseWriter, r *http.Request) {
	serveMarketingAdminList(h, w, r, parseAmbassadorListQuery,
		h.svc.ListPromotionAmbassadors, newPromotionAmbassadorDTO)
}

// parseAmbassadorListQuery 解析档位列表的查询条件（契约只有分页参数）。
func parseAmbassadorListQuery(_ *http.Request, page httpx.PageRequest) (*AmbassadorQuery, error) {
	return &AmbassadorQuery{Limit: page.Limit(), Offset: page.Offset()}, nil
}

// handleAdminCreateAmbassador 处理 POST /admin/promotion_ambassadors。
func (h *MarketingHandler) handleAdminCreateAmbassador(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}
	var req ambassadorInput
	if derr := httpx.DecodeJSON(w, r, &req, ambassadorMaxBodyBytes); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	in, err := req.toCreate()
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	created, err := h.svc.CreatePromotionAmbassador(ctx, in)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.Created(w, ambassadorLocationPrefix, newPromotionAmbassadorDTO(created))
}

// ── 渠道回执 ────────────────────────────────────────────────────────────

// handleMessageReceipt 处理 POST /client/messages/{id}/receipt。
//
// 契约只声明 204（无论「已应用」「重复」「忽略」）。三种结果都返回 204：
// 回执是外部系统的尽力而为，对「重复/冲突」返回非 2xx 只会让它无限重试
// 同一批无效回执；真正需要区分时看服务端指标（outcome 已结构化为枚举）。
//
// 归属用户来自 HMAC 身份（`apauth.OpenIdentityFrom`），**不读 claims**：
// 回执端点不套 JWT 中间件，读 claims 会恒 401。
// HandleMessageReceipt 是对 handleMessageReceipt 的导出包装。
//
// 开放 API 分组需要「键 → handler」映射来逐条包 scope 中间件，
// 因此装配层必须能拿到这个函数值。**不要**改成在域内直接 Mount 到
// 开放分组：那样拿不到 scope 包装，端点会对全部密钥开放。
func (h *MarketingHandler) HandleMessageReceipt(w http.ResponseWriter, r *http.Request) {
	h.handleMessageReceipt(w, r)
}

func (h *MarketingHandler) handleMessageReceipt(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	deliveryID, err := positiveUint64(chi.URLParam(r, pathParamID), pathParamID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	userID, err := receiptUserID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var req messageReceiptInput
	if derr := httpx.DecodeJSON(w, r, &req, receiptMaxBodyBytes); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	in, err := req.toInput(deliveryID, userID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if _, err := h.svc.ApplyReceipt(ctx, in); err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// receiptUserID 从开放 API 身份里取归属用户 ID。
//
// 缺失说明鉴权中间件没挂上——这是装配错误（500），不是客户端错误（401）。
func receiptUserID(r *http.Request) (uint64, error) {
	ident, ok := apauth.OpenIdentityFrom(r.Context())
	if !ok || ident.UserID == 0 {
		return 0, errs.New(errs.CodePLTInternal, "鉴权上下文缺失（回执端点必须经 HMAC 中间件）")
	}
	return ident.UserID, nil
}

// ── 身份 ────────────────────────────────────────────────────────────────

// requireAdmin 校验管理端令牌（本组端点不需要审计主体）。
func (h *MarketingHandler) requireAdmin(ctx context.Context) error {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	return authz.RequireType(c, authz.TypAdmin)
}

// ── 错误映射 ────────────────────────────────────────────────────────────

// writeError 把服务层错误映射为 RFC 9457 problem+json。
//
// 顺序与既有 Handler 一致：业务错误原样输出 → 域哨兵按语义映射 →
// 其余交给 errs.From 归一为 PLT_INTERNAL（detail 不对外泄露）。
func (h *MarketingHandler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil {
		errs.WriteProblem(w, r, e)
		return
	}
	switch {
	case errors.Is(err, ErrSceneExists):
		errs.WriteProblem(w, r, ErrSceneExists)
	case errors.Is(err, ErrAmbassadorNameExists):
		errs.WriteProblem(w, r, ErrAmbassadorNameExists)
	case errors.Is(err, ErrCouponTemplateNotFound):
		errs.WriteProblem(w, r, ErrCouponTemplateNotFound)
	case errors.Is(err, ErrAmbassadorUserNotFound):
		errs.WriteProblem(w, r, ErrAmbassadorUserNotFound)
	case errors.Is(err, ErrDeliveryNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "投递任务不存在"))
	default:
		errs.WriteProblem(w, r, errs.From(err))
	}
}

// ── 请求体 ──────────────────────────────────────────────────────────────

// messageSceneInput 是 `MessageSceneInput` 的请求体映射。
//
// 指针字段区分「未传」与「传了零值」：`variables` 未传与 `[]` 在存储上
// 都要落成「没有变量」，但 `recipient_group` 的 null 与空串含义不同
// （null = 不设接收组，空串 = 显式清空）。用指针后两者都能表达。
type messageSceneInput struct {
	Key            string   `json:"key"`
	Name           string   `json:"name"`
	Channels       []string `json:"channels"`
	RecipientGroup *string  `json:"recipient_group"`
	Variables      []string `json:"variables"`
	// Audience 是**额外**接受的字段（契约把它放在旧系统的 query 参数里）。
	//
	// 缺省 customer：契约 `MessageSceneInput` 没有 audience，但 admin 侧场景
	// 必须落在 admin 受众下，否则会与 customer 同名场景撞唯一键。
	Audience *string `json:"audience"`
}

// toCreate 归一请求体为域输入。
func (in *messageSceneInput) toCreate() (*MessageSceneCreate, error) {
	audience := AudienceCustomer
	if in.Audience != nil {
		raw := strings.TrimSpace(*in.Audience)
		if raw == "" {
			return nil, invalidField("audience", "只允许 customer / admin（不能为空串）")
		}
		audience = Audience(raw)
	}
	if len(in.Channels) == 0 {
		return nil, invalidField("channels", "至少需要一个渠道")
	}
	channels := make([]Channel, 0, len(in.Channels))
	for _, raw := range in.Channels {
		sc := SceneChannel(strings.TrimSpace(raw))
		ch, ok := channelOfScene(sc)
		if !ok {
			return nil, invalidField("channels", "只允许 inapp / email / sms")
		}
		channels = append(channels, ch)
	}
	var group *string
	if in.RecipientGroup != nil {
		trimmed := strings.TrimSpace(*in.RecipientGroup)
		if trimmed == "" {
			// 显式空串 = 不设接收组（而不是落一个空串进配置）。
			group = nil
		} else {
			group = &trimmed
		}
	}
	variables := make([]string, 0, len(in.Variables))
	for _, v := range in.Variables {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return nil, invalidField("variables", "变量名不能为空")
		}
		variables = append(variables, trimmed)
	}
	return &MessageSceneCreate{
		Audience:       audience,
		Key:            strings.TrimSpace(in.Key),
		Name:           strings.TrimSpace(in.Name),
		Channels:       channels,
		RecipientGroup: group,
		Variables:      variables,
	}, nil
}

// couponCampaignInput 是 `CouponCampaignInput` 的请求体映射。
type couponCampaignInput struct {
	Name            string   `json:"name"`
	CouponID        string   `json:"coupon_id"`
	Weekdays        []int    `json:"weekdays"`
	TriggerTime     string   `json:"trigger_time"`
	Audience        *string  `json:"audience"`
	AudienceUserIDs []string `json:"audience_user_ids"`
	Enabled         *bool    `json:"enabled"`
}

// toCreate 归一请求体为域输入。
func (in *couponCampaignInput) toCreate() (*CouponCampaignCreate, error) {
	// audience 只有 all 是真实可落库的取值（表无人群定向列，见域层注释）。
	if in.Audience != nil {
		raw := strings.TrimSpace(*in.Audience)
		if raw != "" && raw != couponCampaignAudienceAll {
			return nil, invalidField("audience",
				"当前实现只支持 all：活动表没有人群定向列，接受其它取值等于静默丢弃定向条件")
		}
	}
	if len(in.AudienceUserIDs) > 0 {
		return nil, invalidField("audience_user_ids",
			"audience=all 时不接受 audience_user_ids（没有可落库的定向列）")
	}
	couponID, err := positiveUint64(in.CouponID, "coupon_id")
	if err != nil {
		return nil, err
	}
	weekdays, err := NormalizeWeekdays(in.Weekdays)
	if err != nil {
		return nil, err
	}
	trigger, ok := NormalizeTriggerTime(in.TriggerTime)
	if !ok {
		return nil, invalidField("trigger_time", "必须是 HH:mm（也接受 HH:mm:ss）")
	}
	enabled := true // 契约缺省：启用（与旧系统 status 默认 1 一致）
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	return &CouponCampaignCreate{
		Name:        strings.TrimSpace(in.Name),
		CouponID:    couponID,
		Weekdays:    weekdays,
		TriggerTime: trigger,
		Enabled:     enabled,
	}, nil
}

// ambassadorInput 是 `adminCreatePromotionAmbassador` 的请求体映射。
type ambassadorInput struct {
	UserID   string `json:"user_id"`
	RebateBp int    `json:"rebate_bp"`
}

// toCreate 归一请求体为域输入。
func (in *ambassadorInput) toCreate() (*AmbassadorCreate, error) {
	userID, err := positiveUint64(in.UserID, "user_id")
	if err != nil {
		return nil, err
	}
	if in.RebateBp < 0 || in.RebateBp > maxRebateBp {
		return nil, invalidField("rebate_bp", "必须在 0..10000 之间（10000 = 100%）")
	}
	return &AmbassadorCreate{UserID: userID, RebateBp: uint32(in.RebateBp)}, nil
}

// messageReceiptInput 是 `clientMessageReceipt` 的请求体映射。
type messageReceiptInput struct {
	Status string `json:"status"`
	Reason string `json:"reason"`
}

// toInput 归一请求体为域输入。
func (in *messageReceiptInput) toInput(deliveryID, userID uint64) (*ReceiptInput, error) {
	status := ReceiptStatus(strings.TrimSpace(in.Status))
	if !status.Valid() {
		return nil, invalidField("status", "只允许 delivered / failed")
	}
	return &ReceiptInput{
		DeliveryID: deliveryID,
		UserID:     userID,
		Status:     status,
		Reason:     strings.TrimSpace(in.Reason),
	}, nil
}

// ── 响应 DTO ────────────────────────────────────────────────────────────

// messageSceneDTO 是场景的对外表示（契约 `MessageScene`）。
//
// `name` 恒非空（回落为 key，见域层文件头错配 2）：契约 required 含 name，
// 下发 null 会让前端在表格里渲染出空格子。`recipient_group` / `variables`
// 用 omitempty：从库读回时它们不可知（密文内），省略比下发空值诚实。
type messageSceneDTO struct {
	ID                string   `json:"id"`
	Key               string   `json:"key"`
	Name              string   `json:"name"`
	Channels          []string `json:"channels"`
	RecipientGroup    *string  `json:"recipient_group,omitempty"`
	Variables         []string `json:"variables,omitempty"`
	SecretsConfigured bool     `json:"secrets_configured"`
	UpdatedAt         string   `json:"updated_at,omitempty"`
}

// newMessageSceneDTO 映射场景。
func newMessageSceneDTO(s *MessageScene) messageSceneDTO {
	channels := make([]string, 0, len(s.Channels))
	for _, ch := range s.Channels {
		channels = append(channels, string(ch))
	}
	dto := messageSceneDTO{
		ID:                s.ID(),
		Key:               s.Key,
		Name:              s.Name,
		Channels:          channels,
		RecipientGroup:    s.RecipientGroup,
		Variables:         s.Variables,
		SecretsConfigured: s.SecretsConfigured,
	}
	if !s.UpdatedAt.IsZero() {
		dto.UpdatedAt = formatTime(s.UpdatedAt)
	}
	return dto
}

// couponCampaignDTO 是活动的对外表示（契约 `CouponCampaign`）。
type couponCampaignDTO struct {
	ID               string  `json:"id"`
	Name             string  `json:"name"`
	CouponID         string  `json:"coupon_id"`
	Weekdays         []int   `json:"weekdays"`
	TriggerTime      string  `json:"trigger_time"`
	Audience         string  `json:"audience"`
	Enabled          bool    `json:"enabled"`
	DispatchedTotal  int64   `json:"dispatched_total"`
	LastDispatchedAt *string `json:"last_dispatched_at"`
}

// newCouponCampaignDTO 映射活动。
//
// `coupon_id` 未反推出（活动尚未发过券）时输出空串而不是 "0"：
// "0" 会看起来像一个真实的主键，空串明确表示「未知」。
func newCouponCampaignDTO(c *CouponCampaign) couponCampaignDTO {
	weekdays := make([]int, 0, len(c.Weekdays))
	for _, d := range c.Weekdays {
		weekdays = append(weekdays, int(d))
	}
	couponID := ""
	if c.CouponID > 0 {
		couponID = formatID(c.CouponID)
	}
	audience := c.Audience
	if audience == "" {
		audience = couponCampaignAudienceAll
	}
	return couponCampaignDTO{
		ID:               formatID(c.ID),
		Name:             c.Name,
		CouponID:         couponID,
		Weekdays:         weekdays,
		TriggerTime:      c.TriggerTime,
		Audience:         audience,
		Enabled:          c.Enabled,
		DispatchedTotal:  c.DispatchedTotal,
		LastDispatchedAt: optFormattedTime(c.LastDispatchedAt),
	}
}

// promotionAmbassadorDTO 是档位的对外表示（契约 `PromotionAmbassador`）。
type promotionAmbassadorDTO struct {
	ID       string            `json:"id"`
	User     adminUserBriefDTO `json:"user"`
	RebateBp uint32            `json:"rebate_bp"`
	Enabled  bool              `json:"enabled"`
}

// adminUserBriefDTO 是契约 `AdminUserBrief` 的最小安全投影。
//
// 只输出 id / account / display_name / phone_masked / customer_type；
// **不输出 phone**（明文手机号不在契约里，多输出一个字段就多一条泄露路径）。
type adminUserBriefDTO struct {
	ID           string  `json:"id"`
	Account      string  `json:"account"`
	DisplayName  *string `json:"display_name"`
	PhoneMasked  *string `json:"phone_masked"`
	CustomerType *string `json:"customer_type"`
}

// newPromotionAmbassadorDTO 映射档位。
//
// 无指派会员时输出零值对象（`{"id":"","account":""}`）：契约把 `user` 列为
// required，下发 null 会让严格校验的客户端直接判定响应非法。
func newPromotionAmbassadorDTO(a *PromotionAmbassador) promotionAmbassadorDTO {
	brief := adminUserBriefDTO{ID: "", Account: ""}
	if a.User != nil {
		brief.ID = formatID(a.User.ID)
		brief.Account = a.User.Account
		brief.DisplayName = optString(a.User.DisplayName)
		brief.PhoneMasked = optString(a.User.PhoneMasked)
		brief.CustomerType = optString(a.User.CustomerType)
	}
	return promotionAmbassadorDTO{
		ID:       formatID(a.ID),
		User:     brief,
		RebateBp: a.RewardRateBp,
		Enabled:  a.Enabled,
	}
}
