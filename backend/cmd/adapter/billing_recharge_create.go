package adapter

// 充值创建的幂等与支付单读取适配器。
//
// # 为什么复用 finance 的幂等表
//
// `billing.RechargeIdempotency` 的语义（Begin 原子占用 / 同键同摘要视为重放 /
// 同键异摘要 409 / Succeed 记终态 / Fail 释放）与 `finance.OperationService`
// 完全一致。再建一张 `billing_recharge_idempotency` 表意味着两套幂等状态、
// 两套清理策略、两处会漂移的过期判断。
//
// 因此本适配器把 billing 的接口桥到 finance 的实现上——**只做类型转换，
// 不复制语义**。这与 `ReferralLedgerBridge` 同一做法。
//
// # 为什么 PaymentReader 也是桥接
//
// `billing.RechargePaymentReader.GetByID` 与 `billing.PaymentRepository.GetByID`
// 签名相同（后者是超集）。直接转发即可，不写第二个查询。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/finance"
)

// rechargeIdempotencyScope 是充值创建在 `finance_operations` 里的作用域。
//
// 与支付、退款等其它资金操作分开：同一 Idempotency-Key 打在不同作用域上
// 不构成重放（它们是不同的操作）。
const rechargeIdempotencyScope = "billing.recharge.create"

// RechargeIdempotencyBridge 把 `finance.OperationService` 桥成
// `billing.RechargeIdempotency`。
type RechargeIdempotencyBridge struct {
	ops *finance.OperationService
}

// NewRechargeIdempotencyBridge 构造；nil 服务直接拒绝（fail-closed）。
func NewRechargeIdempotencyBridge(ops *finance.OperationService) (*RechargeIdempotencyBridge, error) {
	if ops == nil {
		return nil, errors.New("adapter: finance.OperationService 不能为 nil（充值幂等外壳缺失）")
	}
	return &RechargeIdempotencyBridge{ops: ops}, nil
}

var _ billing.RechargeIdempotency = (*RechargeIdempotencyBridge)(nil)

// Begin 占用幂等键。
//
// 返回的 `replay` 是「上次成功的结果」：从 `ResultJSON` 解出账单与支付单 ID。
// **不存 pay_url**（见 `billing.RechargeReplay` 的注释：收银台链接往往带
// 一次性参数，回放一个已失效的链接比返回空更糟）。
func (b *RechargeIdempotencyBridge) Begin(ctx context.Context, key string, payload []byte, userID uint64) (uint64, *billing.RechargeReplay, error) {
	if b == nil || b.ops == nil {
		return 0, nil, errors.New("adapter: 充值幂等桥接未初始化")
	}
	res, err := b.ops.Begin(ctx, &finance.Operation{
		Scope:       rechargeIdempotencyScope,
		ActorType:   "client",
		ActorID:     userID,
		RequestKey:  key,
		RequestHash: finance.HashRequest(rechargeIdempotencyScope, payload),
		Status:      finance.OpProcessing,
	})
	if err != nil {
		return 0, nil, err
	}
	if res.Replay == nil {
		return res.ID, nil, nil
	}
	// 重放：解析上次的终态结果。
	var stored struct {
		InvoiceID uint64 `json:"invoice_id"`
		PaymentID uint64 `json:"payment_id"`
	}
	if len(res.Replay.ResultJSON) > 0 {
		if uerr := json.Unmarshal(res.Replay.ResultJSON, &stored); uerr != nil {
			// 终态结果损坏：不能假装成功让客户端拿到空的 invoice_id。
			return 0, nil, fmt.Errorf("adapter: 充值幂等终态结果无法解析: %w", uerr)
		}
	}
	return res.ID, &billing.RechargeReplay{
		InvoiceID: stored.InvoiceID,
		PaymentID: stored.PaymentID,
	}, nil
}

// Succeed 记幂等终态。
func (b *RechargeIdempotencyBridge) Succeed(ctx context.Context, token uint64, replay *billing.RechargeReplay) error {
	if b == nil || b.ops == nil {
		return errors.New("adapter: 充值幂等桥接未初始化")
	}
	var payload []byte
	if replay != nil {
		encoded, err := json.Marshal(struct {
			InvoiceID uint64 `json:"invoice_id"`
			PaymentID uint64 `json:"payment_id"`
		}{InvoiceID: replay.InvoiceID, PaymentID: replay.PaymentID})
		if err != nil {
			return fmt.Errorf("adapter: 编码充值幂等结果失败: %w", err)
		}
		payload = encoded
	}
	return b.ops.Succeed(ctx, token, payload)
}

// Fail 释放幂等键并记录失败原因。
func (b *RechargeIdempotencyBridge) Fail(ctx context.Context, token uint64, cause error) error {
	if b == nil || b.ops == nil {
		return errors.New("adapter: 充值幂等桥接未初始化")
	}
	return b.ops.Fail(ctx, token, cause)
}

// RechargePaymentBridge 把 `billing.PaymentRepository` 的 GetByID 桥成
// `billing.RechargePaymentReader`。
//
// 两个接口在 GetByID 上签名相同；单独一个类型是为了让装配层显式表达
// 「充值只需要读支付单」这一最小依赖，而不是把整个 PaymentRepository
// （含写入方法）暴露给充值路径。
type RechargePaymentBridge struct {
	payments interface {
		GetByID(ctx context.Context, id uint64) (*billing.Payment, error)
	}
}

// NewRechargePaymentBridge 构造。
func NewRechargePaymentBridge(repo interface {
	GetByID(ctx context.Context, id uint64) (*billing.Payment, error)
}) (*RechargePaymentBridge, error) {
	if repo == nil {
		return nil, errors.New("adapter: 支付单仓储不能为 nil（充值响应需要真实 payment_no）")
	}
	return &RechargePaymentBridge{payments: repo}, nil
}

var _ billing.RechargePaymentReader = (*RechargePaymentBridge)(nil)

// GetByID 转发到支付单仓储。
func (r *RechargePaymentBridge) GetByID(ctx context.Context, id uint64) (*billing.Payment, error) {
	if r == nil || r.payments == nil {
		return nil, errors.New("adapter: 充值支付单桥接未初始化")
	}
	return r.payments.GetByID(ctx, id)
}
