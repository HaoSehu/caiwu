// verifier.go —— 实名回调的验签契约与显式拒绝桩。
//
// # 契约形状为什么是「原始报文 + 请求头」
//
// 验签依赖服务商签名时的**确切字节**。任何重编码（JSON 反序列化后再序列化、
// 表单重新排序）都会让合法签名变成非法。因此 `Verify` 收 `[]byte` 而不是
// 解析后的结构体。
//
// # 为什么需要 RequestContext
//
// 旧实现的插件契约要 method / path / headers / raw_body（见
// `PluginVerificationDriver::verifyCallback`）。保留这四个字段让适配器既能
// 实现纯 HMAC，也能把调用转发给插件桥，不必回来改本接口。
package webhooks

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// MaxCallbackBodyBytes 是回调报文的大小上限。
//
// 1 MiB：实名回跳报文是表单/JSON 的小体积载荷。设上限是因为这是**公开入口**
// ——不限长度的读取等于把内存暴露给任何人，而验签发生在读完报文之后，
// 来不及拦截超大请求。与 `billing.maxCallbackBodyBytes` 同一口径。
const MaxCallbackBodyBytes = 1 << 20

// RequestContext 是验签所需的请求元信息。
type RequestContext struct {
	// Method 是 HTTP 方法（服务商可能区分 GET 回跳与 POST 通知）。
	Method string
	// Path 是回调路径（不含 query；签名可能覆盖它）。
	Path string
	// Header 是请求头（可能含 `X-Signature` / `X-Timestamp` / `X-Nonce`）。
	Header http.Header
}

// SignatureVerifier 是「验证一次回调的签名」的能力（由装配层注入）。
//
// 实现方必须遵守：
//
//   - **不得**在错误信息里回显报文、签名或密钥（错误会进 401 的 cause 日志）；
//   - 验签通过返回 nil；失败返回**任意** error，本层统一映射成 401
//     （不区分「缺签名」「签名错」「时间戳过期」——那是给攻击者的信息）；
//   - 需要防重放时，实现方在**自己的存储**里做 nonce 去重（本包不持有存储，
//     见 doc.go 的「没有任何写路径」）。
type SignatureVerifier interface {
	Verify(ctx context.Context, rc *RequestContext, body []byte) error
}

// UnconfiguredVerifier 是未接入真实验签时的**显式拒绝桩**。
//
// **永远返回错误**：没有验签能力就没有回调处理能力，两者不可分割。
// 与 `billing.UnconfiguredCallbackVerifier` 同一裁决（fail-closed 桩）。
type UnconfiguredVerifier struct {
	// Reason 追加到 501 的 detail 后面（说明缺什么）。
	Reason string
}

// 编译期断言：桩满足验签契约。
var _ SignatureVerifier = UnconfiguredVerifier{}

// ErrVerifierNotConfigured 是「验签器未装配」的哨兵。
//
// 与「签名不匹配」严格分开：本层据此回 **501**（能力没做）而不是 401
// （你签名错了）。把两者混成 401 会让服务商去查自己的密钥，而真正的原因是我方
// 没有验签实现——一个注定查不出来的方向。
var ErrVerifierNotConfigured = errors.New("webhooks: 验签器未配置")

// Verify 恒返回 ErrVerifierNotConfigured（包装了 Reason）。
func (v UnconfiguredVerifier) Verify(context.Context, *RequestContext, []byte) error {
	reason := strings.TrimSpace(v.Reason)
	if reason == "" {
		reason = "缺少服务商公钥与签名算法实现"
	}
	return fmt.Errorf("%w: %s", ErrVerifierNotConfigured, reason)
}
