package finance

// stuck_replay.go —— 滞留预扣的**按 id 重放**写路径。
//
// 端点：`POST /admin/finance/stuck_payments/{id}/replay`
// （operationId `adminReplayStuckPayment`）。
//
// # 为什么不直接调 billing 的 ReplayPending
//
// `billing.MixPaymentService.ReplayPending(limit)` 是**批量、按列表**的重放：
// 它按 `replayed_at IS NULL` 取前 N 条，逐条 `Restore` + `MarkReplayed`。
// 管理端点的是**某一条**记录（运营在列表里看到一行，点它的「重放」），
// 两者语义不同：
//
//   - 批量的语义是「把积压清一遍」，失败记录留在原地等下一轮；
//   - 按 id 的语义是「这一次只处理这一条」，必须能明确回答
//     「这条不存在 / 已闭环 / 数据不完整 / 回补失败」。
//
// 域隔离硬规则禁止 finance import billing，因此这里**定义能力接口**，
// 由 `cmd/adapter` 用 `billing.BalanceOperator.Restore` 实现
// （与 billing 的 `ReplayPending` 走同一条回补路径，不另造加钱通道）。
//
// # 资金写操作的三条铁律在这里如何落地
//
//  1. **行锁**：`PendingReplayRepository.ReplayLocked` 的实现必须以
//     `SELECT … FOR UPDATE` 锁住滞留记录，并在**同一事务**内完成
//     「CAS 闭环 → 回补 → 提交」；持有行锁期间，第二个管理员的请求会阻塞，
//     而不是与第一个并发地各补一次（审查 B4：只靠 CAS 只能保证「至多闭环一次」，
//     保证不了「至多加钱一次」）。
//  2. **事务**：闭环与回补同事务——回补回滚时闭环也回滚，不会出现
//     「记录已闭环、钱没补」或「钱补了、记录还开着」两种断链。
//  3. **幂等键**：`OperationService` 的外壳在**业务事务之外**（doc.go 不变量 6）。
//
// 闭环在回补**之前**写入同一个事务：若先回补后闭环，闭环失败会让回滚把已
// 加的钱撤掉，而回补通道的 ref 是一次性凭据（认领即失效）——那笔钱就再也补
// 不回来了。先闭环后回补，任一失败都整体回滚，ref 未被认领，重试仍然可行。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
	"caiwu/reconstruction/internal/platform/idempotency"
)

const (
	// stuckReplayScope 是重放写操作的幂等 scope。
	//
	// scope 参与 `finance_operations.uk_scope_actor_key`，也参与 `HashRequest`
	// 的摘要——不同写动作即使客户端撞键也不会互相干扰。
	stuckReplayScope = "finance.stuck_payment.replay"

	// StuckReplayAction 是重放的审计动作名。
	StuckReplayAction = "finance.stuck_payment.replay"

	// minStuckReplayReasonRunes / maxStuckReplayReasonRunes 是契约
	// `reason` 的 5..500 字符约束（`api/openapi.yaml` 的 replay 请求体）。
	minStuckReplayReasonRunes = 5
	maxStuckReplayReasonRunes = 500

	// maxPendingRestoreErrorRunes 是 `finance_pending_restores.last_error` 的列宽
	// （VARCHAR(1000)）。超长会在 DB 层以 1406 失败（表现为 500），必须先在
	// 应用层按**字符**截断——按字节截断会把多字节汉字切成半个，再写回库就是乱码。
	maxPendingRestoreErrorRunes = 1000
)

// ErrPendingRestoreAlreadyReplayed 表示记录已被闭环（并发重放或已补过）。
//
// 单独一个哨兵而不是复用 `ErrPendingRestoreNotFound`：两者的 HTTP 语义不同
// （409 vs 404），混用会让调用方以为记录被删了。
var ErrPendingRestoreAlreadyReplayed = errors.New("finance: 滞留记录已闭环")

// PendingRestoreReplayer 是「按 ref 回补一次已预扣余额」的能力。
//
// 实现方（`cmd/adapter`）必须：
//   - 使用传入的 ctx（**已带活跃事务**）调用余额回补；
//   - 按 ref 幂等：同一 ref 重复调用不得重复加钱（`BalanceOperator` 契约）。
type PendingRestoreReplayer interface {
	ReplayByRef(ctx context.Context, userID uint64, amountCents int64, ref string) error
}

// PendingReplayRepository 是重放写路径的持久化契约。
//
// 与 `PendingRestoreRepository`（列表/详情）分开：写路径需要的是「锁 + 事务」，
// 不是「翻页」，接口暴露面即审计面。
type PendingReplayRepository interface {
	// ReplayLocked 在**单一事务**内执行一次重放：
	//
	//  1. `SELECT … FOR UPDATE` 锁住 id 对应的行；不存在 → `ErrPendingRestoreNotFound`；
	//  2. 行已闭环 → `ErrPendingRestoreAlreadyReplayed`（不再调用 fn）；
	//  3. CAS 写入闭环（`replayed_at`）；
	//  4. 调用 fn（fn 内的回补必须使用它拿到的 ctx，才能落进同一事务）；
	//  5. fn 或闭环任一失败 → **整体回滚**；两者都成功 → 提交。
	//
	// fn 收到的记录是**锁内快照**：调用方必须用它做数据校验与回补，
	// 不得使用锁外读到的值（那正是 TOCTOU 的来源）。
	ReplayLocked(ctx context.Context, id uint64,
		fn func(txCtx context.Context, locked *PendingRestoreDetail) error) error
	// RecordError 回写最近一次失败原因（不改变闭环状态）。
	//
	// **必须在 ReplayLocked 之外调用**：事务回滚会把它一起带走。
	RecordError(ctx context.Context, id uint64, message string) error
}

// OpsAudit 是一条财务运营写动作的审计事件。
//
// 为什么单独定义而不是复用 `ReferralWithdrawalAudit`：那个类型绑定了
// 「推荐提现」的 subject_type 与 module，重放/调账的 subject 是
// `finance_pending_restore` / `finance_account`，混用会让运营按 module
// 过滤时看到互相串台的行。
type OpsAudit struct {
	// ActorType 固定 admin（写端点只对管理端开放）。
	ActorType string
	ActorID   uint64
	// ActorName 是操作人名称快照（管理员登录名）。
	ActorName string
	// Action 是动作名，见 `StuckReplayAction` 等常量。
	Action string
	// SubjectType / SubjectID 是被操作对象（`finance_pending_restore` 等）。
	SubjectType string
	SubjectID   uint64
	// Detail 是未脱敏的说明文本；**适配器负责过 `audit.Redact`**。
	Detail string
}

// OpsAuditor 记录财务运营写动作的审计（`platform_activity_logs`）。
//
// **旁路语义**：审计写失败不回滚已提交的资金事实（platform/audit 的约定），
// 但也不得静默吞掉——服务层会记 WARN 日志。
type OpsAuditor interface {
	RecordOps(ctx context.Context, ev *OpsAudit) error
}

// ReplayRequest 是「重放滞留回补」的入参。
type ReplayRequest struct {
	// ID 是滞留记录 ID（路径参数）。
	ID uint64
	// OperatorID 是当前管理员 ID（只来自 claims）。
	OperatorID uint64
	// Reason 是重放理由（契约 5..500 字符）。它进审计，是事后解释的唯一依据。
	Reason string
	// IdempotencyKey 是客户端幂等键（ADR-006：资金类写操作强制）。
	IdempotencyKey string
}

// ReplayOutcome 是一次按 id 重放的结果（可序列化，供同键重放返回首次结果）。
type ReplayOutcome struct {
	ID          uint64 `json:"id"`
	InvoiceID   uint64 `json:"invoice_id"`
	AmountCents int64  `json:"amount_cents"`
	// UserID 只用于审计正文（谁的钱）。它随结果一起存进幂等记录，
	// 是为了同键重放时审计仍能写出真实归属，而不是只写记录 ID。
	UserID uint64 `json:"user_id"`
}

// StuckReplayService 是滞留预扣按 id 重放的用例层。
//
// **不持有 clock**：闭环时间由 `MarkPendingRestoreReplayed` 的 DB 时钟生成
// （`CURRENT_TIMESTAMP(3)`），注入应用时钟也无法影响它——留一个用不上的
// 时钟只会让调用方误以为闭环时间可控。应用侧需要的时间（审计 created_at）
// 由适配器在写库时取。
type StuckReplayService struct {
	repo     PendingReplayRepository
	ops      *OperationService
	executor PendingRestoreReplayer
	auditor  OpsAuditor
}

// NewStuckReplayService 构造服务；任一依赖为 nil 即拒绝（fail-closed）。
//
// 四个依赖缺一不可：
//   - repo：行锁与闭环 CAS 的唯一数据源；
//   - ops：资金类写操作必须有幂等外壳（ADR-006），缺了重试就是第二次回补；
//   - executor：真正加钱的那一步（按 ref 幂等）；
//   - auditor：重放是资金动作，必须留痕（重放理由与操作人没有业务表可存，
//     审计表是唯一载体）。
func NewStuckReplayService(
	repo PendingReplayRepository,
	ops *OperationService,
	executor PendingRestoreReplayer,
	auditor OpsAuditor,
) (*StuckReplayService, error) {
	switch {
	case repo == nil:
		return nil, errors.New("finance: PendingReplayRepository 不能为 nil（重放必须有存储）")
	case ops == nil:
		return nil, errors.New("finance: OperationService 不能为 nil（资金类写操作强制幂等）")
	case executor == nil:
		return nil, errors.New("finance: PendingRestoreReplayer 不能为 nil（没有回补通道就不能重放）")
	case auditor == nil:
		return nil, errors.New("finance: OpsAuditor 不能为 nil（重放必须留痕）")
	}
	return &StuckReplayService{repo: repo, ops: ops, executor: executor, auditor: auditor}, nil
}

// Replay 重放一条滞留回补。
//
// 顺序（顺序即语义，不可调整）：
//
//  1. 入参校验全部在消耗幂等键之前（无效请求不该占用键）；
//  2. 幂等键在业务事务之外占用；同键同摘要重放直接返回首次结果；
//  3. 单一事务内：行锁 → 已闭环检查 → CAS 闭环 → 回补 → 提交；
//  4. 事务提交后写幂等终态；终态写失败转 `ack_pending`（钱已动，禁止重试）；
//  5. 审计是旁路：写失败只记 WARN，不回滚、不改响应。
func (s *StuckReplayService) Replay(ctx context.Context, req *ReplayRequest) (*ReplayOutcome, error) {
	if req == nil {
		return nil, errors.New("finance: 重放入参不能为 nil")
	}
	if req.ID == 0 {
		return nil, invalidField("id", "必须是正整数")
	}
	if req.OperatorID == 0 {
		return nil, errs.New(errs.CodeIDNForbidden, "重放滞留回补必须记录操作人")
	}
	reason := strings.TrimSpace(req.Reason)
	if err := validateOpsReason("reason", reason, minStuckReplayReasonRunes, maxStuckReplayReasonRunes); err != nil {
		return nil, err
	}
	key := strings.TrimSpace(req.IdempotencyKey)
	if err := idempotency.ValidateKey(key); err != nil {
		return nil, err
	}

	// 摘要只装客户端给出的内容（id + reason）。不装服务端补出来的任何值：
	// 超时重试时同 key 同请求体必须命中重放，否则调用方永远无法确认结果。
	payload, mErr := json.Marshal(struct {
		ID     uint64 `json:"id"`
		Reason string `json:"reason"`
	}{ID: req.ID, Reason: reason})
	if mErr != nil {
		return nil, fmt.Errorf("finance: 序列化重放摘要失败: %w", mErr)
	}

	res, err := s.ops.Begin(ctx, &Operation{
		Scope:       stuckReplayScope,
		ActorType:   "admin",
		ActorID:     req.OperatorID,
		RequestKey:  key,
		RequestHash: HashRequest(stuckReplayScope, payload),
		Status:      OpProcessing,
	})
	if err != nil {
		return nil, err
	}
	if res.Replay != nil {
		// 同键同摘要且已成功：首次已经重放过，直接返回首次结果。
		return replayOutcomeFrom(res.Replay, req.ID), nil
	}

	out, err := s.replayInTx(ctx, req.ID)
	if err != nil {
		err = translateReplayError(err, req.ID)
		// 事务已回滚：钱没动、闭环没写。此时写幂等失败态与 last_error 都是安全的。
		//
		// **两处都必须先脱敏**：回补通道的错误串会以 `%q` 打印 ref
		// （`cmd/adapter/billing_balance.go` 的 Restore），而
		//   - `last_error` 原样出现在 `GET /admin/finance/stuck_payments`；
		//   - `finance_operations.error_message` 原样出现在 ack_pending 列表。
		// ref 是「能让系统给账户加钱」的凭据（审查 B2），落库即无法收回。
		safeMsg := redactRefs(err.Error())
		s.recordError(ctx, req.ID, "重放失败: "+safeMsg)
		if ferr := s.ops.Fail(ctx, res.ID, errors.New(safeMsg)); ferr != nil {
			return nil, errors.Join(err, fmt.Errorf("finance: 标记重放幂等失败: %w", ferr))
		}
		return nil, err
	}

	// **事务已提交**（钱已回补、记录已闭环）。从这里开始任何失败都不能让
	// 调用方按「失败」重试：重试会再次走 ref 认领，而 ref 是一次性凭据，
	// 第二次必然失败——运营看到的会是一条「永远补不上」的记录。
	body, bErr := json.Marshal(out)
	if bErr != nil {
		// 序列化失败不影响资金事实；同键重放将只返回记录 ID。
		slog.WarnContext(ctx, "finance: 重放结果序列化失败（资金已回补，同键重放只返回 ID）",
			slog.Uint64("pending_restore_id", req.ID),
			slog.String("error", bErr.Error()))
		body = nil
	}
	if serr := s.ops.Succeed(ctx, res.ID, body); serr != nil {
		return nil, s.ackAfterMoneyMoved(ctx, res.ID, req.ID, serr)
	}

	s.audit(ctx, &OpsAudit{
		ActorType:   "admin",
		ActorID:     req.OperatorID,
		Action:      StuckReplayAction,
		SubjectType: "finance_pending_restore",
		SubjectID:   req.ID,
		// 审计必须能回答「哪张账单、哪个用户、多少钱、为什么」：
		// 只写记录 ID 的话，事后按 ID 反查只能拿到当前值（ref 是凭据，不进正文）。
		Detail: fmt.Sprintf(
			"重放滞留回补：记录 %d，账单 %d，用户 %d，金额 %d 分，理由：%s",
			out.ID, out.InvoiceID, out.UserID, out.AmountCents, reason),
	})
	return out, nil
}

// translateReplayError 把仓储哨兵翻译成 HTTP 语义正确的业务错误。
//
// 必须在**服务层**翻译而不是只在 `writeError` 里映射：仓储哨兵是裸 error，
// 一旦被 `ops.Fail` 存进幂等记录、或被 `recordError` 写进 `last_error`，
// 运维看到的就是一句没有错误码的英文；而 `writeError` 的哨兵分支只覆盖
// HTTP 出口，覆盖不到这两条持久化路径。
func translateReplayError(err error, id uint64) error {
	switch {
	case errors.Is(err, ErrPendingRestoreNotFound):
		return errs.Newf(errs.CodePLTNotFound, "滞留回补记录 %d 不存在", id)
	case errors.Is(err, ErrPendingRestoreAlreadyReplayed):
		// **409 而不是 422**：ID 是对的、参数也没错，只是这条记录已被闭环。
		return errs.Newf(errs.CodeFINConcurrentModified,
			"滞留记录 %d 已闭环（可能已被其他管理员重放），请刷新后核对回补结果", id)
	}
	return err
}

// replayInTx 在单一事务内完成「行锁 → 校验 → 闭环 → 回补」。
//
// 闭环在回补之前：先闭环后回补时，任一失败都会整体回滚，回补通道的 ref
// 未被认领（它只在 `Restore` 调用时一次性消费），重试仍然可行。反过来
// （先回补再闭环）则会在闭环失败时把钱回滚掉、ref 已失效——那笔钱就永远
// 补不回来了。
func (s *StuckReplayService) replayInTx(ctx context.Context, id uint64) (*ReplayOutcome, error) {
	var out *ReplayOutcome
	err := s.repo.ReplayLocked(ctx, id,
		func(txCtx context.Context, locked *PendingRestoreDetail) error {
			// 数据不完整时**绝不调用回补**：宁可让人工核对，也不能把金额补到
			// 错误的用户或补错金额（那会变成一次真实的资金错误）。与 billing
			// 批量重放同一口径。返回 409 而不是 422：记录 ID 没错，是这条记录
			// 本身不具备自动回补条件。
			ref := strings.TrimSpace(locked.Ref)
			if locked.UserID == 0 || locked.AmountCents <= 0 || ref == "" {
				return errs.New(errs.CodeFINConcurrentModified,
					"滞留记录缺少回补凭据（ref 为空或金额非法），需人工核对后手工冲正")
			}
			if rerr := s.executor.ReplayByRef(txCtx, locked.UserID, locked.AmountCents, ref); rerr != nil {
				return fmt.Errorf("finance: 重放滞留回补失败（余额未变动）: %w", rerr)
			}
			out = &ReplayOutcome{
				ID:          locked.ID,
				InvoiceID:   locked.InvoiceID,
				AmountCents: locked.AmountCents,
				UserID:      locked.UserID,
			}
			return nil
		})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ackAfterMoneyMoved 处理「回补已提交但幂等终态没写进去」。
//
// 转 ack_pending 而不是返回普通失败：同键重试会被 `OperationService` 挡成
// `FIN_ACK_PENDING`（409），人工核销后才允许再次操作——这是旧系统 P0 缺口
// （B-1：钱扣了、业务未完成、运营无法核销）在新系统的解除路径。
func (s *StuckReplayService) ackAfterMoneyMoved(
	ctx context.Context, opID, recordID uint64, cause error,
) error {
	trace := errs.RequestIDFromContext(ctx)
	if trace == "" {
		trace = fmt.Sprintf("stuck-replay-%d", recordID)
	}
	detail := fmt.Sprintf(
		"滞留记录 %d 的余额回补已提交，但幂等终态写入失败，需人工核对: %v", recordID, cause)
	if aerr := s.ops.AckPending(ctx, opID, trace); aerr != nil {
		return errors.Join(cause, fmt.Errorf(
			"finance: 回补已提交但 ack_pending 也写入失败，需立即人工核对（记录 %d）: %w", recordID, aerr))
	}
	// 记录已在同一事务里闭环，`RecordPendingRestoreError` 自带
	// `AND replayed_at IS NULL`，因此这次回写**不会生效**（也不会污染已闭环
	// 的历史）。仍然尝试一次是刻意的：若闭环标记其实没落库（例如事务提交
	// 报告成功而连接已断），这条原因就会成为运营的第一条线索。
	s.recordError(ctx, recordID, detail)
	return errs.New(errs.CodeFINAckPending,
		"余额回补已完成，但终态记录失败，已转人工核销（请勿重复重放）")
}

// recordError 把失败原因写回滞留记录（best-effort：失败只记日志）。
//
// 为什么不让它返回错误：这里已经是错误路径，主错误必须原样上抛；
// 把「写不回原因」并进主错误会让调用方看到一个与被操作对象无关的消息。
// 但也不能静默——日志里必须能看到哪条记录的原因为何没能落库。
//
// **入参在这里统一脱敏（第二道 choke point）**：`last_error` 会原样出现在
// `GET /admin/finance/stuck_payments` 的响应里。调用方忘了脱敏时，这一层
// 仍能拦住 ref 泄漏——而 `redactRefs` 是幂等的，重复调用无副作用。
func (s *StuckReplayService) recordError(ctx context.Context, id uint64, msg string) {
	truncated := truncateRunes(redactRefs(msg), maxPendingRestoreErrorRunes)
	if err := s.repo.RecordError(ctx, id, truncated); err != nil {
		slog.WarnContext(ctx, "finance: 滞留记录的原因未能写回（不影响本次结果）",
			slog.Uint64("pending_restore_id", id),
			slog.String("error", err.Error()))
	}
}

// audit 记录审计（旁路）。
func (s *StuckReplayService) audit(ctx context.Context, ev *OpsAudit) {
	if err := s.auditor.RecordOps(ctx, ev); err != nil {
		slog.WarnContext(ctx, "finance: 财务运营审计写入失败（业务已提交，审计缺失需人工补录）",
			slog.String("action", ev.Action),
			slog.Uint64("subject_id", ev.SubjectID),
			slog.String("error", err.Error()))
	}
}

// replayOutcomeFrom 从同键重放的既有记录还原首次结果。
//
// ResultJSON 缺失或损坏时只返回 ID：那是历史行（本次之前写入），
// 让调用方拿到「成功但字段不全」比让它重做一次资金操作安全得多。
func replayOutcomeFrom(op *Operation, id uint64) *ReplayOutcome {
	out := &ReplayOutcome{ID: id}
	if len(op.ResultJSON) == 0 {
		return out
	}
	var stored ReplayOutcome
	if err := json.Unmarshal(op.ResultJSON, &stored); err != nil {
		return out
	}
	if stored.ID == 0 {
		stored.ID = id
	}
	return &stored
}

// validateOpsReason 校验运营写操作的「理由」。
//
// 理由是这个操作**唯一的事后解释**（重放没有业务表可存原因，只有审计）。
// 过短、占位文本都等于没有理由。
func validateOpsReason(field, reason string, minRunes, maxRunes int) error {
	n := utf8.RuneCountInString(reason)
	if n < minRunes {
		return invalidField(field, fmt.Sprintf("至少 %d 个字符", minRunes))
	}
	if n > maxRunes {
		return invalidField(field, fmt.Sprintf("最多 %d 个字符", maxRunes))
	}
	if placeholderReasons[reason] {
		return invalidField(field, "不能是占位文本——它是这笔操作唯一的事后解释")
	}
	return nil
}

// truncateRunes 按字符截断（不按字节：多字节汉字被切半后写回库就是乱码）。
func truncateRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit])
}

// stuckRefPattern 匹配回补凭据 `bal-` + 32 位小写 hex（见
// `cmd/adapter/billing_balance.go` 的 `refFor`）。
//
// 为什么在 finance 域里复制一份而不是共享：ref 的格式是**适配器的实现细节**
// （finance 不 import billing / adapter），但「不得把凭据写进任何可读字段」
// 是域层不变量。两处各写一份正则的风险是格式漂移——因此这里只做**宽松**
// 擦除（任意长度的 bal- 十六进制串），宁可多擦也不漏擦。
var stuckRefPattern = regexp.MustCompile(`bal-[0-9a-fA-F]{8,}`)

// redactRefs 把错误文本里的回补凭据替换成占位符。
//
// 三条路径都需要它，且都**不能只依赖适配器**：
//   - `last_error` 会被列表端点原样返回给任何持管理端读权限的人；
//   - `finance_operations.error_message` 会被 ack_pending 列表原样返回；
//   - 审计正文虽已过 `audit.Redact`，但那是 PII 脱敏，不认识 ref 格式。
//
// 适配器侧的根治（错误文案不再拼接 ref）属于 billing 批次，本批不能改；
// 这里做兜底，两道防线互不依赖。
func redactRefs(s string) string {
	if !strings.Contains(s, "bal-") {
		return s
	}
	return stuckRefPattern.ReplaceAllString(s, "bal-[redacted]")
}

// ── HTTP ────────────────────────────────────────────────────────────────

// replayStuckPaymentBody 是 `POST .../{id}/replay` 的请求体。
//
// 只允许 `reason`：多传字段必须 422（`httpx.DecodeJSON` 的
// DisallowUnknownFields），而不是被静默忽略。
type replayStuckPaymentBody struct {
	Reason string `json:"reason"`
}

// replayStuckPaymentDTO 是 202 的响应体。
//
// 只回可核对的最小集合：记录 ID、账单 ID、回补金额。**不含 ref**——
// 它是加钱凭据（见 stuck_payment.go 的 DTO 注释）。
type replayStuckPaymentDTO struct {
	ID          string `json:"id"`
	InvoiceID   string `json:"invoice_id"`
	AmountCents int64  `json:"amount_cents"`
}

// stuckReplayUnavailableDetail 是「未装配重放服务」时 501 的对外说明。
//
// 与调账端点的 detail 同一口径：写清**缺什么**与**谁能解**，而不是
// 含糊的「暂不支持」——运维与集成商要据此判断「能力没做」还是「服务坏了」。
//
// 注意它与「已装配但单条记录不可重放」的区别：后者是 409，detail 指向
// 具体记录；本常量只在整条链路未接线时出现。
const stuckReplayUnavailableDetail = "滞留回补重放尚未接线：需要由 billing 的余额回补通道" +
	"（BalanceOperator.Restore）实现 PendingRestoreReplayer 并注入 finance.Handler。" +
	"前置条件：混付链路（billing-mixpay-http）先落地 `finance_pending_restores` 的写入方，" +
	"否则队列恒为空、无记录可重放。解除条件：装配 `adapter.NewFinanceBalanceReplayer` + " +
	"`adapter.NewFinanceStuckReplayRepo` 并传入 HandlerDeps.StuckReplay。本请求未做任何修改。"

// handleAdminReplayStuckPayment 处理
// POST /admin/finance/stuck_payments/{id}/replay。
//
// 顺序：鉴权 → 幂等键 → 路径 ID → 请求体 → 未接线拒绝 → 服务层。
//
// 两条顺序是刻意的，不要调换：
//   - **鉴权在最前**：401/403 不能被任何后续错误掩盖（否则未认证的调用方
//     能靠错误码差异探测路由是否存在）；
//   - **参数校验先于「未接线」**：未接线是能力裁决，不该掩盖「请求写错了」。
//     若一律 501，接线那天同样的请求会突然变成 422，调用方无从准备。
//
// 成功返回 **202 Accepted**（契约如此）。
func (h *Handler) handleAdminReplayStuckPayment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}
	if err := requireIdempotencyKey(r); err != nil {
		h.writeError(w, r, err)
		return
	}
	id, err := positiveUint64(chi.URLParam(r, "id"), "id")
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body replayStuckPaymentBody
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	// 理由在未接线时也校验：它是契约的一部分，且与调账端点共用校验器。
	if verr := validateOpsReason("reason", strings.TrimSpace(body.Reason),
		minStuckReplayReasonRunes, maxStuckReplayReasonRunes); verr != nil {
		h.writeError(w, r, verr)
		return
	}
	if h.stuckReplay == nil {
		h.writeError(w, r, errs.New(errs.CodePLTNotImplemented, stuckReplayUnavailableDetail))
		return
	}
	operatorID, err := h.claimsSubjectID(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	out, err := h.stuckReplay.Replay(ctx, &ReplayRequest{
		ID:             id,
		OperatorID:     operatorID,
		Reason:         body.Reason,
		IdempotencyKey: strings.TrimSpace(r.Header.Get("Idempotency-Key")),
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.Accepted(w, replayStuckPaymentDTO{
		ID:          formatID(out.ID),
		InvoiceID:   formatID(out.InvoiceID),
		AmountCents: out.AmountCents,
	})
}
