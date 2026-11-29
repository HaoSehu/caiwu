package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// 本文件实现支付回调的验签与幂等（C-BIL-011 ~ C-BIL-014）。
//
// 回调链路的三条铁律：
//
//  1. **验签失败不落业务**（C-BIL-011）：验签不过只写审计凭证，绝不推进账单/支付。
//  2. **非第三方网关编码直接拒绝**（C-BIL-013）：连验签都不做，避免攻击者用
//     不存在的网关编码把请求塞进未认证处理链路；限流必须在本服务之前（C-BIL-012，
//     由 handler 中间件负责）。
//  3. **验签结果必须留痕**（C-BIL-014）：通知 / 主动查询 / 退款三类回调都走同一入口，
//     每次验签无论成败都写 CallbackRecord，否则事后无法还原「这笔钱为什么被处理」。

// CallbackVerifier 是支付网关验签能力的依赖倒置契约。
//
// 由 `cmd/` 注入具体网关适配器（支付宝 / 微信），本域不 import 任何网关 SDK——
// 否则每加一个网关都要改 billing 包，域边界会被 SDK 的依赖树拖垮。
//
// 实现要求：
//   - 只返回「签名是否通过」的结论；**不得**在内部改任何业务状态。
//   - 返回值 err 会原样进入审计 reason（不对外暴露），因此可携带网关返回的错误文本；
//     但不得含密钥或用户敏感信息。
//   - 必须能处理重复投递：验签是无状态计算，不能被调用次数影响。
//   - 能力未配置时必须包装 `ErrCallbackUnavailable`，而不是普通错误：
//     HTTP 层据此回 5xx（让网关重试），与「签名不通过」的 401 区分。
type CallbackVerifier interface {
	Verify(ctx context.Context, channel PaymentChannel, headers http.Header, body []byte) error
}

// CallbackBodyNormalizer 是可选的报文归一化能力。
//
// 微信 APIv3 的 resource 是 AES-256-GCM 密文，幂等键（transaction_id）
// 藏在解密后的明文里。验签仍基于**原始 body**（审计也存原文），
// 本接口只把「用于提取业务字段的明文」交给服务层。
//
// 未实现该接口的验签器等价于「body 即明文」。
type CallbackBodyNormalizer interface {
	Normalize(ctx context.Context, channel PaymentChannel, headers http.Header, body []byte) ([]byte, error)
}

// CallbackRecord 是一次回调的审计凭证。
//
// 对应 `billing_payment_callbacks`（SCHEMA-DESIGN §3.4）。它同时承担两个职责：
// 事后审计（谁在什么时候发了什么）和幂等账本（这个网关流水号是否已被处理）。
//
// 为什么 RawBody 是原始字节而不是解析后的结构：网关的字段口径各不相同且会变，
// 验签又依赖原始报文（重编码会改变参与签名的字节）。存原文才能复现验签结果。
type CallbackRecord struct {
	Channel PaymentChannel
	RawBody []byte
	// Verified 是验签结论。注意它只表示「签名通过」，不表示「业务已处理」。
	Verified bool
	// Reason 记录验签失败的原因，或验签通过但拒绝处理的业务原因（如缺流水号）。
	Reason string
	// GatewayTradeNo 是第三方网关流水号，幂等去重的键（Verified=true 时必填）。
	//
	// 为什么失败记录也必须留这个字段但值为空：见 HandleCallback 中
	// 「先占位」攻击的说明——失败的报文不能让攻击者预先占用真实流水号。
	GatewayTradeNo string
	ReceivedAt     time.Time
}

// ErrCallbackDuplicate 表示同一 (通道, 网关流水号) 的回调已被处理过。
//
// CallbackRepository 的实现在唯一键冲突时必须返回**包装了本错误**的错误
// （用 `fmt.Errorf("...: %w", ErrCallbackDuplicate)`），而不是静默插入重复行：
// 服务层要靠它区分「重复投递」与「存储故障」——前者应答 200 让网关停止重试，
// 后者必须让网关继续重试。
var ErrCallbackDuplicate = errors.New("billing: 回调已处理过（网关流水号重复）")

// ErrCallbackUnauthorized 表示回调验签失败。
//
// handler 据此映射 401（API-DESIGN：验签失败统一 401，真实原因只进日志）。
// 错误链里可能还带着写入审计记录失败的内部错误，但**不得**把细节回给网关。
var ErrCallbackUnauthorized = errors.New("billing: 回调验签失败")

// ErrCallbackUnavailable 表示验签能力本身未配置（不是签名不通过）。
//
// handler 据此映射 5xx 而不是 401：网关会按退避策略重试，等运维补齐密钥后
// 回调即可恢复；把它当成 401 会让网关把「我方未配置」误判成「报文被篡改」，
// 既误导排查方向，也可能触发网关侧的告警/封禁策略。
var ErrCallbackUnavailable = errors.New("billing: 回调验签能力未配置")

// CallbackRepository 是回调审计凭证的持久化契约。
//
// **实现必须对 (channel, gateway_trade_no) 建唯一约束**，且只对
// `Verified=true 且 GatewayTradeNo 非空` 的行生效：
//
//   - 重复到达返回包装 ErrCallbackDuplicate 的错误，不得插入第二行、也不得覆盖首行；
//   - 验签失败的行（Verified=false）不参与去重——否则攻击者可以先拿真实流水号
//     发一条签名错误的回调，把该流水号「占位」，让真正的回调被当成重复而丢弃
//     （一条无需密钥的拒付攻击）。
//   - Insert 必须**先落盘再返回成功**：验签通过但审计写失败时必须让调用方失败，
//     不能因为「反正钱的事后面再做」而放行一条无痕的回调。
//
// 关于唯一性的实现：MySQL 不支持部分唯一索引，可另建一张只含已受理流水号的
// 账本表（或在同一事务里先 CAS 占位再写凭证）。本契约只约束语义，不规定表结构。
type CallbackRepository interface {
	Insert(ctx context.Context, rec *CallbackRecord) (uint64, error)
}

// CallbackOutcome 是一次**已通过验签且首次出现**的回调的处理凭据。
//
// Duplicate=true 表示这是网关的重复投递：调用方**不得**再执行业务动作，
// 但必须回 200（否则网关会按退避策略一直重试同一笔）。此时 RecordID 为 0。
type CallbackOutcome struct {
	RecordID       uint64
	Channel        PaymentChannel
	GatewayTradeNo string
	// OutTradeNo 是本地支付单号（网关原样带回），入账据此反查支付单。
	OutTradeNo string
	// AmountCents 是网关声明的实收金额（支付宝已由元换算为分，微信为 amount.total）。
	AmountCents int64
	Duplicate   bool
}

// CallbackService 是支付回调入口。
//
// 它只负责「验签 → 留痕 → 幂等占位」，不推进账单/支付状态：
// 支付落账依赖账单级锁与金额核对（C-BIL-008），属于 PaymentService 的职责。
// 本服务返回 CallbackOutcome 作为一次性处理授权，调用方必须只在
// Duplicate=false 时推进业务，且同一网关流水号只能推进一次。
type CallbackService struct {
	repo     CallbackRepository
	verifier CallbackVerifier
	// now 可在测试中替换；生产为 time.Now。审计时间必须由服务端决定，
	// 不能信任回调报文里的时间戳（可被伪造，且网关时钟不一定同步）。
	now func() time.Time
}

// NewCallbackService 构造回调服务。
//
// 两个依赖都必须非 nil（fail-closed）：没有验签器等于接受任意伪造回调，
// 没有仓储等于回调无痕，两种都属于「上线即资金事故」的配置错误。
func NewCallbackService(repo CallbackRepository, verifier CallbackVerifier) (*CallbackService, error) {
	if repo == nil {
		return nil, errors.New("billing: CallbackRepository 不能为 nil")
	}
	if verifier == nil {
		return nil, errors.New("billing: CallbackVerifier 不能为 nil（否则任意伪造回调都会被接受）")
	}
	return &CallbackService{repo: repo, verifier: verifier, now: time.Now}, nil
}

// HandleCallback 处理一次支付回调。
//
// 调用顺序是不可调换的：
//
//  1. 通道校验（C-BIL-013）：不是第三方网关编码 → 立即拒绝，不验签、不留痕。
//     为什么不审计这类请求：验签与审计都是工作放大的入口，C-BIL-013 的目的
//     正是让伪造的网关名在进入未认证处理链路之前就消失。限流在更外层（C-BIL-012）。
//  2. 验签（C-BIL-011）：失败只写 verified=false 的审计凭证，然后返回
//     ErrCallbackUnauthorized；任何业务状态都不碰。
//  3. 提取网关流水号：验签通过却没有流水号就无法幂等。宁可拒绝（让网关重试
//     并暴露集成缺陷），也不能无去重地放行——那等于允许同一笔钱被记两次。
//  4. 审计 + 幂等占位：写 verified=true 的凭证，靠仓储唯一键原子占位。
//     唯一键冲突 = 重复投递，返回 Duplicate=true 且 nil error（让网关停止重试）。
func (s *CallbackService) HandleCallback(
	ctx context.Context,
	channel PaymentChannel,
	headers http.Header,
	body []byte,
) (*CallbackOutcome, error) {
	// 1. 通道校验必须在验签之前：未知通道连「签名是否有效」都不该被计算，
	//    更不该写审计表。错误码用 BIL_PAYMENT_GATEWAY_DISABLED，handler 按
	//    C-BIL-013 的旧口径映射为 404（不暴露「该网关存在/不存在」的差异）。
	if !channel.IsRealGateway() {
		return nil, errs.Newf(errs.CodeBILPaymentGatewayDisabled,
			"通道 %q 不是第三方网关编码，拒绝进入回调处理链路（C-BIL-013）", channel)
	}

	receivedAt := s.now().UTC()
	// 复制一份报文：调用方可能在返回后复用/改写缓冲区，而审计凭证必须保持
	// 收到时的原始字节（验签可复现性依赖这一点）。
	raw := cloneBytes(body)

	// 2. 验签。失败时只写审计，绝不落业务。
	if verr := s.verifier.Verify(ctx, channel, headers, body); verr != nil {
		rec := &CallbackRecord{
			Channel:    channel,
			RawBody:    raw,
			Verified:   false,
			Reason:     verr.Error(),
			ReceivedAt: receivedAt,
			// 刻意不写 GatewayTradeNo：失败报文不参与幂等占位，
			// 否则攻击者可用坏签名抢先占用真实流水号，让真回调被丢弃。
		}
		// 「未配置」与「验签失败」的主错误必须分开：前者 5xx、后者 401。
		primary := ErrCallbackUnauthorized
		if errors.Is(verr, ErrCallbackUnavailable) {
			primary = ErrCallbackUnavailable
		}
		if _, ierr := s.repo.Insert(ctx, rec); ierr != nil {
			// 验签失败 + 审计失败：两个事实都要保留。仍以主错误为准，
			// handler 才不会把内部存储故障误报成 500 而诱发无限重试；
			// 审计补记交给告警/对账。
			return nil, fmt.Errorf("%w: 审计记录写入失败，需人工补记: %w",
				primary, errors.Join(verr, ierr))
		}
		return nil, fmt.Errorf("%w: %w", primary, verr)
	}

	// 2b. 归一化。验签通过后，把加密报文解成明文再提取幂等键。
	// 失败同样 fail-closed：验签通过但解不开，说明密钥与网关不一致，
	// 此时放行会让同一笔支付被后续回调重复处理。
	normalized := body
	if normalizer, ok := s.verifier.(CallbackBodyNormalizer); ok {
		nb, nerr := normalizer.Normalize(ctx, channel, headers, body)
		if nerr != nil {
			rec := &CallbackRecord{
				Channel:    channel,
				RawBody:    raw,
				Verified:   true,
				Reason:     "验签通过但报文归一化失败: " + nerr.Error(),
				ReceivedAt: receivedAt,
			}
			if _, ierr := s.repo.Insert(ctx, rec); ierr != nil {
				return nil, fmt.Errorf("billing: 回调归一化失败且审计写入失败，需人工补记: %w", errors.Join(nerr, ierr))
			}
			return nil, fmt.Errorf("billing: 回调报文归一化失败: %w", nerr)
		}
		if nb != nil {
			normalized = nb
		}
	}

	// 3. 幂等键。只从**原始报文**（或验签器归一化后的明文）提取：这是网关
	//    签过名的内容；从 header 或调用方解析结果取都可能是未签名数据，可被伪造。
	tradeNo := extractGatewayTradeNo(normalized)
	if tradeNo == "" {
		// 验签已通过，审计仍要留痕（C-BIL-014），但业务必须拒绝。
		// 用 PLT_VALIDATION_FAILED 而非硬套一个 BIL 码：现有的 BIL_* 语义
		// （账单/订单状态、金额）都不描述「回调报文缺字段」，硬用会误导客户端
		// 去改账单而不是修网关集成；错误码表不在本批可改范围内。
		rec := &CallbackRecord{
			Channel:    channel,
			RawBody:    raw,
			Verified:   true,
			Reason:     "验签通过但缺少网关流水号，无法保证幂等，已拒绝处理",
			ReceivedAt: receivedAt,
		}
		if _, ierr := s.repo.Insert(ctx, rec); ierr != nil {
			return nil, fmt.Errorf("billing: 回调缺网关流水号且审计写入失败，需人工补记: %w", ierr)
		}
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"通道 %q 的回调已通过验签但缺少网关流水号，无法保证幂等", channel)
	}

	// 3b. 入账键。`out_trade_no` 是下单时交给网关的本地支付单号；没有它
	//    验签通过也无法定位支付单，只能拒绝（让网关重试并暴露集成缺陷）。
	outTradeNo := extractOutTradeNo(normalized)
	if outTradeNo == "" {
		rec := &CallbackRecord{
			Channel:    channel,
			RawBody:    raw,
			Verified:   true,
			Reason:     "验签通过但缺少 out_trade_no，无法定位本地支付单，已拒绝处理",
			ReceivedAt: receivedAt,
		}
		if _, ierr := s.repo.Insert(ctx, rec); ierr != nil {
			return nil, fmt.Errorf("billing: 回调缺 out_trade_no 且审计写入失败，需人工补记: %w", ierr)
		}
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"通道 %q 的回调已通过验签但缺少 out_trade_no", channel)
	}
	amountCents, aerr := extractAmountCents(channel, normalized)
	if aerr != nil {
		rec := &CallbackRecord{
			Channel:    channel,
			RawBody:    raw,
			Verified:   true,
			Reason:     "验签通过但实收金额解析失败: " + aerr.Error(),
			ReceivedAt: receivedAt,
		}
		if _, ierr := s.repo.Insert(ctx, rec); ierr != nil {
			return nil, fmt.Errorf("billing: 回调金额解析失败且审计写入失败，需人工补记: %w", errors.Join(aerr, ierr))
		}
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"通道 %q 的回调已通过验签但实收金额不合法: %v", channel, aerr)
	}

	// 4. 审计 + 原子占位。Insert 成功即表示「本流水号由本次调用独占」。
	rec := &CallbackRecord{
		Channel:        channel,
		RawBody:        raw,
		Verified:       true,
		GatewayTradeNo: tradeNo,
		ReceivedAt:     receivedAt,
	}
	id, ierr := s.repo.Insert(ctx, rec)
	if ierr != nil {
		if errors.Is(ierr, ErrCallbackDuplicate) {
			// 重复投递是**成功**而非错误：网关收到非 2xx 会按退避策略重试到
			// 上限，既浪费配额也会在日志里制造「一直失败」的假象。
			return &CallbackOutcome{
				Channel:        channel,
				GatewayTradeNo: tradeNo,
				OutTradeNo:     outTradeNo,
				AmountCents:    amountCents,
				Duplicate:      true,
			}, nil
		}
		// 其它写入失败意味着「验签通过但无法留痕/占位」，此时放行会破坏
		// 幂等与审计，必须 fail-closed 让网关重试。
		return nil, fmt.Errorf("billing: 回调审计写入失败，未授权业务处理: %w", ierr)
	}

	return &CallbackOutcome{
		RecordID:       id,
		Channel:        channel,
		GatewayTradeNo: tradeNo,
		OutTradeNo:     outTradeNo,
		AmountCents:    amountCents,
	}, nil
}

// callbackTradeNoKeys 是各网关流水号的常见字段名，按优先级排列。
//
// gateway_trade_no 排在最前：我方适配器可能在归一化后使用统一字段名，
// 此时它比 trade_no 更权威；两者同时存在时取统一字段，避免误用商户订单号。
var callbackTradeNoKeys = []string{"gateway_trade_no", "trade_no", "transaction_id"}

// extractGatewayTradeNo 从原始回调报文提取第三方网关流水号。
//
// 支持两类报文，都是旧系统真实出现过的形态：
//   - JSON（微信 v3 / 新版支付宝插件）：平铺字段；兼容 `resource` 下一层的平铺字段
//     （微信 v3 的 resource 通常是密文，这种情况下必须由验签适配器在验签时解密并
//     回填——本函数只认已解密的明文，绝不尝试解密）。
//   - form-urlencoded（支付宝异步通知）：`trade_no=...`。
//
// 提取失败返回空串，由调用方 fail-closed 处理。**不做宽松猜测**（如从模糊字段
// 里拼凑）：幂等键一旦取错，重复回调会被当成新回调，直接导致重复入账。
func extractGatewayTradeNo(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return ""
	}

	if strings.HasPrefix(trimmed, "{") {
		var payload map[string]any
		if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
			return ""
		}
		if v := tradeNoFromMap(payload); v != "" {
			return v
		}
		if resource, ok := payload["resource"].(map[string]any); ok {
			return tradeNoFromMap(resource)
		}
		return ""
	}

	values, err := url.ParseQuery(trimmed)
	if err != nil {
		// 解析出错的表单不可信：宁可拒绝，也不能从半截数据里取键。
		return ""
	}
	for _, key := range callbackTradeNoKeys {
		if v := strings.TrimSpace(values.Get(key)); v != "" {
			return v
		}
	}
	return ""
}

// tradeNoFromMap 按固定优先级取字符串型流水号；非字符串值一律忽略
// （数字型流水号在 JSON 里会丢前导零，等值比较会出错，属于网关侧缺陷）。
func tradeNoFromMap(payload map[string]any) string {
	for _, key := range callbackTradeNoKeys {
		if raw, ok := payload[key]; ok {
			if v, ok := raw.(string); ok {
				if v = strings.TrimSpace(v); v != "" {
					return v
				}
			}
		}
	}
	return ""
}

// cloneBytes 复制报文，避免审计凭证与调用方共享底层数组。
func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

// extractOutTradeNo 从已验签/已归一化的报文提取本地支付单号。
//
// 支付宝是 form（`out_trade_no=...`）；微信是 JSON，验签器解密 resource 后
// 已把业务字段平铺到顶层。两种都只认 `out_trade_no`，不做别名猜测。
func extractOutTradeNo(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "{") {
		var payload map[string]any
		if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
			return ""
		}
		if v, ok := payload["out_trade_no"].(string); ok {
			return strings.TrimSpace(v)
		}
		return ""
	}
	values, err := url.ParseQuery(trimmed)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(values.Get("out_trade_no"))
}

// extractAmountCents 提取网关声明的实收金额（分）。
//
// 支付宝 `total_amount` 是「元」字符串（两位小数）；微信 `amount.total` 已是分。
// 解析失败一律拒绝：金额口径错了比缺字段更危险（会按错误金额入账）。
func extractAmountCents(channel PaymentChannel, body []byte) (int64, error) {
	switch channel {
	case ChannelAlipay:
		// 线上支付宝是 form；JSON 分支兼容验签适配器归一化后的内部形态
		// （测试与未来的统一报文转换层），金额口径与表单一致。
		trimmed := strings.TrimSpace(string(body))
		if strings.HasPrefix(trimmed, "{") {
			// 分开解析：微信归一化报文里 `amount` 是对象，
			// 与支付宝的字符串 total_amount 不能塞进同一个结构体
			// （类型不匹配会让整个 Unmarshal 失败，连 total_amount 一起丢）。
			var stringAmount struct {
				TotalAmount string `json:"total_amount"`
			}
			if err := json.Unmarshal(body, &stringAmount); err == nil {
				if strings.TrimSpace(stringAmount.TotalAmount) != "" {
					return yuanToCents(stringAmount.TotalAmount)
				}
			}
			var numericAmount struct {
				Amount int64 `json:"amount"`
			}
			if err := json.Unmarshal(body, &numericAmount); err == nil && numericAmount.Amount > 0 {
				return numericAmount.Amount, nil
			}
		}
		values, err := url.ParseQuery(trimmed)
		if err != nil {
			return 0, fmt.Errorf("支付宝回调不是合法表单: %w", err)
		}
		raw := strings.TrimSpace(values.Get("total_amount"))
		if raw == "" {
			return 0, errors.New("支付宝回调缺少 total_amount")
		}
		return yuanToCents(raw)
	case ChannelWechat:
		var payload struct {
			Amount struct {
				Total int64 `json:"total"`
			} `json:"amount"`
			Total int64 `json:"total"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			return 0, fmt.Errorf("微信回调不是合法 JSON: %w", err)
		}
		total := payload.Amount.Total
		if total <= 0 {
			total = payload.Total
		}
		if total <= 0 {
			return 0, errors.New("微信回调缺少 amount.total")
		}
		return total, nil
	case ChannelYipay:
		// 易支付异步通知是表单，金额字段是 `money`（**元**，两位小数）。
		// 与支付宝同口径（都是元），但字段名不同，不能复用上面的分支。
		//
		// 部分实现会用 JSON 发送通知，这里同样接受：只认 `money`。
		trimmed := strings.TrimSpace(string(body))
		if strings.HasPrefix(trimmed, "{") {
			var payload struct {
				Money string `json:"money"`
			}
			if err := json.Unmarshal(body, &payload); err != nil {
				return 0, fmt.Errorf("易支付回调不是合法 JSON: %w", err)
			}
			raw := strings.TrimSpace(payload.Money)
			if raw == "" {
				return 0, errors.New("易支付回调缺少 money")
			}
			return yuanToCents(raw)
		}
		values, err := url.ParseQuery(trimmed)
		if err != nil {
			return 0, fmt.Errorf("易支付回调不是合法表单: %w", err)
		}
		raw := strings.TrimSpace(values.Get("money"))
		if raw == "" {
			return 0, errors.New("易支付回调缺少 money")
		}
		return yuanToCents(raw)
	default:
		return 0, fmt.Errorf("不支持的支付通道 %q", channel)
	}
}

// yuanToCents 把「元」字符串转成整数分；超过 2 位小数直接拒绝（不静默截断）。
//
// 用整数解析而不是 float：`99.99 * 100` 在二进制浮点下可能得到 9998.999…
// 被截成 9998，资金路径不允许这种误差。
func yuanToCents(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, errors.New("金额为空")
	}
	if strings.HasPrefix(raw, "-") {
		return 0, fmt.Errorf("金额不能为负: %q", raw)
	}
	parts := strings.SplitN(raw, ".", 2)
	intPart := parts[0]
	fracPart := ""
	if len(parts) == 2 {
		fracPart = parts[1]
	}
	if len(fracPart) > 2 {
		return 0, fmt.Errorf("金额超过 2 位小数: %q", raw)
	}
	for len(fracPart) < 2 {
		fracPart += "0"
	}
	if intPart == "" {
		intPart = "0"
	}
	iv, err := strconv.ParseInt(intPart, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("金额整数部分非法: %q", raw)
	}
	fv, err := strconv.ParseInt(fracPart, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("金额小数部分非法: %q", raw)
	}
	if iv > (math.MaxInt64-fv)/100 {
		return 0, fmt.Errorf("金额超出 int64 范围: %q", raw)
	}
	return iv*100 + fv, nil
}
