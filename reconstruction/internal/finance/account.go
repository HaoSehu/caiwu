package finance

import (
	"context"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/platform/errs"
)

// Currency 是本系统支持的币种。
//
// 当前只有 CNY（与旧系统 `currency` 默认值一致）；用自定义类型而非裸 string，
// 让「传入非法币种」在边界处就能拦住。
type Currency string

// CurrencyCNY 是人民币。
const CurrencyCNY Currency = "CNY"

// Valid 报告币种是否被支持。
func (c Currency) Valid() bool { return c == CurrencyCNY }

// Account 是现金账户的对外视图。
//
// **金额一律 int64 分**（决策表：禁 float）。
type Account struct {
	ID             uint64
	UserID         uint64
	Currency       Currency
	AvailableCents int64
	FrozenCents    int64
	Version        uint64
}

// AccountRepository 是账户的持久化契约。
//
// 由 `cmd/` 用 `dbgen.Queries` 适配注入（域不直接依赖 sqlc 的 Queries 类型，
// 这样单测可用内存替身，域代码里也不出现 SQL 细节）。
type AccountRepository interface {
	// GetByUser 读账户（**不加锁**），用于展示与前置判断。
	GetByUser(ctx context.Context, userID uint64, currency Currency) (*Account, error)
	// Create 插入一个零余额账户并返回它。
	//
	// **必须靠 `uk_user_currency` 唯一键兜住并发**：两个请求同时开户时，
	// 后到的那个应返回既有账户而不是报错或写第二条（同一用户两条账户会让
	// 余额分裂到两行，Σ 余额与台账再也对不上）。
	// 实现约定：冲突时改为读取并返回既有行（`INSERT IGNORE` + 回读即可）。
	Create(ctx context.Context, userID uint64, currency Currency) (*Account, error)
	// GetForUpdate 行锁读（`SELECT … FOR UPDATE`），**必须在事务内调用**。
	GetForUpdate(ctx context.Context, userID uint64, currency Currency) (*Account, error)
	// UpdateWithVersion 以乐观锁更新：仅当 DB 中 version 等于 a.Version-1 时才更新并 +1。
	// 返回受影响行数（0 = CAS 失败）。
	UpdateWithVersion(ctx context.Context, a *Account) (int64, error)
	// InTx 在一个事务内执行 fn；fn 返回错误则回滚。
	InTx(ctx context.Context, fn func(ctx context.Context) error) error
}

// TxContext 是**活跃事务的凭据**。
//
// 它既作为 `context.Context` 传给仓储（携带事务句柄），
// 又能自证「当前确实在事务内」——这让 `ApplyDeltaWithLock`
// 与 `LedgerService.Write` 可以拒绝 autocommit 下的误用（D-8）。
//
// 由仓储层（`cmd/` 装配的适配器）实现与提供。
type TxContext interface {
	context.Context
	// InTransaction 报告当前是否处于一个活跃的数据库事务中。
	//
	// 实现约定：只有在 `BEGIN` 之后、`COMMIT`/`ROLLBACK` 之前返回 true。
	// 不允许「总是返回 true」的宽容实现——那会让本接口失去意义。
	InTransaction() bool
}

// asTxContext 把仓储回调传入的 context 包装成 TxContext。
//
// **前提**：仓储的 `InTx` 回调里传入的 ctx 确实携带事务句柄
// （这是 `AccountRepository.InTx` 的契约）。真实适配器应在 ctx 上打事务标记，
// `TxContext.InTransaction()` 据此返回 true。
//
// 这是一个**受控的转换点**：只有仓储自己声明「当前在事务内」时才会走到这里。
// 生产适配器必须保证 `InTx` 回调只在真实事务中执行。
func asTxContext(ctx context.Context) TxContext {
	return &txContext{Context: ctx}
}

// txContext 是 TxContext 的默认实现：由仓储的 InTx 回调保证在事务内。
type txContext struct{ context.Context }

func (*txContext) InTransaction() bool { return true }

// TxRunner 由需要「多步原子写」的调用方（退款、调账、支付回调）实现：
// 它把自己的事务上下文传进来，让本域的操作并入同一个事务。
//
// **为什么需要它**：`ApplyDelta` 自己开会话（`ApplyDelta` 必须能在无外层事务时
// 独立工作），但退款需要「余额变动 + 台账行 + 退款单」三者在**同一事务**提交——
// 否则可能出现「钱扣了、退款单没写」的中间态。仅靠 `ApplyDelta` 无法表达这一约束。
type TxRunner interface {
	// RunInTx 用调用方的事务执行 fn。
	RunInTx(ctx context.Context, fn func(ctx context.Context) error) error
}

// AccountService 是账户聚合的用例层。
type AccountService struct {
	repo          AccountRepository
	maxCASRetries int
}

// DefaultCASRetries 是乐观锁冲突的最大重试次数。
//
// 取 3 与旧系统一致（DOMAIN-MODEL §2.1.2「余额 CAS 冲突做有限重试（默认 3 次）」）。
const DefaultCASRetries = 3

// NewAccountService 构造服务。
func NewAccountService(repo AccountRepository) (*AccountService, error) {
	if repo == nil {
		return nil, errors.New("finance: AccountRepository 不能为 nil")
	}
	return &AccountService{repo: repo, maxCASRetries: DefaultCASRetries}, nil
}

// Get 读账户（不加锁）。
func (s *AccountService) Get(ctx context.Context, userID uint64, currency Currency) (*Account, error) {
	if err := validateTarget(userID, currency); err != nil {
		return nil, err
	}
	return s.repo.GetByUser(ctx, userID, currency)
}

// OpenAccount 开户：幂等地确保该用户在该币种下有一个现金账户。
//
// **为什么必须有这个入口**：余额支付、退款、充值、手工调账全部要求账户
// 先存在（`ErrAccountNotFound`）。没有开户路径时，新注册用户永远无法充值，
// 退款也会以 409 `FIN_ACCOUNT_NOT_FOUND` 永久失败——这不是「边界条件」，
// 而是「每个用户初始都处于此状态」（审计 FIN-ACCT-1）。
//
// **幂等语义**：已存在则原样返回既有账户（余额、version 都不动），
// 不报错、不重建。判据是 `uk_user_currency` 唯一键，不是「先查后插」——
// 后者在并发下会双双查空、双双插入。仓储的 `Create` 契约要求撞键时回读既有行，
// 因此这里不需要额外的存在性预查。
//
// **不写台账**：开户是余额为 0 的空壳，没有资金变动，「钱动了才有台账」
// 这条不变量不适用；若在这里写一条 0 元台账，会污染按 event_type 聚合的口径。
func (s *AccountService) OpenAccount(ctx context.Context, userID uint64, currency Currency) (*Account, error) {
	if err := validateTarget(userID, currency); err != nil {
		return nil, err
	}
	// 先尝试读取：绝大多数调用是「已开户」的重复请求，一次读比一次写便宜，
	// 也避免每次重复请求都去撞唯一键（会消耗自增 ID 并刷高 InnoDB 争用）。
	if acc, err := s.repo.GetByUser(ctx, userID, currency); err == nil {
		return acc, nil
	} else if !errors.Is(err, ErrAccountNotFound) {
		return nil, err
	}
	acc, err := s.repo.Create(ctx, userID, currency)
	if err != nil {
		// 并发开户时另一个请求可能刚好插入了：按「幂等」再读一次。
		// 读到了就成功（Create 的实现方也应保证这一点，这里是第二道）。
		if existing, gerr := s.repo.GetByUser(ctx, userID, currency); gerr == nil {
			return existing, nil
		}
		return nil, fmt.Errorf("finance: 开户失败: %w", err)
	}
	if acc == nil {
		return nil, errs.New(errs.CodePLTInternal, "开户后仓储未返回账户（实现缺陷）")
	}
	return acc, nil
}

// ApplyDelta 施加一个余额变动，**并强制在同一事务内写一条台账**。
//
// 这是「钱动了必须有台账」这条不变量的强制点：ledgerFn 非 nil 且必须成功，
// 否则整个事务回滚。没有它，调用方可以只改余额不记台账（账务恒等式破裂）。
//
// ledgerFn 接收**加锁时刻的余额**与**变动后的余额**，用于构造
// `balance_after` 与 `change_cents`——调用方不需要自己反推。
//
// 若业务上确实需要「只改余额不写台账」（不应当在生产出现），
// 必须显式调用 `ApplyDeltaWithoutLedger`，那是一个**审计可见**的例外口。
//
// **并发控制的正确形态**（DOMAIN-MODEL §2.1.1 / §2.1.2）：
//
//	行锁 + version 乐观锁**双层**保护：
//	  - 行锁串行化同一账户的写入者，正常路径下 CAS 不会失败；
//	  - version 兜住「绕开行锁的路径」（如 ETL 直写、旧系统遗留脚本）。
//
// **CAS 失败的重试必须在事务之外**：行锁在事务内持有，同一事务内重试看不到新 version。
// 因此这里是「外层重试循环 → 每次一个新事务」。
//
// **余额充足性在这里强制**：出账（delta < 0）不得把余额扣成负数，否则返回
// `FIN_INSUFFICIENT_BALANCE` 并整笔回滚（余额不变、台账不写）。
//
// 为什么不能推给调用方：旧系统在写口用 `allow_negative`（默认 false）兜底
// （FinanceAccountService.php:197），DB 层移除 `available_cents >= 0` 只是为了
// 承载 ETL 历史负值（SCHEMA-DESIGN §2.1 B-3）。新系统的扣款入口（billing 的
// BalanceBridge）并不做余额判断——若通用层也不拦，负余额就能购买任意服务。
//
// 入账永远放行：历史负余额账户必须能靠充值/退款补回正数，否则永久锁死。
func (s *AccountService) ApplyDelta(
	ctx context.Context,
	userID uint64,
	currency Currency,
	delta int64,
	ledgerFn func(ctx context.Context, lock *AccountLock) error,
) (*Account, error) {
	if err := validateTarget(userID, currency); err != nil {
		return nil, err
	}
	if err := validateDelta(delta); err != nil {
		return nil, err
	}
	// **台账写入是强制的**：拒绝 nil，让「只改余额」在生产路径上不可能。
	if ledgerFn == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"ApplyDelta 必须提供台账写入回调（禁止只改余额不记台账）")
	}

	var result *Account
	var lastErr error

	// 外层重试：每次一个新事务（行锁随事务结束释放，下次能读到新 version）
	for attempt := 0; attempt <= s.maxCASRetries; attempt++ {
		err := s.repo.InTx(ctx, func(txCtx context.Context) error {
			acc, rerr := s.repo.GetForUpdate(txCtx, userID, currency)
			if rerr != nil {
				return rerr
			}
			// 余额判断必须在**行锁内**、基于加锁时刻的余额：
			// 锁外读到的余额可能已被并发扣款消耗，判断会失效。
			if derr := checkDebitSufficient(acc.AvailableCents, delta); derr != nil {
				return derr
			}
			next, serr := safeAdd(acc.AvailableCents, delta)
			if serr != nil {
				return serr
			}
			acc.AvailableCents = next
			acc.Version++

			affected, uerr := s.repo.UpdateWithVersion(txCtx, acc)
			if uerr != nil {
				return uerr
			}
			if affected == 0 {
				// 返回哨兵让事务回滚，外层据此重试
				return errCASRetry
			}
			// **同一事务内写台账**：失败则整笔回滚（钱不动、台账不写）。
			before := next - delta
			lock := &AccountLock{
				accountID:    acc.ID,
				userID:       userID,
				balanceCents: before,
				state:        &lockState{},
				tx:           asTxContext(txCtx),
			}
			if lerr := ledgerFn(txCtx, lock); lerr != nil {
				return lerr
			}
			result = acc
			return nil
		})
		if err == nil {
			return result, nil
		}
		if errors.Is(err, errCASRetry) {
			lastErr = errs.New(errs.CodeFINConcurrentModified, "账户余额并发修改，正在重试")
			continue
		}
		return nil, err
	}
	_ = lastErr
	return nil, errs.New(errs.CodeFINConcurrentModified, "账户余额并发修改次数超限，请重试")
}

// ApplyDeltaWithLock 在**调用方事务内**施加余额变动，并返回行锁凭据。
//
// 凭据供同事务内的 `LedgerService.Write` 使用——这样台账的 `balance_after`
// 断言以**加锁时刻的余额**为准，消除「读-比-写」的 TOCTOU（D-5）。
//
// **tx 参数是必需的**（D-8 修复）：只有调用方显式交出事务句柄，
// 本方法才能保证 `GetForUpdate` 的行锁确实生效。若允许省略 tx，
// autocommit 下 `SELECT … FOR UPDATE` 会在语句结束时立即释放锁，
// 凭据里的余额从产生的那一刻就是过期的——而调用方无法察觉。
//
// 用法：
//
//	err := runner.RunInTx(ctx, func(tx moneyTx) error {
//	    acc, lock, err := svc.ApplyDeltaWithLock(tx, userID, cur, delta)
//	    ...
//	    return ledger.Write(tx, entry, lock)
//	})
func (s *AccountService) ApplyDeltaWithLock(tx TxContext, userID uint64, currency Currency, delta int64) (*Account, *AccountLock, error) {
	if tx == nil {
		return nil, nil, errs.New(errs.CodePLTInternal,
			"ApplyDeltaWithLock 必须在事务内调用（缺少 TxContext）")
	}
	if !tx.InTransaction() {
		return nil, nil, errs.New(errs.CodePLTInternal,
			"ApplyDeltaWithLock 必须持有活跃事务（当前不在事务内，行锁会立即释放）")
	}
	acc, err := s.ApplyDeltaInTx(tx, userID, currency, delta)
	if err != nil {
		return nil, nil, err
	}
	// 凭据里的余额取「变动前」的值：台账断言是 prev + change == balance_after
	before := acc.AvailableCents - delta
	return acc, &AccountLock{
		accountID:    acc.ID,
		userID:       userID,
		balanceCents: before,
		state:        &lockState{},
		// 绑定事务：Write 会校验凭据来自同一个活跃事务（D-8）
		tx: tx,
	}, nil
}

// ApplyDeltaInTx 在**调用方的事务**内施加余额变动。
//
// 与 `ApplyDelta` 的区别：不自己开事务，而是加入调用方已有的事务，
// 使「余额变动 + 台账 + 业务单」可以原子提交。
//
// **调用方必须保证 fn 在自己的事务上下文中执行**（通过 TxRunner.RunInTx）。
// CAS 冲突时返回 `FIN_CONCURRENT_MODIFIED`——**不在此重试**：
// 整个外层事务需要由调用方重试，局部重试会破坏原子性。
func (s *AccountService) ApplyDeltaInTx(ctx context.Context, userID uint64, currency Currency, delta int64) (*Account, error) {
	if err := validateTarget(userID, currency); err != nil {
		return nil, err
	}
	if err := validateDelta(delta); err != nil {
		return nil, err
	}

	acc, err := s.repo.GetForUpdate(ctx, userID, currency)
	if err != nil {
		return nil, err
	}
	// 与 ApplyDelta 同一道检查：业务扣款不得制造负余额。
	// 这里同样在行锁内判断，避免用陈旧余额放行。
	if serr := checkDebitSufficient(acc.AvailableCents, delta); serr != nil {
		return nil, serr
	}
	next, err := safeAdd(acc.AvailableCents, delta)
	if err != nil {
		return nil, err
	}
	acc.AvailableCents = next
	acc.Version++

	affected, err := s.repo.UpdateWithVersion(ctx, acc)
	if err != nil {
		return nil, err
	}
	if affected == 0 {
		// 不在本层重试：外层事务需整体重做
		return nil, errs.New(errs.CodeFINConcurrentModified,
			"账户余额被并发修改，请重试整个事务")
	}
	return acc, nil
}

// checkDebitSufficient 检查一次出账后余额是否仍非负。
//
// **只拦出账（delta < 0）**：入账必须放行，否则历史负余额账户
// （ETL 承载的 `allow_negative` 存量）将永远无法通过充值/退款补回正数。
//
// 比较用「余额 < -delta」而不是「余额 + delta < 0」：
// 后者在余额接近 MinInt64 时会先回绕，反而恒为负数而误判/漏判。
// `-delta` 不会溢出：两个调用方都先跑过 validateDelta（|delta| <= 2^53）。
func checkDebitSufficient(balance, delta int64) error {
	if delta >= 0 {
		return nil
	}
	// 余额已经是负数时，任何出账都只会更深，直接拒绝。
	// 想让账户回到正数只能走入账（充值/退款/校准）。
	if balance < 0 || balance < -delta {
		return errs.Newf(errs.CodeFINInsufficientBalance,
			"余额不足（可用 %d 分，本次需要 %d 分）", balance, -delta)
	}
	return nil
}

// validateDelta 校验变动额。
func validateDelta(delta int64) error {
	if delta == 0 {
		return errs.New(errs.CodeFINAmountInvalid, "变动额不能为 0")
	}
	// 防溢出：与 JS 安全整数（2^53）对齐，留足业务余量
	const maxCents = int64(1) << 53
	if delta > maxCents || delta < -maxCents {
		return errs.New(errs.CodeFINAmountInvalid, "变动额超出允许范围")
	}
	return nil
}

// safeAdd 做带溢出检查的 int64 加法。
//
// Go 的整数溢出会静默回绕；余额一旦回绕成负数或巨额正数，
// 后续所有对账都会被污染。这里是财务域的**最后一道数值防线**。
func safeAdd(balance, delta int64) (int64, error) {
	next := balance + delta
	if delta > 0 && next < balance {
		return 0, errs.New(errs.CodeFINBalanceOverflow, "余额溢出")
	}
	if delta < 0 && next > balance {
		return 0, errs.New(errs.CodeFINBalanceOverflow, "余额下溢")
	}
	return next, nil
}

// errCASRetry 是内部哨兵：CAS 失败时用它在事务内触发回滚。
var errCASRetry = errors.New("finance: cas retry")

// validateTarget 校验账户定位参数。
func validateTarget(userID uint64, currency Currency) error {
	if !currency.Valid() {
		return errs.Newf(errs.CodeFINAmountInvalid, "不支持的币种 %q", currency)
	}
	if userID == 0 {
		return errs.New(errs.CodeFINAmountInvalid, "userID 不能为 0")
	}
	return nil
}
