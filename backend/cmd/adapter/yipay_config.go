package adapter

// 易支付插件配置的加载器：把 `plugin_integration_plugins` +
// `plugin_integration_plugin_configs` + `platform_secrets` 三张表里的
// 易支付配置拼成 `YipayConfig`。
//
// # 为什么与支付宝读环境变量不同
//
// 支付宝直连的凭据在 `PAYMENT_ALIPAY_*` 环境变量里；易支付的商户号、密钥、
// 私钥属于**插件配置**（旧库后台「插件管理」里填的那份），落库在：
//
//   - 非敏感项（merchant_id / api_endpoint / sign_type / payment_types / enabled）
//     → `plugin_integration_plugin_configs.config_json`；
//   - 凭据（merchant_key / merchant_private_key / platform_public_key）
//     → `platform_secrets` 的整块 JSON 密文（`owner_kind='plugin'`，
//       `secret_name='credentials'`，由 `PluginSecretRepo` 解密）。
//
// # 为什么在这里读而不是在域层
//
// `internal/billing` 不 import plugin 域，也不得依赖 `database/sql`。
// 跨域读取属于 `cmd/adapter` 的职责（与 `PluginRechargeChannelRepo` 同一口径）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// yipayPluginKey 是易支付插件的 `plugin_key`。
//
// 旧库 `plugins/gateways/yi_pay/config.php` 的 `info.key` 就是 `yipay`；
// 目录名 `yi_pay` 是 slug，二者不同，按 key 匹配（契约枚举用的也是 key）。
const yipayPluginKey = "yipay"

// YipayConfigSource 从插件表读取易支付配置。
type YipayConfigSource struct {
	db      *sql.DB
	secrets *PluginSecretRepo
}

// NewYipayConfigSource 构造。
//
// `db` 与 `secrets` 都必须非 nil：前者查非敏感配置，后者解凭据。
// 缺任何一个都意味着「读不全」，宁可让装配失败也不要半套配置。
func NewYipayConfigSource(db *sql.DB, secrets *PluginSecretRepo) (*YipayConfigSource, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（易支付配置无处读取）")
	}
	if secrets == nil {
		return nil, errors.New("adapter: PluginSecretRepo 不能为 nil（易支付凭据无法解密）")
	}
	return &YipayConfigSource{db: db, secrets: secrets}, nil
}

// yipayPluginRowSQL 取已启用的易支付插件与非敏感配置。
//
// 只认 `domain='payment' AND plugin_key='yipay' AND status=1`：
// 停用的插件不该被当成交付渠道（与服务层 `EnabledChannels` 同口径）。
// `LEFT JOIN` 而非 `JOIN`：插件已登记但从未保存过配置是合法状态，
// 此时 `config_json` 为 NULL，仍应返回「装了但没配」而不是查不到。
const yipayPluginRowSQL = `
SELECT p.id, p.name, c.config_json
FROM plugin_integration_plugins p
LEFT JOIN plugin_integration_plugin_configs c ON c.plugin_id = p.id
WHERE p.domain = 'payment' AND p.plugin_key = ? AND p.status = 1
LIMIT 1`

// yipayPluginConfig 是从库里读到的原始配置（未归一）。
type yipayPluginConfig struct {
	// PluginID 是插件主键（用于取凭据）。
	PluginID uint64
	// PluginName 是插件展示名（管理端维度，不用于收银台）。
	PluginName string
	// NonSecret 是 `config_json` 解出来的键值。
	NonSecret map[string]any
	// Secret 是解密后的凭据 JSON 解出来的键值（可能为空）。
	Secret map[string]any
}

// Load 读取易支付配置。
//
// 返回值语义：
//   - `(nil, nil)`：插件未安装或未启用 —— 这是**正常状态**（部署可以不接支付），
//     调用方据此决定是否装配网关，而不是当成错误；
//   - `(cfg, nil)`：读到配置（可能不完整，由 `YipayConfig.Ready()` 判定）；
//   - `(nil, err)`：存储故障或凭据解密失败 —— 必须上抛，不能降级成「未配置」
//     （那样会把配置问题伪装成「没装插件」，排查方向完全错）。
func (s *YipayConfigSource) Load(ctx context.Context) (*yipayPluginConfig, error) {
	if s == nil || s.db == nil || s.secrets == nil {
		return nil, errors.New("adapter: 易支付配置源未初始化")
	}

	var (
		pluginID   uint64
		pluginName sql.NullString
		rawConfig  []byte
	)
	err := s.db.QueryRowContext(ctx, yipayPluginRowSQL, yipayPluginKey).
		Scan(&pluginID, &pluginName, &rawConfig)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("adapter: 查询易支付插件失败: %w", err)
	}

	out := &yipayPluginConfig{
		PluginID:   pluginID,
		PluginName: pluginName.String,
		NonSecret:  map[string]any{},
		Secret:     map[string]any{},
	}
	if len(rawConfig) > 0 {
		if derr := json.Unmarshal(rawConfig, &out.NonSecret); derr != nil {
			return nil, fmt.Errorf("adapter: 易支付 config_json 解析失败（插件 %d）: %w", pluginID, derr)
		}
	}

	secretRaw, serr := s.secrets.Resolve(ctx, pluginID)
	if serr != nil {
		// 解密失败必须上抛：降级成「没配凭据」会让下单在网关处 400，
		// 而真实原因是密钥环（APP_KEY）不对。
		return nil, fmt.Errorf("adapter: 读取易支付凭据失败（插件 %d）: %w", pluginID, serr)
	}
	if strings.TrimSpace(secretRaw) != "" {
		if derr := json.Unmarshal([]byte(secretRaw), &out.Secret); derr != nil {
			return nil, fmt.Errorf("adapter: 易支付凭据不是合法 JSON（插件 %d）: %w", pluginID, derr)
		}
	}
	return out, nil
}

// ToYipayConfig 把原始配置翻译成客户端所需的 `YipayConfig`。
//
// `notifyURL` 由装配层用 `PAYMENT_CALLBACK_BASE_URL` 拼好传入：
// 回调地址是部署事实（对外域名），不属于插件配置。
func (c *yipayPluginConfig) ToYipayConfig(notifyURL, returnURL string) YipayConfig {
	if c == nil {
		return YipayConfig{}
	}
	pick := func(keys ...string) string {
		// 先看凭据，再看非敏感配置：凭据里的同名键优先（旧库把密钥放在 secret 侧）。
		for _, k := range keys {
			if v, ok := c.Secret[k]; ok {
				if s := strings.TrimSpace(anyToString(v)); s != "" {
					return s
				}
			}
		}
		for _, k := range keys {
			if v, ok := c.NonSecret[k]; ok {
				if s := strings.TrimSpace(anyToString(v)); s != "" {
					return s
				}
			}
		}
		return ""
	}
	return YipayConfig{
		MerchantID:         pick("merchant_id", "pid"),
		APIEndpoint:        pick("api_endpoint", "api_base_url", "endpoint"),
		SignType:           pick("sign_type"),
		MerchantKey:        pick("merchant_key", "key"),
		MerchantPrivateKey: pick("merchant_private_key", "private_key"),
		PlatformPublicKey:  pick("platform_public_key", "public_key"),
		NotifyURL:          strings.TrimSpace(notifyURL),
		ReturnURL:          strings.TrimSpace(returnURL),
		SiteName:           pick("site_name", "sitename"),
	}
}

// PaymentTypes 返回易支付已启用的支付方式（alipay / wxpay）。
//
// 用于渠道投影：同一插件下可同时开支付宝与微信两个渠道。
// 空值回落到 `['alipay']`（与旧库 `resolvePaymentTypes` 一致）。
func (c *yipayPluginConfig) PaymentTypes() []string {
	if c == nil {
		return nil
	}
	raw, ok := c.NonSecret["payment_types"]
	if !ok {
		return []string{"alipay"}
	}
	out := make([]string, 0, 2)
	seen := map[string]bool{}
	for _, t := range anyToStringSlice(raw) {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" || seen[t] {
			continue
		}
		// 只接受易支付实际支持的两种渠道，其它值视为脏数据丢弃。
		if t != "alipay" && t != "wxpay" {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	if len(out) == 0 {
		return []string{"alipay"}
	}
	return out
}

// Enabled 报告插件配置里的 `enabled` 开关是否为真。
//
// 插件表 `status=1` 已保证「启用」，但旧库还有一层 `config.enabled`：
// 运营可能在保持插件启用的同时关掉这个渠道。两者都真才发单。
func (c *yipayPluginConfig) Enabled() bool {
	if c == nil {
		return false
	}
	v, ok := c.NonSecret["enabled"]
	if !ok {
		return true // 缺省视为启用（与旧库 `configBool('enabled', true)` 一致）
	}
	return anyToBool(v)
}

// ── 类型转换小工具 ────────────────────────────────────────────────────────

func anyToString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case float64:
		return trimFloatSuffix(t)
	case bool:
		if t {
			return "true"
		}
		return "false"
	default:
		return fmt.Sprint(t)
	}
}

// trimFloatSuffix 把 JSON 数字转成「整数不带 .0」的文本。
//
// JSON 里的数字统一解成 float64，`1` 会变成 `1.0`；直接 fmt 会让
// sign_type 之类的枚举值带上小数点，与网关口径对不上。
func trimFloatSuffix(f float64) string {
	if f == float64(int64(f)) {
		return fmt.Sprintf("%d", int64(f))
	}
	return fmt.Sprintf("%v", f)
}

func anyToBool(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "1", "true", "yes", "on":
			return true
		}
		return false
	case float64:
		return t != 0
	default:
		return false
	}
}

// anyToStringSlice 把 JSON 解出来的数组/逗号串转成字符串切片。
//
// 旧库 `payment_types` 是 checkbox，可能存成数组、JSON 串或逗号分隔串；
// 三种都要接受，否则「运营配了两个渠道，系统只认一个」。
func anyToStringSlice(v any) []string {
	switch t := v.(type) {
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			out = append(out, anyToString(item))
		}
		return out
	case []string:
		return t
	case string:
		trimmed := strings.TrimSpace(t)
		if strings.HasPrefix(trimmed, "[") {
			var arr []any
			if err := json.Unmarshal([]byte(trimmed), &arr); err == nil {
				return anyToStringSlice(arr)
			}
			return nil
		}
		if trimmed == "" {
			return nil
		}
		parts := strings.Split(trimmed, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			out = append(out, p)
		}
		return out
	default:
		return nil
	}
}

// 编译期断言：本文件产出的配置必须能被客户端直接消费。
var _ = func(c *yipayPluginConfig) YipayConfig { return c.ToYipayConfig("", "") }
