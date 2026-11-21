package services

// 上游「配置项快照」的解析与报价金额读取。
//
// # 为什么单独一个文件
//
// 流量包（traffic.go）与升降配（upgrade.go）都要读上游 zjmf 风格接口的
// 响应：`{status|code, msg, data}` 信封、`host` 上的带宽字段、`options[]`
// 里的配置项与子项、以及报价里的金额字段。两份实现迟早在
// 「`code:0` 算不算成功」「金额是字符串还是数字」上分叉，而分叉的代价
// 是**算错钱**或把一次成功报价判成失败。
//
// # 与 `ServiceTransformService`（旧系统）的关系
//
// 旧系统用 `ServiceDetailService::extractPayload` + `assertSuccess` +
// `HandlesApiConfigOptions::normalizeHostUpgradeConfigOptions` 三处完成
// 同一件事。这里只保留**本域用得到**的部分：
//
//   - 信封解包（`data` 优先）；
//   - 成功判定（`status` / `code` ∈ {200, 1001}，与旧 `assertSuccess` 一致）；
//   - 配置项字段归一（id / field / name / sub / qty 上下限 / 当前值）；
//   - 金额解析（数字或数字字符串，按「元」精确换算到分）。
//
// **不做**的事：HTML 抓取（旧 `flowpacket` 回退链）、货币换算、
// 上游文案透传（上游 msg 可能含内部路径，一律不进响应）。

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"caiwu/reconstruction/internal/platform/plugincall"
)

// upstreamEnvelope 是 zjmf 风格响应的外层。
//
// `Status` / `Code` 用 RawMessage：上游有时给数字、有时给字符串
// （"200"），两种都要认。
type upstreamEnvelope struct {
	Status json.RawMessage `json:"status"`
	Code   json.RawMessage `json:"code"`
	Msg    string          `json:"msg"`
	Data   json.RawMessage `json:"data"`
}

// upstreamPayload 解出上游响应的业务载荷（`data` 优先，否则原对象）。
//
// 返回的 map 用于按需读取字段；raw 是**未经重新序列化**的 `data` 原文，
// 给需要把报价整体冻结进快照的调用方用。
func upstreamPayload(resp *plugincall.Response) (map[string]json.RawMessage, json.RawMessage, error) {
	if resp == nil || len(resp.Body) == 0 {
		return nil, nil, fmt.Errorf("%w: 上游响应体为空", plugincall.ErrUpstreamUnavailable)
	}
	var env upstreamEnvelope
	if err := json.Unmarshal(resp.Body, &env); err != nil {
		return nil, nil, fmt.Errorf("%w: 上游响应不是合法 JSON", plugincall.ErrUpstreamUnavailable)
	}
	if err := assertUpstreamOK(env); err != nil {
		return nil, nil, err
	}

	raw := env.Data
	var payload map[string]json.RawMessage
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &payload); err == nil && len(payload) > 0 {
			return payload, raw, nil
		}
	}
	// 没有 `data` 信封：整个响应就是载荷。
	if err := json.Unmarshal(resp.Body, &payload); err != nil || len(payload) == 0 {
		return nil, nil, fmt.Errorf("%w: 上游响应缺少数据载荷", plugincall.ErrUpstreamUnavailable)
	}
	return payload, resp.Body, nil
}

// assertUpstreamOK 判定上游业务状态。
//
// 成功取值：200 / 1001（旧 `ServiceDetailService::assertSuccess` 的口径，
// 1001 是 zjmf 的「成功但有提示」）与 **0**。
//
// # 为什么额外接受 0（与旧系统的一处有意差异）
//
// 旧系统对 `code:0` 会判失败；但同一批插件的新版本（以及大量 REST 风格
// 网关）用 `code:0` 表示成功。两者并存时，只认 200/1001 会让「换了新版
// 插件」表现为「所有流量包请求都 422」，而错误里看不出真正原因。
// 接受 0 的代价可控：真正的错误响应不会带 `code:0`，且**数据载荷缺失**
// 另有独立检查（`upstreamPayload` 返回 502）。
//
// 两个字段都缺时视为成功——说明该端点只有 HTTP 语义。
//
// 失败一律归为 `ErrUpstreamRejected`（对外 422）：请求内容或实例状态
// 与上游不匹配，属于调用方可纠正的范围。**不透传上游 msg**。
func assertUpstreamOK(env upstreamEnvelope) error {
	for _, raw := range []json.RawMessage{env.Status, env.Code} {
		if len(raw) == 0 {
			continue
		}
		n, ok := numericInt(raw)
		if !ok {
			// 字段存在但不是数字：视为不合约定，不能猜成成功。
			return fmt.Errorf("%w: 上游业务状态码不是数字", plugincall.ErrUpstreamUnavailable)
		}
		switch n {
		case 0, 200, 1001:
			return nil
		default:
			return fmt.Errorf("%w: 上游业务状态 %d", plugincall.ErrUpstreamRejected, n)
		}
	}
	return nil
}

// numericInt 把 JSON 数字或数字字符串读成 int64。
func numericInt(raw json.RawMessage) (int64, bool) {
	s, ok := numericText(raw)
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return int64(math.Round(f)), true
}

// numericText 把 JSON 数字/数字字符串读成原始十进制文本。
func numericText(raw json.RawMessage) (string, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", false
	}
	var num json.Number
	if err := json.Unmarshal(raw, &num); err == nil {
		return num.String(), true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return "", false
		}
		return s, true
	}
	return "", false
}

// numericFloat 把 JSON 数字/数字字符串读成 float64（只用于展示量级，
// **不用于金额**：金额一律走 decimalToCents）。
func numericFloat(raw json.RawMessage) (float64, bool) {
	s, ok := numericText(raw)
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// ── 配置项 ─────────────────────────────────────────────────────────────

// upstreamConfigSub 是配置项的一个子项（choice 模式下的一个可选项）。
type upstreamConfigSub struct {
	ID int64
	// Name / First 是两个候选文本：不同版本把可选项标签放在不同键里。
	Name  string
	First string
}

// upstreamConfigOption 是上游 `upgradeconfig` 返回的一个配置项。
//
// `QtyMin` / `QtyMax` 只对「范围型」配置项（`option_type` ∈ rangeTrafficOptionTypes）
// 有意义：那种模式的价格按「数量 × 单价」算，提交的是数量而不是子项 ID。
type upstreamConfigOption struct {
	ID           int64
	Field        string
	Name         string
	OptionType   int64
	CurrentSubID int64
	CurrentQty   int64
	CurrentLabel string
	QtyMin       int64
	QtyMax       int64
	Unit         string
	Sub          []upstreamConfigSub
}

// rangeTrafficOptionTypes 与旧系统 `ServiceTrafficPackageService::RANGE_OPTION_TYPES`
// **逐项一致**：这些 option_type 是「范围/滑块」型，提交的是数量。
//
// 两份必须同步：差一个类型就会把「数量型」配置项按「子项选择型」处理，
// 生成的 configoption 是错的，上游要么拒绝、要么按错误档位计费。
var rangeTrafficOptionTypes = map[int64]bool{
	4: true, 7: true, 9: true, 11: true, 14: true,
	15: true, 16: true, 17: true, 18: true, 19: true,
}

// isRange 报告该配置项是否按数量提交。
func (o *upstreamConfigOption) isRange() bool {
	return o != nil && rangeTrafficOptionTypes[o.OptionType]
}

// parseUpgradeConfigOptions 解析上游 `host` 下的 `options[]`。
//
// 字段名兼容两套：`id`/`oid`、`option_name`/`name`、`sub` 数组里的
// `option_name`/`version`/`option_name_first`（旧基座两个版本并存）。
// 任何一项缺 id 或 field 都**跳过该项**而不是整体失败：一个坏配置项
// 不该让整个流量包页面无法打开。
func parseUpgradeConfigOptions(raw json.RawMessage) []upstreamConfigOption {
	if len(raw) == 0 {
		return nil
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil
	}
	out := make([]upstreamConfigOption, 0, len(items))
	for _, item := range items {
		id := rawInt64(firstRaw(item, "id", "oid"))
		if id <= 0 {
			continue
		}
		opt := upstreamConfigOption{
			ID:           id,
			Field:        rawString(item["field"]),
			Name:         firstNonEmptyString(item["name"], item["option_name"]),
			OptionType:   rawInt64(item["option_type"]),
			CurrentSubID: rawInt64(item["current_sub_id"]),
			CurrentQty:   rawInt64(item["current_qty"]),
			CurrentLabel: firstNonEmptyString(item["current_label"], item["suboption_name"]),
			QtyMin:       rawInt64(item["qty_minimum"]),
			QtyMax:       rawInt64(item["qty_maximum"]),
			Unit:         rawString(item["unit"]),
		}
		if len(item["sub"]) > 0 {
			var subs []map[string]json.RawMessage
			if err := json.Unmarshal(item["sub"], &subs); err == nil {
				for _, s := range subs {
					subID := rawInt64(firstRaw(s, "id", "oid"))
					if subID <= 0 {
						continue
					}
					opt.Sub = append(opt.Sub, upstreamConfigSub{
						ID:    subID,
						Name:  firstNonEmptyString(s["version"], s["option_name"]),
						First: rawString(s["option_name_first"]),
					})
				}
			}
		}
		out = append(out, opt)
	}
	return out
}

// findTrafficOption 在一组配置项里找出「流量」那一项。
//
// 匹配顺序（与旧 `findTrafficPackageOption` 一致，不可颠倒）：
//  1. `field` 精确等于配置的 `option_field`（默认 `flow_limit`）——最可靠，
//     运营就是按字段名配置的；
//  2. `name` 含配置的关键字（默认「流量」）作为兜底，但**排除**
//     `field` 含 `traffic_bill` / `bill_type` 的项：那两个是「流量计费方式」，
//     不是「流量额度」，选错会把计费模式当容量卖。
//
// 模式开关（`allow_choice_mode` / `allow_quantity_mode`）在这里生效：
// 运营关掉某种模式时，对应类型的配置项不参与匹配。
func findTrafficOption(options []upstreamConfigOption, cfg *TrafficPackageConfig) *upstreamConfigOption {
	if cfg == nil {
		return nil
	}
	var keywordMatches []*upstreamConfigOption
	for i := range options {
		opt := &options[i]
		rangeOpt := opt.isRange()
		if (rangeOpt && !cfg.AllowQuantityMode) || (!rangeOpt && !cfg.AllowChoiceMode) {
			continue
		}
		if cfg.OptionField != "" && strings.EqualFold(strings.TrimSpace(opt.Field), cfg.OptionField) {
			return opt
		}
		if cfg.OptionKeyword != "" && strings.Contains(opt.Name, cfg.OptionKeyword) {
			keywordMatches = append(keywordMatches, opt)
		}
	}
	for _, opt := range keywordMatches {
		field := strings.ToLower(strings.TrimSpace(opt.Field))
		if strings.Contains(field, "traffic_bill") || strings.Contains(field, "bill_type") {
			continue
		}
		return opt
	}
	return nil
}

// buildConfigOption 生成提交给上游的 `configoption`。
//
//	范围型：{optionID: 数量}       （数量必须落在 [qty_min, qty_max]）
//	选择型：{optionID: 子项 ID}    （按子项文本里的容量值匹配）
//
// 第二个返回值 false 表示「该档位在这个配置项上不可售」——调用方应跳过
// 这一档，而不是报错（目录里配了上游没有的档位是配置漂移，不是请求错误）。
func buildConfigOption(opt *upstreamConfigOption, targetGB int64) (map[string]int64, bool) {
	if opt == nil || opt.ID <= 0 || targetGB <= 0 {
		return nil, false
	}
	key := strconv.FormatInt(opt.ID, 10)
	if opt.isRange() {
		minQty := opt.QtyMin
		if minQty < 1 {
			minQty = 1
		}
		maxQty := opt.QtyMax
		if maxQty < minQty {
			maxQty = minQty
		}
		if targetGB < minQty || targetGB > maxQty {
			return nil, false
		}
		return map[string]int64{key: targetGB}, true
	}
	for _, sub := range opt.Sub {
		candidate := sub.Name
		if candidate == "" {
			candidate = sub.First
		}
		if trafficRawValue(candidate) == targetGB {
			return map[string]int64{key: sub.ID}, true
		}
	}
	return nil, false
}

// trafficRawValue 从一段文本里读出容量（GB）。
//
//	"100"   → 100
//	"100G"  → 100
//	"1T"    → 1024   （旧系统同样把 T 按 1024 折算）
//	"不限"  → 0
func trafficRawValue(text string) int64 {
	s := strings.TrimSpace(text)
	if s == "" {
		return 0
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return nonNegativeInt64(f)
	}
	upper := strings.ToUpper(s)
	if idx := strings.Index(upper, "T"); idx > 0 {
		if f, err := strconv.ParseFloat(strings.TrimSpace(upper[:idx]), 64); err == nil {
			return nonNegativeInt64(f * 1024)
		}
	}
	if idx := strings.Index(upper, "G"); idx > 0 {
		if f, err := strconv.ParseFloat(strings.TrimSpace(upper[:idx]), 64); err == nil {
			return nonNegativeInt64(f)
		}
	}
	return 0
}

// nonNegativeInt64 四舍五入到整数并夹到 >= 0。
func nonNegativeInt64(f float64) int64 {
	if f <= 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return int64(math.Round(f))
}

// ── 上游报价金额 ───────────────────────────────────────────────────────

// upstreamAmountCents 从报价载荷里读出应付金额（分）。
//
// 候选键顺序与旧系统一致：`amount_total` → `total` → `subtotal`。
// 上游可能给数字也可能给字符串（PHP `number_format` 输出 4 位小数），
// 两种都认；超过 2 位小数时**按四舍五入到分**（与旧 `round($x, 2)` 同口径）。
//
// 币种：契约只支持 CNY（`currency` 常量），上游报价被视作人民币。
// 若上游显式给出**字符串**币种且不是 CNY，拒绝——把 USD 当 CNY 收是
// 账务事故。非字符串（数组/对象）的 `currency` 是 zjmf 的「可选币种表」，
// 不是本次报价的币种，忽略。
func upstreamAmountCents(payload map[string]json.RawMessage) (int64, error) {
	if cur, ok := payload["currency"]; ok {
		var s string
		if err := json.Unmarshal(cur, &s); err == nil {
			if c := strings.ToUpper(strings.TrimSpace(s)); c != "" && c != currencyCNY {
				return 0, fmt.Errorf("%w: 上游报价币种 %q 不受支持", plugincall.ErrUpstreamRejected, c)
			}
		}
	}
	for _, key := range []string{"amount_total", "total", "subtotal"} {
		raw, ok := payload[key]
		if !ok {
			continue
		}
		text, ok := numericText(raw)
		if !ok {
			continue
		}
		cents, err := decimalToCents(text)
		if err != nil {
			return 0, fmt.Errorf("%w: 上游报价金额无法解析", plugincall.ErrUpstreamUnavailable)
		}
		if cents <= 0 {
			return 0, fmt.Errorf("%w: 上游报价金额无效（%d 分）", plugincall.ErrUpstreamRejected, cents)
		}
		return cents, nil
	}
	return 0, fmt.Errorf("%w: 上游未返回有效的报价金额", plugincall.ErrUpstreamUnavailable)
}

// decimalToCents 把「元」的十进制文本精确换算为「分」，第 3 位小数四舍五入。
//
// 全程整数运算（不经 float64）：金额走 float 会在 0.1+0.2 这类值上丢失
// 精度，而那是**钱**。第 3 位及以后的处理：
//
//	"12.345"  → 1235（第 3 位 5 进位）
//	"12.344"  → 1234
//	"12.3400" → 1234（尾部 0 不影响）
//
// 与 `cmd/adapter` 的 `yuanToCents` 的差别：那个拒绝 >2 位小数（配置文件
// 写错要暴露），这个对上游报价宽容（上游普遍给 4 位），但**只在这里**
// 宽容，目录价仍走严格那条。
func decimalToCents(text string) (int64, error) {
	s := strings.TrimSpace(text)
	if s == "" {
		return 0, errors.New("金额为空")
	}
	neg := false
	switch s[0] {
	case '-':
		neg = true
		s = s[1:]
	case '+':
		s = s[1:]
	}
	intPart, fracPart, _ := strings.Cut(s, ".")
	if intPart == "" {
		intPart = "0"
	}
	for _, r := range intPart {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("金额 %q 含非数字字符", text)
		}
	}
	yuan, err := strconv.ParseInt(intPart, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("金额 %q 整数部分非法", text)
	}
	const maxYuan = (1<<63 - 1) / 100
	if yuan > maxYuan {
		return 0, fmt.Errorf("金额 %q 超出可表示范围", text)
	}
	// 取前两位小数作为「分」，第三位决定进位。
	padded := fracPart
	for len(padded) < 3 {
		padded += "0"
	}
	cents, err := strconv.ParseInt(padded[:2], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("金额 %q 小数部分非法", text)
	}
	if padded[2] >= '5' {
		cents++
	}
	total := yuan*100 + cents
	if neg {
		total = -total
	}
	return total, nil
}

// ── 小工具 ─────────────────────────────────────────────────────────────

// firstRaw 返回第一个存在且非空的键。
func firstRaw(m map[string]json.RawMessage, keys ...string) json.RawMessage {
	for _, k := range keys {
		if raw, ok := m[k]; ok && len(raw) > 0 && string(raw) != "null" {
			return raw
		}
	}
	return nil
}

// rawString 把 JSON 字符串读出来（非字符串返回空串）。
func rawString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return strings.TrimSpace(s)
}

// rawInt64 把 JSON 数字/数字字符串读成 int64（失败返回 0）。
func rawInt64(raw json.RawMessage) int64 {
	n, ok := numericInt(raw)
	if !ok {
		return 0
	}
	return n
}

// firstNonEmptyString 返回第一个非空字符串。
func firstNonEmptyString(values ...json.RawMessage) string {
	for _, raw := range values {
		if s := rawString(raw); s != "" {
			return s
		}
	}
	return ""
}
