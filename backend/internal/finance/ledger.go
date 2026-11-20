package finance

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// AccountTypeCash 是现金账户类型。
//
// 非 cash 的类型（referral / referral_frozen / referral_available）见
// DOMAIN-MODEL §2.1.1；cash 行必须有 account_id，其余必须为 nil。
const AccountTypeCash = "cash"

// EventType 是台账事件类型（**冻结口径**）。
//
// 旧系统 `FinanceLedgerEventType` 是业务语义的唯一标签；新系统沿用同名语义，
// 但用自定义类型 + 白名单强制约束：拼错的事件类型会让对账口径漂移，
// 而这种错误在运行时很难发现。
type EventType string

// 事件类型白名单。**新增必须在此登记**——未登记的类型会被拒绝写入。
const (
	// 入账类
	EventRecharge       EventType = "recharge"        // 充值
	EventPaymentCredit  EventType = "payment_credit"  // 第三方支付入账
	EventRefundCredit   EventType = "refund_credit"   // 退款回余额
	EventReferralReward EventType = "referral_reward" // 推荐奖励入账
	EventManualCredit   EventType = "manual_credit"   // 管理员手工调增
	EventCalibration    EventType = "calibration"     // 校准（迁移期差额）
	// 出账类
	EventConsumption EventType = "consumption"  // 消费扣款
	EventRefundDebit EventType = "refund_debit" // 退款扣回
	EventManualDebit EventType = "manual_debit" // 管理员手工调减
	EventSmsPayg     EventType = "sms_payg"     // 短信按量扣费
	// 冻结/解冻类
	EventFreeze   EventType = "freeze"   // 冻结
	EventUnfreeze EventType = "unfreeze" // 解冻
	// 回补类
	EventRestore EventType = "restore" // 批次回补（不改台账余额）
)

// eventTypes 是白名单集合。
var eventTypes = map[EventType]struct{}{
	EventRecharge: {}, EventPaymentCredit: {}, EventRefundCredit: {},
	EventReferralReward: {}, EventManualCredit: {}, EventCalibration: {},
	EventConsumption: {}, EventRefundDebit: {}, EventManualDebit: {}, EventSmsPayg: {},
	EventFreeze: {}, EventUnfreeze: {}, EventRestore: {},
}

// Valid 报告事件类型是否已登记。
func (e EventType) Valid() bool { _, ok := eventTypes[e]; return ok }

// AllEventTypes 返回全部已登记的事件类型（供测试与文档核对）。
func AllEventTypes() []EventType {
	out := make([]EventType, 0, len(eventTypes))
	for t := range eventTypes {
		out = append(out, t)
	}
	return out
}

// LedgerEntry 是一条台账行（append-only）。
//
// **金额一律 int64 分**；`ChangeCents` 可负（出账）。
type LedgerEntry struct {
	ID                uint64
	EntryNo           string
	AccountID         *uint64 // nil 表示非 cash 台账行（见迁移文件的 ck_ledger_account_by_type）
	UserID            uint64
	AccountType       string
	EventType         EventType
	ChangeCents       int64
	BalanceAfterCents int64
	Currency          Currency
	SourceType        string
	SourceID          *uint64
	OriginType        string
	OriginID          *uint64
	FundingLotID      *uint64
	OperatorType      string
	OperatorID        *uint64
	OperatorName      string
	Remark            string
	TraceID           string
	CreatedAt         time.Time
}

// LedgerRepository 是台账的持久化契约。
//
// **只提供 Insert**：append-only 由接口层面保证，实现方不得暴露 Update/Delete。
type LedgerRepository interface {
	// Insert 插入一条台账行，返回新 ID。
	Insert(ctx context.Context, e *LedgerEntry) (uint64, error)
	// LastBalance 返回某账户最近的 balance_after（用于一致性断言）。
	//
	// **必须在事务内、且已持有该账户的行锁**（`SELECT … FOR UPDATE`）——
	// 否则「读上一条 → 比较 → 插入」是 TOCTOU：两个并发写者各自读到同一个
	// prev 并都通过断言，落库后台账链断裂且无人察觉。
	LastBalance(ctx context.Context, accountID uint64, currency Currency) (int64, bool, error)
}

// AccountLock 是「账户行锁已持有」的**凭据**。
//
// 它没有导出字段、也不能凭空构造——只能由 `AccountService` 在同一事务内
// 锁住账户后取得。`LedgerService.Write` 要求它作为参数，
// 使「无锁写台账」在**类型层面**不可能发生（而不是靠注释约定）。
//
// 这解决的是 D-5 TOCTOU：`balance_after` 断言若在无锁路径上执行，
// 两个并发写者会各自读到同一 prev 并双双通过，落库后台账链断裂。
type AccountLock struct {
	// noCopy 让 `go vet` 报告「凭据被值拷贝」。
	//
	// **为什么必须防拷贝**：`consumed` 若在结构体里，`l2 := *lock` 就把它重置为 false
	// ——「一次性」变成纸糊的。把可变状态放到指针字段里，拷贝出的副本与原凭据
	// **共享同一状态**，拷贝就无法绕过一次性检查。
	noCopy noCopy

	accountID    uint64
	userID       uint64
	balanceCents int64

	// state 是指针：拷贝 AccountLock 值时 state 被共享，consumed 不会被重置。
	state *lockState

	// tx 是产生本凭据的活跃事务（D-8）。
	//
	// `Write` 会校验：凭据携带的 tx 仍在事务内。这把「凭据」与「真实行锁」
	// 绑在了一起——autocommit 下 `SELECT … FOR UPDATE` 结束时即释放锁，
	// 那时的凭据必须被拒绝，而不是被当作有效锁。
	tx TxContext
}

// lockState 是凭据的可变状态，独立分配以抵抗值拷贝。
type lockState struct {
	consumed bool
}

// noCopy 是标准的「禁止值拷贝」标记。
//
// `go vet` 的 copylocks 检查会识别名为 Lock 的 noCopy 类型；
// 运行时它不占空间、无副作用。
type noCopy struct{}

func (*noCopy) Lock()   {}
func (*noCopy) Unlock() {}

// AccountID 返回被锁定的账户 ID。
func (l *AccountLock) AccountID() uint64 { return l.accountID }

// BalanceCents 返回加锁时刻的余额。
func (l *AccountLock) BalanceCents() int64 { return l.balanceCents }

// LedgerService 是台账写口。
//
// **唯一写口约束**（DOMAIN-MODEL §2.1.2）：余额、台账、批次必须同事务提交。
// 本服务只负责台账；事务与行锁由上层用例（`AccountService.ApplyDelta`）持有，
// 并通过 `AccountLock` 凭据传入。
type LedgerService struct {
	repo     LedgerRepository
	clock    func() time.Time
	entrySeq func() string
}

// NewLedgerService 构造台账服务。
func NewLedgerService(repo LedgerRepository, clock func() time.Time) (*LedgerService, error) {
	if repo == nil {
		return nil, errors.New("finance: LedgerRepository 不能为 nil")
	}
	if clock == nil {
		clock = time.Now
	}
	return &LedgerService{repo: repo, clock: clock, entrySeq: newEntrySeq(clock)}, nil
}

// Write 在**已持有账户行锁**的前提下写入一条台账行。
//
// lock 是行锁凭据（见 `AccountLock`）。cash 台账行必须传非 nil 的 lock；
// 非 cash 行（`account_id == nil`）没有余额可对，传零值即可。
//
// **核心一致性断言**：`balance_after` 必须等于 `lock.BalanceCents() + change`。
// 用**加锁时刻读到的余额**而非再查一次数据库，是消除 TOCTOU 的关键：
// 若再查，两个并发写者仍可能读到同一 prev 并双双通过。
func (s *LedgerService) Write(ctx context.Context, e *LedgerEntry, lock *AccountLock) (uint64, error) {
	if e == nil {
		return 0, errors.New("finance: 台账行不能为 nil")
	}
	if err := validateEntry(e); err != nil {
		return 0, err
	}
	if e.EntryNo == "" {
		e.EntryNo = s.entrySeq()
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = s.clock()
	}

	// 一致性断言：balance_after 必须接得上「加锁时刻的余额」。
	//
	// **cash 行必须有 lock**：没有行锁凭据就写 cash 台账，等于允许
	// 并发写者制造断链。这里直接拒绝，而不是靠注释约定。
	if e.AccountID != nil {
		if lock == nil {
			return 0, errs.New(errs.CodeFINConcurrentModified,
				"写 cash 台账必须持有账户行锁（缺少 AccountLock 凭据）")
		}
		if lock.accountID != *e.AccountID {
			return 0, fmt.Errorf(
				"finance: 台账行的 account_id=%d 与行锁凭据的 account_id=%d 不一致",
				*e.AccountID, lock.accountID)
		}
		// userID 也必须一致：否则「锁了 A 的账户，却给 B 写台账行」能通过断言，
		// 造成台账归属错误用户（对账时按 user_id 聚合会漏/串）。
		if lock.userID != e.UserID {
			return 0, fmt.Errorf(
				"finance: 台账行的 user_id=%d 与行锁凭据的 user_id=%d 不一致",
				e.UserID, lock.userID)
		}
		// 一次性使用：一次加锁只对应一笔余额变动。
		// 复用会让同账户第二笔写入仍按旧余额通过断言，落库后链条断裂。
		if lock.state == nil {
			return 0, errs.New(errs.CodePLTInternal, "行锁凭据状态缺失（实现缺陷）")
		}
		// D-8：凭据必须来自**仍然活跃**的事务。
		// 否则行锁早已释放，凭据里的余额从产生时就过期了。
		if lock.tx == nil {
			return 0, errs.New(errs.CodePLTInternal,
				"行锁凭据未绑定事务（必须由 ApplyDeltaWithLock 在事务内产生）")
		}
		if !lock.tx.InTransaction() {
			return 0, errs.New(errs.CodeFINConcurrentModified,
				"行锁凭据所属事务已结束（行锁已释放），拒绝写台账")
		}
		if lock.state.consumed {
			return 0, errs.New(errs.CodeFINConcurrentModified,
				"行锁凭据已被使用过，一次加锁只对应一笔台账写入")
		}
		lock.state.consumed = true
		want, serr := safeAdd(lock.BalanceCents(), e.ChangeCents)
		if serr != nil {
			return 0, fmt.Errorf("finance: 台账余额计算溢出（锁定余额 %d + 变动 %d）：%w",
				lock.BalanceCents(), e.ChangeCents, serr)
		}
		if e.BalanceAfterCents != want {
			return 0, fmt.Errorf(
				"finance: 台账 balance_after 不一致（锁定余额 %d + 变动 %d = %d，实际 %d）：这是程序缺陷，不是业务冲突",
				lock.BalanceCents(), e.ChangeCents, want, e.BalanceAfterCents)
		}
	}

	id, err := s.repo.Insert(ctx, e)
	if err != nil {
		return 0, fmt.Errorf("finance: 写入台账失败: %w", err)
	}
	e.ID = id
	return id, nil
}

// validateEntry 校验台账行的必填字段与业务约束。
func validateEntry(e *LedgerEntry) error {
	if !e.EventType.Valid() {
		return errs.Newf(errs.CodeFINAmountInvalid, "未登记的事件类型 %q（必须在 EventType 白名单中）", e.EventType)
	}
	if e.UserID == 0 {
		return errs.New(errs.CodeFINAmountInvalid, "userID 不能为 0")
	}
	if !e.Currency.Valid() {
		return errs.Newf(errs.CodeFINAmountInvalid, "不支持的币种 %q", e.Currency)
	}
	if e.ChangeCents == 0 {
		return errs.New(errs.CodeFINAmountInvalid, "台账变动额不能为 0（无变动的操作不应写台账）")
	}
	// 迁移文件的 CHECK：cash 必须有 account_id，非 cash 必须为 nil
	accountType := e.AccountType
	if accountType == "" {
		// **必须写回**：否则落库的是空串 + 非 nil account_id，
		// 与迁移文件的 ck_ledger_account_by_type 冲突（非 cash 行 account_id 必须为 NULL）。
		accountType = AccountTypeCash
		e.AccountType = AccountTypeCash
	}
	switch {
	case accountType == AccountTypeCash && e.AccountID == nil:
		return errs.New(errs.CodeFINAmountInvalid, "cash 台账行必须带 account_id")
	case accountType != AccountTypeCash && e.AccountID != nil:
		return errs.Newf(errs.CodeFINAmountInvalid,
			"非 cash 台账行（%s）的 account_id 必须为空（否则会混入现金视图）", accountType)
	}
	if len(e.Remark) > 500 {
		return errs.New(errs.CodeFINAmountInvalid, "remark 超过 500 字符")
	}
	return nil
}

// entryNoPattern 约束流水号格式：`FL` + 时间 + 随机后缀。
var entryNoPattern = regexp.MustCompile(`^FL\d{14,20}[A-Z0-9]{4,16}$`)

// entrySeq 生成台账流水号。
//
// 格式：`FL` + `YYYYMMDDHHMMSSmmm`（毫秒 UTC）+ 6 位随机。
// **不用自增**：流水号需要跨实例唯一，自增在分库后失效。
type entrySeq struct {
	clock func() time.Time
}

func newEntrySeq(clock func() time.Time) func() string {
	seq := &entrySeq{clock: clock}
	return seq.next
}

func (s *entrySeq) next() string {
	now := s.clock().UTC()
	// 前缀：毫秒精度的时间戳（14 位秒 + 3 位毫秒 = 17 位），满足 entryNoPattern 的 14..20 位约束
	ts := now.Format("20060102150405") + fmt.Sprintf("%03d", now.Nanosecond()/1e6)
	// 后缀：3 字节 crypto/rand → 6 位大写十六进制
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		// 熵源故障时退化：用纳秒补足，宁可撞唯一键被拒，也不产出可预测流水号
		return "FL" + ts + fmt.Sprintf("%06d", now.Nanosecond()%1000000)
	}
	return "FL" + ts + strings.ToUpper(hexEncode(b[:]))
}

// hexEncode 是小写的十六进制编码（上层再转大写）。
func hexEncode(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, v := range b {
		out[i*2] = digits[v>>4]
		out[i*2+1] = digits[v&0x0f]
	}
	return string(out)
}

// ValidEntryNo 报告流水号是否符合格式（供测试与导入校验）。
func ValidEntryNo(no string) bool { return entryNoPattern.MatchString(no) }
