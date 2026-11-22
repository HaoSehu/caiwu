package adapter

// billing 域的支付回调仓储适配器。
//
// # 契约来源
//
// 实现 `billing.CallbackRepository`（`internal/billing/callback.go`）。该契约
// 有两条**必须由实现兜住**的语义，而不是靠调用方自觉：
//
//  1. **幂等原子性**：同一 `(通道, 网关流水号)` 只允许首次 Insert 成功，
//     后续必须返回包装了 `billing.ErrCallbackDuplicate` 的错误。
//     拆分「先查后插」会让两个并发的重复投递都读到「不存在」，然后各自插入。
//  2. **失败凭证不参与去重**：`Verified=false` 的行必须能重复写入。
//     否则攻击者可以先拿真实流水号发一条坏签名回调把该号「占位」，
//     让真正的回调被当成重复丢弃（一条无需密钥的拒付攻击）。
//
// # 为什么不能直接用 `billing_payment_callbacks` 的唯一键
//
// 该表的唯一键是 `uk_payment_type (payment_id, callback_type)`——它的语义是
// 「一张支付单每种回调类型只保留一行投影」，服务于旧库「回调最新结论」的读法
// （见旧 `PaymentCallbackProjector`：updateOrInsert）。它**不是**按网关流水号
// 去重的账本，因此无法区分「同一支付单的两条不同网关流水号」。
//
// 本适配器把幂等占位做在**写入前的条件判断**上：
//
//	INSERT ... SELECT ... WHERE NOT EXISTS (同通道且同流水号的已验签行)
//
// 让 MySQL 在单条语句里完成「判存在 + 写入」，并用 `RowsAffected` 判定是否
// 抢到了占位。
//
// # 已知的表结构缺口（必须显式记录，不得静默绕过）
//
// `billing_payment_callbacks` 上**没有** `(gateway_key, gateway_trade_no)`
// 唯一索引，且 `payment_id` 是 NOT NULL + 外键。这两点共同导致：
//
//   - 无法为「还没匹配到支付单的回调」落凭证（payment_id 无处可填）；
//   - 单靠 NOT EXISTS 在**多实例并发**下不是严格互斥的（少了唯一键兜底）。
//
// **2026-11-23 更新**：迁移 000048 已把唯一键扩成
// `uk_payment_type_sig (payment_id, callback_type, signature_ok)`，于是
// 「一单一条已验签 + 任意多条未通过」各自独立成行，`insertRejected` 不再与
// 已验证行冲突。适配器仍在 1062 处做了降级（见 insertRejected），兼容
// 迁移尚未执行的部署。
//
// 它把「已验签但未匹配到支付单」判为**可重试的集成错误**向上抛（fail-closed：让网关重试，
// 并在日志里暴露集成缺陷），而不是伪造一个 payment_id 把无主凭证塞进表里。
// 补齐唯一键 + 允许 payment_id 为空的迁移应作为后续独立任务处理；届时
// `isDuplicateKey` 分支会自动生效，本文件无需再改。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"

	"caiwu/reconstruction/internal/billing"
)

// callbackTypeNotify 是异步通知的 callback_type 取值。
//
// 旧库实际写入 notify/query/refund/payment 多种值（迁移 000010 的列注释有记）。
// 本适配器只处理**异步通知**这一条链路，因此固定写 notify：与旧
// `PaymentCallbackProjector` 成功投影用的 'payment' 分开，避免两条链路
// 抢同一个 `uk_payment_type` 唯一键（旧投影是 updateOrInsert，本链路是
// append-only 凭证；混用会让旧投影的 update 覆盖掉这里写的第一手证据）。
const callbackTypeNotify = "notify"

// callbackRemarkMaxRunes 是 remark 截断长度（列宽 VARCHAR(255)）。
//
// 按 **rune** 而不是 byte 截断：验签失败原因可能含中文（我方适配器的文案），
// 按 byte 截断会把一个汉字劈成半个，MySQL 在严格模式下会直接报错。
const callbackRemarkMaxRunes = 255

// BillingCallbackRepo 把 `*sql.DB` 适配成 `billing.CallbackRepository`。
type BillingCallbackRepo struct {
	db *sql.DB
}

// NewBillingCallbackRepo 构造回调仓储适配器；nil DB 直接拒绝（fail-closed）。
func NewBillingCallbackRepo(db *sql.DB) (*BillingCallbackRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &BillingCallbackRepo{db: db}, nil
}

// 编译期断言：漏方法或签名漂移在编译期就暴露。
var _ billing.CallbackRepository = (*BillingCallbackRepo)(nil)

// Insert 写入一条回调审计凭证，并承担幂等占位。
//
// 返回值为凭证主键；重复投递返回 `(0, 包装了 ErrCallbackDuplicate 的错误)`。
func (r *BillingCallbackRepo) Insert(ctx context.Context, rec *billing.CallbackRecord) (uint64, error) {
	if r == nil || r.db == nil {
		return 0, errBillingAdapterNotReady
	}
	if rec == nil {
		return 0, errors.New("adapter: 回调凭证不能为 nil")
	}
	// 通道是回调归因的必要条件（gateway_key 列可空，但空通道会让「按通道
	// 对账」永久漏掉这一行，且幂等键的通道维度会退化成空串）。
	if strings.TrimSpace(string(rec.Channel)) == "" {
		return 0, errors.New("adapter: 回调凭证缺少通道")
	}

	switch {
	case !rec.Verified:
		// 验签失败：**不解析报文取商户单号之外的信息**——签名没通过，
		// 报文内容一律不可信。仅用 out_trade_no 做「能不能归因到某张支付单」
		// 的判断，与旧库 recordNotifyRejection 同口径。
		return r.insertRejected(ctx, rec)
	case strings.TrimSpace(rec.GatewayTradeNo) == "":
		// 验签通过但缺流水号：C-BIL-014 要求留痕，但它没有幂等键。
		return r.insertUnkeyed(ctx, rec)
	default:
		return r.insertVerified(ctx, rec)
	}
}

// contractPaymentID 在写凭证前把「通道 + 商户单号」解析成支付单主键。
//
// 表约束（payment_id NOT NULL + FK → billing_payments）决定了**每条凭证
// 都必须挂在一张真实支付单上**。三条写入路径共用这段解析，避免三处漂移。
//
// 返回 `(0, false, nil)` 表示报文里没有可解析的商户单号，或该单号对不上本网关
// 的任何支付单——由调用方按各自语义处理（拒绝类放弃留痕、验签成功类 fail-closed）。
func (r *BillingCallbackRepo) contractPaymentID(
	ctx context.Context,
	rec *billing.CallbackRecord,
) (uint64, bool, error) {
	return r.lookupPaymentID(ctx, rec.Channel, extractMerchantTradeNo(rec.RawBody))
}

// insertRejected 写入验签失败的凭证（可重复，不参与幂等）。
//
// 找不到对应支付单时与旧库一致地**放弃留痕**并返回 `(0, nil)`：
// 表上的 FK 不允许无主行，而失败回调本身不推进任何业务，丢一条无主拒绝行
// 的代价（少一条审计）远小于伪造 payment_id 污染「回调 ↔ 支付单」关联。
func (r *BillingCallbackRepo) insertRejected(ctx context.Context, rec *billing.CallbackRecord) (uint64, error) {
	paymentID, found, err := r.contractPaymentID(ctx, rec)
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, nil
	}

	res, err := billingConn(ctx, r.db).ExecContext(ctx, insertRejectedCallbackSQL,
		paymentID,
		callbackTypeNotify,
		string(rec.Channel),
		optionalStringArg(rec.GatewayTradeNo),
		jsonPayloadArg(rec.RawBody),
		truncateRunes(rec.Reason, callbackRemarkMaxRunes),
		rec.ReceivedAt.UTC(),
	)
	if err != nil {
		// 纵深防御：000048 已把唯一键扩成 (payment_id, callback_type, signature_ok)，
		// 正常不再与已验证行冲突。但若线上仍是旧键（迁移未执行），一次伪签名
		// 回调就会撞 1062——而本函数按设计「可重复、不参与幂等」，没有 1062 分支，
		// 于是上抛成 500。这里把它降级为「没写进去」：验签失败本身已经
		// 拒绝了请求，少一条审计远好过让端点可被稳定打成 500。
		if isDuplicateKey(err) {
			slog.WarnContext(ctx, "失败回调凭证与已有行冲突（疑似旧唯一键），放弃留痕",
				slog.Uint64("payment_id", paymentID))
			return 0, nil
		}
		return 0, fmt.Errorf("adapter: 写入失败回调凭证失败: %w", err)
	}
	return lastInsertID(res, "失败回调凭证")
}

// insertUnkeyed 写入「验签通过但无网关流水号」的凭证（C-BIL-014 留痕）。
//
// 不参与占位：没有幂等键就没有去重依据。硬拿 payment_id 去重会把同一支付单的
// 多条不同通知折叠成一条，反而掩盖「网关反复发来缺字段通知」这一集成缺陷。
func (r *BillingCallbackRepo) insertUnkeyed(ctx context.Context, rec *billing.CallbackRecord) (uint64, error) {
	paymentID, found, err := r.contractPaymentID(ctx, rec)
	if err != nil {
		return 0, err
	}
	if !found {
		// 无主凭证无法满足 FK；它不影响幂等与入账，服务层仍会把
		// PLT_VALIDATION_FAILED 返回给网关，后者会重试并暴露问题。
		return 0, nil
	}

	res, err := billingConn(ctx, r.db).ExecContext(ctx, insertUnkeyedCallbackSQL,
		paymentID,
		callbackTypeNotify,
		string(rec.Channel),
		jsonPayloadArg(rec.RawBody),
		truncateRunes(rec.Reason, callbackRemarkMaxRunes),
		rec.ReceivedAt.UTC(),
	)
	if err != nil {
		return 0, fmt.Errorf("adapter: 写入无流水号回调凭证失败: %w", err)
	}
	return lastInsertID(res, "无流水号回调凭证")
}

// insertVerified 写入验签通过的凭证，并原子占位网关流水号。
//
// 占位判定条件：**同通道、同流水号、且已验签**的行是否已存在。
// 只比 `gateway_trade_no` 不比通道会漏掉「不同网关的流水号空间独立」这一事实
// （同一串数字可能同时出现在两家网关），让其中一家的合法回调被误判重复。
func (r *BillingCallbackRepo) insertVerified(ctx context.Context, rec *billing.CallbackRecord) (uint64, error) {
	tradeNo := strings.TrimSpace(rec.GatewayTradeNo)

	paymentID, found, err := r.contractPaymentID(ctx, rec)
	if err != nil {
		return 0, err
	}
	if !found {
		// 验签已通过但报文里的商户单号对不上任何支付单：这是我方与网关的集成
		// 缺陷（或网关发错了通知）。**必须 fail-closed**：放行会让网关停止重试，
		// 这笔钱就再没有任何凭证；而上抛错误会让网关重试并让运维看见。
		return 0, fmt.Errorf(
			"adapter: 验签通过的回调找不到对应支付单（通道 %q，商户单号 %q，网关流水号 %q），需检查网关集成",
			rec.Channel, extractMerchantTradeNo(rec.RawBody), tradeNo)
	}

	res, err := billingConn(ctx, r.db).ExecContext(ctx, insertVerifiedCallbackSQL,
		paymentID,
		callbackTypeNotify,
		string(rec.Channel),
		tradeNo,
		jsonPayloadArg(rec.RawBody),
		rec.ReceivedAt.UTC(),
		// WHERE NOT EXISTS 的两个条件：与上面写入的 (通道, 流水号) 同值。
		string(rec.Channel),
		tradeNo,
	)
	if err != nil {
		// 并发窗口内另一实例已抢到同一流水号：唯一键兜底后翻译成领域哨兵。
		// 若表上尚未建该唯一键（见文件头「已知的表结构缺口」），这条分支
		// 不会命中，此时依赖 INSERT…SELECT 的 NOT EXISTS 判定。
		if isDuplicateKey(err) {
			return 0, fmt.Errorf("adapter: 网关流水号 %q 已被处理过: %w",
				tradeNo, billing.ErrCallbackDuplicate)
		}
		return 0, fmt.Errorf("adapter: 写入回调凭证失败: %w", err)
	}

	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取回调凭证写入行数失败: %w", err)
	}
	if affected == 0 {
		// NOT EXISTS 未命中：同一流水号已有一条已验签凭证。
		// 这是**成功**语义上的重复投递（服务层会翻成 Duplicate=true + nil error）。
		return 0, fmt.Errorf("adapter: 网关流水号 %q 已被处理过: %w",
			tradeNo, billing.ErrCallbackDuplicate)
	}
	return lastInsertID(res, "回调凭证")
}

// lookupPaymentID 按「网关 + 商户单号」定位支付单。
//
// 商户单号取报文里的 `out_trade_no`，与我方下单时交给网关的 `payment_no`
// 同源（旧库 `GatewayInvoicePaymentService` 用
// `whereGatewayKey($gateway)->where('payment_no', $out_trade_no)` 也是这个口径）。
//
// **必须同时限定网关**：否则任一网关都能用自己的回调确认别家网关的支付单
// （旧库同一处注释写明了这个攻击面）。
func (r *BillingCallbackRepo) lookupPaymentID(
	ctx context.Context,
	channel billing.PaymentChannel,
	merchantTradeNo string,
) (uint64, bool, error) {
	if merchantTradeNo == "" {
		return 0, false, nil
	}
	var id uint64
	err := billingConn(ctx, r.db).QueryRowContext(ctx, findPaymentByMerchantTradeNoSQL,
		string(channel), merchantTradeNo).Scan(&id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("adapter: 按商户单号 %q 查支付单失败: %w", merchantTradeNo, err)
	}
	if id == 0 {
		// 自增主键不可能是 0；扫到 0 说明列错位或数据损坏，必须报错而不是继续。
		return 0, false, fmt.Errorf("adapter: 商户单号 %q 命中了非法支付单 ID 0", merchantTradeNo)
	}
	return id, true, nil
}

// ─────────────────────────────────────────────────────────────
// SQL
// ─────────────────────────────────────────────────────────────

// findPaymentByMerchantTradeNoSQL 按 (网关, 商户单号) 定位支付单。
//
// 不过滤 `status`：已取消/已退款的支付单仍需要留回调凭证（审计价值），
// 是否推进业务由服务层判定。`LIMIT 1` 只为收敛结果集。
const findPaymentByMerchantTradeNoSQL = `
SELECT id
FROM billing_payments
WHERE gateway_key = ? AND payment_no = ?
LIMIT 1`

// insertVerifiedCallbackSQL 写入已验签凭证，并只在「无同号已验签行」时落库。
//
// `WHERE NOT EXISTS` 的判定必须与去重口径一致：**同通道 + 同流水号 + 已验签**。
// 三个条件缺一不可（理由见 insertVerified 的注释）。
//
// `FROM DUAL` 是 MySQL 的惯用写法：INSERT…SELECT 必须有 FROM，而这里不读表。
const insertVerifiedCallbackSQL = `
INSERT INTO billing_payment_callbacks
  (payment_id, callback_type, gateway_key, gateway_trade_no, signature_ok, raw_payload, received_at)
SELECT ?, ?, ?, ?, 1, ?, ?
FROM DUAL
WHERE NOT EXISTS (
  SELECT 1 FROM billing_payment_callbacks
  WHERE gateway_key = ? AND gateway_trade_no = ? AND signature_ok = 1
)`

// insertRejectedCallbackSQL 写入验签失败的凭证（可重复，不参与幂等）。
const insertRejectedCallbackSQL = `
INSERT INTO billing_payment_callbacks
  (payment_id, callback_type, gateway_key, gateway_trade_no, signature_ok, raw_payload, remark, received_at)
VALUES (?, ?, ?, ?, 0, ?, ?, ?)`

// insertUnkeyedCallbackSQL 写入「验签通过但缺网关流水号」的凭证。
const insertUnkeyedCallbackSQL = `
INSERT INTO billing_payment_callbacks
  (payment_id, callback_type, gateway_key, signature_ok, raw_payload, remark, received_at)
VALUES (?, ?, ?, 1, ?, ?, ?)`

// ─────────────────────────────────────────────────────────────
// 小工具
// ─────────────────────────────────────────────────────────────

// callbackMerchantTradeNoKeys 是商户单号（我方订单号）的字段名，按优先级排列。
//
// 与 `internal/billing` 的 `callbackTradeNoKeys`（**网关**流水号）刻意分开：
// 两者用途不同——流水号是幂等键，商户单号是关联支付单的键。混用会让
// 「用网关流水号去查 payment_no」这种必然查不到的组合进入查询路径。
var callbackMerchantTradeNoKeys = []string{"out_trade_no", "outTradeNo"}

// extractMerchantTradeNo 从原始报文提取商户单号（我方 `payment_no`）。
//
// 支持 JSON 与 form-urlencoded（支付宝异步通知是表单，微信 v3 是 JSON）。
// 解析失败返回空串，由调用方按「无主凭证」处理。**不做模糊匹配**：把错误的
// 单号关联到支付单会让一条属于 A 单的通知写进 B 单的凭证，事后对账会追错方向。
func extractMerchantTradeNo(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return ""
	}

	if strings.HasPrefix(trimmed, "{") {
		var payload map[string]any
		if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
			return ""
		}
		if v := merchantTradeNoFromMap(payload); v != "" {
			return v
		}
		// 微信 v3 的 resource 下可能平铺业务字段（已解密时）。
		if resource, ok := payload["resource"].(map[string]any); ok {
			return merchantTradeNoFromMap(resource)
		}
		return ""
	}

	values, err := url.ParseQuery(trimmed)
	if err != nil {
		// 解析出错的表单不可信：宁可判为无主，也不能从半截数据里取键。
		return ""
	}
	for _, key := range callbackMerchantTradeNoKeys {
		if v := strings.TrimSpace(values.Get(key)); v != "" {
			return v
		}
	}
	return ""
}

// merchantTradeNoFromMap 按固定优先级取字符串型商户单号。
//
// 非字符串值一律忽略：JSON 里的数字型单号会丢前导零，拼出来的值查不到库，
// 却会让人误以为「支付单不存在」。
func merchantTradeNoFromMap(payload map[string]any) string {
	for _, key := range callbackMerchantTradeNoKeys {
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

// jsonPayloadArg 把原始报文转成 JSON 列参数。
//
// `raw_payload` 是 JSON 列：写入非法 JSON 会被 MySQL 直接拒绝（严格模式）。
// 回调报文**未必是合法 JSON**（支付宝是表单编码），此时写 NULL 而不是硬塞
// 一个字符串——塞进去会让后续 `JSON_EXTRACT` 报错，把审计表变成雷区。
//
// 返回 `any` 是因为 nil 必须映射成 SQL NULL。
func jsonPayloadArg(raw []byte) any {
	if len(raw) == 0 || !json.Valid(raw) {
		return nil
	}
	return string(raw)
}

// truncateRunes 按 rune 截断到 n 个字符（列宽约束）。
func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}

// optionalStringArg 把「空串」视为「无值」（写 SQL NULL）。
//
// 与 `billingOptionalString`（入参 *string）互补：回调凭证的
// `GatewayTradeNo` 在失败分支就是空串，没有「指针 nil」的区分。
func optionalStringArg(v string) any {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	return v
}

// lastInsertID 读取自增主键并校验其合法性。
func lastInsertID(res sql.Result, what string) (uint64, error) {
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取%s自增 ID 失败: %w", what, err)
	}
	if id <= 0 {
		return 0, fmt.Errorf("adapter: 写入%s后得到非法自增 ID %d", what, id)
	}
	return uint64(id), nil
}
