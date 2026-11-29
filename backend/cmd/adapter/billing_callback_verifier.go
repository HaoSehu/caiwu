package adapter

// 支付回调的验签器占位实现。
//
// # 为什么是「显式拒绝」而不是「暂时放行」
//
// `billing.CallbackVerifier` 的真实实现需要对支付宝/微信的签名算法与密钥，
// 这些在 Go 侧尚未落地。此时若挂一个「总是通过」的验签器，等于对外宣称
// 「任何伪造回调都会被接受」——攻击者可以凭空把任意账单标记为已付。
//
// 项目在退款权益回收上用同样的裁决（fail-closed 桩，见 routes.go 文件头）：
// **回收不了权益就拒绝退款**；这里是 **验不了签就拒绝回调**。
//
// # 接线方式
//
// 把本类型注入 `billing.NewCallbackService`。真实实现到位后替换构造即可，
// 调用方（`billing.CallbackService`）无需改动。
//
// 网关侧的表现：每次回调都会收到 5xx 并按其退避策略重试，日志里能看到
// 「验签器未配置」——这是正确的暴露方式，而不是静默接受。

import (
	"context"
	"fmt"
	"net/http"

	"caiwu/reconstruction/internal/billing"
)

// UnconfiguredCallbackVerifier 是未接入真实网关时的验签器。
//
// **永远返回错误**：没有验签能力就没有回调处理能力，两者不可分割。
type UnconfiguredCallbackVerifier struct{}

// 编译期断言：必须满足 billing 的验签契约。
var _ billing.CallbackVerifier = UnconfiguredCallbackVerifier{}

// Verify 恒返回错误。
//
// 错误包装 `billing.ErrCallbackUnavailable`：HTTP 层据此回 5xx（网关重试），
// 与「签名不通过」的 401 区分。错误信息会进审计记录（`CallbackRecord.Reason`），
// 因此要说清是「未配置」而不是「验签失败」——否则运维会去查签名算法，
// 而实际是没接线。
func (UnconfiguredCallbackVerifier) Verify(_ context.Context, channel billing.PaymentChannel, _ http.Header, _ []byte) error {
	return fmt.Errorf("%w: 通道 %s 缺网关公钥与签名算法实现，拒绝所有回调（fail-closed）",
		billing.ErrCallbackUnavailable, channel)
}
