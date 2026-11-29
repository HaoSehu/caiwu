package billing

// 支付窗口过期清理：批量作废仍为 pending 且已超过支付窗口的支付单。
//
// # 为什么需要主动清理
//
// `pickReusablePending` 会复用「同通道 + 同金额」的 pending 单。若这些单
// 长期不清理，用户下次发起支付会命中一张**网关侧早已失效**的收银台链接：
// 页面看着正常，付款却被网关拒（或重复占用 pending 导致金额对不上）。
//
// 查询路径（`InvoicePaymentQueryService`）已对「被查到的这一张」做过期作废，
// 但那要求用户主动点开该账单。本服务是**兜底**：定时扫一批、批量作废。
//
// # 为什么按批次
//
// 一次扫全量会在积压时长时间持锁并产生大事务。按 id 升序、LIMIT 批次，
// 每批独立提交：中途失败只影响当前批，下一轮接着扫。
//
// # 为什么只作废、不关网关单
//
// 作废本地 pending 是**保守**做法：网关侧若用户仍在收银台，付款后回调到达，
// `CallbackSettlementService` 会因为「支付单状态非 pending」拒绝入账——
// 那时钱已到网关，需要人工处理。
//
// 这与旧库行为一致（旧库 `cancelExpiredPendingRecharge` 同样只改本地状态），
// 且优于「留着一张可复用的失效单」：至少状态是诚实的。

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// ExpiredPaymentScanner 是「找出过期 pending 单」的读能力面。
type ExpiredPaymentScanner interface {
	// ListExpiredPending 返回 `created_at` 早于 cutoff 且仍为 pending 的支付单，
	// 并附带每笔单所属账单**已被余额预扣的金额**（分）。
	//
	// 为什么要带预扣额：混付的余额预扣在**更早的独立事务**里就已提交，
	// 作废支付单并不会退回那笔钱。若不加区分地作废，会留下
	// 「余额被扣走、账单仍 unpaid、支付单已 cancelled」的三不管状态。
	//
	// **按 id 升序**且带 LIMIT：让批次推进有确定顺序，
	// 失败重试不会反复扫同一批。
	ListExpiredPending(ctx context.Context, cutoff time.Time, limit int32) ([]ExpiredPayment, error)
}

// ExpiredPayment 是一条待清理的过期支付单 + 其账单的余额预扣额。
type ExpiredPayment struct {
	Payment Payment
	// PrepaidCents 是该账单已被余额预扣的总额（0 表示纯网关支付，可安全作废）。
	PrepaidCents int64
}

// ExpiredPaymentCanceller 是作废能力面（复用 `PaymentRepository.CancelPending`）。
type ExpiredPaymentCanceller interface {
	CancelPending(ctx context.Context, id uint64) (int64, error)
}

// PaymentExpiryService 批量作废过期 pending 支付单。
type PaymentExpiryService struct {
	scanner   ExpiredPaymentScanner
	canceller ExpiredPaymentCanceller
	auditor   Auditor
	now       func() time.Time
}

// NewPaymentExpiryService 构造；依赖全部 fail-closed。
func NewPaymentExpiryService(
	scanner ExpiredPaymentScanner,
	canceller ExpiredPaymentCanceller,
	auditor Auditor,
) (*PaymentExpiryService, error) {
	switch {
	case scanner == nil:
		return nil, errors.New("billing: ExpiredPaymentScanner 不能为 nil")
	case canceller == nil:
		return nil, errors.New("billing: ExpiredPaymentCanceller 不能为 nil")
	case auditor == nil:
		return nil, errors.New("billing: Auditor 不能为 nil")
	}
	return &PaymentExpiryService{scanner: scanner, canceller: canceller, auditor: auditor, now: time.Now}, nil
}

// ExpiryResult 是一次清理的结果。
type ExpiryResult struct {
	// Scanned 是本轮扫到的过期单数。
	Scanned int
	// Cancelled 是成功作废的条数。
	Cancelled int
	// Skipped 是「扫到但作废未命中」的条数（并发下已被回调推进为 succeeded）。
	Skipped int
}

// Sweep 执行一批清理。
//
// limit 收敛到 [1, 500]：无上限会让一次调用扫完整表。
// 返回 nil error 不代表「没有过期单」——要看 `Scanned`。
func (s *PaymentExpiryService) Sweep(ctx context.Context, limit int32) (*ExpiryResult, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	// 清理截止时间 = 现在 − (支付窗口 + 宽限期)。
	//
	// **为什么加宽限期**：网关回调可能晚于支付窗口到达（用户踩点付款、
	// 网关重投延迟）。若一到 300 秒就作废，一张「刚到帐但回调还在路上」的
	// 支付单会被清掉，随后回调因「支付单已非 pending」被拒——钱到了网关、
	// 本地既不认账也不退款，只能人工处理。
	//
	// 宽限期取一个窗口长度（300 秒）：给回调留出与支付窗口同量级的余量，
	// 同时仍能在两倍窗口内完成清理。
	cutoff := s.now().Add(-(PaymentSessionTTL + PaymentExpiryGrace))
	rows, err := s.scanner.ListExpiredPending(ctx, cutoff, limit)
	if err != nil {
		return nil, fmt.Errorf("billing: 扫描过期支付单失败: %w", err)
	}
	out := &ExpiryResult{Scanned: len(rows)}
	for _, item := range rows {
		p := item.Payment
		// **有余额预扣的单不作废**：那笔钱已从余额扣走，作废支付单不会退回它，
		// 只会留下「余额少了、账单未付」的悬空状态。这类单必须走
		// `Restore`（需要扣款 ref）或人工处理（W1-2 的滞留回补）。
		//
		// 计数进 Skipped 并在审计里标明原因，避免「扫了但没清」看起来像故障。
		if item.PrepaidCents > 0 {
			out.Skipped++
			s.recordAudit(ctx, "payment.expire.skipped_prepaid", p,
				fmt.Sprintf("余额已预扣 %d 分，作废需先回补（不在此清理范围）", item.PrepaidCents))
			continue
		}
		// 单条失败不中断整批：一条数据损坏不该让其余几十条继续挂着。
		// 失败原因进审计，便于运维定位是哪张单一直清不掉。
		n, cerr := s.canceller.CancelPending(ctx, p.ID)
		if cerr != nil {
			s.recordAudit(ctx, "payment.expire.failed", p, cerr.Error())
			continue
		}
		if n == 0 {
			// CAS 未命中：并发下回调已把它推进为 succeeded/refunded。
			// 这是**正常**结果，不是错误。
			out.Skipped++
			continue
		}
		out.Cancelled++
		s.recordAudit(ctx, "payment.expired", p, "")
	}
	return out, nil
}

// recordAudit 写一条过期清理审计（失败只进日志，不改变返回值）。
//
// 审计失败不能把「已作废」变成「失败」：钱没动，状态已如实写库。
func (s *PaymentExpiryService) recordAudit(ctx context.Context, action string, p Payment, cause string) {
	detail := fmt.Sprintf("支付窗口过期清理 payment_no=%s channel=%s amount_cents=%d",
		p.PaymentNo, p.Channel, p.AmountCents)
	if cause != "" {
		detail += " cause=" + cause
	}
	// 审计失败**有意**不改变调用方结果：钱没动、状态已如实写库，
	// 把「已作废」降级成「失败」会让清理反复重试同一批。
	// 但也不静默：写进日志，运维能发现审计链路本身坏了。
	if err := s.auditor.Record(ctx, action, "payment", p.ID, detail); err != nil {
		slog.WarnContext(ctx, "过期清理审计写入失败",
			slog.Uint64("payment_id", p.ID), slog.String("action", action),
			slog.String("error", err.Error()))
	}
}
