package finance

// 本文件把「批次 FIFO 扣减 + 写消费映射」编排成**一个可被扣款路径调用**的步骤。
//
// # 为什么需要单独的编排（而不是让调用方自己调 Allocate）
//
// `LotService.Allocate` 只做「按 FIFO 扣批次剩余」，不写 `finance_consumptions`；
// 而「钱从哪几个批次扣的」这份血缘证据只存在于 consumption 映射里。
// 若调用方只调 `Allocate` 就返回，批次剩余减少了、血缘却缺失，
// 退款分摊（`finance_refund_allocations.consumption_id`）无处可挂，
// 「退款资金来源可说明」无从校验（C-FIN-017）。
//
// 更进一步：`Allocate` 需要**出账台账行的 ID** 才能写映射，而台账行是
// 在余额扣减之后才写的。因此编排顺序必须是：
//
//	余额扣减（拿 AccountLock） → 写台账（拿 entryID） → Allocate → 写消费映射
//
// 全部在调用方的同一个事务内。本文件只提供最后两步，前两步仍由
// `AccountService` / `LedgerService` 承担（它们已经强制了不变量）。

import (
	"context"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/platform/errs"
)

// DebitLotRecorder 在一次出账后完成「批次扣减 + 消费映射」的编排。
//
// 它由 `LotService` 实现（见下方 `RecordDebit`），装配层只需把它传给
// 需要记账批次的调用方（目前是 billing 的余额扣款桥接）。
type DebitLotRecorder struct {
	lots *LotService
	// strict 决定「批次不足以说明资金来源」时的行为。
	//
	// 生产余额扣款必须 **strict=false**：历史迁移账户存在「余额有但批次不足」
	// （旧系统虚高消费）的情形，strict 会让所有这类存量用户无法消费。
	// 不足部分由 `strict` 语义显式登记为差异（见 Allocate 注释），
	// 而不是伪造批次——伪造才是真正断裂恒等式的做法。
	//
	// 新数据（本系统产生的入账/消费）批次是完整闭合的，strict=false 下
	// 分配额度等于扣款额，差异仅出现在迁移存量上。
	strict bool
}

// NewDebitLotRecorder 构造出账批次记录器。
//
// strict 默认为 false（见字段注释）；调用方若确认账户集合不含迁移存量
// （如全新租户）可传 true 提前发现问题。
func NewDebitLotRecorder(lots *LotService, strict bool) (*DebitLotRecorder, error) {
	if lots == nil {
		return nil, errors.New("finance: LotService 不能为 nil（出账必须能说明资金来源）")
	}
	return &DebitLotRecorder{lots: lots, strict: strict}, nil
}

// RecordDebit 在**调用方事务内**为一次已完成的出账扣减批次并写消费映射。
//
// 参数：
//   - accountID：出账账户（批次归属）
//   - userID：账户归属用户（映射冗余列，便于按用户聚合）
//   - entryID：**本次出账的台账行 ID**（映射必须指向它，血缘才可追溯）
//   - amountCents：出账金额（必须与台账行 change_cents 的绝对值一致）
//   - sourceType/sourceID：业务来源（如 `billing_invoice_payment` + 发票号）
//
// **调用时机**：`LedgerService.Write` 成功之后、事务提交之前。
// 放在台账之后有两个硬理由：
//  1. 需要 entryID（台账行的自增 ID 只有写成功才知道）；
//  2. 台账是资金来源的权威事实，先有台账再挂消费映射，顺序与
//     `fk_cons_entry` 外键一致（反过来会外键失败）。
//
// **必须与扣款同事务**：批次扣减、消费映射、余额、台账四者任一失败都
// 必须整笔回滚，否则出现「余额扣了、批次没扣」这类只在对账时才暴露的漂移。
func (r *DebitLotRecorder) RecordDebit(
	ctx context.Context,
	accountID, userID, entryID uint64,
	amountCents int64,
	sourceType string,
	sourceID *uint64,
) error {
	if r == nil || r.lots == nil {
		return errs.New(errs.CodePLTInternal, "finance: 出账批次记录器未初始化")
	}
	if accountID == 0 || userID == 0 {
		return errs.New(errs.CodeFINAmountInvalid, "出账扣批次必须带 account_id 与 user_id")
	}
	if entryID == 0 {
		return errs.New(errs.CodeFINAmountInvalid,
			"出账扣批次必须带出账台账行 entry_id（否则消费映射无法指向资金来源）")
	}
	if amountCents <= 0 {
		return errs.New(errs.CodeFINAmountInvalid, "出账金额必须为正（分）")
	}

	allocs, err := r.lots.Allocate(ctx, accountID, amountCents, r.strict)
	if err != nil {
		return fmt.Errorf("finance: 批次分配失败: %w", err)
	}

	// 把每条分配写成消费映射。
	//
	// **分配为空**（账户无批次的迁移存量或 strict=false 下的完全不足）
	// 时，循环体不执行：这是「资金来源不可说明」的真实事实，
	// 不应伪造一条映射。对账的 lots_vs_account 差异会暴露它。
	for _, a := range allocs {
		if _, ierr := r.lots.RecordConsumption(ctx, &Consumption{
			AccountID:   accountID,
			UserID:      userID,
			LotID:       a.LotID,
			EntryID:     entryID,
			SourceType:  sourceType,
			SourceID:    sourceID,
			AmountCents: a.Amount,
		}); ierr != nil {
			return fmt.Errorf("finance: 写消费映射失败（批次 %d，金额 %d）: %w",
				a.LotID, a.Amount, ierr)
		}
	}
	return nil
}

// RecordCredit 在**调用方事务内**为一次已完成的入账创建资金批次。
//
// 与 `RecordDebit` 对称：入账（回补、充值、退款）必须建批次，
// 否则 `Σ 批次剩余 = 余额` 在每次入账后多出一个「有钱无来源」的差额。
//
// 参数：
//   - accountID/userID：批次归属
//   - entryID：**本次入账的台账行 ID**（`uk_entry` 唯一键的幂等键）
//   - amountCents：入账金额（批次金额与剩余都取它）
//   - sourceType/sourceID：业务来源
//
// **幂等**：同一 entry_id 重复建批次会被唯一键拒绝（由仓储保证），
// 调用方据此识别「已建过」并放弃重试。这里不做「先查再建」——
// 那样仍是 TOCTOU，唯一键才是原子仲裁。
func (r *DebitLotRecorder) RecordCredit(
	ctx context.Context,
	accountID, userID, entryID uint64,
	amountCents int64,
	sourceType string,
	sourceID *uint64,
) error {
	if r == nil || r.lots == nil {
		return errs.New(errs.CodePLTInternal, "finance: 出账批次记录器未初始化")
	}
	if accountID == 0 || userID == 0 {
		return errs.New(errs.CodeFINAmountInvalid, "入账建批次必须带 account_id 与 user_id")
	}
	if entryID == 0 {
		return errs.New(errs.CodeFINAmountInvalid, "入账建批次必须带入账台账行 entry_id")
	}
	if amountCents <= 0 {
		return errs.New(errs.CodeFINAmountInvalid, "入账金额必须为正（分）")
	}
	if _, lerr := r.lots.CreateLot(ctx, &FundingLot{
		AccountID:      accountID,
		UserID:         userID,
		EntryID:        entryID,
		SourceType:     sourceType,
		SourceID:       sourceID,
		AmountCents:    amountCents,
		RemainingCents: amountCents,
	}); lerr != nil {
		return fmt.Errorf("finance: 入账建批次失败: %w", lerr)
	}
	return nil
}

// RecordConsumption 写入一条消费映射（校验后转发给仓储）。
//
// 校验放在这里而不是只靠 DB：外键会拦住「批次/台账行不存在」，
// 但拦不住「金额为 0」「已回补超过消费额」这类语义错误，
// 而那些错误会污染对账口径。
func (s *LotService) RecordConsumption(ctx context.Context, c *Consumption) (uint64, error) {
	if c == nil {
		return 0, errors.New("finance: 消费映射不能为 nil")
	}
	if c.AccountID == 0 || c.UserID == 0 {
		return 0, errs.New(errs.CodeFINAmountInvalid, "消费映射必须带 account_id 与 user_id")
	}
	if c.LotID == 0 {
		return 0, errs.New(errs.CodeFINAmountInvalid, "消费映射必须带 lot_id（钱来自哪个批次）")
	}
	if c.EntryID == 0 {
		return 0, errs.New(errs.CodeFINAmountInvalid, "消费映射必须带 entry_id（对应哪一笔出账台账）")
	}
	if c.AmountCents <= 0 {
		return 0, errs.New(errs.CodeFINAmountInvalid, "消费金额必须为正（分）")
	}
	if c.RestoredCents < 0 || c.RefundedCents < 0 {
		return 0, errs.New(errs.CodeFINAmountInvalid, "已回补/已追认退款不能为负")
	}
	// 用减法而非相加：两个 MaxInt64 相加会回绕成负数并「通过」检查。
	if c.RefundedCents > c.AmountCents ||
		c.RestoredCents > c.AmountCents-c.RefundedCents {
		return 0, errs.Newf(errs.CodeFINAmountInvalid,
			"已回补 %d + 已追认退款 %d 超过消费额 %d",
			c.RestoredCents, c.RefundedCents, c.AmountCents)
	}
	id, err := s.consumptions.Insert(ctx, c)
	if err != nil {
		return 0, fmt.Errorf("finance: 写消费映射失败: %w", err)
	}
	return id, nil
}
