package adapter

// 滞留回补（按 id 重放）的持久化实现。
//
// # 对应关系
//
//	FinanceStuckReplayRepo（本文件）  → finance.PendingReplayRepository
//	                                 → finance.OpsAuditor
//	FinanceBalanceReplayer（本文件） → finance.PendingRestoreReplayer
//
// # 为什么用 `SELECT … FOR UPDATE` + 单事务
//
// 审查 B4 的结论：只做「回补 → 事后标记闭环」时，两次并发重放都能读到
// `replayed_at IS NULL`，唯一互斥是 `BalanceBridge` 进程内的 ref 认领
// ——多实例或进程重启即失效。之后补上的 ref 幂等只保证「同一凭据不补两次」，
// 仍不阻止两个管理员**同时**发起两笔（其中一笔会因凭据被认领而失败，
// 但它已经看过列表、点过按钮，运营看到的是「一次成功一次报错」的混乱）。
//
// 因此本实现把「读 → 判定 → 闭环 → 回补」全部放进**一个事务**，并在第一步
// 就 `SELECT … FOR UPDATE` 锁住该行：第二个请求在行锁上等待，拿到锁时
// 已看到 `replayed_at` 非空 → 直接 409。这是数据库级的互斥，与实例数量无关。
//
// # 为什么闭环写在回补之前（同一事务内）
//
// 回补通道的 ref 是**一次性凭据**：`BalanceBridge.Restore` 认领即删除。
// 若先回补后闭环，闭环失败会让事务回滚——已加的余额被撤销，而 ref 已被
// 认领删除，重试必然失败，那笔钱就永远补不回来。
// 先闭环后回补则相反：任一失败都整体回滚，ref 未被消费，重试仍然可行。
//
// # 为什么事务载体复用 txScope
//
// `finance.AccountService.ApplyDeltaWithLock` 要求 ctx 带活跃事务，且
// `FinanceAccountRepo` / `FinanceLedgerRepo` / `FinanceLotRepo` 全部通过
// `scopeFrom(ctx)` 取当前事务。用 `txScope` 挂事务，三条写路径才会看到
// 同一个 `*sql.Tx`；另建一套载体就是两套上下文，行锁与回滚都会分叉。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/finance"
	"caiwu/reconstruction/internal/platform/audit"
)

const (
	// stuckReplayAuditModule 是重放审计写入 `platform_activity_logs.module` 的值。
	//
	// 与旧库 `RechargePaymentService` 的 `module: 'finance'` 一致：运营按 module
	// 过滤财务动作时，迁移前后的事件落在同一处。
	stuckReplayAuditModule = "finance"
	// stuckReplayAuditSubjectType 是重放审计的 subject_type。
	//
	// 用**表名**而不是业务名：审计与业务表要对得上，运维按 subject_type
	// 反查时才能直接定位到 `finance_pending_restores`。
	stuckReplayAuditSubjectType = "finance_pending_restore"
)

// 行锁读语句在 `db/queries/finance/stuck_payment.sql` 的
// `-- name: GetPendingRestoreForUpdate :one`（sqlc 生成到
// `db/gen/stuck_payment.sql.go`）。硬规则：仓储查询只写在 db/queries，
// 不手写 SQL 常量。它必须**在事务内**执行，见 `ReplayLocked`。

// FinanceStuckReplayRepo 实现 `finance.PendingReplayRepository` 与
// `finance.OpsAuditor`。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewFinanceStuckReplayRepo 构造。
type FinanceStuckReplayRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewFinanceStuckReplayRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewFinanceStuckReplayRepo(db *sql.DB) (*FinanceStuckReplayRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（FinanceStuckReplayRepo）")
	}
	return &FinanceStuckReplayRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var (
	_ finance.PendingReplayRepository = (*FinanceStuckReplayRepo)(nil)
	_ finance.OpsAuditor              = (*FinanceStuckReplayRepo)(nil)
)

// errStuckReplayRepoNotReady 是零值适配器被调用时的错误。
//
// 报普通 error 而不是让 nil 指针 panic：panic 在 handler 里会被兜底成 500，
// 把装配错误伪装成服务端 bug。
var errStuckReplayRepoNotReady = errors.New(
	"adapter: 滞留重放仓储未初始化（请用 NewFinanceStuckReplayRepo 构造）")

// queries 返回「当前应当使用的 Queries」：事务作用域内用事务的。
func (r *FinanceStuckReplayRepo) queries(ctx context.Context) *dbgen.Queries {
	if s := scopeFrom(ctx); s != nil && s.q != nil {
		return s.q
	}
	return r.q
}

// ReplayLocked 在一个事务内完成「行锁 → 已闭环检查 → CAS 闭环 → fn」。
//
// 事务边界与失败语义见接口注释（`finance.PendingReplayRepository`）。
func (r *FinanceStuckReplayRepo) ReplayLocked(
	ctx context.Context, id uint64,
	fn func(txCtx context.Context, locked *finance.PendingRestoreDetail) error,
) error {
	if r == nil || r.db == nil || r.q == nil {
		return errStuckReplayRepoNotReady
	}
	if id == 0 {
		return errors.New("adapter: 滞留记录 ID 不能为 0")
	}
	if fn == nil {
		return errors.New("adapter: ReplayLocked 的回调不能为 nil")
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adapter: 开启滞留重放事务失败: %w", err)
	}
	scope := &txScope{tx: tx, q: dbgen.New(tx)}
	fnErr := func() error {
		txCtx := withTxScope(ctx, scope)

		locked, lerr := r.lockPendingRestore(txCtx, id)
		if lerr != nil {
			return lerr
		}
		if locked.ReplayedAt != nil {
			return finance.ErrPendingRestoreAlreadyReplayed
		}

		// CAS 闭环：`replayed_at IS NULL` 是二道保险（行锁已互斥，
		// 但万一实现方在锁外调用了本方法，CAS 仍能拦住重复闭环）。
		res, merr := r.queries(txCtx).MarkPendingRestoreReplayed(txCtx, id)
		if merr != nil {
			return fmt.Errorf("adapter: 标记滞留记录 %d 闭环失败: %w", id, merr)
		}
		if n, rerr := res.RowsAffected(); rerr == nil && n == 0 {
			// 行锁内已确认未闭环，CAS 却打 0 行：说明有写者绕过了锁。
			// 宁可在加钱之前失败，也不能在「闭环失败」的情况下继续回补。
			return finance.ErrPendingRestoreAlreadyReplayed
		} else if rerr != nil {
			return fmt.Errorf("adapter: 读取滞留记录 %d 闭环影响行数失败: %w", id, rerr)
		}

		// fn 必须用 txCtx：它内部的余额回补才会落进本事务。
		return fn(txCtx, locked)
	}()

	if fnErr != nil {
		// 回滚失败并入错误：回滚失败说明连接可能已损坏，这个信息不能丢
		// （主错误仍是 fnErr）。
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return errors.Join(fnErr, fmt.Errorf("adapter: 回滚滞留重放事务失败: %w", rbErr))
		}
		return fnErr
	}
	if cerr := tx.Commit(); cerr != nil {
		return fmt.Errorf("adapter: 提交滞留重放事务失败: %w", cerr)
	}
	// 提交后清理（database/sql 推荐做法；ErrTxDone 属正常）。
	if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
		return fmt.Errorf("adapter: 提交后清理滞留重放事务失败: %w", rbErr)
	}
	return nil
}

// lockPendingRestore 行锁读一条滞留记录（sqlc 生成的 `GetPendingRestoreForUpdate`）。
//
// 无行返回 `finance.ErrPendingRestoreNotFound`（域层据此给 404），
// 而不是裸 `sql.ErrNoRows`。
//
// **必须用 txCtx**：`queries(ctx)` 在事务作用域内返回事务的 Queries，行锁
// 才会一直持有到提交；用裸 ctx 会退回 `*sql.DB` 自动提交，FOR UPDATE
// 语句结束即释放（互斥形同虚设）。
func (r *FinanceStuckReplayRepo) lockPendingRestore(
	ctx context.Context, id uint64,
) (*finance.PendingRestoreDetail, error) {
	row, err := r.queries(ctx).GetPendingRestoreForUpdate(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, finance.ErrPendingRestoreNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 行锁读取滞留记录 %d 失败: %w", id, err)
	}
	return &finance.PendingRestoreDetail{
		PendingRestore: finance.PendingRestore{
			ID:          row.ID,
			InvoiceID:   row.InvoiceID,
			UserID:      row.UserID,
			AmountCents: row.AmountCents,
			LastError:   row.LastError,
			CreatedAt:   row.CreatedAt,
		},
		Ref:        row.Ref,
		ReplayedAt: nullTimePtr(row.ReplayedAt),
	}, nil
}

// RecordError 回写最近一次失败原因（不改变 `replayed_at`）。
//
// `RecordPendingRestoreError` 自带 `AND replayed_at IS NULL`：已闭环的记录
// 不接受新的错误文本，这是对的——否则一次迟到的重放失败会改写已确认闭环的
// 历史（运营会看到「已补 + 报错」的自相矛盾行）。
func (r *FinanceStuckReplayRepo) RecordError(ctx context.Context, id uint64, message string) error {
	if r == nil || r.db == nil || r.q == nil {
		return errStuckReplayRepoNotReady
	}
	if _, err := r.queries(ctx).RecordPendingRestoreError(ctx, dbgen.RecordPendingRestoreErrorParams{
		LastError: message,
		ID:        id,
	}); err != nil {
		return fmt.Errorf("adapter: 回写滞留记录 %d 的失败原因失败: %w", id, err)
	}
	return nil
}

// RecordOps 写一条财务运营写动作审计。
//
// 三条约束（与 `RecordWithdrawal` 同一口径）：
//  1. **走连接池而不是事务**：审计是旁路，业务提交后单独写；
//  2. **description 必须过 `audit.Redact`**：审计一旦落库就改不回来；
//  3. **失败返回 error**（不吞）：由服务层决定记日志而不回滚业务。
func (r *FinanceStuckReplayRepo) RecordOps(ctx context.Context, ev *finance.OpsAudit) error {
	if r == nil || r.db == nil || r.q == nil {
		return errStuckReplayRepoNotReady
	}
	if ev == nil {
		return errors.New("adapter: 财务运营审计事件不能为 nil")
	}
	switch ev.ActorType {
	case audit.ActorAdmin:
	default:
		// 写端点只对管理端开放；其它 actor 说明调用方缺陷（不是数据问题），
		// 必须显式失败而不是落一条错误的归属。
		return fmt.Errorf("adapter: 财务运营审计的 actor_type 非法：%q", ev.ActorType)
	}
	if ev.Action == "" || ev.SubjectID == 0 {
		return errors.New("adapter: 财务运营审计缺少 action 或 subject_id")
	}
	subjectType := ev.SubjectType
	if subjectType == "" {
		subjectType = stuckReplayAuditSubjectType
	}
	// BIGINT UNSIGNED 与 BIGINT 的上界不同：超出 int64 的 ID 在审计表里
	// 无法表达。它们是「不存在的行」而非合法归属，必须在写库前拒绝——
	// 截断成负数会让审计行指向一个完全不同的主体（比写不进去危险得多）。
	actorID, ok := uint64ToNullInt64(ev.ActorID)
	if !ok {
		return fmt.Errorf("adapter: 财务运营审计的 actor_id %d 超出 BIGINT 有符号上限", ev.ActorID)
	}
	subjectID, ok := uint64ToNullInt64(ev.SubjectID)
	if !ok {
		return fmt.Errorf("adapter: 财务运营审计的 subject_id %d 超出 BIGINT 有符号上限", ev.SubjectID)
	}
	_, err := r.queries(ctx).InsertPlatformActivityLog(ctx, dbgen.InsertPlatformActivityLogParams{
		ActorType:   ev.ActorType,
		ActorID:     actorID,
		ActorName:   ev.ActorName,
		Module:      stuckReplayAuditModule,
		Action:      ev.Action,
		Description: audit.Redact(ev.Detail),
		SubjectType: sql.NullString{String: subjectType, Valid: true},
		SubjectID:   subjectID,
		Context:     nil,
		CreatedAt:   time.Now().UTC(),
	})
	if err != nil {
		return fmt.Errorf("adapter: 写入财务运营审计失败: %w", err)
	}
	return nil
}

// FinanceBalanceReplayer 把 billing 的余额回补能力桥接成
// `finance.PendingRestoreReplayer`。
//
// # 为什么桥接而不是在 finance 内实现
//
// 回补必须复用**同一条加钱通道**（`billing.BalanceOperator.Restore`）：
// 它已经实现了 ref 认领（同 ref 只加一次）、归属校验、台账 + 批次对称写入。
// 在 finance 里另写一条 `ApplyDelta` 加钱路径会出现「两条入账通道」，
// 对账时无法解释某笔余额来自哪一条。
//
// 域隔离：finance 不 import billing，billing 不 import finance；本类型在
// `cmd/adapter`，是唯一允许同时看到两边的地方。
//
// # 为什么**不**在这里再开事务
//
// 调用方（`FinanceStuckReplayRepo.ReplayLocked`）已在事务内，传入的 ctx
// 上挂着 txScope。再开一层事务会让回补写在一个嵌套的独立事务里，
// 外层回滚时它不会回滚——「闭环回滚了、钱却加上了」。因此本类型只做转发，
// 事务边界完全由调用方掌握。
type FinanceBalanceReplayer struct {
	balance billing.BalanceOperator
}

// NewFinanceBalanceReplayer 构造；nil 回补通道直接拒绝（fail-closed）。
func NewFinanceBalanceReplayer(balance billing.BalanceOperator) (*FinanceBalanceReplayer, error) {
	if balance == nil {
		return nil, errors.New("adapter: billing.BalanceOperator 不能为 nil（重放没有回补通道）")
	}
	return &FinanceBalanceReplayer{balance: balance}, nil
}

var _ finance.PendingRestoreReplayer = (*FinanceBalanceReplayer)(nil)

// ReplayByRef 按 ref 回补余额（使用传入 ctx 上的事务）。
//
// 错误原样上抛（包装后）：域层据此把原因写回 `last_error` 并让调用方看到
// 「余额未变动」。**不在这里吞任何错误**——回补失败是资损风险的前兆。
func (r *FinanceBalanceReplayer) ReplayByRef(
	ctx context.Context, userID uint64, amountCents int64, ref string,
) error {
	if r == nil || r.balance == nil {
		return errors.New("adapter: 余额回补桥接未初始化（请用 NewFinanceBalanceReplayer 构造）")
	}
	if userID == 0 || amountCents <= 0 || strings.TrimSpace(ref) == "" {
		// 与 `billing.ReplayPending` 同一道前置：数据非法时**不调用 Restore**，
		// 否则可能把钱补到错误的用户或补错金额。
		return fmt.Errorf("adapter: 回补入参非法（user=%d amount=%d ref存在=%t）",
			userID, amountCents, strings.TrimSpace(ref) != "")
	}
	// 事务由调用方（ReplayLocked）保证；Restore 内部会再校验
	// `ApplyDeltaWithLock` 的 TxContext 是否处于活跃事务。
	return r.balance.Restore(ctx, userID, amountCents, ref)
}
