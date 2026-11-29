package adapter

// 充值到账的两块适配器：
//
//  1. `BalanceCreditAdapter`：把 finance 的「加余额 + 写台账 + 建批次」
//     桥成 `billing.BalanceCreditSink`；
//  2. `BillingRechargeRecordRepo`：实现 `billing.RechargeSettlementRepository`
//     里与充值凭证相关的两件事（行锁读账单、写凭证），其余方法复用
//     `BillingPaymentRepo`。
//
// # 为什么加余额要单独一个适配器
//
// `BalanceBridge`（`billing_balance.go`）是**扣款/回补**方向，语义围绕
// 「ref 凭据 + 幂等」。充值到账是纯加款、无需 ref（幂等由支付单状态与
// 凭证唯一键保证），混用同一个类型会让两套幂等规则互相干扰：
// `Restore` 要求「凭据存在且 committed」，而充值根本没有凭据。
//
// 因此这里新写一条最小的加款路径，但**复用同一份 finance 写纪律**：
// `ApplyDeltaWithLock` + `LedgerService.Write` + `RecordCredit` 三件套，
// 少任何一件都会让「Σ 批次剩余 = 余额」的恒等式破掉。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/finance"
)

// BalanceCreditAdapter 实现 `billing.BalanceCreditSink`。
type BalanceCreditAdapter struct {
	accounts *finance.AccountService
	ledger   *finance.LedgerService
	lots     *finance.DebitLotRecorder
	currency finance.Currency
}

// NewBalanceCreditAdapter 构造；四依赖全部必填（fail-closed）。
func NewBalanceCreditAdapter(
	accounts *finance.AccountService,
	ledger *finance.LedgerService,
	lots *finance.DebitLotRecorder,
	currency finance.Currency,
) (*BalanceCreditAdapter, error) {
	switch {
	case accounts == nil:
		return nil, errors.New("adapter: AccountService 不能为 nil（充值无处加余额）")
	case ledger == nil:
		return nil, errors.New("adapter: LedgerService 不能为 nil（加余额必须写台账）")
	case lots == nil:
		return nil, errors.New("adapter: DebitLotRecorder 不能为 nil（加余额必须建批次）")
	}
	return &BalanceCreditAdapter{accounts: accounts, ledger: ledger, lots: lots, currency: currency}, nil
}

var _ billing.BalanceCreditSink = (*BalanceCreditAdapter)(nil)

// CreditRecharge 在调用方事务内加余额并写台账与批次，返回台账行 ID。
//
// 三件事的顺序不可颠倒：
//  1. `ApplyDeltaWithLock` 拿账户行锁并改余额（返回行锁凭据）；
//  2. `LedgerService.Write` 写台账（需要第 1 步的凭据，且断言 prev+delta=after）；
//  3. `RecordCredit` 建批次（需要台账行 ID）。
//
// 任何一步失败都返回错误，由调用方事务整体回滚——绝不会留下
// 「余额加了但没有流水」或「有流水但没有批次」的半套状态。
func (a *BalanceCreditAdapter) CreditRecharge(
	ctx context.Context, userID uint64, amountCents int64, paymentID uint64, remark string,
) (uint64, error) {
	if amountCents <= 0 {
		return 0, fmt.Errorf("adapter: 充值金额必须大于 0（收到 %d 分）", amountCents)
	}
	if paymentID == 0 {
		return 0, errors.New("adapter: 充值必须带正的支付单 ID（台账需可回溯）")
	}

	tx := asFinanceTx(ctx)
	//nolint:contextcheck // tx 由 asFinanceTx(ctx) 派生，取消传播与 trace 链路都在。
	acc, lock, err := a.accounts.ApplyDeltaWithLock(tx, userID, a.currency, amountCents)
	if err != nil {
		return 0, fmt.Errorf("adapter: 充值加余额失败: %w", err)
	}
	if lock == nil || acc == nil {
		return 0, errors.New("adapter: 加余额未返回账户与行锁凭据（finance 契约被违反）")
	}

	entryID, werr := a.ledger.Write(ctx, &finance.LedgerEntry{
		AccountID:         &acc.ID,
		UserID:            userID,
		AccountType:       finance.AccountTypeCash,
		EventType:         finance.EventRecharge,
		ChangeCents:       amountCents,
		BalanceAfterCents: acc.AvailableCents,
		Currency:          a.currency,
		// source_type/source_id 让台账能回答「这笔钱为哪笔支付入的」——
		// 留空时按支付单对账只能靠金额与时间的巧合。
		SourceType:   "recharge",
		SourceID:     &paymentID,
		Remark:       remark,
		OperatorType: "system",
	}, lock)
	if werr != nil {
		return 0, fmt.Errorf("adapter: 写充值台账失败（资金已变动，必须回滚）: %w", werr)
	}

	// 批次：充值加款必须建批次，否则 `Σ 批次剩余 = 余额` 出现无来源差额。
	if cerr := a.lots.RecordCredit(ctx, acc.ID, userID, entryID, amountCents,
		"recharge", &paymentID); cerr != nil {
		return 0, fmt.Errorf("adapter: 建充值批次失败（资金已变动，必须回滚）: %w", cerr)
	}
	return entryID, nil
}

// ── 充值凭证 ──────────────────────────────────────────────────────────────

// BillingRechargeRecordRepo 承担充值到账所需的账单行锁读与凭证写入。
//
// 其余方法（`GetByOutTradeNoForUpdate` / `MarkSucceeded`）直接复用
// `BillingPaymentRepo`：先 `billing.PaymentSettlementRepository` 嵌入，
// 再补两个自有方法，避免把支付仓储整份复制一遍。
type BillingRechargeRecordRepo struct {
	db *sql.DB
	billing.PaymentSettlementRepository
}

// NewBillingRechargeRecordRepo 构造。
//
// `payments` 必填：充值到账前半段（行锁读支付单 + 推进状态）与购买路径
// 完全一致，复用同一实现才能保证两条链路的 CAS 口径不漂移。
func NewBillingRechargeRecordRepo(
	db *sql.DB, payments billing.PaymentSettlementRepository,
) (*BillingRechargeRecordRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	if payments == nil {
		return nil, errors.New("adapter: PaymentSettlementRepository 不能为 nil（复用支付 CAS 口径）")
	}
	return &BillingRechargeRecordRepo{db: db, PaymentSettlementRepository: payments}, nil
}

var _ billing.RechargeSettlementRepository = (*BillingRechargeRecordRepo)(nil)

// GetInvoiceForUpdate 在事务内行锁读账单。
//
// 复用 `BillingInvoiceRepo.GetForUpdate`：不另写 SQL，避免出现两份
// 「哪些列被锁定」的定义（漏一列会让金额恒等式校验读到旧值）。
func (r *BillingRechargeRecordRepo) GetInvoiceForUpdate(
	ctx context.Context, invoiceID uint64,
) (*billing.Invoice, error) {
	if r == nil || r.db == nil {
		return nil, errBillingAdapterNotReady
	}
	repo, err := NewBillingInvoiceRepo(r.db)
	if err != nil {
		return nil, err
	}
	return repo.GetForUpdate(ctx, invoiceID)
}

// MarkPaid 把充值账单置为已付。
//
// 同样复用账单仓储的 CAS 实现（`status='unpaid'`），而不是另写 UPDATE：
// 充值账单与购买账单的「已付」语义必须完全一致，否则订单同步那一步会漏。
func (r *BillingRechargeRecordRepo) MarkPaid(
	ctx context.Context, invoiceID uint64, paidCents int64, paidAt time.Time,
) error {
	if r == nil || r.db == nil {
		return errBillingAdapterNotReady
	}
	repo, err := NewBillingInvoiceRepo(r.db)
	if err != nil {
		return err
	}
	return repo.MarkPaid(ctx, invoiceID, paidCents, paidAt)
}

// insertRechargeRecordSQL 写一条充值凭证。
//
// `uk_payment (payment_id)` 与 `uk_account_transaction` 是幂等键：
// 重复写入会触发唯一键冲突，由下面的错误翻译成 `ErrRechargeRecordDuplicate`。
const insertRechargeRecordSQL = `
INSERT INTO billing_recharge_records (
  record_no, user_id, invoice_id, payment_id, account_transaction_id,
  scene, direction, amount_cents, currency, entry_type, remark, operator_type, trace_id
) VALUES (?, ?, ?, ?, ?, ?, 'in', ?, ?, ?, ?, 'system', ?)`

// InsertRechargeRecord 写充值凭证。
//
// 唯一键冲突翻译成 `billing.ErrRechargeRecordDuplicate`（而不是让它
// 以 MySQL 1315 的原样上抛）：调用方要据此判定「已入账」，靠错误文本
// 匹配数据库驱动消息是不可靠的。
func (r *BillingRechargeRecordRepo) InsertRechargeRecord(
	ctx context.Context, rec *billing.RechargeRecordInput,
) error {
	if r == nil || r.db == nil {
		return errBillingAdapterNotReady
	}
	if rec == nil {
		return errors.New("adapter: 充值凭证不能为 nil")
	}
	_, err := billingConn(ctx, r.db).ExecContext(ctx, insertRechargeRecordSQL,
		rec.RecordNo, rec.UserID, rec.InvoiceID, rec.PaymentID, nullUint64Arg(rec.AccountTransactionID),
		rec.Scene, rec.AmountCents, rec.Currency, rec.EntryType,
		billingOptionalString(rec.Remark), billingOptionalString(rec.TraceID))
	if err != nil {
		if isDuplicateKey(err) {
			return fmt.Errorf("%w（record_no=%s payment_id=%d）",
				billing.ErrRechargeRecordDuplicate, rec.RecordNo, rec.PaymentID)
		}
		return fmt.Errorf("adapter: 写充值凭证失败: %w", err)
	}
	return nil
}

// nullUint64Arg 把 0 视作 NULL（跨域引用「没有」）。
func nullUint64Arg(v uint64) any {
	if v == 0 {
		return nil
	}
	return v
}

// ── 回调分派：按商户单号查账单类型 ──────────────────────────────────────

// invoiceTypeByOutTradeNoSQL 按支付单的 `out_trade_no` 反查账单类型。
//
// 只取 `type` 一列：分派只需要「购买 vs 充值」，不需要整行。
// 用 `COALESCE(..., ”)` 把「支付单存在但账单为 NULL」的情况归一成空串，
// 避免 `sql.ErrNoRows` 与「确实为 NULL」两种语义在同一处判定里分叉。
const invoiceTypeByOutTradeNoSQL = `
SELECT i.type
FROM billing_payments p
JOIN billing_invoices i ON i.id = p.invoice_id
WHERE p.out_trade_no = ?
LIMIT 1`

// InvoiceTypeByOutTradeNo 实现 `billing.SettlementTarget`（回调分派用）。
//
// 找不到时返回 `("", nil)`：这是「报文里的单号不认识」，
// 由后面的入账服务给出精确错误（`支付单不存在`），而不是在这里编一个类型。
func (r *BillingRechargeRecordRepo) InvoiceTypeByOutTradeNo(
	ctx context.Context, outTradeNo string,
) (string, error) {
	if r == nil || r.db == nil {
		return "", errBillingAdapterNotReady
	}
	var invType string
	err := billingConn(ctx, r.db).QueryRowContext(ctx, invoiceTypeByOutTradeNoSQL, outTradeNo).Scan(&invType)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("adapter: 按商户单号查询账单类型失败: %w", err)
	}
	return invType, nil
}

var _ billing.SettlementTarget = (*BillingRechargeRecordRepo)(nil)

// ── 混付：反查账单已预扣的余额 ──────────────────────────────────────────

// prepaidByInvoiceSQL 统计某张账单已被余额预扣的总额（分）。
//
// 口径必须与 `BalanceBridge.Deduct` 写入的完全一致：
// `source_type='billing_invoice_payment'` 且 `source_id=invoice_id`，
// 且只取**消费类**（`change_cents < 0`）——同一 source 下还有回补行
// （`billing_payment_restore`，正数），把它算进来会让混付金额虚高，
// 回调金额校验随之中一个不可能满足的条件。
//
// 取绝对值返回正数：调用方要的是「预扣了多少」，不是「余额变动量」。
const prepaidByInvoiceSQL = `
SELECT CAST(COALESCE(SUM(-change_cents), 0) AS CHAR)
FROM finance_ledger_entries
WHERE source_type = 'billing_invoice_payment'
  AND source_id = ?
  AND change_cents < 0`

// PrepaidByInvoice 实现 `billing.BalancePrepaidReader`。
//
// 用 `CAST(... AS CHAR)` 而不是直接扫 int64：与仓储规范一致
// （聚合金额一律转文本再解析，避免驱动层精度问题）。
func (r *BillingRechargeRecordRepo) PrepaidByInvoice(
	ctx context.Context, invoiceID uint64,
) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errBillingAdapterNotReady
	}
	if invoiceID == 0 {
		return 0, errors.New("adapter: 反查余额预扣缺少账单 ID")
	}
	var raw string
	if err := billingConn(ctx, r.db).QueryRowContext(ctx, prepaidByInvoiceSQL, invoiceID).Scan(&raw); err != nil {
		return 0, fmt.Errorf("adapter: 反查账单 %d 的余额预扣失败: %w", invoiceID, err)
	}
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	cents, perr := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if perr != nil {
		return 0, fmt.Errorf("adapter: 余额预扣金额 %q 不是整数（账单 %d）", raw, invoiceID)
	}
	return cents, nil
}

var _ billing.BalancePrepaidReader = (*BillingRechargeRecordRepo)(nil)

// ── 过期 pending 单扫描（支付窗口清理）────────────────────────────────

// listExpiredPendingSQL 扫「仍 pending 且已超支付窗口」的支付单。
//
// **按 id 升序 + LIMIT**：批次推进顺序确定，失败重试不会反复扫同一批
// （若按 created_at 排序，同一毫秒的多行顺序不定，可能漏扫或重复扫）。
//
// 走 `idx_status_created (status, created_at)`（迁移 000050）：
// 只命 pending 段 + 时间范围，不会把已付/已取消的历史单一起扫进来。
// 关联子查询算「该账单已被余额预扣多少」：只算**消费类**（change_cents < 0）
// 的 `billing_invoice_payment` 台账行（与 `PrepaidByInvoice` 同口径）。
//
// 用相关子查询而不是 JOIN：一笔账单可能有 0..N 条预扣/回补台账，
// JOIN 会把同一支付单翻成多行。子查询按行求值，对 LIMIT 批次（≤500）足够。
const listExpiredPendingSQL = `
SELECT ` + billingPaymentColumns + `,
  CAST(COALESCE((
    SELECT SUM(-e.change_cents) FROM finance_ledger_entries e
    WHERE e.source_type = 'billing_invoice_payment'
      AND e.source_id = billing_payments.invoice_id
      AND e.change_cents < 0
  ), 0) AS CHAR) AS prepaid_cents
FROM billing_payments
WHERE status = 'pending' AND created_at < ?
ORDER BY id ASC
LIMIT ?`

// ListExpiredPending 实现 `billing.ExpiredPaymentScanner`。
func (r *BillingRechargeRecordRepo) ListExpiredPending(
	ctx context.Context, cutoff time.Time, limit int32,
) ([]billing.ExpiredPayment, error) {
	if r == nil || r.db == nil {
		return nil, errBillingAdapterNotReady
	}
	rows, err := billingConn(ctx, r.db).QueryContext(ctx, listExpiredPendingSQL, cutoff, limit)
	if err != nil {
		return nil, fmt.Errorf("adapter: 扫描过期支付单失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]billing.ExpiredPayment, 0, int(limit))
	for rows.Next() {
		var row billingPaymentRow
		var prepaidRaw string
		// 列顺序：billingPaymentColumns 的全部列 + prepaid_cents（最后）。
		if serr := row.scan(extraScanner{rows: rows, extra: &prepaidRaw}); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描过期支付单行失败: %w", serr)
		}
		prepaid, _ := strconv.ParseInt(strings.TrimSpace(prepaidRaw), 10, 64)
		p, perr := toBillingPayment(&row)
		if perr != nil {
			// 单行映射失败（状态无法映射 = 数据损坏）跳过该行而不是整批失败：
			// 一条脏数据不该让其余过期单永远清不掉。但要留痕，
			// 否则「某张单永远清不掉」没有任何线索。
			slog.Warn("跳过无法映射的过期支付单行",
				slog.Uint64("payment_id", row.ID),
				slog.String("status", row.Status),
				slog.String("error", perr.Error()))
			continue
		}
		out = append(out, billing.ExpiredPayment{Payment: *p, PrepaidCents: prepaid})
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历过期支付单失败: %w", rerr)
	}
	return out, nil
}

// extraScanner 在 row.scan 的固定列之后追加一个额外扫描目标。
//
// `billingPaymentRow.scan` 的列顺序被既有 sqlmock 用例钉死，
// 这里不改它，而是包一层把「额外一列」接上。
type extraScanner struct {
	rows  *sql.Rows
	extra any
	used  bool
}

func (e extraScanner) Scan(dest ...any) error {
	// **先复制再追加**：直接 append 到形参切片在 cap 足够时会写穿到
	// 调用方底层数组（虽未观察到实际影响，但这是经典的 append 别名陷阱）。
	all := make([]any, 0, len(dest)+1)
	all = append(all, dest...)
	all = append(all, e.extra)
	return e.rows.Scan(all...)
}

var _ billing.ExpiredPaymentScanner = (*BillingRechargeRecordRepo)(nil)
var _ billing.ExpiredPaymentCanceller = (*BillingPaymentRepo)(nil)
