// 短信送达回执的持久化适配器。
//
// # 三步一事务
//
//	① 定位批次（user_id + batch_no 双条件）
//	② 更新收件人状态（不倒退：已 success 的不改）
//	③ 重算批次计费 + 按差额调整扣费
//
// 三步必须同事务：否则「明细改了、汇总没改」会让列表与明细长期不一致，
// 而且没人能解释差额从哪来。
package adapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/sms"
)

// SmsReceiptRepo 实现 sms.SmsReceiptStore。
type SmsReceiptRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewSmsReceiptRepo 构造；nil DB 拒绝。
func NewSmsReceiptRepo(db *sql.DB) (*SmsReceiptRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（SmsReceiptRepo）")
	}
	return &SmsReceiptRepo{db: db, q: dbgen.New(db)}, nil
}

var _ sms.SmsReceiptStore = (*SmsReceiptRepo)(nil)

// ApplyReceipt 应用一条回执。
func (r *SmsReceiptRepo) ApplyReceipt(ctx context.Context, in *sms.SmsReceiptInput) (sms.ReceiptOutcome, error) {
	if in == nil {
		return sms.ReceiptIgnored, errors.New("adapter: 回执不能为 nil")
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return sms.ReceiptIgnored, fmt.Errorf("adapter: 开启回执事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	qtx := r.q.WithTx(tx)

	// ① 定位批次（双条件，不区分「不存在」与「不属于你」）
	batch, err := qtx.FindSmsBatchForReceipt(ctx, dbgen.FindSmsBatchForReceiptParams{
		MessageID: in.BatchNo,
		UserID:    in.UserID,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return sms.ReceiptNoBatch, nil
		}
		return sms.ReceiptIgnored, fmt.Errorf("adapter: 查询回执批次失败: %w", err)
	}

	// 上游只给聚合结果（无 seq）时，无法定位到具体号码。
	//
	// **不做「按比例更新」的猜测**：把 n 条标为送达听起来合理，但哪 n 条是
	// 随机的，而计费以条数为准——猜错不影响金额，却让明细失真，
	// 将来排查「这个号码到底送达没有」时无从判断。
	// 因此要求上游必须给出 seq；没有就忽略本条回执。
	if in.Seq == nil {
		return sms.ReceiptIgnored, nil
	}

	// ② 更新收件人状态（不倒退）
	var affected int64
	switch in.Status {
	case sms.ReceiptDelivered:
		affected, err = qtx.MarkSmsRecipientDelivered(ctx, dbgen.MarkSmsRecipientDeliveredParams{
			ProviderCode: in.ProviderCode,
			BatchID:      batch.ID,
			Seq:          uint32(*in.Seq),
		})
	case sms.ReceiptFailed:
		affected, err = qtx.MarkSmsRecipientUndelivered(ctx, dbgen.MarkSmsRecipientUndeliveredParams{
			ProviderCode: in.ProviderCode,
			BatchID:      batch.ID,
			Seq:          uint32(*in.Seq),
		})
	default:
		return sms.ReceiptIgnored, nil
	}
	if err != nil {
		return sms.ReceiptIgnored, fmt.Errorf("adapter: 更新收件人送达状态失败: %w", err)
	}
	if affected == 0 {
		// 状态未变（已 success）或该 seq 不存在：幂等忽略。
		return sms.ReceiptIgnored, nil
	}

	// ③ 重算批次计费
	if err := qtx.RecomputeSmsBatchBilling(ctx, batch.ID); err != nil {
		return sms.ReceiptIgnored, fmt.Errorf("adapter: 重算批次计费失败: %w", err)
	}
	billing, err := qtx.GetSmsBatchBilling(ctx, batch.ID)
	if err != nil {
		return sms.ReceiptIgnored, fmt.Errorf("adapter: 读取重算后计费失败: %w", err)
	}

	// 单价取自**扣费记录**，不是批次列：`sms_messages.unit_price_cents`
	// 从未被写入（恒 0），读它算出的金额永远是 0——状态变了钱没动。
	basis, err := qtx.GetSmsBatchChargeBasis(ctx, dbgen.GetSmsBatchChargeBasisParams{
		ID:     batch.ID,
		UserID: in.UserID,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 归属条件在事务内被并发改变（批次转手不成立），按无批次处理。
			return sms.ReceiptNoBatch, nil
		}
		return sms.ReceiptIgnored, fmt.Errorf("adapter: 读取计费基准失败: %w", err)
	}
	if !basis.IsPayg {
		// 资源包批次：条数已在包内预扣，回执只能让计费条数变少，
		// 但**不回补包余量**——资源包的消耗在投递时已发生，
		// 平台已向上游付过费。因此这里只更新汇总，金额恒为 0。
		if err := qtx.UpdateSmsBatchCharge(ctx, dbgen.UpdateSmsBatchChargeParams{
			BalanceCostCents: 0,
			ID:               batch.ID,
		}); err != nil {
			return sms.ReceiptIgnored, fmt.Errorf("adapter: 更新批次已扣金额失败: %w", err)
		}
	} else {
		newCost := basis.UnitPriceCents * int64(billing.BillableCount)
		if err := qtx.UpdateSmsBatchCharge(ctx, dbgen.UpdateSmsBatchChargeParams{
			BalanceCostCents: uint32(newCost),
			ID:               batch.ID,
		}); err != nil {
			return sms.ReceiptIgnored, fmt.Errorf("adapter: 更新批次已扣金额失败: %w", err)
		}
		if err := qtx.AdjustSmsPaygChargeAmount(ctx, dbgen.AdjustSmsPaygChargeAmountParams{
			AmountCents: newCost,
			Quantity:    billing.BillableCount,
			BatchID:     batch.ID,
			UserID:      in.UserID,
		}); err != nil {
			return sms.ReceiptIgnored, fmt.Errorf("adapter: 调整按量扣费金额失败: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return sms.ReceiptIgnored, fmt.Errorf("adapter: 提交回执事务失败: %w", err)
	}
	return sms.ReceiptApplied, nil
}
