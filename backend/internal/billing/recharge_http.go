package billing

// 充值域（`recharges`）的 HTTP 适配层。
//
// # 覆盖的 operationId
//
//	GET  /admin/recharges                adminListRecharges
//	POST /client/recharges               clientCreateRecharge
//	GET  /client/recharges/channels      clientListRechargeChannels
//	GET  /client/recharges/{payment_no}  clientGetRecharge
//
// 三条只读端点**零资金风险**；POST 是资金类写操作，它的能力缺口与装配红线
// 见 `recharge.go` 文件头（预下单能力未注入时本 handler 返回 501，且装配层
// 在真实网关接通前**不得**注入 `Placer`）。
//
// # 为什么独立 Handler + 独立 Mount
//
// 与 `admin_extra.go` / `mixpay_http.go` / `client_extra_http.go` 同一裁决：
// 并行批次不允许改 `cmd/api/routes.go`，装配层只需构造本 Handler 并调用
// `MountClientRecharges` / `MountAdminRecharges`，与既有 `Mount*` 并存
// （路径不重叠，chi 不会冲突）。
//
// # 复用 `Handler` 的 claims 解析
//
// `subjectID` 的「解析失败一律 403、绝不回退到 0」口径必须全域一致：
// 0 在服务层会被当成系统发起，等于把匿名请求提权。此处复用同一个 `*Handler`。
//
// # 越权口径
//
// client 详情的契约只声明 200/404（没有 403），因此「不存在」与
// 「属于别人」**同形 404**——与 `cancel.go` / `payment_query.go` 一致，
// 与 `http.go` GET 详情的 403 口径的差异已在服务层注释里登记。

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// RechargeDeps 是充值域 Handler 的依赖。
//
// Base 必填（提供 claims 解析）；其余用例都可为 nil：
// 为 nil 的路由不注册，由 `verifyRouteTable` 在启动期报「声明了但未注册」，
// 而不是等到运行时才 500。
type RechargeDeps struct {
	// Base 提供 claims → 操作人解析（必填）
	Base *Handler
	// Admin 是管理端充值列表用例
	Admin *AdminRechargeQueryService
	// Client 是客户端充值查询用例
	Client *ClientRechargeService
	// Channels 是客户端可用渠道用例
	Channels *RechargeChannelService
	// Create 是客户端发起充值用例。
	//
	// 为 nil 时 POST 路由**不注册**（由装配层 `registerLeftovers` 兜成 503）。
	Create *RechargeCreateService
	// Placer 是网关「创建待支付单」能力（`MixGateway`）。
	//
	// **可为 nil**：此时 POST 仍注册，但返回 501 并说明需要配什么
	// （从路由表消失会让客户端以为路径写错了）。非 nil 时必须与
	// `Create` 内持有的那个是**同一个值**，否则两处对「是否接入」会给出不同答案
	// （构造期 `NewRechargeHandler` 会校验并拒绝这种装配）。
	//
	// 装配红线：真实网关（`adapter.Precreator`）未接通前**不得**赋值，
	// 否则用户会真的付款而本仓没有任何到账链路（到账尚未接线）。
	Placer MixGateway
	// Tokens 可选：签发充值轮询凭证（`poll_token`）。
	//
	// 为 nil 时创建响应不带 `poll_token`，前端会提示「缺少支付轮询凭证」——
	// 因此**接入支付网关时必须同时提供**，否则用户无法查询到账状态。
	Tokens *PollTokenIssuer
}

// RechargeHandler 是充值域的 HTTP 适配层。
//
// 无内部可变状态，可并发共享。
type RechargeHandler struct {
	base     *Handler
	admin    *AdminRechargeQueryService
	client   *ClientRechargeService
	channels *RechargeChannelService
	create   *RechargeCreateService
	// placer 与 `create.placer` 是同一个值；保存一份是为了在
	// `Create` 为 nil 时仍能给出 501（而不是无声 503）。
	placer MixGateway
	// tokens 签发/校验充值轮询凭证（可为 nil：此时不下发 poll_token，
	// 前端依赖登录态 + 归属校验轮询，仍可正确工作）。
	tokens *PollTokenIssuer
}

// NewRechargeHandler 构造；Base 为 nil 即拒绝（否则无法识别操作人）。
//
// 另做一条装配期校验：`Create` 与 `Placer` 对「网关是否接入」必须给出同一答案。
// 一个说「接入」（非 nil）、另一个说「没接」（nil）会在运行时表现为
// 「路由注册了但服务层恒 501」或反之，这类不一致在故障排查时最难定位。
func NewRechargeHandler(deps RechargeDeps) (*RechargeHandler, error) {
	if deps.Base == nil {
		return nil, errors.New("billing: RechargeDeps.Base 不能为 nil（复用 claims→操作人解析）")
	}
	if deps.Create != nil {
		svcPlacer := deps.Create.placer
		if (svcPlacer == nil) != (deps.Placer == nil) {
			return nil, errors.New(
				"billing: RechargeDeps.Create 与 RechargeDeps.Placer 对「网关是否接入」不一致" +
					"（两者必须是同一个值）")
		}
	}
	return &RechargeHandler{
		tokens:   deps.Tokens,
		base:     deps.Base,
		admin:    deps.Admin,
		client:   deps.Client,
		channels: deps.Channels,
		create:   deps.Create,
		placer:   deps.Placer,
	}, nil
}

// MountClientRecharges 注册客户端充值路由（路径相对 /api/v1）。
//
// 装配层负责套 `requireAuth(manager, authz.TypClient)` 与 claims 注入。
//
// POST **无条件注册**：spec 已把它标为 `x-implemented: true`，且装配层当前
// 传 `Placer: nil`（真实网关未接）。handler 按 501 回答并说明需要配什么——
// 若在这里按依赖缺失跳过注册，`verifyRouteTable` 会因「表中有、handler 没注册」
// 在启动期 panic；而从路由表消失又会让客户端把「能力未接入」误判成「路径写错了」。
func (h *RechargeHandler) MountClientRecharges(r chi.Router) {
	r.Post("/client/recharges", h.createRecharge)
	if h.channels != nil {
		r.Get("/client/recharges/channels", h.listRechargeChannels)
	}
	if h.client != nil {
		r.Get("/client/recharges/{payment_no}", h.getRecharge)
	}
}

// MountAdminRecharges 注册管理端充值路由（路径相对 /api/v1）。
//
// 装配层负责套 `requireAuth(manager, authz.TypAdmin)`。
func (h *RechargeHandler) MountAdminRecharges(r chi.Router) {
	if h.admin != nil {
		r.Get("/admin/recharges", h.listAdminRecharges)
	}
}

// ─────────────────────────────────────────────────────────────
// 客户端
// ─────────────────────────────────────────────────────────────

// createRechargeRequest 是 `clientCreateRecharge` 的请求体。
//
// 手写 DTO 而不是用 `internal/gen`：本包 HTTP 层一律手写（见 `http.go`），
// 且生成类型的 `Money` 只是 `int64` 别名，没有额外收益。
type createRechargeRequest struct {
	// AmountCents 是充值金额（整数分）。0 与负数都交给服务层给出
	// 「超出允许范围」的字段级错误，handler 不重复判断上下界。
	AmountCents int64 `json:"amount_cents"`
	// Channel 是 `PaymentGatewayCode` 取值
	Channel string `json:"channel"`
	// ReturnURL 是支付完成后跳回地址（可选）。
	//
	// 当前接受但不透传：`MixGateway.CreatePendingPayment` 不携带跳回地址。
	// 拒绝它会让契约里合法的字段变成 422，而丢掉它只少一次跳转。
	ReturnURL string `json:"return_url"`
	// PaymentType 是支付方式（`alipay` / `wxpay`）。
	//
	// 前端 `useRecharge` 会把它一起提交；易支付用它区分同插件的两个渠道。
	// 与 `OptionKey` 二选一：两者都传时以 `PaymentType` 为准。
	PaymentType string `json:"payment_type"`
	// OptionKey 是渠道稳定键（`yipay:wxpay`），来自渠道列表的 `option_key`。
	//
	// 提供它是为了让前端「用列表里拿到的值原样回传」，不必自己拆字符串。
	OptionKey string `json:"option_key"`
}

// createRecharge 处理 POST /client/recharges。
//
// 顺序：claims → 幂等键 → 请求体 → 能力检查 → 渠道校验 → 服务调用。
// 幂等键在请求体之前校验：缺键的请求根本不该进入金额解析与服务调用。
func (h *RechargeHandler) createRecharge(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, err := h.base.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	key, err := idempotencyKey(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	var body createRechargeRequest
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}

	// 能力检查**先于**渠道校验：网关没接时，「渠道没开」是个会误导人的结论
	// （用户会去改参数，但改哪个都一样失败）。
	//
	// 两个 nil 都归到 501，但对调用方的含义不同，detail 因此分开写：
	//   - `placer == nil` → 网关未接入（装配层当前的默认状态）；
	//   - `create == nil` → 连充值服务都没构造（装配漏了）。
	// 用 501 而不是 503：缺的是**能力**，重试不会成功。
	if h.placer == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotImplemented,
			"充值网关未接入：本部署缺少 MixGateway（真实网关预下单）实现；"+
				"接通前请勿开放本端点（否则用户会付款而没有到账链路）").
			WithCause(ErrRechargeGatewayUnavailable))
		return
	}
	if h.create == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotImplemented,
			"充值服务未装配：缺少 RechargeCreateService（无法建账单与幂等）"))
		return
	}

	// 渠道必须在**当前已启用且本域支持**的清单内，否则 422。
	//
	// 依赖 `channels` 为 nil 时拒绝而不是放行：没有渠道清单就无法证明
	// 「这个渠道是开着的」，放行等于把配置校验交给客户端。
	if h.channels == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotImplemented,
			"充值渠道清单未接入（缺少 RechargeChannelService），无法校验渠道是否启用"))
		return
	}
	enabled, cerr := h.channels.EnabledChannels(ctx)
	if cerr != nil {
		errs.WriteProblem(w, r, cerr)
		return
	}
	channel := strings.ToLower(strings.TrimSpace(body.Channel))
	paymentType := strings.ToLower(strings.TrimSpace(body.PaymentType))
	if paymentType == "" {
		// 兼容「前端直接回传 option_key」的形式（`yipay:wxpay`）。
		if opt := strings.ToLower(strings.TrimSpace(body.OptionKey)); strings.Contains(opt, ":") {
			parts := strings.SplitN(opt, ":", 2)
			if strings.ToLower(parts[0]) == NormalizeGatewayKey(channel) {
				paymentType = parts[1]
			}
		}
	}
	if !rechargeChannelEnabled(enabled, channel, paymentType) {
		errs.WriteProblem(w, r, errs.Newf(errs.CodeBILPaymentGatewayDisabled,
			"渠道 %q 当前未启用（可用渠道：%s）",
			describeRequestedChannel(channel, paymentType), enabledChannelCodes(enabled)).
			WithCause(ErrRechargeChannelDisabled).
			WithFields(errs.FieldError{Field: "channel", Message: "该渠道未启用或不受支持"}))
		return
	}

	res, err := h.create.Create(ctx, &RechargeCreateRequest{
		UserID:         userID,
		AmountCents:    body.AmountCents,
		Channel:        channel,
		ReturnURL:      strings.TrimSpace(body.ReturnURL),
		IdempotencyKey: key,
		PaymentType:    paymentType,
	})
	if err != nil {
		errs.WriteProblem(w, r, rechargeCreateIf(err))
		return
	}
	if res == nil || res.PaymentID == 0 || res.PaymentNo == "" {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal,
			"充值未返回支付单号（实现违约，结果不可对账）"))
		return
	}

	dto := newRechargeCreatedDTO(res)
	// 轮询凭证：前端拿到 201 后立即写 sessionStorage（微信内支付会整页跳走），
	// 回来时用同一张票据查询到账。签不出来不算失败——前端有「缺凭证」的提示分支，
	// 但会在日志里留下原因。
	if h.tokens != nil {
		tok, exp, terr := h.tokens.Issue(res.PaymentNo, res.UserID)
		if terr == nil {
			expStr := formatTime(exp)
			dto.PollToken, dto.PollExpires = tok, &expStr
		} else {
			slog.WarnContext(r.Context(), "签发充值轮询凭证失败",
				slog.String("payment_no", res.PaymentNo), slog.String("error", terr.Error()))
		}
	}
	httpx.Created(w, rechargeLocation(res.PaymentNo), dto)
}

// rechargeLocation 返回充值单的可回查地址（201 的 Location 头）。
//
// 指向 `GET /client/recharges/{payment_no}`——客户端拿到 201 后应当能直接
// 用同一个 Location 轮询状态，而不是自己拼路径。
func rechargeLocation(paymentNo string) string {
	return "/api/v1/client/recharges/" + url.PathEscape(paymentNo)
}

// rechargeChannelEnabled 报告 channel 是否在已启用渠道清单内。
// rechargeChannelEnabled 判断「网关 + 支付方式」这一组合是否在已启用清单内。
//
// 必须按组合匹配而不是只看 `code`：易支付的 `alipay` 与 `wxpay` 是
// 同一插件下的两个渠道，只验网关会让「插件只开了 alipay、用户提交 wxpay」
// 通过校验，然后在网关侧失败——那是把配置错误推迟到用户付款后才发现。
//
// `paymentType` 为空时只验网关：单渠道网关（直连支付宝/微信）没有这一维。
func rechargeChannelEnabled(enabled []RechargeChannel, channel, paymentType string) bool {
	if channel == "" {
		return false
	}
	normalized := NormalizeGatewayKey(channel)
	for _, ch := range enabled {
		if ch.Code != normalized {
			continue
		}
		if paymentType == "" || ch.PaymentType == "" || ch.PaymentType == paymentType {
			return true
		}
	}
	return false
}

// enabledChannelCodes 把渠道清单拼成可读字符串（用于错误提示）。
//
// 用 `option_key`（`yipay:alipay` / `yipay:wxpay`）而不是裸网关名：
// 让用户一眼看出该传哪个值，而不是被告知「yipay 不可用」却不知道缺哪一维。
func enabledChannelCodes(enabled []RechargeChannel) string {
	if len(enabled) == 0 {
		return "无"
	}
	codes := make([]string, 0, len(enabled))
	for _, ch := range enabled {
		codes = append(codes, ch.OptionKey())
	}
	return strings.Join(codes, "/")
}

// describeRequestedChannel 把请求里的「网关[+支付方式]」拼成可读文本。
func describeRequestedChannel(channel, paymentType string) string {
	if paymentType == "" {
		return channel
	}
	return channel + ":" + paymentType
}

// rechargeCreateIf 把服务层哨兵映射成准确的 HTTP 语义。
//
//   - 网关能力未接入 → 501（缺的是能力，不是临时故障，也不是参数错误）
//   - 渠道未启用/不支持 → 409 `BIL_PAYMENT_GATEWAY_DISABLED`（配置问题，改参数没用）
//   - 其余原样上抛（金额越界 422、幂等键非法 422、存储故障 500…）
func rechargeCreateIf(err error) error {
	switch {
	case errors.Is(err, ErrRechargeGatewayUnavailable):
		return errs.New(errs.CodePLTNotImplemented,
			"充值网关未接入：本部署缺少可用的预下单能力").WithCause(err)
	case errors.Is(err, ErrRechargeChannelDisabled):
		return errs.New(errs.CodeBILPaymentGatewayDisabled,
			"该充值渠道当前不可用（未启用或本部署不支持）").WithCause(err)
	default:
		return err
	}
}

// listRechargeChannels 处理 GET /client/recharges/channels。
//
// 响应是 `{data: RechargeChannel[]}`（spec 未声明分页，也没有 meta/links）。
//
// 渠道清单与用户无关，但仍**要求已认证**：本路由属于 `/client` 分组，
// 若装配层因失误把它挂进公开端，缺 claims 的请求必须 401 而不是匿名
// 拿到渠道清单（fail-closed，与 `coupon_http.go` 的客户端列表同口径）。
func (h *RechargeHandler) listRechargeChannels(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, err := h.base.subjectID(ctx); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	channels, err := h.channels.List(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items := make([]rechargeChannelDTO, len(channels))
	for i := range channels {
		ch := channels[i]
		pluginName := ch.PluginName
		if pluginName == "" {
			pluginName = ch.Name
		}
		channelName := ch.ChannelName
		if channelName == "" {
			channelName = ch.Name
		}
		items[i] = rechargeChannelDTO{
			Code:    ch.Code,
			Name:    ch.Name,
			Enabled: ch.Enabled,
			// `key` 与 `code` 同值：前端既有代码按 `key` 读，契约按 `code` 声明。
			Key:         ch.Code,
			OptionKey:   ch.OptionKey(),
			PluginName:  pluginName,
			ChannelName: channelName,
			Label:       channelName,
			PaymentType: ch.PaymentType,
		}
	}
	httpx.WriteJSON(w, http.StatusOK, items)
}

// getRecharge 处理 GET /client/recharges/{payment_no}。
func (h *RechargeHandler) getRecharge(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, err := h.base.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	paymentNo := strings.TrimSpace(chi.URLParam(r, "payment_no"))

	// 轮询凭证校验（可选）。
	//
	// 本端点已要求登录态 + 归属校验（`h.client.Get` 按 userID 过滤），
	// 票据是**额外**一层：一旦将来有人把查询改成匿名入口，票据能立刻
	// 承担鉴权职责。现在传了票据就校验，不传仍按登录态放行——
	// 强制作废会让「前端还没发版、后端先上线」时用户查不到状态。
	if token := strings.TrimSpace(r.URL.Query().Get("poll_token")); token != "" && h.tokens != nil {
		if verr := h.tokens.Verify(token, paymentNo, userID); verr != nil {
			errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed,
				"支付轮询凭证无效或已过期，请重新发起充值").
				WithCause(verr).
				WithFields(errs.FieldError{Field: "poll_token", Message: "无效或已过期"}))
			return
		}
	}

	rec, err := h.client.Get(ctx, userID, paymentNo)
	if err != nil {
		errs.WriteProblem(w, r, rechargeNotFoundIf(err))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newRechargeDTO(rec))
}

// rechargeNotFoundIf 把「充值单不存在/不属于你」映射成 404 problem+json。
//
// 与 `notFoundIf` 同构，单独一个函数是为了让 404 的 detail 口径
// （全站统一「资源不存在」）在本域只出现一次。
func rechargeNotFoundIf(err error) error {
	if errors.Is(err, ErrRechargeNotFound) {
		return errs.New(errs.CodePLTNotFound, "充值单不存在")
	}
	return err
}

// ─────────────────────────────────────────────────────────────
// 管理端
// ─────────────────────────────────────────────────────────────

// listAdminRecharges 处理 GET /admin/recharges。
//
// 列表本身不按操作人过滤，但仍**要求 claims 可解析**：本路由属于 `/admin`
// 分组，若装配层因失误把它挂进公开端，缺 claims 的请求必须 401 而不是
// 匿名读到全站充值流水（含会员摘要）。这是纵深防御，不是权限判断——
// 真正的端别校验由装配层的 `requireAuth(manager, authz.TypAdmin)` 完成。
func (h *RechargeHandler) listAdminRecharges(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, err := h.base.subjectID(ctx); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	preq, err := httpx.ParsePage(r, adminExtraDefaultPageSize, adminExtraSortFields)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	preq = clampPage(preq)
	page, size, err := pageParams(preq)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	filter, err := parseAdminRechargeFilter(r, preq)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	result, err := h.admin.List(ctx, filter, page, size)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items := make([]adminRechargeDTO, len(result.Data))
	for i := range result.Data {
		items[i] = newAdminRechargeDTO(&result.Data[i])
	}
	httpx.WriteJSON(w, http.StatusOK,
		httpx.NewPage(preq, pageTotal(result.Meta.Total), items, r))
}

// parseAdminRechargeFilter 解析管理端充值列表的查询参数。
//
// 只认 spec 声明过的 `status` 与 `channel`：未声明的参数一律忽略
// （spell 错的参数若被静默接受，会让「我筛了渠道」变成「看到全渠道」）。
func parseAdminRechargeFilter(r *http.Request, preq httpx.PageRequest) (*AdminRechargeFilter, error) {
	q := r.URL.Query()
	sortBy, sortDesc, ok := sortFromPage(preq)
	if !ok {
		return nil, errs.New(errs.CodePLTValidationFailed, "仅支持单个排序字段").
			WithFields(errs.FieldError{Field: "sort", Message: "仅支持单个排序字段"})
	}
	f := &AdminRechargeFilter{SortBy: sortBy, SortDesc: sortDesc}

	if raw := strings.TrimSpace(q.Get("status")); raw != "" {
		st := RechargeStatus(raw)
		if !st.Valid() {
			return nil, invalidEnum("status", raw)
		}
		f.Status = &st
	}
	if raw := strings.TrimSpace(q.Get("channel")); raw != "" {
		// 用与创建路径同一份枚举校验：拼错的渠道名不是「筛出空列表」，
		// 而是请求不合约（422），客户端改参数才有意义。
		c := strings.ToLower(raw)
		if !isSpecGatewayCode(c) {
			return nil, invalidEnum("channel", raw)
		}
		f.Channel = &c
	}
	return f, nil
}

// ─────────────────────────────────────────────────────────────
// 响应 DTO
// ─────────────────────────────────────────────────────────────

// rechargeDTO 是契约 `Recharge` 的形状。
//
// `gateway_payload` 第一版**不下发**：它是「配置好的支付链接/二维码 URL」的
// 载体，而当前没有任何网关接入能产出它（见 `recharge.go` 文件头）。
// 契约里它非必填（且 `nullable: true`），省略比编一个空对象干净。
type rechargeDTO struct {
	PaymentNo   string `json:"payment_no"`
	AmountCents int64  `json:"amount_cents"`
	// Channel 是契约 `PaymentGatewayCode`；历史行可能为空串（渠道未迁移）
	Channel   string  `json:"channel"`
	Status    string  `json:"status"`
	InvoiceID *string `json:"invoice_id"`
	PaymentID *string `json:"payment_id"`
	CreatedAt string  `json:"created_at"`
	PaidAt    *string `json:"paid_at"`
}

// newRechargeDTO 组装客户端充值视图。
func newRechargeDTO(rec *RechargeRecord) rechargeDTO {
	paymentID := formatID(rec.PaymentID)
	return rechargeDTO{
		PaymentNo:   rec.PaymentNo,
		AmountCents: rec.AmountCents,
		Channel:     rec.ChannelCode(),
		Status:      string(rec.Status()),
		InvoiceID:   formatOptID(rec.InvoiceID),
		PaymentID:   &paymentID,
		CreatedAt:   formatTime(rec.CreatedAt),
		PaidAt:      formatOptTime(rec.PaidAt),
	}
}

// rechargeCreatedDTO 是 201 的响应体（契约 `Recharge` + 支付链接）。
//
// 与只读路径的 `rechargeDTO` 分开的理由：只有创建路径**当场**知道支付链接，
// 而 `RechargeRecord`（读模型）刻意不携带它——把 `pay_url` 塞进读模型会让
// 「查询充值单」也声称能给出链接，而那时链接早已过期。
//
// `gateway_payload` 在创建响应里**必须下发**：客户端要靠 `pay_url` 跳转收银台
// 或生成二维码。支付宝/微信的扫码通道可能返回空 `pay_url`（二维码内容由前端
// 按 `payment_no` 生成），因此 `pay_url` 在 payload 内是可选键。
type rechargeCreatedDTO struct {
	PaymentNo      string         `json:"payment_no"`
	AmountCents    int64          `json:"amount_cents"`
	Channel        string         `json:"channel"`
	Status         string         `json:"status"`
	InvoiceID      *string        `json:"invoice_id"`
	PaymentID      *string        `json:"payment_id"`
	GatewayPayload map[string]any `json:"gateway_payload"`
	CreatedAt      string         `json:"created_at"`
	PaidAt         *string        `json:"paid_at"`
	// 以下三个字段是前端 `useRecharge` 直接读取的收银台交付三件套
	// （2026-11-29 补齐）。此前它们只存在于 `gateway_payload` 里，
	// 而前端读的是顶层字段——表现为「二维码生成成功但页面仍是空态」。
	QRCode      string  `json:"qr_code"`
	PollToken   string  `json:"poll_token"`
	PollExpires *string `json:"poll_expires_at"`
	Gateway     string  `json:"gateway"`
	PaymentType string  `json:"payment_type,omitempty"`
}

// newRechargeCreatedDTO 组装发起充值的响应。
func newRechargeCreatedDTO(res *RechargeCreateResult) rechargeCreatedDTO {
	paymentID := formatID(res.PaymentID)
	invoiceID := formatID(res.InvoiceID)
	payload := map[string]any{
		"gateway":     res.Channel,
		"gateway_key": res.Channel,
		// status 恒为 pending：刚创建的待支付单还没收到任何回调。
		"status": string(RechargePending),
	}
	if res.PayURL != "" {
		payload["pay_url"] = res.PayURL
	}
	// `qr_code` 与 `gateway_payload.pay_url` 同源：易支付返回的收银台/二维码地址。
	// 前端读的是顶层 `qr_code`（`normalizePaymentUrl` 优先用它），
	// 只放 payload 里会让页面停在「还没生成二维码」的空态。
	qrCode := res.PayURL
	return rechargeCreatedDTO{
		PaymentNo:      res.PaymentNo,
		AmountCents:    res.AmountCents,
		Channel:        res.Channel,
		Status:         string(RechargePending),
		InvoiceID:      &invoiceID,
		PaymentID:      &paymentID,
		GatewayPayload: payload,
		CreatedAt:      formatTime(res.CreatedAt),
		PaidAt:         nil,
		QRCode:         qrCode,
		Gateway:        res.Channel,
		PaymentType:    res.PaymentType,
	}
}

// adminRechargeDTO 是契约 `AdminRecharge`（Recharge + user + channel_name）。
type adminRechargeDTO struct {
	rechargeDTO
	User        *adminUserBriefDTO `json:"user"`
	ChannelName string             `json:"channel_name,omitempty"`
}

// newAdminRechargeDTO 组装管理端充值视图。
func newAdminRechargeDTO(v *AdminRechargeView) adminRechargeDTO {
	out := adminRechargeDTO{
		rechargeDTO: newRechargeDTO(&v.Record),
		ChannelName: v.Name,
	}
	if v.User != nil {
		out.User = newUserBriefDTO(v.User)
	}
	return out
}

// rechargeChannelDTO 是契约 `RechargeChannel` 的形状。
//
// `min_cents` / `max_cents` / `fee_bp` 不下发（无来源，见 `RechargeChannel` 注释）。
type rechargeChannelDTO struct {
	Code    string `json:"code"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	// 五维模型（2026-11-29 补齐，见契约 RechargeChannel 的 description）：
	// 一个插件可开多个支付方式，用户端只读 `channel_name`。
	Key         string `json:"key"`
	OptionKey   string `json:"option_key"`
	PluginName  string `json:"plugin_name"`
	ChannelName string `json:"channel_name"`
	Label       string `json:"label"`
	PaymentType string `json:"payment_type,omitempty"`
}
