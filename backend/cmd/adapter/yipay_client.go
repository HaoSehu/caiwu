package adapter

// 易支付（yipay）聚合网关客户端。
//
// # 为什么是易支付而不是支付宝/微信直连
//
// 旧库 `plugins/gateways/` 下只有 `ali_pay` / `yi_pay` / `demo_pay` 三个插件，
// **没有微信支付插件**；微信的唯一在线入口是易支付的 `payment_type=wxpay`
// 通道（见 `yi_pay/config.php` 的 `payment_types`）。因此生产实际网关是
// 易支付，本客户端是 `W1-5` 的主体实现。
//
// # 协议（对齐 `plugins/gateways/yi_pay/lib/YiPayClient.php`）
//
//	下单  POST <api_endpoint>/mapi.php
//	      pid/type/out_trade_no/notify_url/return_url/name/money/clientip/
//	      device/param/sign_type/sign
//	查询  GET  <api_endpoint>/api.php?act=order&pid=..&out_trade_no=..
//	      MD5 时附 key；RSA 时附 sign_type+sign
//	成功  code == "1"；下单取 qrcode/img/payurl/urlscheme 首个非空，
//	      查询 status == 1 即 TRADE_SUCCESS
//	签名  去 sign/sign_type → ksort → 跳过 null/空串/数组 → `k=v&k=v`
//	      MD5: md5(canonical + merchant_key)
//	      RSA: SHA256withRSA(canonical)，base64
//
// # 金额
//
// 网关收**元**（两位小数字符串），域内一律**整数分**。转换用除法与
// `strconv.FormatInt` 拼接，**不经 float64**——浮点在 50000.00 这类值上
// 会产生 49999.999... 的尾差，签名与对账都会因此错位。
//
// # 凭据
//
// 与支付宝直连（读 `PAYMENT_ALIPAY_*` 环境变量）本质不同：易支付的商户号、
// 密钥、私钥存在**插件配置**里（非敏感项 `plugin_integration_plugin_configs.config_json`，
// 敏感项 `platform_secrets` 的整块 JSON 密文）。本文件只消费已装配好的
// `YipayConfig`，加载与解密在 `yipay_config.go`。

import (
	"context"
	"crypto"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"caiwu/reconstruction/internal/billing"
)

// 易支付签名方式。
const (
	yipaySignMD5 = "MD5"
	yipaySignRSA = "RSA"
)

// yipayHTTPTimeout 是单次网关请求超时。
//
// 与 `docs/deployment/gateway-integration.md` 的「单次 ≤10s」一致：
// 超时返回可重试错误，不把付款单作废（用户可能已经付了）。
const yipayHTTPTimeout = 10 * time.Second

// YipayConfig 是调用易支付所需的全部配置（已解密、已归一）。
//
// 不含任何「是否启用」的派生判断：是否装配由 `cmd/api` 决定，
// 避免同一个布尔在两处出现两份真相。
type YipayConfig struct {
	// MerchantID 是易支付商户 ID（pid）。
	MerchantID string
	// APIEndpoint 是接口根地址（或某个 *.php 具体地址，按同目录解析）。
	APIEndpoint string
	// SignType 是 MD5 或 RSA。
	SignType string
	// MerchantKey 是 MD5 签名密钥（RSA 模式下可为空）。
	MerchantKey string
	// MerchantPrivateKey 是 RSA 商户私钥（仅 RSA 模式需要）。
	MerchantPrivateKey string
	// PlatformPublicKey 是 RSA 平台公钥（验回调与查询响应）。
	PlatformPublicKey string
	// NotifyURL 是异步回调地址（完整绝对 URL）。
	NotifyURL string
	// ReturnURL 是支付完成后的跳回地址（可为空）。
	ReturnURL string
	// SiteName 是收银台展示的站点名（可为空）。
	SiteName string
}

// Ready 报告配置是否足以发起请求。
//
// 只校验「下单必需」的三项：商户号、接口地址、与所选签名方式对应的密钥。
// 缺任何一项都返回可读错误而不是静默发出无效请求（那会表现为网关 400，
// 排查时看不出是本地没配）。
func (c *YipayConfig) Ready() error {
	if c == nil {
		return errors.New("yipay: 配置不能为 nil")
	}
	if strings.TrimSpace(c.MerchantID) == "" {
		return errors.New("yipay: 缺少商户 ID（merchant_id）")
	}
	if strings.TrimSpace(c.APIEndpoint) == "" {
		return errors.New("yipay: 缺少接口地址（api_endpoint）")
	}
	switch c.normalizedSignType() {
	case yipaySignMD5:
		if strings.TrimSpace(c.MerchantKey) == "" {
			return errors.New("yipay: MD5 签名模式缺少商户密钥（merchant_key）")
		}
	case yipaySignRSA:
		if strings.TrimSpace(c.MerchantPrivateKey) == "" {
			return errors.New("yipay: RSA 签名模式缺少商户私钥（merchant_private_key）")
		}
	}
	return nil
}

// readyForSigning 报告**签名相关**材料是否齐备（验签比下单少一项：接口地址）。
//
// 验签只关心密钥，不需要 `api_endpoint`；用 `Ready()` 统一要求会让
// 「插件配了凭据但接口地址还没填」时连回调都无法验签——那是反向的失败模式。
func (c *YipayConfig) readyForSigning() error {
	if c == nil {
		return errors.New("yipay: 配置不能为 nil")
	}
	switch c.normalizedSignType() {
	case yipaySignMD5:
		if strings.TrimSpace(c.MerchantKey) == "" {
			return errors.New("yipay: MD5 签名模式缺少商户密钥（merchant_key）")
		}
	case yipaySignRSA:
		if strings.TrimSpace(c.PlatformPublicKey) == "" && strings.TrimSpace(c.MerchantPrivateKey) == "" {
			return errors.New("yipay: RSA 签名模式缺少公钥与私钥")
		}
	}
	return nil
}

// normalizedSignType 归一签名方式，未知值回落 MD5（与旧库一致）。
func (c *YipayConfig) normalizedSignType() string {
	switch strings.ToUpper(strings.TrimSpace(c.SignType)) {
	case yipaySignRSA:
		return yipaySignRSA
	case yipaySignMD5:
		return yipaySignMD5
	default:
		return yipaySignMD5
	}
}

// YipayClient 实现支付网关的三组能力。
//
// 三个方法共用同一份配置与签名逻辑：拆成三个类型会让签名串的实现出现三份，
// 而签名串是「签对了就通、签错了一个字段就全挂」的东西，必须只有一处。
type YipayClient struct {
	cfg  YipayConfig
	http *http.Client
	// now 可在测试中替换（支付时间与 device 判定无关，只为可断言）。
	now func() time.Time
	// provider 是惰性配置来源（nil 表示 cfg 已就绪）。
	//
	// **为什么需要惰性**：装配期不能查库。`cmd/api` 的测试用「不拨号的连接池」
	// 构造全部 handler 来验证路由挂载，装配期一旦发起查询就会在那里失败。
	// 生产同理：启动期多一次未必必要的往返，且 DB 抖动会让整个进程起不来。
	// 因此配置在**首次实际使用**时加载并缓存。
	provider yipayConfigProvider
	// mu 保护 provider 的求值状态（HTTP handler 并发调用）。
	mu sync.Mutex
	// evaluated 表示 provider 已**成功**求值（错误不计入，允许重试）。
	evaluated bool
	// enabled 是求值后「是否可用」的结论。
	enabled bool
}

// yipayConfigProvider 供应易支付配置（首次使用时调用一次）。
//
// 返回 `(cfg, false, nil)` 表示插件未装/未启用/配置不全——**不是错误**。
// 返回 error 表示存储或解密故障，必须让调用方看到真实原因。
type yipayConfigProvider func(ctx context.Context) (YipayConfig, bool, error)

// 编译期断言：跨包接口漂移必须在这里变红。
var (
	_ billing.PaymentGatewayQuerier = (*YipayClient)(nil)
	_ billing.CallbackVerifier      = (*YipayClient)(nil)
)

// NewYipayClient 构造（配置已就绪）。
//
// 配置不完整时**不**在这里失败：装配层可能已经拿到一个「装了但没配」的插件，
// 那种情况下端点应返回明确的 501 而不是整机起不来。这里只校验
// 结构性的 nil，真正的 `Ready()` 在每次请求前判定。
func NewYipayClient(cfg YipayConfig, hc *http.Client) (*YipayClient, error) {
	if hc == nil {
		hc = &http.Client{Timeout: yipayHTTPTimeout}
	}
	return &YipayClient{cfg: cfg, http: hc, now: time.Now}, nil
}

// NewLazyYipayClient 构造惰性客户端（首次使用时才读插件配置）。
//
// 这是装配层的生产用法：既满足「装配期不查库」的既有约定，
// 又能在运营装好插件后**无需重启**即可发单（每次进程内求值一次）。
func NewLazyYipayClient(provider yipayConfigProvider, hc *http.Client) (*YipayClient, error) {
	if provider == nil {
		return nil, errors.New("yipay: 配置提供者不能为 nil")
	}
	if hc == nil {
		hc = &http.Client{Timeout: yipayHTTPTimeout}
	}
	return &YipayClient{http: hc, now: time.Now, provider: provider}, nil
}

// resolve 返回可用配置；未接入时返回 false。
//
// 一次性求值：结果（含错误）被缓存，后续调用不再触库。
func (c *YipayClient) resolve(ctx context.Context) (YipayConfig, bool, error) {
	if c.provider == nil {
		// 非惰性：只要签名材料齐备就视为「已接入」。接口地址由调用点
		// 的 `Ready()` 单独把关（验签不需要它，下单需要它）。
		if err := c.cfg.readyForSigning(); err != nil {
			return YipayConfig{}, false, nil
		}
		return c.cfg, true, nil
	}
	// **只缓存「成功求值」的结果**，不缓存错误。
	//
	// 早先用 `sync.Once` 把 `loadErr` 一并缓存：一次 DB 抖动（或密钥环
	// 短暂不可用）会让本进程内**所有**后续请求都失败，直到重启。
	// 运维重启后一切正常，现场表现为「偶发、重启即好」，极难定位。
	//
	// 失败时不标记 evaluated，下一次调用会重试 provider。
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.evaluated {
		return c.cfg, c.enabled, nil
	}
	cfg, ok, err := c.provider(ctx)
	if err != nil {
		return YipayConfig{}, false, err
	}
	c.cfg, c.enabled, c.evaluated = cfg, ok, true
	return c.cfg, c.enabled, nil
}

// Configured 报告配置是否足以发起下单。
//
// 惰性客户端在首次求值前无法回答「是否可用」，这里返回 true
// （「可能可用」）：装配层据此挂载路由，真正的可用性在请求时判定。
// 若返回 false，路由会整条消失，运营装好插件后连「配错了」的提示都看不到。
func (c *YipayClient) Configured() bool {
	if c == nil {
		return false
	}
	if c.provider != nil {
		return true
	}
	return c.cfg.Ready() == nil
}

// ── 预下单 ────────────────────────────────────────────────────────────────

// Precreate 实现 `billing.PaymentGatewayQuerier`（纯网关支付路径）。
//
// 通道从 `p.Channel` 取；具体支付方式从 `p.GatewayKey`/`payment_type` 语义
// 推导——本客户端的 `Payment` 只带 Channel，因此 alipay→alipay、
// wechat/yipay→按易支付默认渠道选择（见 selectPaymentType）。
func (c *YipayClient) Precreate(ctx context.Context, p *billing.Payment) (string, error) {
	return c.precreate(ctx, p, "")
}

// Precreate 实现 `adapter.Precreator`（混付路径，多一个 channel 参数）。
//
// **与上面同名无法共存**，因此混付路径改用 `PrecreateForChannel`；
// `MixGatewayBridge` 接线时注入 `yipayPrecreatorAdapter`（见文件末尾）。
func (c *YipayClient) precreateWithChannel(
	ctx context.Context, channel billing.PaymentChannel, p *billing.Payment,
) (string, error) {
	return c.precreate(ctx, p, channel)
}

// precreate 是两条路径共用的下单实现。
//
// channelOverride 为空时用 `p.Channel`。
func (c *YipayClient) precreate(
	ctx context.Context, p *billing.Payment, channelOverride billing.PaymentChannel,
) (string, error) {
	if p == nil {
		return "", errors.New("yipay: 支付单不能为 nil")
	}
	cfg, ready, rerr := c.resolve(ctx)
	if rerr != nil {
		return "", fmt.Errorf("yipay: 读取网关配置失败: %w", rerr)
	}
	if !ready {
		return "", fmt.Errorf("%w: 易支付未接入（插件未启用或凭据不全）",
			billing.ErrCallbackUnavailable)
	}
	if err := cfg.Ready(); err != nil {
		return "", fmt.Errorf("%w: %v", billing.ErrCallbackUnavailable, err)
	}
	if strings.TrimSpace(p.PaymentNo) == "" {
		return "", errors.New("yipay: 支付单缺少 payment_no（out_trade_no 无来源）")
	}
	if p.AmountCents <= 0 {
		return "", fmt.Errorf("yipay: 支付金额必须大于 0（收到 %d 分）", p.AmountCents)
	}

	channel := channelOverride
	if channel == "" {
		channel = p.Channel
	}
	paymentType := c.selectPaymentType(p, channel)

	payload := map[string]string{
		"pid":          cfg.MerchantID,
		"type":         paymentType,
		"out_trade_no": p.PaymentNo,
		"notify_url":   cfg.NotifyURL,
		"name":         truncateRunes(paymentSubject(p), 100),
		"money":        centsToYuan(p.AmountCents),
		"clientip":     clientIPFromContext(ctx),
		"device":       resolveDevice(paymentType, clientUAFromContext(ctx)),
		"param":        p.PaymentNo,
		"sign_type":    cfg.normalizedSignType(),
	}
	if cfg.ReturnURL != "" {
		payload["return_url"] = cfg.ReturnURL
	}
	if cfg.SiteName != "" {
		payload["sitename"] = cfg.SiteName
	}

	sign, err := c.signWith(payload, cfg)
	if err != nil {
		return "", fmt.Errorf("yipay: 下单签名失败: %w", err)
	}
	payload["sign"] = sign

	res, err := c.postForm(ctx, c.endpoint(cfg, "mapi.php"), payload)
	if err != nil {
		return "", err
	}
	if !isYipaySuccess(res["code"]) {
		// 网关文本可能回显商户号，只取短摘要，不把整串透出到 problem cause。
		return "", fmt.Errorf("yipay: 预下单被拒（code=%s, msg=%s）",
			asString(res["code"]), truncateRunes(asString(res["msg"]), 120))
	}

	payURL := firstNonEmptyString(res, "qrcode", "img", "payurl", "urlscheme")
	if payURL == "" {
		return "", errors.New("yipay: 预下单响应缺少支付链接（qrcode/img/payurl/urlscheme 均为空）")
	}
	return payURL, nil
}

// ── 查询 ──────────────────────────────────────────────────────────────────

// Query 主动查询网关侧状态。
//
// 契约要求：查询结果**只有验签通过才可作为入账依据**（旧库 M-39）。
// 易支付的查询接口不保证带签名，因此这里返回的 Status 在无签名时仍可展示，
// 但调用方（入账链路）必须先看 `verified`。为满足
// `billing.PaymentQueryResult` 的现有形状，本实现把 `verified=false` 的
// succeeded 降级为 pending——**宁可不入账，也不认一份未验签的「已付」**。
func (c *YipayClient) Query(ctx context.Context, p *billing.Payment) (*billing.PaymentQueryResult, error) {
	if p == nil {
		return nil, errors.New("yipay: 支付单不能为 nil")
	}
	cfg, ready, rerr := c.resolve(ctx)
	if rerr != nil {
		return nil, fmt.Errorf("yipay: 读取网关配置失败: %w", rerr)
	}
	if !ready {
		return nil, fmt.Errorf("%w: 易支付未接入（插件未启用或凭据不全）",
			billing.ErrCallbackUnavailable)
	}
	if err := cfg.Ready(); err != nil {
		return nil, fmt.Errorf("%w: %v", billing.ErrCallbackUnavailable, err)
	}
	if strings.TrimSpace(p.PaymentNo) == "" {
		return nil, errors.New("yipay: 支付单缺少 payment_no")
	}

	query := map[string]string{
		"act":          "order",
		"pid":          cfg.MerchantID,
		"out_trade_no": p.PaymentNo,
	}
	if cfg.normalizedSignType() == yipaySignRSA {
		sign, err := c.signWith(query, cfg)
		if err != nil {
			return nil, fmt.Errorf("yipay: 查询签名失败: %w", err)
		}
		query["sign_type"] = yipaySignRSA
		query["sign"] = sign
	} else if cfg.MerchantKey != "" {
		// 旧库 `withApiCredentials`：MD5 模式附 key（查询/退款接口若服务商要求）。
		query["key"] = cfg.MerchantKey
	}

	res, err := c.getJSON(ctx, c.endpoint(cfg, "api.php"), query)
	if err != nil {
		return nil, err
	}
	if asString(res["code"]) != "1" {
		return nil, fmt.Errorf("yipay: 查询被拒（code=%s, msg=%s）",
			asString(res["code"]), truncateRunes(asString(res["msg"]), 120))
	}

	verified := c.verifyPayload(res, cfg)
	tradeStatus := billing.PaymentPending
	if statusNum, _ := strconv.Atoi(asString(res["status"])); statusNum == 1 {
		tradeStatus = billing.PaymentSucceeded
	}
	if tradeStatus == billing.PaymentSucceeded && !verified {
		// 未验签的 succeeded 不可入账：降级为 pending，等异步回调完成结算。
		tradeStatus = billing.PaymentPending
	}

	out := &billing.PaymentQueryResult{
		TradeNo: asString(res["trade_no"]),
		Status:  tradeStatus,
	}
	if tradeStatus == billing.PaymentSucceeded {
		t := c.now().UTC()
		out.PaidAt = &t
	}
	return out, nil
}

// ── 回调验签 ──────────────────────────────────────────────────────────────

// Verify 实现 `billing.CallbackVerifier`。
//
// 未配置凭据时返回 `ErrCallbackUnavailable`（5xx，网关重试）——绝不返回 nil，
// 那等于接受任意伪造回调。验签不通过返回 `ErrCallbackUnauthorized`（401）。
func (c *YipayClient) Verify(ctx context.Context, channel billing.PaymentChannel, _ http.Header, body []byte) error {
	if channel != billing.ChannelYipay {
		return fmt.Errorf("%w: 通道 %s 不由易支付验签器处理",
			billing.ErrCallbackUnavailable, channel)
	}
	if c == nil {
		return fmt.Errorf("%w: 易支付验签器未初始化", billing.ErrCallbackUnavailable)
	}
	cfg, ready, rerr := c.resolve(ctx)
	if rerr != nil {
		return fmt.Errorf("yipay: 读取网关配置失败: %w", rerr)
	}
	if !ready {
		// 未接入时回调必须 fail-closed（5xx 让网关重试），
		// 而不是 401（那会让网关把一条合法通知永久判死）。
		return fmt.Errorf("%w: 易支付未接入（插件未启用或凭据不全）",
			billing.ErrCallbackUnavailable)
	}
	if err := cfg.readyForSigning(); err != nil {
		return fmt.Errorf("%w: %v", billing.ErrCallbackUnavailable, err)
	}

	values, err := parseCallbackValues(body)
	if err != nil {
		return fmt.Errorf("%w: 回调报文解析失败", billing.ErrCallbackUnauthorized)
	}
	if !c.verifyValues(values, cfg) {
		return billing.ErrCallbackUnauthorized
	}
	return nil
}

// verifyValues 按报文自带的 sign_type 选择验签方式。
func (c *YipayClient) verifyValues(values map[string]string, cfg YipayConfig) bool {
	sign := strings.TrimSpace(values["sign"])
	if sign == "" {
		return false
	}
	signType := strings.ToUpper(strings.TrimSpace(values["sign_type"]))
	if signType == "" {
		signType = cfg.normalizedSignType()
	}

	canonical := yipayCanonical(values)
	switch signType {
	case yipaySignRSA:
		pub, err := parseYipayPublicKey(cfg.PlatformPublicKey)
		if err != nil {
			return false
		}
		sig, err := base64.StdEncoding.DecodeString(sign)
		if err != nil {
			return false
		}
		digest := sha256.Sum256([]byte(canonical))
		return rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig) == nil
	default:
		if strings.TrimSpace(cfg.MerchantKey) == "" {
			return false
		}
		want := md5Hex(canonical + cfg.MerchantKey)
		return constantTimeEquals(strings.ToLower(sign), want)
	}
}

// verifyPayload 用同一套规则验证查询响应（若响应带 sign）。
//
// 无签名时返回 false：查询结果不是入账依据（M-39），只看回调。
func (c *YipayClient) verifyPayload(res map[string]any, cfg YipayConfig) bool {
	values := make(map[string]string, len(res))
	for k, v := range res {
		if s, ok := v.(string); ok {
			values[k] = s
		} else if v != nil {
			values[k] = asString(v)
		}
	}
	if strings.TrimSpace(values["sign"]) == "" {
		return false
	}
	return c.verifyValues(values, cfg)
}

// ── 签名 ──────────────────────────────────────────────────────────────────

// sign 计算请求签名（入参不含 sign 本身）。
func (c *YipayClient) signWith(payload map[string]string, cfg YipayConfig) (string, error) {
	canonical := yipayCanonical(payload)
	if cfg.normalizedSignType() == yipaySignRSA {
		key, err := parseYipayPrivateKey(cfg.MerchantPrivateKey)
		if err != nil {
			return "", err
		}
		digest := sha256.Sum256([]byte(canonical))
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if err != nil {
			return "", fmt.Errorf("RSA 签名失败: %w", err)
		}
		return base64.StdEncoding.EncodeToString(sig), nil
	}
	return md5Hex(canonical + cfg.MerchantKey), nil
}

// yipayCanonical 构造待签名字符串。
//
// 规则与旧库 `YiPayClient::canonicalString` 逐条对齐：
//   - 去掉 `sign` 与 `sign_type`；
//   - 按 key 字典序（`SORT_STRING`，即字节序）排序；
//   - 跳过空值（null / 空串）与数组/对象；
//   - 拼成 `k=v&k=v`（**不**做 URL 编码）。
//
// 任一差异都会让签名与网关对不上，因此这里不引入任何「优化」。
func yipayCanonical(payload map[string]string) string {
	keys := make([]string, 0, len(payload))
	for k, v := range payload {
		if k == "sign" || k == "sign_type" {
			continue
		}
		// **严格空串**才跳过（对齐旧库 `$value === null || $value === ''`）。
		//
		// 不能改成 `strings.TrimSpace(v) == ""`：那会把纯空白值（" "、"	"）
		// 也剔除，而网关侧会把它们原样参与签名——签名串少一段，验签必然失败，
		// 且只在「某个字段恰好是空白」时才复现，极难定位。
		if v == "" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(payload[k])
	}
	return b.String()
}

// ── HTTP ──────────────────────────────────────────────────────────────────

// endpoint 把 `mapi.php` / `api.php` 解析成绝对 URL。
//
// 与旧库一致：若配置的是具体 `*.php` 地址，按同目录替换文件名；
// 否则视为根地址直接拼接。
func (c *YipayClient) endpoint(cfg YipayConfig, path string) string {
	base := strings.TrimRight(strings.TrimSpace(cfg.APIEndpoint), "/")
	if strings.HasSuffix(strings.ToLower(base), ".php") {
		if idx := strings.LastIndex(base, "/"); idx > 0 {
			return base[:idx+1] + path
		}
	}
	return base + "/" + path
}

// postForm 以表单方式 POST 并解析 JSON 响应。
//
// 不自动重试：预下单有副作用，连接异常时无法确认网关是否已受理，
// 重试可能产生重复单（旧库同样只对 GET 查询重试）。
func (c *YipayClient) postForm(ctx context.Context, endpoint string, payload map[string]string) (map[string]any, error) {
	form := url.Values{}
	for k, v := range payload {
		form.Set(k, v)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("yipay: 构造下单请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return c.do(req)
}

// getJSON 以 GET 方式查询。
func (c *YipayClient) getJSON(ctx context.Context, endpoint string, query map[string]string) (map[string]any, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("yipay: 接口地址非法: %w", err)
	}
	q := u.Query()
	for k, v := range query {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("yipay: 构造查询请求失败: %w", err)
	}
	return c.do(req)
}

// do 发送请求并解析响应。
//
// 错误分类（调用方据此映射到可重试/不可重试）：
//   - 连接/超时 → 可重试的上游故障；
//   - 非 2xx → 网关异常，同样如实上报；
//   - 非 JSON → 响应异常。
//
// 所有错误都不含凭据与完整响应体（后者可能回显商户号）。
func (c *YipayClient) do(req *http.Request) (map[string]any, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("yipay: 网关请求失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("yipay: 读取网关响应失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("yipay: 网关返回 HTTP %d: %s",
			resp.StatusCode, truncateRunes(string(body), 200))
	}

	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("yipay: 网关响应不是合法 JSON（%d 字节）", len(body))
	}
	return out, nil
}

// ── 辅助 ──────────────────────────────────────────────────────────────────

// selectPaymentType 决定易支付的 `type` 参数。
//
// 口径：
//   - `wechat` 通道在易支付下走 `wxpay`（旧库 `payment_options` 的唯一微信入口）；
//   - `alipay` / `alipay_f2f` 走 `alipay`；
//   - `yipay` 通道按 `gatewayKey` 指定的具体渠道，缺省 `alipay`
//     （与插件 `payment_types` 的默认首项一致）。
//
// selectPaymentType 决定易支付的 `type` 参数。
//
// 优先级（高 → 低）：
//  1. 支付单自带的 `PaymentType`（`alipay` / `wxpay`）——这是唯一能表达
//     「经易支付走微信」的字段，充值请求里的 `payment_type` 就落在这里；
//  2. 直连通道：`wechat` → `wxpay`，`alipay` → `alipay`；
//  3. 兜底 `alipay`（易支付插件 `payment_types` 的默认首项）。
//
// **不能靠 `GatewayKey`**：它是网关标识（`yipay`），不是支付方式；
// 早先的实现在这里读 gatewayKey，导致「选微信」永远落到支付宝。
func (c *YipayClient) selectPaymentType(p *billing.Payment, channel billing.PaymentChannel) string {
	if p != nil {
		if pt := normalizeYipayPaymentType(p.PaymentType); pt != "" {
			return pt
		}
	}
	switch channel {
	case billing.ChannelWechat:
		return "wxpay"
	case billing.ChannelAlipay:
		return "alipay"
	}
	return "alipay"
}

// normalizeYipayPaymentType 把支付方式归一成易支付接受的两个取值。
//
// 只接受 `alipay` / `wxpay`，其余返回空串（由调用方回落）：
// 放行未知值会让网关侧 400，而错误信息不会说明「这个 type 不支持」。
func normalizeYipayPaymentType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "alipay":
		return "alipay"
	case "wxpay", "wechat":
		// `wechat` 是契约里的通道名，易支付协议里叫 `wxpay`，这里做一次映射。
		return "wxpay"
	}
	return ""
}

// paymentSubject 生成收银台订单标题。
//
// 不硬编码渠道名：同一笔充值可能走易支付下的任一渠道。
func paymentSubject(p *billing.Payment) string {
	if p.PaymentNo != "" {
		return "订单 " + p.PaymentNo
	}
	return "订单支付"
}

// resolveDevice 按 UA 决定 `device` 参数（旧库口径）。
//
// 只有 `wxpay` 区分微信内置浏览器；支付宝通道固定 `pc`。
// 用错会让微信通道拿到公众号 JSAPI 收银台，在微信外打开被拒（invalid_source）。
func resolveDevice(paymentType, ua string) string {
	if paymentType != "wxpay" {
		return "pc"
	}
	lower := strings.ToLower(ua)
	if lower == "" {
		return "pc"
	}
	if strings.Contains(lower, "micromessenger") {
		return "wechat"
	}
	for _, kw := range []string{"android", "iphone", "ipad", "ipod", "windows phone", "harmonyos", "mobile"} {
		if strings.Contains(lower, kw) {
			return "mobile"
		}
	}
	return "pc"
}

// centsToYuan 把整数分格式化成网关要求的两位小数字符串。
//
// **不经 float64**：50000.00 元 = 5000000 分，浮点除法可能得到
// 49999.999999999996，格式化后就变成 50000.00 或 49999.99——
// 金额差一分，签名与对账全部错位。这里用整数除法与补零拼接。
func centsToYuan(cents int64) string {
	// 负数按绝对值格式化（调用方已校验 > 0，这里只是防御）。
	//
	// **不能用 `cents = -cents`**：对 math.MinInt64 取负会溢出回它自己，
	// 结果仍为负，拼出来的 "money" 会带负号——网关侧直接报参数错误，
	// 而错误信息不会说明是本地溢出。用无符号取绝对值规避。
	if cents < 0 {
		return "-" + formatCentsMagnitude(uint64(-(cents+1))+1)
	}
	return formatCentsMagnitude(uint64(cents))
}

// formatCentsMagnitude 把非负的分值格式化成两位小数元。
func formatCentsMagnitude(cents uint64) string {
	whole := cents / 100
	frac := cents % 100
	fracStr := strconv.FormatUint(frac, 10)
	if frac < 10 {
		fracStr = "0" + fracStr
	}
	return strconv.FormatUint(whole, 10) + "." + fracStr
}

// md5Hex 返回小写十六进制 MD5（与旧库 `md5()` 输出一致）。
func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// constantTimeEquals 常量时间比较（避免签名比较的时序侧信道）。
//
// 用标准库 `subtle.ConstantTimeCompare` 而不是手写循环：手写版本容易在
// 「长度不等提前返回」或「编译器优化」上出错，而这是安全原语，
// 应当交给经过审计的实现。
func constantTimeEquals(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// truncateRunes 复用 `billing_callback.go` 的同名实现（按 rune 截断，
// 避免把汉字劈成半个）。同包内只保留一份，防止两处的边界处理漂移。

// asString 把 JSON 解出来的任意值转成字符串（数字、布尔都按原样）。
func asString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case float64:
		// JSON 数字统一是 float64；整数用整数格式，避免 "1.0"。
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		if t {
			return "true"
		}
		return "false"
	default:
		return fmt.Sprint(t)
	}
}

// isYipaySuccess 判定网关成功码（"1" 或 1）。
func isYipaySuccess(v any) bool {
	return asString(v) == "1"
}

// firstNonEmptyString 按给定顺序取第一个非空字符串。
func firstNonEmptyString(payload map[string]any, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(asString(payload[k])); v != "" {
			return v
		}
	}
	return ""
}

// parseYipayPrivateKey 解析 RSA 私钥（PKCS#1 / PKCS#8，PEM 或裸 base64）。
func parseYipayPrivateKey(raw string) (*rsa.PrivateKey, error) {
	der, err := decodeKeyMaterial(raw)
	if err != nil {
		return nil, err
	}
	if key, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return key, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, fmt.Errorf("既不是 PKCS#1 也不是 PKCS#8 私钥: %w", err)
	}
	rsaKey, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("私钥不是 RSA 类型")
	}
	return rsaKey, nil
}

// parseYipayPublicKey 解析 RSA 公钥（PKIX / PKCS#1，PEM 或裸 base64）。
func parseYipayPublicKey(raw string) (*rsa.PublicKey, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("平台公钥为空")
	}
	return parseRSAPublicKey(raw)
}

// parseCallbackValues 把回调报文解析成字符串表。
//
// 易支付的异步通知是 `application/x-www-form-urlencoded`，
// 但部分网关实现会以 JSON 发送；两种都接受，只认「键→字符串」。
func parseCallbackValues(body []byte) (map[string]string, error) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return nil, errors.New("空报文")
	}
	if strings.HasPrefix(trimmed, "{") {
		var raw map[string]any
		if err := json.Unmarshal([]byte(trimmed), &raw); err != nil {
			return nil, err
		}
		out := make(map[string]string, len(raw))
		for k, v := range raw {
			out[k] = asString(v)
		}
		return out, nil
	}
	values, err := url.ParseQuery(trimmed)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(values))
	for k, v := range values {
		if len(v) > 0 {
			out[k] = v[0]
		}
	}
	return out, nil
}

// contextKey 是本文件使用的私有 context 键类型（避免与其他包的键冲突）。
type yipayContextKey string

const (
	yipayCtxClientIP  yipayContextKey = "yipay.client_ip"
	yipayCtxUserAgent yipayContextKey = "yipay.user_agent"
)

// WithYipayRequestMeta 把客户端 IP 与 UA 挂到 ctx。
//
// 两者都影响网关侧行为（clientip 参与风控、device 决定收银台形态），
// 但又都属于「传输层信息」，不该出现在 `Payment` 域模型里。
func WithYipayRequestMeta(ctx context.Context, clientIP, userAgent string) context.Context {
	ctx = context.WithValue(ctx, yipayCtxClientIP, clientIP)
	return context.WithValue(ctx, yipayCtxUserAgent, userAgent)
}

func clientIPFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(yipayCtxClientIP).(string); ok {
		return v
	}
	return ""
}

func clientUAFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(yipayCtxUserAgent).(string); ok {
		return v
	}
	return ""
}

// yipayPrecreatorAdapter 把 `YipayClient` 适配成 `adapter.Precreator`。
//
// 为什么需要一层：`billing.PaymentGatewayQuerier.Precreate(ctx, p)` 与
// `adapter.Precreator.Precreate(ctx, channel, p)` 签名不同（后者多一个通道）。
// Go 不允许同一类型有两个同名方法，因此用这层薄适配器把「多出的 channel」
// 转交给客户端，而不是让调用方各自记住该用哪个。
type yipayPrecreatorAdapter struct {
	client *YipayClient
}

// NewYipayPrecreator 构造混付预下单适配器。
func NewYipayPrecreator(client *YipayClient) Precreator {
	return &yipayPrecreatorAdapter{client: client}
}

func (a *yipayPrecreatorAdapter) Precreate(
	ctx context.Context, channel billing.PaymentChannel, p *billing.Payment,
) (string, error) {
	if a == nil || a.client == nil {
		return "", errors.New("yipay: 预下单适配器未初始化")
	}
	return a.client.precreateWithChannel(ctx, channel, p)
}
