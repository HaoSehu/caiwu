// 业务发送的计费适配器：实现 `sms.MessageSender`。
//
// # 扣费顺序：资源包优先，不足走按量
//
// 资源包是预付的（用户已经付过钱），先走按量再扣包会让包内仍有余额的用户
// 被二次收费——这是投诉与退款的主要来源。
//
// # 幂等
//
//   - 批次：(user_id, idempotency_key) 唯一（`InsertBatch` 已保证）；
//   - 扣费：`sms_payg_charges.uk_batch`（一个批次只扣一次）。
//
// 两层幂等缺一不可：只有批次唯一时，重试会拿到旧批次但可能重复扣费；
// 只有扣费唯一时，重试会创建两个批次（两个幂等键不同的行其实内容相同）。
package adapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/sms"
)

// SmsMessageSender 实现 sms.MessageSender。
type SmsMessageSender struct {
	db       *sql.DB
	q        *dbgen.Queries
	testRepo *SmsTestSendRepo
}

// NewSmsMessageSender 构造；nil DB 拒绝。
func NewSmsMessageSender(db *sql.DB) (*SmsMessageSender, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（SmsMessageSender）")
	}
	tr, err := NewSmsTestSendRepo(db)
	if err != nil {
		return nil, err
	}
	return &SmsMessageSender{db: db, q: dbgen.New(db), testRepo: tr}, nil
}

var _ sms.MessageSender = (*SmsMessageSender)(nil)

// LoadApprovedSignature 读一条已审核通过的签名（含平台预留签名）。
func (r *SmsMessageSender) LoadApprovedSignature(ctx context.Context, userID, signatureID uint64) (*sms.Signature, error) {
	row, err := r.q.GetSmsSignatureForSend(ctx, dbgen.GetSmsSignatureForSendParams{
		ID: signatureID, UserID: userID,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sms.ErrSignatureNotApproved
		}
		return nil, fmt.Errorf("adapter: 读取签名失败: %w", err)
	}
	return &sms.Signature{
		ID: row.ID, UserID: row.UserID, IsPlatform: row.IsPlatform,
		Name: row.Name, NormalizedName: row.NormalizedName,
		Status: sms.SignatureStatus(row.Status),
	}, nil
}

// LoadApprovedTemplate 读一条已审核通过的模板；templateID 为 nil 时返回 (nil, nil)。
func (r *SmsMessageSender) LoadApprovedTemplate(ctx context.Context, userID uint64, templateID *uint64) (*sms.TemplateView, error) {
	if templateID == nil {
		return nil, nil
	}
	row, err := r.q.GetSmsTemplateForSend(ctx, dbgen.GetSmsTemplateForSendParams{
		ID: *templateID, UserID: userID,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sms.ErrTemplateNotApproved
		}
		return nil, fmt.Errorf("adapter: 读取模板失败: %w", err)
	}
	return &sms.TemplateView{Name: row.Name, Content: row.Content}, nil
}

// AccountReady 校验账户可发送。
func (r *SmsMessageSender) AccountReady(ctx context.Context, userID uint64) error {
	acc, err := r.q.GetSmsAccount(ctx, userID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return sms.ErrAccountNotReady
		}
		return fmt.Errorf("adapter: 读取短信账户失败: %w", err)
	}
	if acc.Status != "active" {
		return sms.ErrAccountNotReady
	}
	if acc.BillingStatus == "insufficient" {
		return sms.ErrInsufficientBalance
	}
	return nil
}

// PlanBilling 决定走资源包还是按量。
//
// 优先找**未过期且有剩余**的资源包；找不到时按量（需账户开通 PAYG）。
func (r *SmsMessageSender) PlanBilling(ctx context.Context, userID uint64, count int64) (*sms.BillingPlan, error) {
	pack, err := r.q.FindUsableSmsPack(ctx, dbgen.FindUsableSmsPackParams{
		UserID: userID, ExpiresAt: time.Now().UTC(),
	})
	if err == nil && pack.ID != 0 {
		id := pack.ID
		return &sms.BillingPlan{PackageID: &id, BillableCount: count}, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("adapter: 查询资源包失败: %w", err)
	}

	// 无可用资源包 → 按量。需确认账户开通了 PAYG。
	acc, aerr := r.q.GetSmsAccount(ctx, userID)
	if aerr != nil {
		return nil, fmt.Errorf("adapter: 读取短信账户失败: %w", aerr)
	}
	if !acc.PaygEnabled {
		return nil, sms.ErrNoPackAndPaygDisabled
	}
	// 两级单价：先租户专属，无规则回落全局（与 account.go 的 Overview 同口径）。
	now := time.Now().UTC()
	unit, perr := r.q.GetTenantSmsUnitPriceCents(ctx, dbgen.GetTenantSmsUnitPriceCentsParams{
		UserID: sql.NullInt64{Int64: int64(userID), Valid: true}, MinCount: uint32(count),
		EffectiveFrom: sql.NullTime{Time: now, Valid: true}, EffectiveTo: sql.NullTime{Time: now, Valid: true},
	})
	if perr != nil && !errors.Is(perr, sql.ErrNoRows) {
		return nil, fmt.Errorf("adapter: 解析租户单价失败: %w", perr)
	}
	if errors.Is(perr, sql.ErrNoRows) {
		unit, perr = r.q.GetGlobalSmsUnitPriceCents(ctx, dbgen.GetGlobalSmsUnitPriceCentsParams{
			MinCount:      uint32(count),
			EffectiveFrom: sql.NullTime{Time: now, Valid: true}, EffectiveTo: sql.NullTime{Time: now, Valid: true},
		})
		if perr != nil && !errors.Is(perr, sql.ErrNoRows) {
			return nil, fmt.Errorf("adapter: 解析全局单价失败: %w", perr)
		}
		if errors.Is(perr, sql.ErrNoRows) {
			// 没有任何定价规则：0 元不是「免费」，是「没配价格」。
			return nil, sms.ErrInsufficientBalance
		}
	}
	return &sms.BillingPlan{
		BillableCount:  count,
		UnitPriceCents: unit,
		AmountCents:    unit * count,
	}, nil
}

// InsertBatch 落库批次（幂等键在这里生效）。
func (r *SmsMessageSender) InsertBatch(ctx context.Context, in sms.TestBatchInsert) (uint64, error) {
	// 复用已有的测试批次写入查询：结构相同（批次 + 收件人），
	// 区别只在业务语义——`source` 列区分 test / api。
	return r.testRepo.InsertTestBatch(ctx, in)
}

// MarkResult 回填发送结果。
func (r *SmsMessageSender) MarkResult(ctx context.Context, batchID uint64,
	res *sms.TestSendResult, status string, chargeCents int64) error {
	if res == nil {
		res = &sms.TestSendResult{}
	}
	// 业务发送用**专用回填**：测试发送那条刻意不写计费列（自测不计费），
	// 复用它会让列表显示「计费 0 条」而实际已扣费。
	//
	// 计费口径 = **本地可确定的口径**：
	//   billable_count = 上游接受数（accepted）
	//
	// 上游网关只返回聚合数（accepted / rejected），拿不到逐号码结果，
	// 更拿不到「送达」——短信域没有回执链路。因此：
	//   - accepted 个收件人按 seq 记为 success（billable=1）；
	//   - 其余记为 failed（billable=0）；
	//   - 对外状态映射为 `sent`（上游受理）而非 `delivered`，不谎称送达。
	if err := r.q.MarkSmsMessageResult(ctx, dbgen.MarkSmsMessageResultParams{
		Status:            status,
		ProviderMessageID: res.ProviderBatchID,
		SuccessCount:      uint32(res.Accepted),
		FailedCount:       uint32(res.Rejected),
		BillableCount:     uint32(res.Accepted),
		BalanceCostCents:  uint32(chargeCents),
		ID:                batchID,
	}); err != nil {
		return fmt.Errorf("adapter: 回填业务发送结果失败: %w", err)
	}

	// 收件人明细必须与批次汇总**自洽**：否则列表显示「成功 1 条」，
	// 展开明细却全是 pending，风控与对账都无法解释。
	if res.Accepted > 0 {
		if err := r.q.MarkSmsRecipientsAccepted(ctx, dbgen.MarkSmsRecipientsAcceptedParams{
			BatchID:  batchID,
			Accepted: uint32(res.Accepted),
		}); err != nil {
			return fmt.Errorf("adapter: 回填收件人成功状态失败: %w", err)
		}
	}
	if err := r.q.MarkSmsRecipientsFailed(ctx, batchID); err != nil {
		return fmt.Errorf("adapter: 回填收件人失败状态失败: %w", err)
	}
	return nil
}

// ChargeBilling 执行扣费。
//
// 资源包：按条扣 remaining_count（CAS，剩余不足返回错误）。
// 按量：写 sms_payg_charges（uk_batch 保证幂等）。
func (r *SmsMessageSender) ChargeBilling(ctx context.Context, userID, batchID uint64,
	plan *sms.BillingPlan) error {
	if plan == nil {
		return errors.New("adapter: 计费计划不能为 nil")
	}
	if plan.PackageID != nil {
		n, err := r.q.ConsumeSmsPack(ctx, dbgen.ConsumeSmsPackParams{
			Count: uint32(plan.BillableCount), ID: *plan.PackageID, UserID: userID,
		})
		if err != nil {
			return fmt.Errorf("adapter: 扣减资源包失败: %w", err)
		}
		if n == 0 {
			return sms.ErrInsufficientBalance
		}
		return nil
	}

	// 按量：INSERT ... 依靠 uk_batch 幂等。
	if _, err := r.q.InsertSmsPaygCharge(ctx, dbgen.InsertSmsPaygChargeParams{
		UserID:         userID,
		BatchID:        batchID,
		Quantity:       uint32(plan.BillableCount),
		UnitPriceCents: plan.UnitPriceCents,
		AmountCents:    plan.AmountCents,
	}); err != nil {
		if isDuplicateKey(err) {
			return nil // 已扣过（幂等命中）
		}
		return fmt.Errorf("adapter: 记按量扣费失败: %w", err)
	}
	return nil
}

// SettleBilling 按实际接受数结算差额（本地计费口径）。
//
// 预扣按提交数，实际只该收接受的条数：
//   - 资源包：把未接受条数回补到包里；
//   - 按量：把该笔扣费金额改为「单价 × 接受数」（不足额时退差）。
func (r *SmsMessageSender) SettleBilling(ctx context.Context, userID, batchID uint64,
	plan *sms.BillingPlan, acceptedCount int64) error {
	if plan == nil {
		return nil
	}
	if acceptedCount >= plan.BillableCount {
		return nil // 全部接受，无需结算
	}
	unaccepted := plan.BillableCount - acceptedCount

	if plan.PackageID != nil {
		// 资源包：回补未接受条数。
		if _, err := r.q.RestoreSmsPack(ctx, dbgen.RestoreSmsPackParams{
			Count: uint32(unaccepted), ID: *plan.PackageID, UserID: userID,
		}); err != nil {
			return fmt.Errorf("adapter: 回补资源包差额失败: %w", err)
		}
		return nil
	}

	// 按量：把扣费金额改为 单价 × 接受数，并把状态标为 refunded
	// （部分退款在数据上表现为「该笔扣费已按实际用量结算」）。
	newAmount := plan.UnitPriceCents * acceptedCount
	if err := r.q.SettleSmsPaygCharge(ctx, dbgen.SettleSmsPaygChargeParams{
		AmountCents: newAmount,
		Quantity:    uint32(acceptedCount),
		BatchID:     batchID,
		UserID:      userID,
	}); err != nil {
		return fmt.Errorf("adapter: 结算按量扣费差额失败: %w", err)
	}
	return nil
}

// RefundBilling 退费（投递失败时）。
func (r *SmsMessageSender) RefundBilling(ctx context.Context, userID, batchID uint64,
	plan *sms.BillingPlan) error {
	if plan == nil {
		return nil
	}
	if plan.PackageID != nil {
		_, err := r.q.RestoreSmsPack(ctx, dbgen.RestoreSmsPackParams{
			Count: uint32(plan.BillableCount), ID: *plan.PackageID, UserID: userID,
		})
		if err != nil {
			return fmt.Errorf("adapter: 退回资源包失败: %w", err)
		}
		return nil
	}
	// 按量：把该批次的扣费标为 refunded（不删行，保留审计）。
	if err := r.q.MarkSmsPaygRefunded(ctx, dbgen.MarkSmsPaygRefundedParams{
		BatchID: batchID, UserID: userID,
	}); err != nil {
		return fmt.Errorf("adapter: 标记按量退费失败: %w", err)
	}
	return nil
}
