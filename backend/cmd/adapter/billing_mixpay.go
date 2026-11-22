package adapter

// 混合支付的网关桥接与滞留回补仓储。
//
// # 网格桥接为什么复用 PaymentService
//
// `billing.MixGateway.CreatePendingPayment` 要做两件事：第三方预下单 + 落
// `billing_payments`，且**两步必须原子**（要么都成功，要么不留下可支付的
// 网关单）。`billing.PaymentService.CreatePayment` 已经实现了「幂等复用 pending
// + 落库 + 审计」，再写一条预下单路径会出现两个互相矛盾的付款单来源。
//
// # 预下单本身**尚未实现**
//
// 真实调用支付宝/微信的 `precreate` 接口需要商户号、密钥与签名算法，
// 这些在 Go 侧未接入。本适配器：
//   - **先落库**（拿到 paymentID），
//   - 再调用 `Precreator`（真实网关预下单）；
//   - 若 `Precreator` 为 nil（当前状态），**回滚付款单并报错**，
//     绝不留下一张「用户能付、我方却不知道」的 pending 单。
//
// 这与 `UnconfiguredCallbackVerifier` 同一裁决：能力缺失就 fail-closed，
// 不假装能用。接上真实网关后只需注入 `Precreator` 实现。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/billing"
)

// Precreator 是第三方网关的预下单能力（由具体网关适配器实现）。
//
// 返回 `payURL` 供客户端跳转；返回空串表示该通道不支持跳转式支付
// （如扫码支付的二维码内容由前端生成）。
type Precreator interface {
	Precreate(ctx context.Context, channel billing.PaymentChannel, p *billing.Payment) (payURL string, err error)
}

// MixGatewayBridge 实现 billing.MixGateway。
type MixGatewayBridge struct {
	payments   *billing.PaymentService
	precreator Precreator
}

// NewMixGatewayBridge 构造。
//
// payments **不得为 nil**：它是付款单的唯一写入口。
// precreator **可为 nil**：此时所有混付请求会在预下单一步失败（fail-closed），
// 由调用方回补余额——这正是当前「网关未接入」的正确表现。
func NewMixGatewayBridge(payments *billing.PaymentService, precreator Precreator) (*MixGatewayBridge, error) {
	if payments == nil {
		return nil, errors.New("adapter: *billing.PaymentService 不能为 nil（付款单无写入口）")
	}
	return &MixGatewayBridge{payments: payments, precreator: precreator}, nil
}

var _ billing.MixGateway = (*MixGatewayBridge)(nil)

// CreatePendingPayment 落库并预下单。
//
// 顺序与失败语义：
//  1. 落 `billing_payments`（pending），幂等键由 PaymentService 处理；
//  2. 调 Precreator；失败则把付款单作废（标记 failed）并返回错误，
//     让 MixPaymentService 回补余额。
//
// **为什么先落库再预下单**：反过来的话，网关已建单而我方落库失败，
// 用户能付款但我方无记录——那是对账黑洞。先落库至少保证「我方知道有这笔」，
// 预下单失败时作废它。
func (b *MixGatewayBridge) CreatePendingPayment(ctx context.Context, p *billing.Payment, idempotencyKey string) (uint64, string, error) {
	if p == nil {
		return 0, "", errors.New("adapter: 待支付单不能为 nil")
	}
	// **先判能力再落库**：网关未接入时不创建付款单，避免留下
	// 「用户能付、我方无网关单」的孤儿 pending 行。
	if b.precreator == nil {
		return 0, "", fmt.Errorf(
			"adapter: 通道 %s 的预下单能力未接入（拒绝创建付款单）", p.Channel)
	}
	created, err := b.payments.CreatePayment(ctx, &billing.CreatePaymentInput{
		InvoiceID:      p.InvoiceID,
		UserID:         p.UserID,
		Channel:        p.Channel,
		AmountCents:    p.AmountCents,
		Currency:       p.Currency,
		IdempotencyKey: idempotencyKey,
	})
	if err != nil {
		return 0, "", fmt.Errorf("adapter: 创建待支付单失败: %w", err)
	}
	if created == nil || created.ID == 0 {
		return 0, "", errors.New("adapter: 创建待支付单未返回主键（实现违约，回调侧无法对账）")
	}

	payURL, err := b.precreator.Precreate(ctx, p.Channel, created)
	if err != nil {
		// 预下单失败：把已落库的 pending 单作废，避免留下可被回调/重试误用的
		// 孤儿 pending 行（ADP-MIX-ORPHAN-02）。作废失败不掩盖原始错误。
		if cerr := b.payments.CancelPayment(ctx, created.ID); cerr != nil {
			return 0, "", fmt.Errorf("adapter: 预下单失败且作废付款单 %d 也失败（需人工核对）: %w",
				created.ID, errors.Join(err, cerr))
		}
		return 0, "", fmt.Errorf("adapter: 预下单失败（付款单 %d 已作废为 cancelled）: %w", created.ID, err)
	}
	return created.ID, payURL, nil
}

// ── 滞留回补仓储 ────────────────────────────────────────────────────────

// FinancePendingRestoreStore 实现 billing.PendingRestoreRepository。
//
// 与 finance 域的只读仓储（`FinancePendingRestoreRepo`）共用同一张表：
// 那个负责「列表/详情」，这个负责「写入/标记闭环」——读写分离，
// 因为写操作只在 billing 的回补失败路径上发生。
type FinancePendingRestoreStore struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewFinancePendingRestoreStore 构造。
func NewFinancePendingRestoreStore(db *sql.DB) (*FinancePendingRestoreStore, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &FinancePendingRestoreStore{db: db, q: dbgen.New(db)}, nil
}

var _ billing.PendingRestoreRepository = (*FinancePendingRestoreStore)(nil)

// Insert 写一条滞留记录。ref 唯一键冲突视为「已经记录过」，不报错——
// 同一笔扣款的回补失败重试不应产生第二条记录。
func (s *FinancePendingRestoreStore) Insert(ctx context.Context, p *billing.PendingRestore) error {
	if p == nil {
		return errors.New("adapter: 滞留记录不能为 nil")
	}
	_, err := s.q.InsertPendingRestore(ctx, dbgen.InsertPendingRestoreParams{
		InvoiceID:   p.InvoiceID,
		UserID:      p.UserID,
		AmountCents: p.AmountCents,
		Ref:         p.Ref,
		LastError:   p.LastError,
	})
	if err != nil {
		if isDuplicateKey(err) {
			return nil
		}
		return fmt.Errorf("adapter: 写入滞留记录失败: %w", err)
	}
	return nil
}

// ListPending 返回未闭环记录（最多 limit 条），按主键升序（先进先出）。
func (s *FinancePendingRestoreStore) ListPending(ctx context.Context, limit int32) ([]billing.PendingRestore, error) {
	rows, err := s.q.ListPendingRestores(ctx, dbgen.ListPendingRestoresParams{
		Limit: limit, Offset: 0,
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询滞留记录失败: %w", err)
	}
	out := make([]billing.PendingRestore, 0, len(rows))
	for _, row := range rows {
		out = append(out, billing.PendingRestore{
			ID:          row.ID,
			InvoiceID:   row.InvoiceID,
			UserID:      row.UserID,
			AmountCents: row.AmountCents,
			// Ref 是回补凭据：ReplayPending 必须用它调 Restore（C-8）。
			// 缺了它，队列里每条都会被判「数据非法」而永远无法重放。
			Ref:       row.Ref,
			LastError: row.LastError,
			CreatedAt: row.CreatedAt,
		})
	}
	return out, nil
}

// MarkReplayed 标记闭环；已闭环的记录返回 0 行（调用方据此判断重复重放）。
func (s *FinancePendingRestoreStore) MarkReplayed(ctx context.Context, id uint64, replayedAt time.Time) error {
	res, err := s.q.MarkPendingRestoreReplayed(ctx, id)
	if err != nil {
		return fmt.Errorf("adapter: 标记闭环失败: %w", err)
	}
	n, rerr := res.RowsAffected()
	if rerr != nil {
		return fmt.Errorf("adapter: 读取影响行数失败: %w", rerr)
	}
	if n == 0 {
		return fmt.Errorf("adapter: 滞留记录 %d 已闭环或不存在", id)
	}
	return nil
}

// RecordError 更新最近一次失败原因。
func (s *FinancePendingRestoreStore) RecordError(ctx context.Context, id uint64, lastError string) error {
	if _, err := s.q.RecordPendingRestoreError(ctx, dbgen.RecordPendingRestoreErrorParams{
		LastError: lastError,
		ID:        id,
	}); err != nil {
		return fmt.Errorf("adapter: 记录失败原因失败: %w", err)
	}
	return nil
}
