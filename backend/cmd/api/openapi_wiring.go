// 开放 API 的鉴权装配。
//
// # 与其他受保护端的区别
//
// `/client` 与 `/admin` 套 `requireAuth`（JWT）。开放 API 面向第三方集成商，
// 它们没有用户会话，用的是 `api_id` + `secret` 的 HMAC 签名。两者互不替代。
//
// # 不挂载 vs 挂成 503
//
// 缺 APP_KEY / 缺 Redis 时，**挂 503 而不是不挂**：
//
//   - 不挂 → chi 返回 404，集成商会以为「端点不存在」而去翻文档找错版本；
//   - 挂 503 → 文档里的端点确实存在，只是服务未就绪，且 detail 点明原因。
//
// 这条区分对正在接入的第三方很重要——404 会让人白跑一轮排查。
package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/cmd/adapter"
	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/platform/apauth"
	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/ratelimit"
	"caiwu/reconstruction/internal/services"
)

// openScopeMap 是「路由键 → 所需 scope」的唯一映射。
//
// 与 `openapi.yaml` 里每个 operation 的 `description: '需要 scope ...'`
// 逐条对应。放在装配层而不是散落在 handler 里：
//
//   - 一处能看全所有 open 端点的授权面，便于审计「哪个端点放宽了」；
//   - `TestOpenScopeMapCoversAllOpenRoutes` 保证「表里的每条 open 路由
//     都有对应 scope」——漏写一条会让该端点**不需要任何 scope**即可访问。
//
// 空切片表示「只要密钥有效，不需要额外 scope」（本批无此情况）。
var openScopeMap = map[string][]string{
	"GET /open/services":                              {"service:read"},
	"GET /open/services/{id}":                         {"service:read"},
	"GET /open/services/{id}/power_status":            {"service:read"},
	"POST /open/services/{id}/power_actions":          {"service:operate"},
	"POST /open/services/{id}/password_resets":        {"service:operate"},
	"GET /open/services/{id}/reinstallations/options": {"service:read"},
	"POST /open/services/{id}/reinstallations":        {"service:operate"},

	"GET /open/services/{id}/security_groups":                               {"network:read"},
	"POST /open/services/{id}/security_groups":                              {"network:write"},
	"GET /open/services/{id}/security_groups/{group_id}/rules":              {"network:read"},
	"POST /open/services/{id}/security_groups/{group_id}/rules":             {"network:write"},
	"DELETE /open/services/{id}/security_groups/{group_id}/rules/{rule_id}": {"network:write"},
	"POST /open/services/{id}/security_groups/{group_id}/apply":             {"network:write"},

	"GET /open/services/{id}/nat_forwardings":                    {"network:read"},
	"POST /open/services/{id}/nat_forwardings":                   {"network:write"},
	"DELETE /open/services/{id}/nat_forwardings/{forwarding_id}": {"network:write"},

	"GET /open/invoices":       {"billing:read"},
	"GET /open/invoices/{id}":  {"billing:read"},
	"GET /open/orders":         {"billing:read"},
	"GET /open/orders/{id}":    {"billing:read"},
	"GET /open/ledger_entries": {"billing:read"},

	"GET /open/call_logs": {"key:read"},

	"GET /open/sms/messages":              {"sms:read"},
	"POST /open/sms/messages":             {"sms:send"},
	"GET /open/sms/messages/{message_id}": {"sms:read"},
	"GET /open/sms/signatures":            {"sms:read"},
	"GET /open/sms/packages":              {"sms:read"},
	// 回执改计费，与发短信同属发送链路，要求 sms:send。
	"POST /open/sms/receipts": {"sms:send"},

	// 消息投递回执（契约 security: hmacAuth，路径虽在 /client 下但归开放 API）。
	// 它回写的是「投递任务的状态」，与发短信同属发送链路，故要求 sms:send。
	"POST /client/messages/{id}/receipt": {"sms:send"},
}

// buildOpenAPIMiddleware 构造开放 API 鉴权中间件。
//
// 三个前置依赖缺一即返回错误，由调用方把路由挂成 503：
//   - `deps.DB`：查密钥必需
//   - `deps.Redis`：nonce 去重必需（缺了重放保护会静默失效）
//   - `cfg.Crypto.AppKey`：解密密钥密文必需
//
// 错误信息直接说明缺什么，便于运维按提示补配置。
func buildOpenAPIMiddleware(deps apiDeps, authMgr *authz.Manager) (*apauth.Middleware, error) {
	if authMgr == nil {
		return nil, errors.New("JWT 管理器未装配（测试路径）")
	}
	if deps.DB == nil {
		return nil, errors.New("数据库未装配，无法查询 API 密钥")
	}
	if deps.Redis == nil {
		return nil, errors.New("Redis 未装配，nonce 去重无处可存（重放保护不可缺失）")
	}
	cfg := deps.Crypto
	if cfg.AppKey == "" {
		return nil, errors.New("APP_KEY 未配置，无法解密 API 密钥（需与 Laravel 一致）")
	}

	decrypter, err := apauth.NewCryptDecrypter(cfg.AppKey, cfg.PreviousKeys)
	if err != nil {
		return nil, fmt.Errorf("构造密钥解密器失败: %w", err)
	}
	// 轮换提醒（红队 L-1）：`APP_PREVIOUS_KEYS` 里的密钥没有到期机制，
	// 只要它还在，历史上用该密钥加密的 secret_ciphertext 就永久可解密。
	// 部署文档要求「轮换窗口内保留，到期前重加密存量并移除」——
	// 这里在启动时提醒，让人不会忘记清理。
	if len(cfg.PreviousKeys) > 0 {
		slog.Warn("APP_PREVIOUS_KEYS 非空：仍有旧密钥在用",
			slog.Int("count", len(cfg.PreviousKeys)),
			slog.String("reminder", "确认存量密钥已用新 APP_KEY 重加密后移除旧密钥"))
	}
	keyRepo, err := adapter.NewOpenAPIKeyRepo(deps.DB)
	if err != nil {
		return nil, fmt.Errorf("构造密钥仓储失败: %w", err)
	}
	nonceStore, err := adapter.NewOpenAPINonceStore(deps.Redis)
	if err != nil {
		return nil, fmt.Errorf("构造 nonce 存储失败: %w", err)
	}
	nonceGuard, err := apauth.NewNonceGuard(nonceStore)
	if err != nil {
		return nil, fmt.Errorf("构造 nonce 守卫失败: %w", err)
	}
	// 开放 API 限流：有 Redis 时用分布式（多实例一致），否则进程内。
	var limiter ratelimit.AllowChecker
	if deps.Redis != nil {
		store, sErr := adapter.NewRedisRateLimitStore(deps.Redis)
		if sErr != nil {
			return nil, fmt.Errorf("构造限流存储失败: %w", sErr)
		}
		dist, dErr := ratelimit.NewDistributed(store, nil)
		if dErr != nil {
			return nil, fmt.Errorf("构造分布式限流失败: %w", dErr)
		}
		dc, dcErr := ratelimit.NewDistributedChecker(dist)
		if dcErr != nil {
			return nil, fmt.Errorf("构造分布式限流检查器失败: %w", dcErr)
		}
		limiter = dc
	} else {
		limiter = ratelimit.NewMemoryChecker(nil)
	}
	openapiLimiter, err := adapter.NewOpenAPIRateLimiter(limiter)
	if err != nil {
		return nil, fmt.Errorf("构造限流器失败: %w", err)
	}

	mw, err := apauth.NewMiddleware(apauth.MiddlewareDeps{
		Keys:    keyRepo,
		Decrypt: decrypter,
		Nonces:  nonceGuard,
		Limiter: openapiLimiter,
		Usage:   keyRepo,
		// **取 RemoteAddr 而不是重读请求头**：上游的 `httpx.RealIP`
		// 已经按可信代理把 RemoteAddr 改写成真实客户端 IP。
		// 在这里再读一次头会绕过「只信任可信代理」的保护——
		// 客户端可以自己伪造 X-Real-IP，直接读它等于让 IP 白名单形同虚设。
		ClientIP: func(r *http.Request) string {
			return remoteIP(r)
		},
	})
	if err != nil {
		return nil, fmt.Errorf("构造开放 API 中间件失败: %w", err)
	}
	return mw, nil
}

// remoteIP 从 RemoteAddr 取 IP（去端口；裸 IP 原样返回）。
func remoteIP(r *http.Request) string {
	addr := r.RemoteAddr
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

// buildOpenAPICallLog 构造调用记录中间件。
//
// 依赖与鉴权中间件同一套：写 `identity_api_call_logs` 只需 DB，
// ClientIP 与验签中间件必须口径一致——否则「鉴权按真实 IP 判白名单、
// 审计记的是代理 IP」会让事后追溯失真。
func buildOpenAPICallLog(deps apiDeps) (*apauth.CallLogMiddleware, error) {
	if deps.DB == nil {
		return nil, errors.New("数据库未装配，无法写入开放 API 调用记录")
	}
	writer, err := adapter.NewAPICallLogRepo(deps.DB)
	if err != nil {
		return nil, fmt.Errorf("构造调用记录仓储失败: %w", err)
	}
	mw, err := apauth.NewCallLogMiddleware(apauth.CallLogDeps{
		Writer:   writer,
		ClientIP: remoteIP,
	})
	if err != nil {
		return nil, fmt.Errorf("构造调用记录中间件失败: %w", err)
	}
	return mw, nil
}

// mountOpenAuthUnavailable 在「开放 API 鉴权不可用」时挂载 open 路由。
//
// 两条语义必须同时成立：
//   - **无签名头 → 401**：端点存在，只是需要鉴权；
//   - **带签名头 → 503**：鉴权能力本身未就绪（缺 DB / Redis / APP_KEY）。
//
// 若一律挂 503（不套任何中间件），无签名头也会得到 503，调用方无法
// 区分「我忘了签名」与「服务没准备好」；若一律不挂，会得到 404，
// 那更糟——文档里有的端点却「不存在」。
func mountOpenAuthUnavailable(api chi.Router) {
	for _, rt := range apiRoutes {
		if rt.auth != authOpen {
			continue
		}
		api.Method(rt.method, rt.path, openAuthUnavailableHandler(rt.domain))
	}
}

// openAuthUnavailableHandler 对无签名头回 401，带头回 503。
//
// 这里**不验签、不限流**（验签能力未就绪），因此它只用于「装配缺口」
// 这一种状态。生产环境配置齐全时不会走到这个 handler。
//
// # 探测风险
//
// 带任意 Authorization 头即得 503，等于对外承认「本服务当前缺 Redis /
// DB / APP_KEY」。这个信息泄露是可接受的：
//   - 503 本身是就绪语义的公开信息，运维探针也依赖它；
//   - 该状态通常只出现在部署未完成时，不是常态；
//   - 攻击者即使知道「服务在缺配置」，也不能借此做任何事——
//     没有密钥查询就没有可绕过的鉴权分支。
//
// 若将来这个状态可能长期存在（例如分期部署而开放 API 后置），
// 应改成「一律 503 但不区分有无 Authorization 头」，避免成为配置探测器。
func openAuthUnavailableHandler(domain string) http.Handler {
	notWired := notWiredHandler(domain)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, "缺少开放 API 鉴权信息"))
			return
		}
		notWired.ServeHTTP(w, r)
	})
}

// mountOpenRoutes 按 openScopeMap 逐条挂载开放 API 路由。
//
// 每条路由单独包 `Require(scopes...)`：scope 逐端点不同，
// 统一套一组会让只读密钥意外获得写权限。
//
// # 两种 handler
//
//   - 已有业务实现的（当前是账单两条）：挂真实 handler，`wired=true`；
//   - 尚未实现的：挂 503 桩，`wired=false`。
//
// 两种都**经过完整鉴权**：集成商能先确认签名、时间戳、nonce、限流、scope
// 都对，再等业务实现落地——这是把鉴权先于业务交付的价值。
//
// # 键失配必须报错，不能静默降级（红队 M-3）
//
// `wired=true` 的路由若因键格式漂移（chi 升级改 Walk 输出、`MountOpen`
// 里路径改名）没能命中真实 handler，会静默保留 503 桩。此时四件事互相矛盾：
// spec 说 `x-implemented: true`、路由表说 `wired=true`、启动日志说已接线、
// 实际返回 503——而且**没有任何测试会发现**。
//
// 因此这里返回 error 而不是降级：宁可启动失败，也不要出现「声称接线、
// 实际 503」的状态。
func mountOpenRoutes(r chi.Router, mw *apauth.Middleware, callLog *apauth.CallLogMiddleware,
	covered map[string]bool, h *apiHandlers) error {
	// 真实 handler 的映射**只构建一次**：在循环里每次都 Walk 一遍是
	// 无谓的重复（开销虽小，但会让「键是否命中」的判断分散在每轮）。
	openHandlers := openRealHandlers(h)

	for _, rt := range apiRoutes {
		if rt.auth != authOpen {
			continue
		}
		scopes, ok := openScopeMap[rt.key()]
		if !ok {
			// 漏配 scope 的端点必须**拒绝挂载**而不是当成「无需 scope」：
			// 后者等于把一个端点对全部密钥开放。
			return fmt.Errorf("开放 API 路由缺 scope 映射: %s", rt.key())
		}

		var handler http.Handler = notWiredHandler(rt.domain)
		if rt.wired {
			// `wired=true` 意味着「必须由真实 handler 服务」。
			// 没能命中就是装配缺陷，必须让启动失败。
			real, ok := openHandlers[rt.key()]
			if !ok {
				return fmt.Errorf(
					"开放 API 路由 %s 标为 wired=true 但没有对应的真实 handler（键失配）",
					rt.key())
			}
			handler = real
		}
		// 调用记录**包在 scope 之后、业务 handler 之前**：
		//   - 在 scope 之后，才拿得到 OpenIdentity（验签成功才注入）；
		//   - 在 handler 之外，才包得住整个处理过程并记录状态码与耗时。
		// 两种 handler（真实/503 桩）都要记录：「端点存在但没实现」同样是
		// 集成商需要看到的调用事实。
		r.With(mw.Require(scopes...), callLog.Wrap).Method(rt.method, rt.path, handler)
		covered[rt.key()] = true
	}
	return nil
}

// openRealHandlers 汇总各域提供的开放 API handler，键与 apiRoutes 的 key() 一致。
//
// 开放路由需要**逐条包不同的 scope 中间件**，域 handler 内部注册时拿不到那个
// 包装，因此统一在这里做「键 → handler」映射。新增一个 open 端点时，
// 除了 apiRoutes 与 openScopeMap，还要在这里登记它的 handler。
func openRealHandlers(h *apiHandlers) map[string]http.Handler {
	m := openBillingRoutes(h.openBilling)
	if h.openOrders != nil {
		m["GET /open/orders"] = wrapChi(h.openOrders.MountOpen)
		m["GET /open/orders/{id}"] = wrapChi(h.openOrders.MountOpen)
	}
	// 服务写端点（电源/改密/重装/安全组/NAT）：与 client 端复用同一 handler，
	// 只把身份来源换成 HMAC（OpenUserResolver），路径参数名做一次映射。
	if h.servicesPower != nil || h.servicesReinstall != nil ||
		h.servicesSecGroup != nil || h.servicesVncNat != nil {
		// 每条路由**各自建一个子 router**并保留它，而不是用 chi.Walk 取裸 handler。
		//
		// Walk 返回的是未套中间件的 handler，而这里每条路由都套了
		// `withUserResolver`（开放端身份来源）与 `aliasPathParam`（参数名映射）。
		// 用 Walk 会把这些中间件全部丢掉：身份解析回落到 handler 自带的 JWT 口径
		// （开放端因此 401），路径参数也取不到——且没有任何报错。
		sub := chi.NewRouter()
		services.ConsoleHandlersMountOpen(h.servicesPower, h.servicesReinstall,
			h.servicesSecGroup, h.servicesVncNat, services.OpenUserResolver(), sub)
		// 逐条按「方法 + 路径」建立独立小 router：把同一条路由单独隔离出来，
		// 其余路由不匹配时会落到该小 router 的 NotFound（不会误命中）。
		_ = chi.Walk(sub, func(method, route string, _ http.Handler,
			_ ...func(http.Handler) http.Handler) error {
			m[method+" "+route] = routeIsolator(sub, method, route)
			return nil
		})
	}
	if h.openServices != nil {
		m["GET /open/services"] = wrapChi(h.openServices.MountOpen)
		m["GET /open/services/{id}"] = wrapChi(h.openServices.MountOpen)
		m["GET /open/services/{id}/power_status"] = wrapChi(h.openServices.MountOpen)
	}
	if h.openSms != nil {
		m["GET /open/sms/messages"] = wrapChi(h.openSms.MountOpen)
		m["GET /open/sms/messages/{message_id}"] = wrapChi(h.openSms.MountOpen)
		m["GET /open/sms/signatures"] = wrapChi(h.openSms.MountOpen)
		m["GET /open/sms/packages"] = wrapChi(h.openSms.MountOpen)
		// 业务发送需要 SendMessageService（计费 + 投递）。未装配时
		// （未配短信网关 / 无 APP_KEY）仍要登记这个键，否则路由表里
		// `wired=true` 的这条会因「键失配」让启动失败——那是把
		// 「外部能力没配」误判成「装配缺陷」。
		//
		// 整段交给子 router（不用 Walk 取裸 handler）：`MountOpenSend` 内部
		// 把 service 绑进闭包，但保留 router 能让将来加中间件时不丢链。
		sendRouter := chi.NewRouter()
		h.openSms.MountOpenSend(sendRouter, h.smsSend)
		m["POST /open/sms/messages"] = sendRouter
	}
	if h.smsReceipt != nil {
		receiptRouter := chi.NewRouter()
		h.smsReceipt.MountOpen(receiptRouter)
		m["POST /open/sms/receipts"] = receiptRouter
	}
	if h.openCallLogs != nil {
		m["GET /open/call_logs"] = wrapChi(h.openCallLogs.MountOpen)
	}
	if h.openLedger != nil {
		m["GET /open/ledger_entries"] = wrapChi(h.openLedger.MountOpen)
	}
	if h.marketing != nil {
		// 消息投递回执：契约里是 `security: hmacAuth`，属开放 API。
		m["POST /client/messages/{id}/receipt"] =
			http.HandlerFunc(h.marketing.HandleMessageReceipt)
	}
	return m
}

// openBillingRoutes 返回账单开放端点的 handler 映射。
//
// 用映射而不是让 handler 自己 `MountOpen`：open 路由必须**逐条包不同的
// scope 中间件**，而 `MountOpen` 内部注册时拿不到那个包装。
// 映射的键与 `apiRoutes` 的 `key()` 口径一致。
// wrapChi 把「在子 router 上挂载一次」变成可复用的 http.Handler。
//
// 与 openBillingRoutes 的 chi.Walk 不同：订单/流水各只有 1–2 条路由，
// 直接建一次 router 并取其 handler 更直观，不必 Walk。
// wrapChi 把「在子 router 上挂载」变成可直接调用的 handler。
//
// **必须保留中间件链**：`chi.Walk` 返回的是**未套中间件的裸 handler**，
// 而开放路由里有用 `r.With(aliasPathParam(...))` 注册的（安全组/NAT 的
// 参数名映射）。用 Walk 取 handler 会把这些中间件全部丢掉——表现为
// 「路径参数取不到」或「服务未注入」，且没有任何报错。
//
// 因此改为：请求原样交给子 router，由它自己跑完整匹配 + 中间件链。
// 路径不匹配时子 router 的 NotFound 会生效（等价于原来的 404）。
// routeIsolator 从完整 router 中「隔离」出一条路由的 handler（含其全部中间件）。
//
// 实现方式：把原 router 包一层，只放行目标方法 + 路径，其余一律 404。
// 这样中间件链（身份注入、参数别名）被完整保留——`chi.Walk` 做不到这点。
func routeIsolator(full chi.Router, method, route string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			http.NotFound(w, r)
			return
		}
		full.ServeHTTP(w, r)
	})
}

func wrapChi(mount func(chi.Router)) http.Handler {
	r := chi.NewRouter()
	mount(r)
	return r
}

func openBillingRoutes(h *billing.OpenBillingHandler) map[string]http.Handler {
	m := map[string]http.Handler{}
	r := chi.NewRouter()
	h.MountOpen(r)
	_ = chi.Walk(r, func(method, route string, handler http.Handler,
		_ ...func(http.Handler) http.Handler) error {
		// chi 注册的 route 带前导斜杠，与 apiRoute.path 口径一致（都含 `/open/...`）
		m[method+" "+route] = handler
		return nil
	})
	return m
}
