package adapter

// 推荐余额的跨域桥接：`referral.WithdrawalLedger` ← `finance.ReferralService`。
//
// # 为什么需要这一层
//
// referral 域要在自己的提现事务里搬推荐余额，但它**不能 import finance**
// （域隔离硬规则）。因此 referral 定义消费方接口 `WithdrawalLedger`，
// 由本文件把 finance 的实现适配进去。
//
// # 事务语义
//
// `MoveToPending` / `RollbackPending` 都直接调 `finance.ReferralService`
// 的方法，后者内部经 `ReferralRepository.GetForUpdate`（行锁）+ CAS 写回。
// 只要调用发生在 referral 的事务作用域内（ctx 上挂着 txScope），
// 行锁与建单就在同一事务里——这也是本桥接不自己开事务的原因：
// 它必须**加入**调用方的事务，而不是另开一个。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/finance"
	"caiwu/reconstruction/internal/platform/audit"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/referral"
)

// ReferralLedgerBridge 把 finance 的推荐余额服务适配成 referral 的消费方接口。
type ReferralLedgerBridge struct {
	svc *finance.ReferralService
}

// NewReferralLedgerBridge 构造；nil 服务直接拒绝（fail-closed）。
func NewReferralLedgerBridge(svc *finance.ReferralService) (*ReferralLedgerBridge, error) {
	if svc == nil {
		return nil, errors.New("adapter: finance.ReferralService 不能为 nil（推荐余额桥接缺失）")
	}
	return &ReferralLedgerBridge{svc: svc}, nil
}

var _ referral.WithdrawalLedger = (*ReferralLedgerBridge)(nil)

// MoveToPending 把 cents 从可提现搬到提现处理中。
//
// 余额不足时 finance 返回的是 `errs.New(CodeFINAmountInvalid, ...)`；
// 这里翻译成 referral 域自己的哨兵，让上层能按域语义返回
// `REF_INSUFFICIENT_AVAILABLE` 而不是财务域的错误码。
func (b *ReferralLedgerBridge) MoveToPending(ctx context.Context, userID uint64, cents int64) error {
	if b == nil || b.svc == nil {
		return errors.New("adapter: 推荐余额桥接未初始化")
	}
	if _, err := b.svc.RequestWithdrawal(ctx, userID, cents, "会员提现申请"); err != nil {
		// 金额类错误（余额不足）翻成域哨兵；其余原样上抛由上层归一成 500。
		if isInsufficientAmount(err) {
			return referral.ErrInsufficientReferralAvailable
		}
		return fmt.Errorf("adapter: 搬移可提现余额失败: %w", err)
	}
	return nil
}

// RollbackPending 把 cents 从处理中退回可提现。
//
// 仅在建单失败时需要（事务已回滚，本方法通常不再被调用）；
// 保留它是为了让补偿路径显式存在，而不是「反正事务会回滚」的隐含假设。
func (b *ReferralLedgerBridge) RollbackPending(ctx context.Context, userID uint64, cents int64) error {
	if b == nil || b.svc == nil {
		return errors.New("adapter: 推荐余额桥接未初始化")
	}
	if _, err := b.svc.RejectWithdrawal(ctx, userID, cents, "提现建单失败回滚"); err != nil {
		return fmt.Errorf("adapter: 回滚提现余额失败: %w", err)
	}
	return nil
}

// isInsufficientAmount 判定错误是否为「金额不足」。
//
// finance 把「可提现余额不足」与「参数非法」都归在 `CodeFINAmountInvalid`
// 下（前者是 `ReferralService.RequestWithdrawal` 的余额判定，后者是入参校验）。
// 两者对会员的语义不同：前者是「余额不够」（业务拒绝），后者是「参数错了」
// （客户端 bug）。这里按 detail 文本区分——不理想，但错误码的粗细是
// finance 域的既有设计，本层不改它。
func isInsufficientAmount(err error) bool {
	e := errs.As(err)
	if e == nil || e.Code != errs.CodeFINAmountInvalid {
		return false
	}
	return strings.Contains(e.Detail, "余额不足")
}

// ReferralBalanceAuditor 把推荐余额变动写进 `platform_activity_logs`。
//
// # 为什么推荐余额的审计必须存在
//
// 旧系统这条路径**完全没有审计**（`ReferralService` 的四列直改无留痕），
// 是「钱动了但无人知道」的典型。新实现在 `finance.ReferralService.mutate`
// 里对每次搬移调用本实现。
//
// # 旁路语义
//
// 与 `platform/audit` 的既有约定一致：审计写失败**不回滚**已提交的资金事实
// （资金已落库，回滚审计只会让状态更不一致），但也不静默吞掉——调用方
// 会记 WARN。这是刻意的 fail-open，与「资金写必须 fail-closed」不矛盾：
// 后者针对资金本身，前者针对旁路留痕。
type ReferralBalanceAuditor struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewReferralBalanceAuditor 构造；nil DB 直接拒绝（fail-closed）。
func NewReferralBalanceAuditor(db *sql.DB) (*ReferralBalanceAuditor, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（ReferralBalanceAuditor）")
	}
	return &ReferralBalanceAuditor{db: db, q: dbgen.New(db)}, nil
}

var _ finance.ReferralAuditor = (*ReferralBalanceAuditor)(nil)

// referralBalanceAuditModule 是审计的模块标识。
const referralBalanceAuditModule = "referral_balance"

// Record 记录一次推荐余额变动。
//
// **审计走连接池，不加入业务事务**：本方法由 `ReferralService.mutate`
// 在事务提交后调用，若强行加入事务，行锁会一直持有到审计写完。
func (r *ReferralBalanceAuditor) Record(ctx context.Context, userID uint64, action string, before, after int64, note string) error {
	if r == nil || r.q == nil {
		return errors.New("adapter: 推荐余额审计未初始化")
	}
	if userID == 0 {
		return errors.New("adapter: 推荐余额审计缺少 user_id")
	}
	if action == "" {
		return errors.New("adapter: 推荐余额审计缺少 action")
	}
	// 只记「变了多少」，不记绝对余额：绝对余额会随时间失真（同一行被后续
	// 变动覆盖），而增量是不可变的事实。
	_, err := r.q.InsertPlatformActivityLog(ctx, dbgen.InsertPlatformActivityLogParams{
		ActorType:   audit.ActorSystem,
		ActorName:   "referral",
		Module:      referralBalanceAuditModule,
		Action:      action,
		Description: audit.Redact(fmt.Sprintf("推荐余额 %d → %d（Δ%+d）：%s", before, after, after-before, note)),
		SubjectType: sql.NullString{String: "identity_user", Valid: true},
		SubjectID:   sql.NullInt64{Int64: int64(userID), Valid: true},
		Context:     nil,
		CreatedAt:   time.Now().UTC(),
	})
	if err != nil {
		return fmt.Errorf("adapter: 写入推荐余额审计失败: %w", err)
	}
	return nil
}
