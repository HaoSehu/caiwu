package adapter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/finance"
)

// BalanceBridge 把 finance 的账户能力桥接成 billing 需要的 `BalanceCharger`。
//
// # 为什么需要桥接
//
// billing 的 `InvoicePaymentService` 要「扣余额」，但那属于 finance 域。
// 域隔离规则禁止 billing import finance，也禁止 finance import billing。
// 桥接放在 `cmd/adapter` —— 只有装配层能同时看到两边。
//
// # 关键：扣款要走 finance 的完整写路径
//
// **不能直接改余额**，必须走 `AccountService.ApplyDelta`：
//
//	行锁 + version CAS + 溢出保护 + 强制台账回调
//
// 少任何一环都会破坏 finance 域的账务不变量（见 `internal/finance/doc.go`）。
type BalanceBridge struct {
	accounts *finance.AccountService
	ledger   *finance.LedgerService
	// lots 记录「这笔扣款从哪些批次扣的」。
	//
	// **不得为 nil**：出账不扣批次会让 `Σ 批次剩余 == 账户余额` 永久断裂，
	// 且退款分摊找不到 `finance_consumptions` 挂点（审计 FIN-LOT-1）。
	// 每一次 Deduct/Restore 都要在写完台账后调它。
	lots *finance.DebitLotRecorder
	// currency 是本桥接使用的币种（当前系统只有 CNY）
	currency finance.Currency
	// refs 记录 Deduct 返回的 ref → 扣款明细，供 Restore 使用。
	//
	// **生产必须换成持久化存储**：进程重启后 ref 丢失，回补会失败。
	// 这里用内存是因为当前没有 `finance_deduct_refs` 表；补表后替换。
	// 已在 StartupCheck 里记录这个限制。
	//
	// **两态**：条目在 Deduct 时写入（committed=false），事务提交后由
	// CommitDeduct 置 true。`Deduct` 的幂等命中只看已确认条目；
	// 未确认条目属于「上一次尝试的事务结果未知」，必须重新扣款。
	mu   sync.Mutex
	refs map[string]deductRef
}

type deductRef struct {
	UserID      uint64
	AmountCents int64
	CreatedAt   time.Time
	// committed 表示这次扣款所在的事务已经提交。
	//
	// 未确认条目不能用于幂等命中：事务可能已回滚，余额其实没动。
	committed bool
}

// NewBalanceBridge 构造桥接。
//
// lots **不得为 nil**：余额扣款必须同时扣批次并写消费映射（FIN-LOT-1）。
// 少这一环时 `Σ 批次剩余 = 余额` 在每次扣款后都多出一笔差额，
// 而差额没有任何行能说明它去哪了。
func NewBalanceBridge(
	accounts *finance.AccountService,
	ledger *finance.LedgerService,
	lots *finance.DebitLotRecorder,
) (*BalanceBridge, error) {
	if accounts == nil {
		return nil, errors.New("adapter: *finance.AccountService 不能为 nil")
	}
	if ledger == nil {
		return nil, errors.New("adapter: *finance.LedgerService 不能为 nil（否则余额动了却无台账）")
	}
	if lots == nil {
		return nil, errors.New("adapter: *finance.DebitLotRecorder 不能为 nil（否则出账不扣批次，账实不符）")
	}
	return &BalanceBridge{
		accounts: accounts,
		ledger:   ledger,
		lots:     lots,
		currency: finance.CurrencyCNY,
		refs:     map[string]deductRef{},
	}, nil
}

// 编译期断言：必须满足 billing 的扣款契约。
var _ billing.BalanceCharger = (*BalanceBridge)(nil)

// Deduct 扣减余额并返回回补凭据。
//
// **幂等**：同一 `idempotencyKey` 重复调用不得重复扣款。
// 实现方式是「按 key 生成确定性 ref，重复调用直接返回同一个 ref」——
// 真正的资金幂等由 finance 的台账 + 幂等表保证（同一 key 只会产生一条台账）。
//
// **命中条件**：只有**已确认提交**的 ref 才走幂等短路。未确认条目说明上一次
// 尝试的事务还没提交（或已回滚），必须重新扣款，否则会「不扣钱但账单已付」。
//
// **必须由调用方在事务内调用**：`ApplyDeltaWithLock` 要求 ctx 上带活跃事务，
// 否则拿不到账户行锁（行锁在语句结束即释放），`LedgerService.Write` 也会
// 因凭据不活跃而拒绝。billing 侧由 `InvoicePaymentService` / `MixPaymentService`
// 经 `TxRunner.RunInTx` 保证。
func (b *BalanceBridge) Deduct(ctx context.Context, userID uint64, amountCents int64, idempotencyKey string) (string, error) {
	if amountCents <= 0 {
		return "", errors.New("adapter: 扣款金额必须大于 0")
	}
	if idempotencyKey == "" {
		return "", errors.New("adapter: 扣款必须带幂等键")
	}
	ref := b.refFor(userID, amountCents, idempotencyKey)

	// 已扣过且已提交：直接返回同一个 ref（幂等）
	b.mu.Lock()
	if d, ok := b.refs[ref]; ok && d.committed {
		b.mu.Unlock()
		return ref, nil
	}
	b.mu.Unlock()

	// 走 finance 的完整写路径。
	//
	// **必须接住 AccountLock 并写台账**：ApplyDeltaWithLock 返回的 lock 是
	// 「账户行锁已持有」的凭据，LedgerService.Write 要求它作为参数——
	// 这是 finance 域「钱动了必须有台账」的**类型级**保证。
	//
	// 早期版本用 `_` 丢掉了 lock、也没写台账：余额变了而台账没变，
	// 对账时表现为「账户余额与流水合计对不上」，且无法追溯是哪一笔。
	tx := asFinanceTx(ctx)
	//nolint:contextcheck // tx 由 asFinanceTx(ctx) 派生（内部 context.WithValue(ctx, ...)），
	// 取消传播与 trace 链路都在；contextcheck 只认形参类型是 context.Context 的调用。
	acc, lock, err := b.accounts.ApplyDeltaWithLock(tx, userID, b.currency, -amountCents)
	if err != nil {
		return "", fmt.Errorf("adapter: 扣减余额失败: %w", err)
	}
	if lock == nil || acc == nil {
		return "", errors.New("adapter: 扣款未返回账户与行锁凭据（finance 契约被违反）")
	}

	entryID, werr := b.ledger.Write(ctx, &finance.LedgerEntry{
		// AccountID 必须显式带上：cash 行缺它会被 validateEntry 直接拒绝
		// （「cash 台账行必须带 account_id」），且 Write 会拿它与行锁凭据比对。
		// 早期漏设时表现为「余额支付 100% 失败」，而报错在 ledger 层，不易定位。
		AccountID:   &acc.ID,
		UserID:      userID,
		AccountType: finance.AccountTypeCash,
		EventType:   finance.EventConsumption,
		ChangeCents: -amountCents,
		// BalanceAfterCents 取自**行锁内**读到的余额，不是事后重查
		BalanceAfterCents: acc.AvailableCents,
		Currency:          b.currency,
		SourceType:        "billing_invoice_payment",
		// SourceID 由调用方语义决定（这里是发票支付），当前接口未透传；
		// 留空会让台账无法回溯到具体账单——已知缺口，见 AUDIT-DEBT。
		OperatorType: "system",
	}, lock)
	if werr != nil {
		return "", fmt.Errorf("adapter: 写扣款台账失败（资金已变动，必须回滚）: %w", werr)
	}

	// **出账必须扣批次并写消费映射**（FIN-LOT-1）。
	//
	// 放在台账之后：消费映射需要出账台账行 ID，且 `fk_cons_entry` 要求
	// 台账行先落库。任何一步失败都整笔回滚——批次扣了而映射没写，
	// 会让「这笔钱从哪几个批次来」永久失去证据。
	if lerr := b.lots.RecordDebit(ctx, acc.ID, userID, entryID, amountCents,
		"billing_invoice_payment", nil); lerr != nil {
		return "", fmt.Errorf("adapter: 扣减批次/写消费映射失败（资金已变动，必须回滚）: %w", lerr)
	}

	b.mu.Lock()
	b.refs[ref] = deductRef{UserID: userID, AmountCents: amountCents, CreatedAt: time.Now().UTC()}
	b.mu.Unlock()
	return ref, nil
}

// DiscardDeduct 丢弃一次「事务已回滚」的扣款幂等缓存。
//
// **为什么需要**：refs 是**跨请求**的幂等记忆，而余额变动本身只在事务提交后
// 才成立。若事务回滚（余额没变）却把 ref 留在 map 里，同一个幂等键的重试
// 会命中 Deduct 的幂等短路直接返回成功——结果是**没扣钱却把账单置为已付**，
// 等于免费开通。
//
// **只删未确认条目**：已确认（committed）的扣款是真实发生的资金变动，
// 删掉它会让滞留回补/重放按 ref 找不到记录，钱永远回不来。
// 那属于调用方误用，直接报错而不是静默忽略。
func (b *BalanceBridge) DiscardDeduct(_ context.Context, ref string) error {
	if ref == "" {
		return errors.New("adapter: 丢弃扣款缓存必须带凭据 ref")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	d, ok := b.refs[ref]
	if !ok {
		// 不存在视为已清理：清理本身要能重试。
		return nil
	}
	if d.committed {
		return fmt.Errorf("adapter: 扣款凭据 %q 已确认提交，不能丢弃（删除会让回补失去依据）", ref)
	}
	delete(b.refs, ref)
	return nil
}

// CommitDeduct 标记 ref 的扣款已随事务提交。
//
// 提交后该 ref 才可用于跨请求幂等与按 ref 回补。重复调用视为成功（幂等）。
func (b *BalanceBridge) CommitDeduct(_ context.Context, ref string) error {
	if ref == "" {
		return errors.New("adapter: 确认扣款缓存必须带凭据 ref")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	d, ok := b.refs[ref]
	if !ok {
		// 缓存丢失（或实现方未经过 Deduct）：不能凭空造一条，
		// 否则回补会按一个不存在的扣款去加钱。
		return fmt.Errorf("adapter: 扣款凭据 %q 不存在，无法确认提交", ref)
	}
	d.committed = true
	b.refs[ref] = d
	return nil
}

// 编译期断言：必须满足 billing 的可选缓存能力（事务提交/回滚路径依赖它）。
var _ billing.DeductCache = (*BalanceBridge)(nil)

// Restore 按 ref 回补已扣余额。
//
// **幂等**：同一 ref 重复回补不得重复加钱（回补后从 refs 删除，
// 第二次调用会因为找不到 ref 而报错，而不是静默成功）。
//
// **只接受已确认提交的 ref**：未确认的扣款可能已随事务回滚，按它回补等于
// 凭空加钱。未确认条目在事务失败时由 DiscardDeduct 清掉。
func (b *BalanceBridge) Restore(ctx context.Context, userID uint64, _ int64, ref string) error {
	if ref == "" {
		return errors.New("adapter: 回补必须带凭据 ref（空 ref 无法证明对应哪次扣款）")
	}

	b.mu.Lock()
	d, ok := b.refs[ref]
	if ok && d.committed {
		delete(b.refs, ref) // 先删：防止并发重复回补
	}
	b.mu.Unlock()

	if !ok {
		// **找不到就报错，不静默成功**：那会让「钱被扣了但没回补」
		// 看起来像「已经回补」，掩盖真实缺口。
		return fmt.Errorf("adapter: 回补凭据 %q 不存在（可能已回补或进程重启丢失）", ref)
	}
	if !d.committed {
		// 扣款所在事务未确认提交：余额没变，回补会凭空造钱。
		return fmt.Errorf("adapter: 回补凭据 %q 的扣款尚未确认提交，拒绝回补", ref)
	}
	if d.UserID != userID {
		return fmt.Errorf("adapter: 回补凭据 %q 属于用户 %d，与请求的用户 %d 不符", ref, d.UserID, userID)
	}

	tx := asFinanceTx(ctx)
	//nolint:contextcheck // 同上：tx 派生自入参 ctx。
	acc, lock, err := b.accounts.ApplyDeltaWithLock(tx, userID, b.currency, d.AmountCents)
	if err != nil {
		// 回补失败：把 ref 放回去，允许下次重试
		b.mu.Lock()
		b.refs[ref] = d
		b.mu.Unlock()
		return fmt.Errorf("adapter: 回补余额失败: %w", err)
	}
	if lock == nil || acc == nil {
		b.mu.Lock()
		b.refs[ref] = d
		b.mu.Unlock()
		return errors.New("adapter: 回补未返回账户与行锁凭据（finance 契约被违反）")
	}

	// 回补也必须写台账：余额动了却没有流水，同样破坏对账恒等式。
	entryID, werr := b.ledger.Write(ctx, &finance.LedgerEntry{
		// 同 Deduct：回补也是 cash 行，缺 account_id 会被拒绝，
		// 且必须与行锁凭据指向同一账户（否则「锁 A 记 B」）。
		AccountID:         &acc.ID,
		UserID:            userID,
		AccountType:       finance.AccountTypeCash,
		EventType:         finance.EventRefundCredit,
		ChangeCents:       d.AmountCents,
		BalanceAfterCents: acc.AvailableCents,
		Currency:          b.currency,
		SourceType:        "billing_payment_restore",
		OperatorType:      "system",
	}, lock)
	if werr != nil {
		b.mu.Lock()
		b.refs[ref] = d
		b.mu.Unlock()
		return fmt.Errorf("adapter: 写回补台账失败（资金已变动，必须回滚）: %w", werr)
	}

	// **入账必须建批次**（与 Deduct 对称）：只加余额不建批次，
	// `Σ 批次剩余 = 余额` 会在回补后出现一个「有余额但无来源」的差额，
	// 对账时表现为批次恒等式失败，却没有任何一笔能定位。
	// entry_id 是幂等键，重复回补会被唯一约束挡住（不会重复建批次）。
	if cerr := b.lots.RecordCredit(ctx, acc.ID, userID, entryID, d.AmountCents,
		"billing_payment_restore", nil); cerr != nil {
		b.mu.Lock()
		b.refs[ref] = d
		b.mu.Unlock()
		return fmt.Errorf("adapter: 建回补批次失败（资金已变动，必须回滚）: %w", cerr)
	}
	return nil
}

// refFor 生成确定性的回补凭据。
//
// **确定性很重要**：同一幂等键在重放时必须得到同一个 ref，
// 否则调用方无法用首次的 ref 去回补。
func (b *BalanceBridge) refFor(userID uint64, amountCents int64, idempotencyKey string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d\x00%d\x00%s", userID, amountCents, idempotencyKey)
	return "bal-" + hex.EncodeToString(h.Sum(nil))[:32]
}

// financeTxKey 是「事务状态」在 context 里的键。
//
// 不用自定义 struct 直接包 ctx，而是走 context.WithValue：
// 这样 `contextcheck` 能看出新 ctx **派生自**调用方的 ctx，
// 而不是一个凭空造出来的新 context（那会切断取消传播与 trace 链路）。
type financeTxKey struct{}

// asFinanceTx 把 ctx 包装成 finance.TxContext。
//
// **前提**：ctx 已由适配器的事务作用域标记为「在事务内」。
// 见 txscope.go 的 scopeFrom。
func asFinanceTx(ctx context.Context) finance.TxContext {
	inTx := scopeFrom(ctx) != nil
	return &financeTx{Context: context.WithValue(ctx, financeTxKey{}, inTx), inTx: inTx}
}

// financeTx 是 TxContext 的适配实现。
type financeTx struct {
	context.Context
	inTx bool
}

func (t *financeTx) InTransaction() bool { return t.inTx }
