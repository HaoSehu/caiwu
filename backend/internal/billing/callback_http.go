// 本文件把支付回调的服务层（callback.go 的 CallbackService）接到 HTTP 上。
//
// 契约依据：api/openapi.yaml 的 `paymentWebhook`
//
//	POST /api/v1/client/webhooks/payments/{gateway}
//	- `security: []`，即**未认证入口**：没有任何 JWT，身份由网关签名证明；
//	- 200 已受理 / 401 验签失败 / 404 网关不存在或非第三方网关；
//	- 「限流在验签之前」（C-BIL-012）——由**装配层的中间件**负责，本层不实现
//	  （限流要用 Redis 计数，属于 platform/ratelimit 的职责，见文件末尾的接线说明）。
//
// 本层的职责边界与其他域一致（《重构任务文档》）：**解析请求 → 调服务 → 写响应**。
// 这里不出现状态机、不访问仓储、不拼 SQL，也**不做验签**（验签是服务层通过
// CallbackVerifier 注入的能力）。
//
// 为什么单独一个文件而不是塞进 http.go：
//   - http.go 的 Handler 依赖 `Deps.ClaimsFrom`（客户端资源都要归属校验），
//     而回调是**公开端点**，强行复用会逼着调用方给一个匿名请求伪造 claims；
//   - 两者的依赖、路由挂载分组（public vs client）、错误映射口径都不同，
//     合在一个 Handler 里只会让「这个端点到底要不要登录」变得靠注释维系。
package billing

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/ratelimit"
)

const (
	// WebhookGatewayParam 是回调路径里的网关编码参数名（与契约 `{gateway}` 一致）。
	WebhookGatewayParam = "gateway"

	// maxCallbackBodyBytes 是回调报文的大小上限。
	//
	// 回调报文是网关生成的小体积表单/JSON（支付宝、微信都在几 KB 量级）。
	// 设上限是因为这是**未认证入口**：不限长度的读取等于把内存暴露给任何人，
	// 而验签发生在读完报文之后，来不及拦截超大请求。
	maxCallbackBodyBytes = 1 << 20 // 1 MiB
)

// callbackChannels 是「路径里的网关编码 → 域内支付通道」的白名单。
//
// 为什么是白名单而不是直接 `PaymentChannel(gateway)`：
//
//  1. 契约 `PaymentGatewayCode` 枚举里的 `stripe` / `alipay_f2f` 目前
//     **没有**对应的 Go 验签适配器。放进来会让一个永远验签失败的通道
//     暴露在未认证链路上。
//  2. 未登记的编码必须在**验签之前**就消失（C-BIL-013）。服务层也会再拦一次
//     （`IsRealGateway`），这里是更早的一道：连报文都不读。
//
// `yipay` 在列：它是生产唯一实际网关（旧库无微信支付插件，微信走它的
// wxpay 通道）。它的验签器由装配层经 `RegisterChannelVerifier` 注入；
// 未注入时仍 fail-closed 为 5xx，不会变成「接受伪造回调」。
//
// 新增网关时必须**同时**实现 CallbackVerifier 并在此登记；只登记不实现等于
// 开了一个永远 401 的公开入口，只会给日志制造噪声。
var callbackChannels = map[string]PaymentChannel{
	"alipay": ChannelAlipay,
	"wechat": ChannelWechat,
	"yipay":  ChannelYipay,
}

// CallbackSettler 是「把已验签回调落成资金事实」的能力面。
//
// 由 `*CallbackSettlementService`（购买）与装配层的分派器（按账单类型
// 分流到购买/充值）共同满足。
type CallbackSettler interface {
	Settle(ctx context.Context, in *CallbackSettlementInput) (uint64, error)
}

// CallbackDeps 是回调 Handler 的依赖。
//
// 只允许注入服务层：本层不需要仓储、不需要 claims、不需要审计器——
// 验签与留痕都已在服务层内完成，这里多注入一样就多一个绕过服务层的口子。
type CallbackDeps struct {
	Callbacks *CallbackService
	// Settlement 把已验签回调落成「支付单 succeeded + 账单 paid」。
	//
	// 允许 nil 仅为兼容未接线/测试路径：**生产必须注入**，否则回调只留审计
	// 不入账（钱到网关、账不落库）。装配层在 routes.go 注入并接履约触发。
	//
	// 类型从具体 `*CallbackSettlementService` 收窄为接口：购买账单与充值账单
	// 的后半段不同（前者开通服务、后者加余额），装配层用一个按
	// `invoice.type` 分流的组合实现同时满足两种。用具体类型会让充值
	// **无法**复用这条已验签的入账入口，只能在别处再写一条（等于两份验签路径）。
	Settlement CallbackSettler
	// Limiter 是 IP 级限流（AllowChecker：内存或分布式）。**可为 nil**：
	// nil 时以 WARN 记录并仍限流（用进程内兜底），绝不让「未装配」变成
	// 「完全不限流」——这是公开入口，网关与伪造者共用同一条路径。
	Limiter ratelimit.AllowChecker
}

// CallbackHandler 是支付回调的 HTTP 处理器。
//
// 无内部可变状态，可并发共享。
type CallbackHandler struct {
	callbacks  *CallbackService
	settlement CallbackSettler
	limiter    ratelimit.AllowChecker
}

// NewCallbackHandler 构造回调处理器；依赖为 nil 即拒绝（fail-closed）。
//
// 这里的 fail-closed 不是形式主义：缺 CallbackService 时如果退化成
// 「一律 200」，网关会认为通知已送达而停止重试，这笔钱就永远没有回调凭证。
func NewCallbackHandler(deps CallbackDeps) (*CallbackHandler, error) {
	if deps.Callbacks == nil {
		return nil, errors.New("billing: CallbackDeps.Callbacks 不能为 nil")
	}
	limiter := deps.Limiter
	if limiter == nil {
		slog.Warn("billing: 回调限流器未装配，使用进程内兜底限流（多实例下限额放大）")
		limiter = ratelimit.NewMemoryChecker(ratelimit.NewLimiter(time.Now))
	}
	return &CallbackHandler{
		callbacks:  deps.Callbacks,
		settlement: deps.Settlement,
		limiter:    limiter,
	}, nil
}

// MountWebhook 注册回调路由（路径相对 `/api/v1`）。
//
// **装配层必须把它挂在「公开端」分组**（不套 requireAuth）：
// 网关不会带 JWT，误挂进会员端分组会让所有真实回调在到达验签之前就被 401 掉——
// 而这种错误在本地「自己带 token 测」时完全看不出来。
//
// 装配层还需要在本路由前套限流中间件（C-BIL-012：限流先于验签），
// 否则伪造请求会先付出一次验签（含网关公钥运算）与一次审计写入的代价。
func (h *CallbackHandler) MountWebhook(r chi.Router) {
	r.Post("/client/webhooks/payments/{gateway}", h.handlePaymentWebhook)
}

// callbackLimit 是回调的默认限额（与实名回调同口径：容量 30、每 2 秒补 1）。
//
// 令牌桶允许前 30 次瞬时突发——网关重投积压通知时不该被逐个卡住。
var callbackLimit = ratelimit.Limit{Burst: 30, Interval: 2 * time.Second}

// allow 做 IP 级限流；超限写 429 + Retry-After 并返回 false。
func (h *CallbackHandler) allow(w http.ResponseWriter, r *http.Request) bool {
	// 只用 RemoteAddr：转发头已由 httpx.RealIP 按可信代理改写，
	// 在这里重读头会让客户端自填的 X-Real-IP 绕过限流。
	key := "billing:webhook:" + callbackPathGateway(r) + ":" + remoteHost(r.RemoteAddr)
	res, err := h.limiter.Allow(r.Context(), key, callbackLimit)
	if err != nil {
		// 存储故障 fail-closed：放行会让公开入口完全失去限流。
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "限流服务暂时不可用"))
		return false
	}
	if res.Allowed {
		return true
	}
	retry := int(res.RetryAfter.Seconds())
	if retry < 1 {
		retry = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(retry))
	errs.WriteProblem(w, r, errs.New(errs.CodePLTRateLimited, "请求过于频繁，请稍后重试"))
	return false
}

// callbackPathGateway 取路径里的网关名（限流键用；取不到用占位）。
func callbackPathGateway(r *http.Request) string {
	if g := chi.URLParam(r, WebhookGatewayParam); g != "" {
		return g
	}
	return "-"
}

// remoteHost 从 RemoteAddr 取主机（去端口；IPv6 去方括号）。
func remoteHost(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return strings.Trim(host, "[]")
	}
	return strings.Trim(strings.TrimSpace(addr), "[]")
}

// handlePaymentWebhook 处理 POST /client/webhooks/payments/{gateway}。
//
// 顺序是不可调换的：**通道白名单 → 读报文 → 验签/幂等（服务层）→ 应答**。
// 把通道校验放在读报文之前，是为了让伪造的网关名不产生任何读取与验签开销。
func (h *CallbackHandler) handlePaymentWebhook(w http.ResponseWriter, r *http.Request) {
	// **限流先于一切**（C-BIL-012）：伪造请求不该先付出读报文与验签的代价。
	// key 带网关名与客户端 IP：不带 IP 会让一个来源耗光全站配额。
	if !h.allow(w, r) {
		return
	}
	channel, ok := callbackChannelFromPath(r)
	if !ok {
		// 404 而不是 422/400：契约要求「网关不存在或非第三方网关」返回 404，
		// 且**不得**暴露「该网关存在但被禁用」与「该网关根本不存在」的差异
		// （C-BIL-013 的旧口径，服务层注释里也写明要按 404 处理）。
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound,
			"网关不存在或不是可用的第三方网关"))
		return
	}

	body, err := readCallbackBody(w, r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	outcome, err := h.callbacks.HandleCallback(r.Context(), channel, r.Header, body)
	if err != nil {
		errs.WriteProblem(w, r, callbackProblem(err))
		return
	}
	if outcome == nil {
		// 服务层契约是「成功必带凭据」。返回 nil 说明实现漂移；
		// 此时绝不能回 200——那等于告诉网关「这笔钱已受理」而实际什么都没记。
		errs.WriteProblem(w, r, errors.New("billing: 回调服务返回空凭据（实现漂移）"))
		return
	}

	// 200：网关据此停止重试。重复投递（outcome.Duplicate）同样走这里——
	// 服务层已经把「重复」翻译成 nil error，正是为了让网关收到 2xx 而不是
	// 按退避策略一直重投同一笔。
	//
	// 入账必须在 200 之前完成：验签通过但金额/支付单对不上时回 5xx，
	// 让网关保留重试；不能先 200 再异步入账（网关停止重试后失败即永久丢失）。
	// 履约的开通部分则在入账提交后触发（Settlement 的 afterPaid），
	// 失败不回滚支付，由兜底重试处理。
	// **重复投递也要尝试入账**（幂等）。
	//
	// 早先这里是 `if !outcome.Duplicate { Settle(...) }`，把「审计占位已存在」
	// 当成「业务已入账」。两者不在同一事务里：首次投递可能占位成功、
	// 随后 Settle 因行锁等待超时/DB 抖动失败。那一刻 handler 回 5xx，
	// 网关重投 —— 而重投因占位已存在被判 Duplicate，**永远不再入账**：
	// 钱到了网关，本地既不 succeeded 也不加余额，且没有任何自动恢复路径。
	//
	// `Settle` 自身是幂等的（支付单已 succeeded / 账单已 paid 都直接返回成功），
	// 因此重复调用是安全的；只有真正未入账时才会推进状态。
	//
	// 余额/重复加钱的风险由两层挡住：`MarkSucceeded`/`MarkPaid` 的 CAS
	// 与充值凭证的唯一键。
	if h.settlement != nil {
		if _, serr := h.settlement.Settle(r.Context(), &CallbackSettlementInput{
			Channel:        outcome.Channel,
			OutTradeNo:     outcome.OutTradeNo,
			GatewayTradeNo: outcome.GatewayTradeNo,
			AmountCents:    outcome.AmountCents,
		}); serr != nil {
			errs.WriteProblem(w, r, serr)
			return
		}
	}
	// 成功应答**必须**回网关认识的文本：
	//
	//   - 支付宝 / 易支付（插件网关）：`text/plain` 的 `success`；
	//   - 微信 APIv3：JSON `{"code":"SUCCESS","message":"成功"}`。
	//
	// 旧库 `buildNotifyResponse()` 就是这么做的（插件网关统一 `success`）。
	// 早先这里给空体，等于告诉网关「没处理成功」——它们会**无限重投**
	// 同一笔通知，而本地已经入账，于是每次重投都走幂等分支空转。
	writeCallbackAck(r.Context(), w, channel)
}

// writeCallbackAck 按通道写成功应答。
//
// 放在 HTTP 层而不是适配器：这段文本是**协议级约定**（网关据此停投），
// 不涉及密钥与业务判断。适配器已经通过 `CallbackVerifier` 表达了「这是哪家网关」，
// 这里只做映射。
func writeCallbackAck(ctx context.Context, w http.ResponseWriter, channel PaymentChannel) {
	var body string
	var contentType string
	switch channel {
	case ChannelWechat:
		contentType = "application/json; charset=utf-8"
		body = `{"code":"SUCCESS","message":"成功"}`
	default:
		// 支付宝与易支付都认字面量 `success`（旧库插件网关同一实现）。
		contentType = "text/plain; charset=utf-8"
		body = "success"
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	// 写失败的后果有限：状态码与 Content-Type 已发出，网关按 2xx 停投。
	// 但仍记日志——若响应体写不出去（连接已断），是「网关没收到 ACK」的信号。
	if _, err := w.Write([]byte(body)); err != nil {
		slog.WarnContext(ctx, "写回调 ACK 失败",
			slog.String("channel", string(channel)), slog.String("error", err.Error()))
	}
}

// callbackChannelFromPath 解析并归一化路径里的网关编码。
//
// 只做大小写与首尾空白归一：**不做别名映射**（ali_pay → alipay 之类）。
// 别名是旧库的历史包袱，归一化属于网关适配器（验签器）的职责；
// 放在这里会让「支持哪些网关」出现两份真相。
func callbackChannelFromPath(r *http.Request) (PaymentChannel, bool) {
	raw := strings.ToLower(strings.TrimSpace(chi.URLParam(r, WebhookGatewayParam)))
	ch, ok := callbackChannels[raw]
	if !ok {
		return "", false
	}
	return ch, true
}

// readCallbackBody 读取原始报文。
//
// **必须保留原始字节**：验签依赖网关签名时的确切字节，任何重编码
// （JSON 反序列化后再序列化、表单重新排序）都会让合法签名变成非法。
// 因此这里只读字节，不做任何解析。
func readCallbackBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	limited := http.MaxBytesReader(w, r.Body, maxCallbackBodyBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		// 读取失败（超限/连接中断）归入 422 而不是 500：这是**请求本身**的问题，
		// 回 4xx 让网关按自身的 4xx 策略处理，避免把它当成我方故障无限重投。
		// 报文为空不在这里拦：缺流水号由服务层按 PLT_VALIDATION_FAILED 处理，
		// 两处的判据（「读不到」vs「读到了但缺字段」）不能混。
		return nil, errs.New(errs.CodePLTValidationFailed,
			"回调报文读取失败：超过大小上限或连接中断").WithCause(err)
	}
	return body, nil
}

// callbackProblem 把服务层错误映射为契约声明的状态码。
//
// 映射表（api/openapi.yaml `paymentWebhook`）：
//
//	ErrCallbackUnavailable             → 5xx（验签器未配置，网关应重试）
//	ErrCallbackUnauthorized            → 401（验签失败；真实原因只进日志）
//	BIL_PAYMENT_GATEWAY_DISABLED       → 404（非第三方网关；不暴露存在性）
//	其余（含审计写入失败）              → 交由 errs.From 归一（多为 500）
//
// 「其余」必须保持 fail-closed 地向上冒泡：验签通过但审计/占位写不进去时，
// 回 2xx 会让网关停止重试，这笔回调就彻底无痕了。
func callbackProblem(err error) error {
	if errors.Is(err, ErrCallbackUnavailable) {
		// 5xx：验签器未配置是**我方部署问题**，网关应按退避策略重试。
		// 回 401 会让网关误判为「报文被篡改」，把排查方向引到签名算法上。
		return errs.New(errs.CodePLTInternal, "支付回调验签能力未配置").WithCause(err)
	}
	if errors.Is(err, ErrCallbackUnauthorized) {
		// 用 IDN_SIGNATURE_INVALID（401）而不是自造状态码：错误码表是集中的，
		// 本批不改 platform/errs。detail 是固定文案，绝不回显验签器的原始错误
		// （可能含网关返回的报文片段）；原始原因通过 WithCause 留在日志里。
		return errs.New(errs.CodeIDNSignatureInvalid, "回调验签失败").WithCause(err)
	}
	if e := errs.As(err); e != nil && e.Code == errs.CodeBILPaymentGatewayDisabled {
		return errs.New(errs.CodePLTNotFound, "网关不存在或不是可用的第三方网关").WithCause(err)
	}
	return err
}
