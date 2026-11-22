package adapter

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/finance"
)

// BalanceBridge 把 finance 的账户能力桥接成 billing 需要的 `BalanceCharger`
// 与 `BalanceOperator`（后者嵌入前者，见 internal/billing/mix_payment.go）。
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
	// refs 是回补凭据的持久化存储（C-3）。
	//
	// **必须持久化**：旧实现用进程内 map，多实例重试会重复扣款、重启后回补按
	// ref 找不到记录（用户预扣的钱永远回不来）。生产实现是 `finance_deduct_refs`
	// 表（dbDeductRefStore）；测试可注入内存实现。
	refs deductRefStore
}

// 编译期断言：必须满足 billing 的扣款契约（以及建立在它之上的余额操作契约）。
var (
	_ billing.BalanceCharger  = (*BalanceBridge)(nil)
	_ billing.BalanceOperator = (*BalanceBridge)(nil)
)

// deductRefRecord 是一条回补凭据的两态快照。
type deductRefRecord struct {
	InvoiceID   uint64
	UserID      uint64
	AmountCents int64
	Committed   bool
}

// deductRefStore 是回补凭据的持久化契约（C-3）。
//
// 所有方法都必须跨实例一致：生产实现走 DB（唯一键 + 事务），测试可用内存。
type deductRefStore interface {
	// Get 读取一条凭据；不存在返回 sql.ErrNoRows（调用方据此区分幂等命中）。
	Get(ctx context.Context, ref string) (deductRefRecord, error)
	// Insert 写一条凭据（committed 指定两态）。
	Insert(ctx context.Context, ref string, rec deductRefRecord) error
	// Commit 把凭据标记为已确认；0 行 = 凭据不存在。
	Commit(ctx context.Context, ref string) (int64, error)
	// Delete 删除一条凭据；返回受影响行数（0 = 不存在）。用于回补认领。
	Delete(ctx context.Context, ref string) (int64, error)
	// DeleteUncommitted 只删除未确认凭据；0 = 已确认或不存在。
	DeleteUncommitted(ctx context.Context, ref string) (int64, error)
}

// dbDeductRefStore 是 deductRefStore 的 DB 实现（`finance_deduct_refs`）。
//
// queries 在事务作用域内自动绑定事务：Deduct 写凭据必须与扣款同事务。
type dbDeductRefStore struct{ db *sql.DB }

func (s *dbDeductRefStore) queries(ctx context.Context) *dbgen.Queries {
	if sc := scopeFrom(ctx); sc != nil && sc.q != nil {
		return sc.q
	}
	return dbgen.New(s.db)
}

func (s *dbDeductRefStore) Get(ctx context.Context, ref string) (deductRefRecord, error) {
	row, err := s.queries(ctx).GetDeductRef(ctx, ref)
	if err != nil {
		return deductRefRecord{}, err
	}
	return deductRefRecord{
		InvoiceID:   row.InvoiceID,
		UserID:      row.UserID,
		AmountCents: row.AmountCents,
		Committed:   row.Committed,
	}, nil
}

func (s *dbDeductRefStore) Insert(ctx context.Context, ref string, rec deductRefRecord) error {
	if rec.Committed {
		return s.queries(ctx).InsertCommittedDeductRef(ctx, dbgen.InsertCommittedDeductRefParams{
			Ref: ref, InvoiceID: rec.InvoiceID, UserID: rec.UserID, AmountCents: rec.AmountCents,
		})
	}
	return s.queries(ctx).InsertDeductRef(ctx, dbgen.InsertDeductRefParams{
		Ref: ref, InvoiceID: rec.InvoiceID, UserID: rec.UserID, AmountCents: rec.AmountCents,
	})
}

func (s *dbDeductRefStore) Commit(ctx context.Context, ref string) (int64, error) {
	return s.queries(ctx).CommitDeductRef(ctx, ref)
}

func (s *dbDeductRefStore) Delete(ctx context.Context, ref string) (int64, error) {
	return s.queries(ctx).DeleteDeductRef(ctx, ref)
}

func (s *dbDeductRefStore) DeleteUncommitted(ctx context.Context, ref string) (int64, error) {
	return s.queries(ctx).DeleteUncommittedDeductRef(ctx, ref)
}

// NewBalanceBridge 构造桥接。
//
// lots **不得为 nil**：余额扣款必须同时扣批次并写消费映射（FIN-LOT-1）。
// db **不得为 nil**：回补凭据必须持久化（C-3），否则多实例/重启下资金幂等失效。
func NewBalanceBridge(
	db *sql.DB,
	accounts *finance.AccountService,
	ledger *finance.LedgerService,
	lots *finance.DebitLotRecorder,
) (*BalanceBridge, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（回补凭据必须持久化）")
	}
	return newBalanceBridge(&dbDeductRefStore{db: db}, accounts, ledger, lots)
}

// newBalanceBridge 是构造的公共实现，refs 可注入（生产=DB，测试=内存）。
func newBalanceBridge(
	refs deductRefStore,
	accounts *finance.AccountService,
	ledger *finance.LedgerService,
	lots *finance.DebitLotRecorder,
) (*BalanceBridge, error) {
	if refs == nil {
		return nil, errors.New("adapter: 回补凭据存储不能为 nil（否则回补无法跨请求定位）")
	}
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
		refs:     refs,
	}, nil
}

// Deduct 扣减余额并返回回补凭据。
//
// **幂等**：同一 `(invoiceID, userID, amountCents, idempotencyKey)` 重复调用不得
// 重复扣款。实现方式是「按这四元组生成确定性 ref，重复调用直接返回同一个 ref」——
// 真正的资金幂等由 finance 的台账 + 幂等表保证（同一 key 只会产生一条台账）。
//
// **账单维度必须进 ref**：去掉它时，同一用户对两张金额相同、幂等键也相同
// （客户端重试、批量代扣复用 key）的账单，第二张会命中第一张的幂等短路——
// 返回一个「已成功」的 ref，余额却只扣了一次，第二张账单随后被置为已付。
//
// **命中条件**：只有**已确认提交**的 ref 才走幂等短路。未确认条目说明上一次
// 尝试的事务还没提交（或已回滚），必须重新扣款，否则会「不扣钱但账单已付」。
//
// **必须由调用方在事务内调用**：`ApplyDeltaWithLock` 要求 ctx 上带活跃事务，
// 否则拿不到账户行锁（行锁在语句结束即释放），`LedgerService.Write` 也会
// 因凭据不活跃而拒绝。billing 侧由 `InvoicePaymentService` / `MixPaymentService`
// 经 `TxRunner.RunInTx` 保证。
func (b *BalanceBridge) Deduct(
	ctx context.Context,
	invoiceID, userID uint64,
	amountCents int64,
	idempotencyKey string,
) (string, error) {
	// 账单 ID 是血缘主键，也是幂等 ref 的一部分：缺失时绝不能「照扣不误」，
	// 那会留下一条无法回溯到任何账单的扣款，且与其它账单共享幂等记录。
	if invoiceID == 0 {
		return "", errors.New("adapter: 扣款必须带正的账单 ID（否则台账与消费映射无法回溯到账单）")
	}
	if amountCents <= 0 {
		return "", errors.New("adapter: 扣款金额必须大于 0")
	}
	if idempotencyKey == "" {
		return "", errors.New("adapter: 扣款必须带幂等键")
	}
	ref := b.refFor(invoiceID, userID, amountCents, idempotencyKey)

	// 已扣过且已提交：直接返回同一个 ref（幂等）。
	//
	// **跨实例安全**：凭据在库里，实例 A 写入的 committed=1 记录，实例 B 也读得到
	// （旧实现用进程内 map，落到 B 就 miss → 重复扣款）。未确认（committed=0）
	// 说明上次事务结果未知，必须重新扣款，不能幂等短路。
	if existing, gerr := b.refs.Get(ctx, ref); gerr == nil {
		if existing.Committed {
			return ref, nil
		}
	} else if !errors.Is(gerr, sql.ErrNoRows) {
		return "", fmt.Errorf("adapter: 读取扣款凭据失败: %w", gerr)
	}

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
		// SourceID 写账单 ID：台账行必须能回答「这笔钱是为哪张账单扣的」。
		// 留空时按账单维度对账只能靠金额与时间的巧合，无法证明资金来源。
		SourceID:     &invoiceID,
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
	//
	// sourceID 与台账行同口径（账单 ID）：血缘证据不能只在台账上有、
	// 在消费映射上缺失，否则按账单追溯批次来源时会出现断点。
	if lerr := b.lots.RecordDebit(ctx, acc.ID, userID, entryID, amountCents,
		"billing_invoice_payment", &invoiceID); lerr != nil {
		return "", fmt.Errorf("adapter: 扣减批次/写消费映射失败（资金已变动，必须回滚）: %w", lerr)
	}

	// 写凭据（committed=0），与本笔扣款在同一事务：事务回滚时凭据一并回滚，
	// 不会留下「凭据在、钱没扣」的假记录。
	if ierr := b.refs.Insert(ctx, ref, deductRefRecord{
		InvoiceID:   invoiceID,
		UserID:      userID,
		AmountCents: amountCents,
	}); ierr != nil {
		return "", fmt.Errorf("adapter: 写入扣款凭据失败（资金已变动，必须回滚）: %w", ierr)
	}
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
//
// 在**事务回滚后**调用：此时 ctx 的事务作用域已结束，走连接池即可。
func (b *BalanceBridge) DiscardDeduct(ctx context.Context, ref string) error {
	if ref == "" {
		return errors.New("adapter: 丢弃扣款缓存必须带凭据 ref")
	}
	// 先查存在性 + committed：区分「不存在(已清理)」「已确认(误用)」「未确认(可删)」。
	existing, gerr := b.refs.Get(ctx, ref)
	if errors.Is(gerr, sql.ErrNoRows) {
		// 不存在视为已清理：清理本身要能重试。
		return nil
	}
	if gerr != nil {
		return fmt.Errorf("adapter: 读取扣款凭据失败: %w", gerr)
	}
	if existing.Committed {
		return fmt.Errorf("adapter: 扣款凭据 %q 已确认提交，不能丢弃（删除会让回补失去依据）", ref)
	}
	if _, derr := b.refs.DeleteUncommitted(ctx, ref); derr != nil {
		return fmt.Errorf("adapter: 删除未确认扣款凭据失败: %w", derr)
	}
	return nil
}

// CommitDeduct 标记 ref 的扣款已随事务提交。
//
// 提交后该 ref 才可用于跨请求幂等与按 ref 回补。重复调用视为成功（幂等）。
//
// 在**事务提交后**调用：此时 ctx 的事务作用域已结束（或仍在收尾），
// 走连接池把 committed 置 1。
func (b *BalanceBridge) CommitDeduct(ctx context.Context, ref string) error {
	if ref == "" {
		return errors.New("adapter: 确认扣款缓存必须带凭据 ref")
	}
	n, merr := b.refs.Commit(ctx, ref)
	if merr != nil {
		return fmt.Errorf("adapter: 确认扣款凭据失败: %w", merr)
	}
	if n == 0 {
		// 凭据丢失（或实现方未经过 Deduct）：不能凭空造一条，
		// 否则回补会按一个不存在的扣款去加钱。
		return fmt.Errorf("adapter: 扣款凭据 %q 不存在，无法确认提交", ref)
	}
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
//
// **先校验归属，再删除缓存**：删除是「这次回补已认领」的唯一凭据，
// 一旦删掉，真正的持有人就再也补不回来了。因此 userID 对不上时必须
// 原样保留 ref 并报错——否则任何调用方（含配置错误的批处理）传错 userID
// 一次，就会把别人一笔合法扣款的回补路径永久毁掉，而账面只显示「凭据不存在」。
func (b *BalanceBridge) Restore(ctx context.Context, userID uint64, _ int64, ref string) error {
	if ref == "" {
		return errors.New("adapter: 回补必须带凭据 ref（空 ref 无法证明对应哪次扣款）")
	}

	// 先读凭据校验三种「不能认领」的情形（找不到 / 未确认 / 归属不符）。
	existing, gerr := b.refs.Get(ctx, ref)
	if errors.Is(gerr, sql.ErrNoRows) {
		// **找不到就报错，不静默成功**：那会让「钱被扣了但没回补」
		// 看起来像「已经回补」，掩盖真实缺口。
		return fmt.Errorf("adapter: 回补凭据 %q 不存在（可能已回补）", ref)
	}
	if gerr != nil {
		return fmt.Errorf("adapter: 读取回补凭据失败: %w", gerr)
	}
	if !existing.Committed {
		// 扣款所在事务未确认提交：余额没变，回补会凭空造钱。
		return fmt.Errorf("adapter: 回补凭据 %q 的扣款尚未确认提交，拒绝回补", ref)
	}
	if existing.UserID != userID {
		// **归属不符时原样保留 ref**：删除是「这次回补已认领」的唯一凭据，
		// 一旦删掉，真正的持有人就再也补不回来了。
		return fmt.Errorf("adapter: 回补凭据 %q 属于用户 %d，与请求的用户 %d 不符", ref, existing.UserID, userID)
	}

	// **原子认领**：单条 DELETE，只有一方删除成功（rows=1）；并发的第二次调用
	// rows=0，直接视为已认领，不再加钱（替代旧实现的「锁内删除」）。
	claimed, cerr := b.refs.Delete(ctx, ref)
	if cerr != nil {
		return fmt.Errorf("adapter: 认领回补凭据失败: %w", cerr)
	}
	if claimed == 0 {
		return fmt.Errorf("adapter: 回补凭据 %q 已被并发认领（不重复回补）", ref)
	}

	// 认领失败（后续步骤报错）时把凭据放回，允许下次重试。
	// 注意：认领即删除，此处已删除；后续失败需重新插入一条 committed=1 的凭据。
	restoreRef := func() error {
		return b.refs.Insert(ctx, ref, deductRefRecord{
			InvoiceID:   existing.InvoiceID,
			UserID:      existing.UserID,
			AmountCents: existing.AmountCents,
			Committed:   true,
		})
	}

	tx := asFinanceTx(ctx)
	//nolint:contextcheck // 同上：tx 派生自入参 ctx。
	acc, lock, err := b.accounts.ApplyDeltaWithLock(tx, userID, b.currency, existing.AmountCents)
	if err != nil {
		// 回补失败：把 ref 放回去，允许下次重试。
		if rerr := restoreRef(); rerr != nil {
			return fmt.Errorf("adapter: 回补余额失败且恢复凭据失败（需人工核对）: %w", errors.Join(err, rerr))
		}
		return fmt.Errorf("adapter: 回补余额失败: %w", err)
	}
	if lock == nil || acc == nil {
		if rerr := restoreRef(); rerr != nil {
			return errors.New("adapter: 回补未返回账户与行锁凭据，且恢复凭据失败（需人工核对）")
		}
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
		ChangeCents:       existing.AmountCents,
		BalanceAfterCents: acc.AvailableCents,
		Currency:          b.currency,
		SourceType:        "billing_payment_restore",
		// 回补同样要带账单 ID：否则「这张账单的预扣被撤销过」只能靠 ref 反推，
		// 而 ref 是进程内凭据，重启即丢。
		SourceID:     &existing.InvoiceID,
		OperatorType: "system",
	}, lock)
	if werr != nil {
		if rerr := restoreRef(); rerr != nil {
			return fmt.Errorf("adapter: 写回补台账失败且恢复凭据失败（需人工核对）: %w", errors.Join(werr, rerr))
		}
		return fmt.Errorf("adapter: 写回补台账失败（资金已变动，必须回滚）: %w", werr)
	}

	// **入账必须建批次**（与 Deduct 对称）：只加余额不建批次，
	// `Σ 批次剩余 = 余额` 会在回补后出现一个「有余额但无来源」的差额，
	// 对账时表现为批次恒等式失败，却没有任何一笔能定位。
	// entry_id 是幂等键，重复回补会被唯一约束挡住（不会重复建批次）。
	if cerr := b.lots.RecordCredit(ctx, acc.ID, userID, entryID, existing.AmountCents,
		"billing_payment_restore", &existing.InvoiceID); cerr != nil {
		if rerr := restoreRef(); rerr != nil {
			return fmt.Errorf("adapter: 建回补批次失败且恢复凭据失败（需人工核对）: %w", errors.Join(cerr, rerr))
		}
		return fmt.Errorf("adapter: 建回补批次失败（资金已变动，必须回滚）: %w", cerr)
	}
	return nil
}

// refFor 生成确定性的回补凭据。
//
// **确定性很重要**：同一幂等键在重放时必须得到同一个 ref，
// 否则调用方无法用首次的 ref 去回补。
//
// **账单 ID 必须参与哈希**：不动它时，同一用户在不同账单上复用
// 「金额 + 幂等键」（客户端重试串了、代扣批次复用 key 都真实发生过）
// 会得到同一个 ref，第二张账单命中第一张的幂等短路——不扣钱，却照样落账。
func (b *BalanceBridge) refFor(invoiceID, userID uint64, amountCents int64, idempotencyKey string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d\x00%d\x00%d\x00%s", invoiceID, userID, amountCents, idempotencyKey)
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
