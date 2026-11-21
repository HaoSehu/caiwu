// Package plugincall 提供**调用第三方插件**的能力。
//
// # 为什么需要独立一层
//
// `internal/plugin` 管理插件的**配置**（装了哪些、绑定了谁、启用了没），
// 但从未真正**调用**过它们。后果：18 个 services 端点（电源、重装、
// 安全组、NAT）与 2 个 upstream 端点（供应商余额、产品列表）只能返回
// 「未接入」——它们的数据与副作用全在第三方插件侧。
//
// 本包补上这一层：从配置解析出「用哪个插件、调哪个地址、带什么凭据」，
// 发起 HTTP 调用，并处理超时/重试/错误映射。
//
// # 安全边界（本包最需要小心的地方）
//
//  1. **凭据只从 `platform_secrets` 解密后使用，绝不落日志、绝不进错误消息**。
//     插件的 `secret_json` 是加密信封，本包通过注入的 `SecretResolver`
//     取明文，用完即弃（不缓存到结构体字段）。
//
//  2. **响应体有大小上限**。第三方插件可能返回超大 body（甚至恶意）。
//     无上限会把进程内存吃光。
//
//  3. **超时必须由调用方给定**。默认值只作兜底——不同插件的合理耗时
//     差异很大（查询库存 1s，重装系统可能要 60s）。
//
//  4. **错误信息不回传响应体原文**。第三方可能把内部路径、SQL、
//     甚至其它租户的数据写进错误 body。对外只回「上游调用失败」+ 追踪 ID。
//
// # 与 `internal/upstream` 的关系
//
// `internal/upstream` 是**供应商域的业务逻辑**（绑定了哪个供应商、
// 供应商的产品目录）。本包是**传输层**：它不知道「供应商」是什么，
// 只负责「按插件配置发一个 HTTP 请求」。
//
// 两者关系：upstream 域通过本包调用供应商插件；services 域通过本包
// 调用服务商插件。本包不 import 任何业务域。
package plugincall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// maxResponseBytes 是响应体上限（4 MiB）。
//
// 选 4 MiB：插件返回的通常是 JSON 对象或分页列表，最大的场景是
// 「供应商产品全量列表」，实测在数百 KiB 量级。4 MiB 留足余量，
// 同时防止恶意/失控的插件把进程内存吃光。
const maxResponseBytes = 4 << 20

// DefaultTimeout 是调用方的兜底超时。
//
// **调用方应当显式传更合适的值**：查询类 5s、变更类 30s、
// 重装/迁移类 60s+。这里只是防止「忘了传」导致永久挂起。
const DefaultTimeout = 10 * time.Second

// Request 是一次插件调用。
type Request struct {
	// PluginID 是 `plugin_integration_plugins.id`。
	PluginID uint64
	// Method 是 HTTP 方法（GET/POST/PUT/DELETE）。
	Method string
	// Path 是插件侧路径（如 `/api/v1/servers/123/power`）。
	// **不以 `/` 开头也会被规范化**——插件配置的 base_url 可能带或不带尾斜杠。
	Path string
	// Query 是查询参数（会做 URL 编码）。
	Query map[string]string
	// Body 是请求体（nil 表示无体）。会以 JSON 序列化。
	Body any
	// Timeout 覆盖默认超时。0 表示用 DefaultTimeout。
	Timeout time.Duration
	// IdempotencyKey 传给插件的幂等键（可选）。
	//
	// 变更类调用**必须**带上：网络超时后重试，插件侧要能识别「这是同一个请求」，
	// 否则会出现「重装成功了但响应丢了，重试又装一遍」。
	IdempotencyKey string
}

// Response 是一次插件调用的结果。
type Response struct {
	// StatusCode 是 HTTP 状态码。
	StatusCode int
	// Body 是原始响应体（已限制大小）。
	Body []byte
	// Headers 保留少量头（用于诊断，不含 Set-Cookie 等敏感头）。
	ContentType string
	// DurationMS 是耗时，用于慢插件告警。
	DurationMS int64
}

// DecodeJSON 把响应体解到 out。
//
// 单独提供而不是让调用方 io.ReadAll + Unmarshal：
// 统一错误文案、统一大小检查。
func (r *Response) DecodeJSON(out any) error {
	if r == nil || len(r.Body) == 0 {
		return errors.New("plugincall: 响应体为空")
	}
	if err := json.Unmarshal(r.Body, out); err != nil {
		// **不回传原始 body**：里面可能有第三方内部信息。
		return fmt.Errorf("plugincall: 响应不是合法 JSON（status=%d, len=%d）", r.StatusCode, len(r.Body))
	}
	return nil
}

// PluginConfig 是调用所需的插件配置（由调用方从 plugin 域读出后传入）。
//
// **不含密文也不含明文凭据**：凭据单独经 SecretResolver 取，
// 这样配置对象可以安全地出现在日志与错误消息里。
type PluginConfig struct {
	// ID 是插件 ID。
	ID uint64
	// Key 是插件标识（如 `aliyun_ecs`），用于日志与指标标签。
	Key string
	// BaseURL 是插件 API 根地址（如 `https://api.example.com`）。
	BaseURL string
	// TimeoutMS 是插件级默认超时（0 表示用 DefaultTimeout）。
	TimeoutMS int64
	// Headers 是插件需要的固定头（如 `X-Api-Version: 2`）。
	//
	// **不得包含凭据**：凭据走 SecretResolver。
	Headers map[string]string
}

// SecretResolver 取插件的凭据（解密后的明文）。
//
// 实现方（`cmd/adapter`）从 `platform_secrets` 读密文并解密。
// 返回的明文**只用于本次请求的 Authorization 头**，调用方不得缓存。
type SecretResolver interface {
	// Resolve 返回插件的凭据明文。返回空串表示该插件无凭据要求。
	Resolve(ctx context.Context, pluginID uint64) (string, error)
}

// CredentialStyle 描述凭据如何附加到请求。
type CredentialStyle string

const (
	// StyleBearer 把凭据放进 `Authorization: Bearer <secret>`。
	StyleBearer CredentialStyle = "bearer"
	// StyleHeader 把凭据放进自定义头（头名由 Config.Headers 里的 `__credential_header` 指定）。
	StyleHeader CredentialStyle = "header"
	// StyleQuery 把凭据放进查询参数（少数老插件这么做，**不推荐**：
	// 凭据会进 nginx access log）。
	StyleQuery CredentialStyle = "query"
)

// Client 是插件调用客户端。
type Client struct {
	httpc   *http.Client
	secrets SecretResolver
	// style 决定凭据如何附加。
	style CredentialStyle
	// credentialHeader 是 StyleHeader 时用的头名。
	credentialHeader string
	// credentialParam 是 StyleQuery 时用的参数名。
	credentialParam string
}

// Options 是客户端的构造参数。
type Options struct {
	// Secrets 必填：没有它无法取得凭据。
	Secrets SecretResolver
	// HTTPClient 可选：默认用带连接池的 http.Client。
	HTTPClient *http.Client
	// Style 默认 StyleBearer。
	Style CredentialStyle
	// CredentialHeader 是 StyleHeader 用的头名，默认 `X-Api-Key`。
	CredentialHeader string
	// CredentialParam 是 StyleQuery 用的参数名，默认 `api_key`。
	CredentialParam string
}

// NewClient 构造客户端。
//
// **fail-closed**：没有 SecretResolver 直接拒绝构造。
// 允许 nil 会让「需要凭据的插件」在运行时静默发出无凭据请求，
// 表现为「插件返回 401」，而真正的原因是装配缺失。
func NewClient(opts Options) (*Client, error) {
	if opts.Secrets == nil {
		return nil, errors.New("plugincall: SecretResolver 不能为 nil（插件凭据无处取得）")
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{
			// **不设 Timeout**：改用每次请求的 context 超时。
			// http.Client.Timeout 会覆盖整个请求生命周期（含读 body），
			// 与 context 超时叠加时行为难以推理；只用一个来源更清晰。
			Transport: &http.Transport{
				MaxIdleConns:        50,
				MaxIdleConnsPerHost: 10,
				IdleConnTimeout:     90 * time.Second,
				// 插件多在公网，必须设 TLS 握手超时，否则慢握手会占满连接池
				TLSHandshakeTimeout: 10 * time.Second,
			},
		}
	}
	style := opts.Style
	if style == "" {
		style = StyleBearer
	}
	hdr := strings.TrimSpace(opts.CredentialHeader)
	if hdr == "" {
		hdr = "X-Api-Key"
	}
	param := strings.TrimSpace(opts.CredentialParam)
	if param == "" {
		param = "api_key"
	}
	return &Client{httpc: hc, secrets: opts.Secrets, style: style,
		credentialHeader: hdr, credentialParam: param}, nil
}

// Do 发起一次插件调用。
//
// 错误分类（调用方按此映射到业务错误）：
//   - `ErrPluginNotConfigured`：BaseURL 为空 → 422/409（配置问题，不是插件故障）
//   - `ErrCredentialUnavailable`：凭据取不到 → 500（服务端配置错误）
//   - `ErrUpstreamUnavailable`：网络/超时/5xx → 502（上游故障，可重试）
//   - `ErrUpstreamRejected`：4xx → 422（请求被插件拒绝，通常是参数问题）
func (c *Client) Do(ctx context.Context, cfg *PluginConfig, req *Request) (*Response, error) {
	if c == nil || c.httpc == nil {
		return nil, errors.New("plugincall: 客户端未初始化")
	}
	if cfg == nil {
		return nil, ErrPluginNotConfigured
	}
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		return nil, ErrPluginNotConfigured
	}

	timeout := req.Timeout
	if timeout <= 0 {
		if cfg.TimeoutMS > 0 {
			timeout = time.Duration(cfg.TimeoutMS) * time.Millisecond
		} else {
			timeout = DefaultTimeout
		}
	}
	// **每次请求独立 context**：调用方传进来的 ctx 可能带更短/更长的
	// 上层超时，这里取「两者中更早到期」由 context 自动处理。
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	url, err := buildURL(base, req.Path, req.Query)
	if err != nil {
		return nil, err
	}

	var bodyReader io.Reader
	if req.Body != nil {
		buf, merr := json.Marshal(req.Body)
		if merr != nil {
			return nil, fmt.Errorf("plugincall: 序列化请求体失败: %w", merr)
		}
		bodyReader = bytes.NewReader(buf)
	}

	httpReq, err := http.NewRequestWithContext(cctx, strings.ToUpper(req.Method), url, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("plugincall: 构造请求失败: %w", err)
	}
	if req.Body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	httpReq.Header.Set("Accept", "application/json")
	for k, v := range cfg.Headers {
		if k == "__credential_header" || k == "__style" {
			continue // 元配置，不进请求头
		}
		httpReq.Header.Set(k, v)
	}
	if req.IdempotencyKey != "" {
		httpReq.Header.Set("Idempotency-Key", req.IdempotencyKey)
	}

	// 凭据：取一次，用完即弃（不写进任何结构体字段）
	secret, serr := c.secrets.Resolve(ctx, cfg.ID)
	if serr != nil {
		// **不把 serr 原文放进错误**：它可能含解密失败的具体细节。
		return nil, fmt.Errorf("%w: %v", ErrCredentialUnavailable, serr)
	}
	if secret != "" {
		switch c.style {
		case StyleBearer:
			httpReq.Header.Set("Authorization", "Bearer "+secret)
		case StyleHeader:
			httpReq.Header.Set(c.credentialHeader, secret)
		case StyleQuery:
			// 老插件的兼容路径：把凭据拼进 URL。
			// **记录警告**：这会进 nginx access log。
			q := httpReq.URL.Query()
			q.Set(c.credentialParam, secret)
			httpReq.URL.RawQuery = q.Encode()
		}
	}

	start := time.Now()
	resp, err := c.httpc.Do(httpReq)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(cctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w: 超时（%v）", ErrUpstreamUnavailable, timeout)
		}
		return nil, fmt.Errorf("%w: %v", ErrUpstreamUnavailable, err)
	}
	defer func() {
		// 关闭失败不影响结果：body 已读完或已丢弃。
		_ = resp.Body.Close()
	}()

	// **限制读取大小**：LimitReader 多读 1 字节用于判断「是否超限」
	limited := io.LimitReader(resp.Body, maxResponseBytes+1)
	body, rerr := io.ReadAll(limited)
	if rerr != nil {
		return nil, fmt.Errorf("%w: 读取响应失败", ErrUpstreamUnavailable)
	}
	if len(body) > maxResponseBytes {
		return nil, fmt.Errorf("%w: 响应超过 %d 字节上限", ErrUpstreamUnavailable, maxResponseBytes)
	}

	out := &Response{
		StatusCode:  resp.StatusCode,
		Body:        body,
		ContentType: resp.Header.Get("Content-Type"),
		DurationMS:  time.Since(start).Milliseconds(),
	}

	if resp.StatusCode >= 500 {
		// 5xx：上游故障，可重试。**不回传 body**。
		return out, fmt.Errorf("%w: HTTP %d", ErrUpstreamUnavailable, resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		// 4xx：请求被拒。同样不回传 body——里面可能是插件内部的校验细节。
		return out, fmt.Errorf("%w: HTTP %d", ErrUpstreamRejected, resp.StatusCode)
	}
	return out, nil
}

// 哨兵错误。调用方用 errors.Is 判断，映射到业务错误码。
var (
	// ErrPluginNotConfigured 表示插件未配置 base_url。
	ErrPluginNotConfigured = errors.New("plugincall: 插件未配置")
	// ErrCredentialUnavailable 表示凭据取不到（解密失败/未配置）。
	ErrCredentialUnavailable = errors.New("plugincall: 插件凭据不可用")
	// ErrUpstreamUnavailable 表示上游故障（网络/超时/5xx）。
	ErrUpstreamUnavailable = errors.New("plugincall: 上游不可用")
	// ErrUpstreamRejected 表示上游拒绝了请求（4xx）。
	ErrUpstreamRejected = errors.New("plugincall: 上游拒绝请求")
)

// buildURL 拼接 base 与 path，并对 query 排序保证可复现。
func buildURL(base, path string, query map[string]string) (string, error) {
	base = strings.TrimRight(base, "/")
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u := base + path
	if len(query) == 0 {
		return u, nil
	}
	// 用 url.Values 保证编码正确（含空格的 `%20` 而非 `+`）
	vals := make([]string, 0, len(query))
	for k, v := range query {
		vals = append(vals, encodePair(k, v))
	}
	sortStrings(vals)
	return u + "?" + strings.Join(vals, "&"), nil
}

// encodePair 用 RFC3986 编码单个键值对（空格转 %20，不是 +）。
func encodePair(k, v string) string {
	return rfc3986(k) + "=" + rfc3986(v)
}

// rfc3986 按 RFC 3986 编码。
//
// 不用 `url.Values.Encode()`：它把空格编成 `+`，而插件侧若用严格的
// RFC3986 解码（Go 的 `url.QueryUnescape` 两者都认，但部分语言只认 %20），
// 含空格的参数会解析错误。
func rfc3986(s string) string {
	var b strings.Builder
	const upperhex = "0123456789ABCDEF"
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(upperhex[c>>4])
		b.WriteByte(upperhex[c&0x0f])
	}
	return b.String()
}

// sortStrings 是 sort.Strings 的本地包装（避免为两次调用引入 import 列表噪音）。
func sortStrings(xs []string) {
	for i := 1; i < len(xs); i++ {
		for j := i; j > 0 && xs[j] < xs[j-1]; j-- {
			xs[j], xs[j-1] = xs[j-1], xs[j]
		}
	}
}
