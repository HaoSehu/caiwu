// http.go —— 实名回调的 HTTP 适配层。
//
// 职责边界：**限流 → 读报文 → 验签 → 应答**。这里不解析业务字段、不写状态、
// 不碰存储（见 doc.go：这个入口永远不写认证状态）。
//
// # 顺序不可调换
//
//  1. **限流在最前**（契约明写「限流在验签之前」）：伪造请求不该付出一次验签
//     （含公钥运算）的代价。
//  2. **读报文**：有大小上限（`MaxCallbackBodyBytes`）。
//  3. **验签**：失败统一 401；验签器未装配 → 501（不是 401，也不是 200）。
//  4. **200 已受理**：空体。契约对 200 没有声明 content。
//
// # 为什么 200 不写响应体
//
// 真实服务商对成功应答的文本各有要求（有的要字面量 `success`）。逐家的 ACK
// 文本属于验签器/适配器的职责；在它落地前给空体是唯一不撒谎、也不把某一家
// 的约定固化成通用行为的写法。这与 `billing.CallbackHandler` 同款裁决。
package webhooks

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

// verificationCallbackPath 是回调路径（相对 `/api/v1`）。
const verificationCallbackPath = "/client/webhooks/verification"

// DefaultVerificationCallbackLimit 是实名回调的默认限额。
//
// 对齐旧库 `RateLimiter::for('client-verification-callback',
// Limit::perMinute(30)->by(ip))`：桶容量 30、每 2 秒补 1（长期平均 30 次/分钟）。
// 令牌桶允许前 30 次瞬时突发——服务商重投积压回调时不该被逐个卡住。
//
// 注意：`ratelimit.Limiter` 是**进程内**的。多实例部署下实际限额放大 N 倍
// ——见 doc.go 的解除条件第 3 条。
var DefaultVerificationCallbackLimit = ratelimit.Limit{Burst: 30, Interval: 2 * time.Second}

// HandlerDeps 是回调 handler 的依赖。
type HandlerDeps struct {
	// Verifier 是验签能力。**可为 nil**：nil 时端点仍挂载并以 501 拒绝
	// （零副作用），而不是从路由表消失——后者会让服务商看到 404，
	// 无法区分「路径写错」与「能力没做」。
	Verifier SignatureVerifier
	// Limiter 是限流器（AllowChecker：内存或分布式）。**可为 nil**：nil 时以 WARN
	// 记录并**仍限流**（用 handler 自带的兜底进程内限流器，见 NewHandler）。
	//
	// 为什么 nil 也要限流：这是公开入口，无鉴权即可发请求。宁可多一层进程内
	// 限额，也不能让「限流未装配」变成「完全不限流」。
	Limiter ratelimit.AllowChecker
	// Limit 是限额参数。零值用 DefaultVerificationCallbackLimit。
	//
	// 可注入是为了让「限流先于验签」这条顺序能被**确定性地**测试：
	// 用默认值（Burst=30）需要打 31 次请求才能触发 429，而那让用例既慢又
	// 依赖时钟。生产不应改小它——限额是防滥用的下限，不是可调优的上限。
	Limit ratelimit.Limit
}

// Handler 是实名回调的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewHandler 构造。
type Handler struct {
	verifier SignatureVerifier
	limiter  ratelimit.AllowChecker
	limit    ratelimit.Limit
}

// NewHandler 构造处理器。
//
// 与其它域的 fail-closed 构造不同，**Verifier 允许为 nil**：未接验签的部署
// 不应整个 API 起不来（本端点不是任何核心链路的前置），但端点必须以 501
// 显式拒绝而不是「挂个总通过的桩」。
func NewHandler(deps HandlerDeps) (*Handler, error) {
	limiter := deps.Limiter
	if limiter == nil {
		// 兜底限流器：进程内、独立桶。未注入时也**不允许**无限流运行。
		slog.Warn("webhooks: 限流器未装配，实名回调使用进程内兜底限流（多实例下限额放大）")
		limiter = ratelimit.NewMemoryChecker(ratelimit.NewLimiter(time.Now))
	}
	limit := deps.Limit
	if limit.Burst <= 0 || limit.Interval <= 0 {
		limit = DefaultVerificationCallbackLimit
	}
	return &Handler{verifier: deps.Verifier, limiter: limiter, limit: limit}, nil
}

// MountPublic 注册回调路由（装配层必须挂在**不套鉴权中间件**的分组上）。
//
// ⚠️ 协调者收口时三处一起改，缺任一处 `verifyRouteTable` 会在启动期 panic：
//
//  1. `cmd/api/routes.go` 的 `apiRoutes` 增加
//     `{http.MethodPost, "/client/webhooks/verification", authPublic, "webhooks", true, ""}`；
//  2. `mountAPIRoutes` 的公开端分组调用 `handlers.webhooks.MountPublic(r)`；
//  3. `probeCovered` 里同样调用一次。
//
// 另外 `api/openapi.yaml` 的 `clientVerificationWebhook` 需改成
// `x-implemented: true`（本批禁改 spec）。
//
// 若验签器仍未装配，把表行的 `wired` 置 false 更合适：`unwiredGate` 会回 503
// 「仓储未接线」，比 501「能力没做」更贴近事实。两条路径都零副作用。
func (h *Handler) MountPublic(r chi.Router) {
	r.Post(verificationCallbackPath, h.handleVerificationCallback)
}

// handleVerificationCallback 处理 POST /client/webhooks/verification。
func (h *Handler) handleVerificationCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// 1. 限流先于验签（契约硬要求）。
	if !h.allow(ctx, w, r) {
		return
	}

	// 2. 读报文（保留原始字节：验签依赖确切字节，任何重编码都会让合法签名变非法）。
	body, err := readCallbackBody(w, r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	// 3. 验签。
	if h.verifier == nil {
		// 未装配：501 + 解除条件，而不是 401（那会让服务商去查自己的密钥）。
		errs.WriteProblem(w, r,
			errs.New(errs.CodePLTNotImplemented, unconfiguredDetail).WithCause(ErrVerifierNotConfigured))
		return
	}

	rc := &RequestContext{Method: r.Method, Path: r.URL.Path, Header: r.Header}
	if verr := h.verifier.Verify(ctx, rc, body); verr != nil {
		if errors.Is(verr, ErrVerifierNotConfigured) {
			// 桩实现（未接真实验签）：与真实验签失败区分开，回 501。
			errs.WriteProblem(w, r,
				errs.New(errs.CodePLTNotImplemented, unconfiguredDetail).WithCause(verr))
			return
		}
		// 4. 验签失败统一 401，**不回显**验签器的原始错误
		//    （可能含报文片段或签名值）。
		errs.WriteProblem(w, r,
			errs.New(errs.CodeIDNSignatureInvalid, "回调验签失败").WithCause(verr))
		return
	}

	// 200：已受理，空体（见文件头）。
	w.WriteHeader(http.StatusOK)
}

// unconfiguredDetail 是 501 的对外说明。
//
// 必须写清**缺什么**与**谁能解**：这条 detail 会被服务商、运维与集成商同时
// 读到，含糊的「暂不支持」只会换来一串工单。
const unconfiguredDetail = "实名回调验签尚未接线：Go 侧没有可执行第三方插件代码的运行时，" +
	"验签能力需由装配层实现 webhooks.SignatureVerifier 并注入 HandlerDeps.Verifier。" +
	"解除条件：① 在 Go 侧实现服务商的签名算法（需公钥与算法文档）；" +
	"② 或把 old_backend 的插件运行时包成内部服务，由适配器经它调用 " +
	"certification.verify_callback。本请求未做任何修改（未验签、未写状态、未消费凭据）。"

// allow 做 IP 级限流；超限写 429 + Retry-After 并返回 false。
//
// key 带端点名与客户端 IP：不带 IP 会让一个攻击者耗光所有人的配额；
// 不带端点名会让将来的第二个回调入口与它共用一份配额。
func (h *Handler) allow(ctx context.Context, w http.ResponseWriter, r *http.Request) bool {
	key := "webhooks:rl:verification:" + clientIP(r)
	res, rlErr := h.limiter.Allow(ctx, key, h.limit)
	if rlErr != nil {
		// 存储故障 fail-closed：放行会让公开入口完全失去限流保护。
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
	// 429 必须在验签之前返回：伪造请求不该付出一次验签的代价（契约 C-BIL-012 同款）。
	errs.WriteProblem(w, r, errs.New(errs.CodePLTRateLimited, "回调过于频繁，请稍后重试"))
	return false
}

// readCallbackBody 读取原始报文，并施加大小上限。
//
// 读取失败（超限/连接中断）归入 422 而不是 500：这是**请求本身**的问题，
// 回 4xx 让服务商按自身的 4xx 策略处理，避免把它当成我方故障无限重投。
func readCallbackBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	limited := http.MaxBytesReader(w, r.Body, MaxCallbackBodyBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"回调报文读取失败：超过大小上限或连接中断").WithCause(err)
	}
	return body, nil
}

// clientIP 从 RemoteAddr 取 IP（去掉端口）。
//
// **只信 RemoteAddr**：`X-Forwarded-For` / `X-Real-IP` 由 `httpx.RealIP`
// 中间件在「对端是可信代理」时改写 RemoteAddr（见其注释）。直接在 handler 里
// 读转发头等于绕过那道闸：直连客户端填什么就记什么，限流形同虚设。
//
// 用 `net.SplitHostPort` 而不是手工找冒号：后者会把 IPv6 的 `[::1]:1234`
// 截成 `[::1]`，而带方括号的字符串不能被后续的键比较与日志分析正确归类。
func clientIP(r *http.Request) string {
	raw := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(raw); err == nil {
		return strings.Trim(host, "[]")
	}
	return strings.Trim(raw, "[]")
}
