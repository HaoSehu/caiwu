package finance

// referral_withdrawal_action.go —— 管理端推荐提现的**写动作**（审批队列的状态机）。
//
// # 本批交付范围
//
//	POST /api/v1/admin/referral_withdrawals/{id}/payment_confirmations  打款确认
//
// 同契约下另外三个写端点仍未实现，且**阻塞在迁移而不是代码**：
//
//	POST .../{id}/approve           待处理 → 已通过
//	                                （推荐账户 pending_withdrawal → withdrawn；
//	                                 method=balance 时还要给现金余额入账 + 建资金批次）
//	POST .../{id}/reject            待处理 → 已拒绝
//	                                （推荐账户 pending_withdrawal → available）
//	POST .../{id}/payment_failures  已通过 → 打款失败
//	                                （推荐账户 withdrawn → available）
//
// 三者都要改 `referral_accounts` 的四列余额，而该表在 db/migrations 全目录零命中
// （`000021_referral.up.sql:38-42` 已记录该缺口）。没有真源表就没有行锁、没有
// version 乐观锁、没有四列非负 CHECK；此时实现写端点只能得到「单据状态变了、
// 余额一分没动」——那是比 404 严重得多的资金事故（用户会看到「已通过」而可提现
// 余额分毫未动）。缺口已按表与列逐项登记在任务报告 needsMigration。
//
// # 打款确认为什么可以单独先做
//
// 它**不动任何余额**。旧库 `ReferralService::confirmWithdrawalPayment`
// （ReferralService.php:1512-1585）在审核通过时已把资金从「提现处理中」记入
// 「已提取」，确认动作只做「回填打款凭证 + 状态 approved → paid + 处理时间」，
// 既不写推荐账户流水，也不动现金余额。因此它只依赖已在 000021 落地的
// `referral_referral_withdrawals` 与已装配的幂等表（`finance_operations`）。
//
// # 四条容易踩错的约束
//
//  1. **状态按名字映射，不按序号**：DB 的 2 是「已拒绝」、3 是「已打款」，
//     而契约枚举序号 2 是 `paid`。本文件只使用
//     `referralWithdrawalStatusApprovedDB` 这类**具名常量**参与业务判断，
//     禁止裸写 `1`/`3`。SQL 里出现的 1/3 是 DB 列值，已在语句注释逐条标明含义。
//  2. **trace_id 不写**：该列 NOT NULL 且唯一。旧库因为要从调用方传入而专门
//     处理过「不传就保留原值」（ReferralService.php:1553）。本实现的 UPDATE
//     **根本不包含该列**，从根上避免写出 null 触发 500。
//  3. **payment_no 无唯一索引**（旧库刻意不加，需兼容历史重复数据）。
//     查重只能「事务内按 payment_no 统计其它单据数」，且必须与状态 CAS 在
//     **同一事务**内——否则两个管理员并发确认两张单可以共用同一个凭证号。
//  4. **幂等外壳在业务事务之外**（doc.go 不变量第 6 条）：`OperationService`
//     的 Begin/Finish 不得包进 InTx，否则业务回滚会把幂等事实一起带走。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

const (
	// referralWithdrawalMethodBalance 是「转余额」收款方式（无打款场景）。
	referralWithdrawalMethodBalance = "balance"
	// referralWithdrawalMethodAlipay 是「线下支付宝打款」收款方式。
	referralWithdrawalMethodAlipay = "alipay"

	// maxReferralVoucherNoRunes 是打款凭证号的最大字符数。
	//
	// **取列宽 120，不是契约的 128**：`referral_referral_withdrawals.payment_no`
	// 是 VARCHAR(120)。按 128 放行会让 121..128 字符的入参通过应用层校验后
	// 在 DB 层以 1406 失败（表现为 500，本该是 422）。契约与列宽的偏差已登记
	// 在 coordinatorTodo（建议契约 maxLength 改为 120，与列宽一致）。
	maxReferralVoucherNoRunes = 120
	// maxReferralOperatorRunes 是 `operator` 列宽（VARCHAR(50)）。
	maxReferralOperatorRunes = 50
	// defaultReferralPaidRemark 是确认打款时的兜底备注（与旧库逐字一致）。
	defaultReferralPaidRemark = "后台确认打款"
	// referralWithdrawConfirmScope 是打款确认的幂等 scope。
	//
	// scope 参与 `uk_scope_actor_key` 唯一键，也参与 `HashRequest` 的摘要，
	// 因此不同写动作即使客户端撞键也不会互相干扰。
	referralWithdrawConfirmScope = "referral.withdrawal.payment_confirm"
	// ReferralWithdrawalActionPaid 是打款确认的审计动作名（与旧库一致）。
	ReferralWithdrawalActionPaid = "referral.withdraw.paid"

	// ReferralWithdrawalActionApproved 审核通过（不动余额）。
	ReferralWithdrawalActionApproved = "referral.withdraw.approved"
	// ReferralWithdrawalActionRejected 审核拒绝（余额退回可提现）。
	ReferralWithdrawalActionRejected = "referral.withdraw.rejected"
	// ReferralWithdrawalActionFailed 打款失败（余额退回可提现）。
	ReferralWithdrawalActionFailed = "referral.withdraw.failed"
)

// ErrReferralWithdrawalNotFound 表示提现单不存在。
//
// 写端点专用（只读列表不需要按 id 读单）。出现该错误时 handler 输出 404：
// 「不存在」与「不属于你」在管理端同形——管理端本来就是全站视图，
// 区别对待只会把提现单 ID 变成可枚举资源。
var ErrReferralWithdrawalNotFound = errors.New("finance: 推荐提现单不存在")

// ErrReferralAccountNotFound 表示会员尚无推荐账户。
//
// 新库的推荐账户是「用时开户」：会员首次产生推荐奖励时才建行。
// 因此「没有行」在业务上等价于「四个余额全为 0」，读路径应据此
// 返回零值账户而不是 404——否则每个还没拿过奖励的会员，打开推荐页
// 都会看到「资源不存在」。
var ErrReferralAccountNotFound = errors.New("finance: 推荐账户不存在")

// ReferralWithdrawalDetail 是写端点需要的提现单完整视图。
//
// 与只读列表的 `ReferralWithdrawal` 分开定义，因为两者口径不同：
//   - 写路径**不需要**脱敏账号（不展示，只判断 method）；
//   - 写路径**需要** `TraceID`（审计追溯链路，也是「不得改写该列」的提醒）
//     与 `Remark` 原文（旧库的「已有备注优先」规则要用它）；
//   - `UserID` / `AmountCents` 供审计行回答「谁的、多少钱」；
//   - `StatusDB` 是 DB 序号而不是契约值：状态机判断必须在 DB 值上做，
//     过早映射成契约值会引入第三份状态映射。
//
// **不含 `AccountName` / `AccountNo`**：确认动作只需 method，多取一列 PII
// 就多一份泄露面（与列表端「不取 account_name」同一口径）。
type ReferralWithdrawalDetail struct {
	ID          uint64
	UserID      uint64
	AmountCents int64
	Method      string
	// StatusDB 是 DB 序号（0..4），见 `referralWithdrawalStatus*DB` 常量。
	StatusDB int8
	// PaymentNo 已回填的打款凭证号；空串表示未回填。
	PaymentNo string
	// Remark 单据备注原文。确认时的兜底规则依赖它（非空则原样保留）。
	Remark string
	// TraceID 链路追踪号（NOT NULL + UNIQUE）。写路径**不得修改**它。
	TraceID string
}

// MarkWithdrawalStatus 是状态推进的 CAS 更新入参。
type MarkWithdrawalStatus struct {
	ID uint64
	// From 是 CAS 条件（行锁内读到的当前状态）。
	From int8
	To   int8
	// Reason 非空时写入 remark。
	Reason      string
	Operator    string
	ProcessedAt time.Time
}

// MarkWithdrawalPaid 是「确认打款」的 CAS 更新入参。
type MarkWithdrawalPaid struct {
	ID        uint64
	PaymentNo string
	PaidAt    time.Time
	Operator  string
	// Remark 是更新后的备注（服务层已按「已有备注优先」规则算好）。
	Remark string
	// ProcessedAt 是审批处理时间（`processed_at`）。
	ProcessedAt time.Time
}

// ReferralWithdrawalActionRepository 是提现写动作的持久化契约。
//
// 所有方法都必须走事务作用域（`scopeFrom`），否则 `FOR UPDATE` 的行锁在语句
// 结束时就释放，「读单据 → 查重 → CAS 改状态」的保护是空的。
type ReferralWithdrawalActionRepository interface {
	// GetForUpdate 行锁读单（`SELECT … FOR UPDATE`），**必须在事务内调用**。
	//
	// **实现方必须在无事务作用域时 fail-closed**，不得静默降级成普通读：
	// autocommit 下 `FOR UPDATE` 在语句结束即释放锁，「查重凭证号 → CAS 改状态」
	// 会退化成两次独立读，同一支付流水号可以被确认到两张提现单上。
	// 与 `billing` 域的 `GetForUpdate` 实现同一策略（显式检查 `scopeFrom`）。
	//
	// 不存在时返回 `ErrReferralWithdrawalNotFound`。
	GetForUpdate(ctx context.Context, id uint64) (*ReferralWithdrawalDetail, error)
	// CountByPaymentNo 统计除 excludeID 外占用该凭证号的提现单数。
	//
	// **必须在同一事务内、且已持有目标单据行锁之后调用**：先查重再锁单会让
	// 两个并发确认各自查空、各自通过。
	CountByPaymentNo(ctx context.Context, paymentNo string, excludeID uint64) (int64, error)
	// MarkStatus 以 CAS 推进单据状态（审核通过 / 拒绝 / 打款失败）。
	//
	// `From` 是调用方在行锁内读到的当前状态，作为 CAS 条件：0 行 = 已被别人处理。
	// `Reason` 非空时写入 remark（DB 无独立 reject_reason 列）。
	MarkStatus(ctx context.Context, p *MarkWithdrawalStatus) (int64, error)
	// ReturnPendingToAvailable 把 cents 从提现处理中退回可提现。
	//
	// **必须在同一事务内、且已持有单据行锁之后调用**：先退钱再改单会让
	// 并发请求看到「钱已退回但单仍在处理中」的中间态。
	ReturnPendingToAvailable(ctx context.Context, userID uint64, cents int64) error
	// SettlePendingToWithdrawn 把 cents 从提现处理中结转为已提现
	// （pending_withdrawal → withdrawn）。
	//
	// **审核通过时的唯一结算路径**：缺了它，钱会永远停在 pending_withdrawal，
	// withdrawn_cents 恒 0，财务对账无法闭合。
	//
	// 与 ReturnPendingToAvailable 同为单条原子 UPDATE，返回 0 行说明单据金额与
	// 账户余额已漂移，实现必须报错（资金表「扣不动但不报错」最危险）。
	// **必须与改单在同一事务内、且已持有单据行锁之后调用。**
	SettlePendingToWithdrawn(ctx context.Context, userID uint64, cents int64) error
	// ReturnWithdrawnToAvailable 把 cents 从已提现退回可提现
	// （withdrawn → available），用于对**已 approve 结算过**的单做 reject / fail。
	//
	// approve 已把 pending_withdrawal 结转进 withdrawn，此时退回必须从 withdrawn
	// 扣，否则扣错列会让 withdrawn 变负或 pending 凭空多钱。语义同上：单条原子
	// UPDATE，0 行即漂移必须报错，且必须与改单在同一事务内。
	ReturnWithdrawnToAvailable(ctx context.Context, userID uint64, cents int64) error
	// MarkPaid 以 CAS 把单据从「已通过」推进到「已打款」，返回受影响行数。
	//
	// **0 行 = 状态冲突**（已被别人处理），调用方据此返回 409。
	// 实现**不得**更新 `trace_id`（NOT NULL + 唯一，写 null 会 500）。
	MarkPaid(ctx context.Context, p *MarkWithdrawalPaid) (int64, error)
	// AdminOperatorName 读管理员登录名（操作人快照来源）。
	//
	// 查不到返回空串（由服务层回退成 "admin"，与旧库 `?: 'admin'` 一致）；
	// 只有 DB 故障才返回错误。它是只读投影（identity_admin_users），
	// 不写任何 identity 域的表。
	AdminOperatorName(ctx context.Context, adminID uint64) (string, error)
	// InTx 在一个事务内执行 fn；fn 返回错误则回滚。
	InTx(ctx context.Context, fn func(ctx context.Context) error) error
}

// ReferralWithdrawalAudit 是一条提现写动作的审计事件。
type ReferralWithdrawalAudit struct {
	// ActorType 固定 admin（写端点只对管理端开放）。
	ActorType string
	ActorID   uint64
	// ActorName 是操作人名称快照（管理员登录名）。
	ActorName string
	// Action 是动作名，见 `ReferralWithdrawalAction*` 常量。
	Action string
	// TargetID 是提现单 ID。
	TargetID uint64
	// Detail 是未脱敏的说明文本；**适配器负责过 `audit.Redact`**。
	//
	// 不在这里脱敏：金额与单号不是 PII，但备注可能带手机号/邮箱，
	// 脱敏口径必须与全仓唯一一份 `audit.Redact` 一致（域层不重复实现）。
	Detail string
}

// ReferralWithdrawalAuditor 记录提现写动作的审计（`platform_activity_logs`）。
//
// **旁路语义**：审计写失败不回滚已提交的资金事实（platform/audit 的约定），
// 但也不得静默吞掉——服务层会记 WARN 日志。旧库 `operationLogService->write`
// 在同一事务内，新实现按本仓 platform 口径改为旁路。
type ReferralWithdrawalAuditor interface {
	RecordWithdrawal(ctx context.Context, ev *ReferralWithdrawalAudit) error
}

// ConfirmPaymentRequest 是「确认打款」的入参。
type ConfirmPaymentRequest struct {
	// ID 是提现单 ID（路径参数）。
	ID uint64
	// OperatorID 是当前管理员 ID（只来自 claims）。
	OperatorID uint64
	// VoucherNo 是打款凭证号（契约 `voucher_no`，必填）。
	VoucherNo string
	// PaidAt 是实际打款时间（契约可选）；nil 表示按确认时刻记。
	//
	// **与旧库的差异（已记录）**：旧库一律写 `now()`，新契约提供了可选
	// `paid_at`。管理员补录历史打款时 `paid_at` 早于确认时刻是正常场景，
	// 因此这里尊重契约：给了就用，没给才用当前时刻。
	PaidAt *time.Time
	// IdempotencyKey 是客户端幂等键（ADR-006：资金类写操作强制）。
	IdempotencyKey string
}

// ReferralWithdrawalActionService 是提现写动作的用例层。
type ReferralWithdrawalActionService struct {
	repo    ReferralWithdrawalActionRepository
	ops     *OperationService
	auditor ReferralWithdrawalAuditor
	clock   func() time.Time
}

// NewReferralWithdrawalActionService 构造服务；任一依赖为 nil 即拒绝（fail-closed）。
//
// 四个依赖缺一不可：
//   - repo：单据锁与 CAS 的唯一数据源；
//   - ops：资金类写操作必须有幂等外壳（ADR-006），缺了会让重试变成第二次打款确认；
//   - auditor：提现是资金动作，必须留痕（旧库同样写 operation log）；
//   - clock：可注入时钟，测试才能钉住 `paid_at` / `processed_at`。
func NewReferralWithdrawalActionService(
	repo ReferralWithdrawalActionRepository,
	ops *OperationService,
	auditor ReferralWithdrawalAuditor,
	clock func() time.Time,
) (*ReferralWithdrawalActionService, error) {
	switch {
	case repo == nil:
		return nil, errors.New("finance: ReferralWithdrawalActionRepository 不能为 nil（提现写动作必须有存储）")
	case ops == nil:
		return nil, errors.New("finance: OperationService 不能为 nil（资金类写操作强制幂等）")
	case auditor == nil:
		return nil, errors.New("finance: ReferralWithdrawalAuditor 不能为 nil（提现动作必须留痕）")
	}
	if clock == nil {
		clock = time.Now
	}
	return &ReferralWithdrawalActionService{repo: repo, ops: ops, auditor: auditor, clock: clock}, nil
}

// ConfirmPayment 确认打款：approved → paid，回填凭证与打款时间。
//
// 不变量（顺序即实现顺序）：
//
//  1. 入参校验全部在消耗幂等键之前（无效请求不该占用键）；
//  2. 幂等键**在业务事务之外**占用；同键重放直接返回成功（已确认过）；
//  3. 事务内：行锁读单 → 状态必须是「已通过」→ 方式必须是 alipay →
//     凭证号未被其它单据占用 → CAS 改状态；任一失败整笔回滚；
//  4. 事务提交后记录幂等终态；终态记录失败转 `ack_pending` 等人工核销
//     （资金事实已提交，不能假装失败让调用方重试）；
//  5. 审计是旁路：写失败只记 WARN，不回滚、不改响应。
func (s *ReferralWithdrawalActionService) ConfirmPayment(
	ctx context.Context, req *ConfirmPaymentRequest,
) error {
	if req == nil {
		return errors.New("finance: 确认打款入参不能为 nil")
	}
	if req.ID == 0 {
		return invalidField("id", "必须是正整数")
	}
	if req.OperatorID == 0 {
		return errs.New(errs.CodeIDNForbidden, "确认打款必须记录操作人")
	}
	voucher := strings.TrimSpace(req.VoucherNo)
	if n := utf8.RuneCountInString(voucher); n < 1 || n > maxReferralVoucherNoRunes {
		return invalidField("voucher_no", fmt.Sprintf("长度必须在 1..%d 字符之间", maxReferralVoucherNoRunes))
	}
	key := strings.TrimSpace(req.IdempotencyKey)
	if key == "" {
		return errs.New(errs.CodePLTIdempotencyKeyInvalid, "确认打款必须提供 Idempotency-Key").
			WithFields(errs.FieldError{Field: "Idempotency-Key", Message: "缺失"})
	}

	operator, err := s.operatorName(ctx, req.OperatorID)
	if err != nil {
		return err
	}

	// **一次调用只读一次时钟**：`paid_at`（缺省值）与 `processed_at` 必须来自
	// 同一次读取，否则一个「每次调用都前进」的时钟会让两个时间戳互相矛盾
	// （processed_at 早于 paid_at），而这类矛盾在数据库里无法事后纠正。
	now := s.clock().UTC()
	paidAt := now
	if req.PaidAt != nil && !req.PaidAt.IsZero() {
		paidAt = req.PaidAt.UTC()
	}

	// 摘要必须包含单据 ID：否则同一 key 打在不同单据上会被判成「同一次操作」，
	// 第二张单会被当成重放而静默跳过（对比 services_place 的同类注释）。
	//
	// **摘要只装客户端给出的内容，不装服务端补出来的默认值**。
	// `paid_at` 可选，缺省时上面会填成「当前时刻」——把那个值放进摘要，
	// 一次超时重试（同 key、同请求体、晚几秒）就会因为「两次的当前时刻不同」
	// 被判成同键异内容并返回 409，调用方永远无法确认打款是否成功。
	// 因此缺省时摘要里记空串（"客户端没给 paid_at"本身就是请求内容的一部分），
	// 只有显式给了才把它算进去 —— 显式 paid_at 改了仍然要 409（另一笔请求）。
	paidAtForHash := ""
	if req.PaidAt != nil && !req.PaidAt.IsZero() {
		paidAtForHash = req.PaidAt.UTC().Format(time.RFC3339Nano)
	}
	payload, err := json.Marshal(struct {
		ID        uint64 `json:"id"`
		VoucherNo string `json:"voucher_no"`
		PaidAt    string `json:"paid_at"`
	}{ID: req.ID, VoucherNo: voucher, PaidAt: paidAtForHash})
	if err != nil {
		return fmt.Errorf("finance: 序列化打款确认摘要失败: %w", err)
	}

	res, err := s.ops.Begin(ctx, &Operation{
		Scope:       referralWithdrawConfirmScope,
		ActorType:   "admin",
		ActorID:     req.OperatorID,
		RequestKey:  key,
		RequestHash: HashRequest(referralWithdrawConfirmScope, payload),
		Status:      OpProcessing,
	})
	if err != nil {
		return err
	}
	if res.Replay != nil {
		// 同键同摘要且已成功：首次已经确认过，直接返回成功（204）。
		// 不重放「再改一次状态」：单据已不是 approved，重做只会撞 CAS。
		return nil
	}

	wd, err := s.confirmInTx(ctx, req.ID, voucher, paidAt, now, operator)
	if err != nil {
		if ferr := s.ops.Fail(ctx, res.ID, err); ferr != nil {
			return errors.Join(err, fmt.Errorf("finance: 标记打款确认幂等失败: %w", ferr))
		}
		return err
	}

	if serr := s.ops.Succeed(ctx, res.ID, nil); serr != nil {
		// 单据状态已落库（钱/状态是事实），但幂等终态没写进去。
		// 不能让调用方按「失败」重试——那会被 CAS 挡成 409，运营看到的
		// 会是「已处理」而不是「服务异常」。转 ack_pending 等人工核销。
		trace := errs.RequestIDFromContext(ctx)
		if trace == "" {
			trace = fmt.Sprintf("referral-withdrawal-confirm-%d", req.ID)
		}
		if aerr := s.ops.AckPending(ctx, res.ID, trace); aerr != nil {
			return errors.Join(serr,
				fmt.Errorf("finance: 打款确认已提交但幂等终态与 ack_pending 均写入失败，需人工核对: %w", aerr))
		}
		return errs.New(errs.CodeFINConcurrentModified,
			"打款已确认，但幂等终态记录失败，已转人工核销")
	}

	s.audit(ctx, &ReferralWithdrawalAudit{
		ActorType: "admin",
		ActorID:   req.OperatorID,
		ActorName: operator,
		Action:    ReferralWithdrawalActionPaid,
		TargetID:  req.ID,
		// 审计必须能回答「谁的钱、多少钱、哪条链路」：只写单号不够——
		// 事后按单号反查提现表只能拿到当前值，而审计是 append-only 的历史事实。
		// 金额是分（整数），无 PII；备注不进审计正文（可能带手机号/邮箱，
		// 虽然适配器会过 audit.Redact，但不写就不会有漏网的机会）。
		Detail: fmt.Sprintf(
			"推荐奖励提现打款确认：单号 %d，用户 %d，金额 %d 分，凭证 %s，打款时间 %s，操作人 %s，原链路 %s",
			req.ID, wd.UserID, wd.AmountCents, voucher, paidAt.Format(time.RFC3339), operator, wd.TraceID),
	})
	return nil
}

// confirmInTx 是「行锁 → 校验 → 查重 → CAS」的事务体，返回锁内读到的单据。
//
// 返回单据是为了让调用方用**锁内的真实值**（user_id / amount_cents / trace_id）
// 写审计：改用调用方入参的话，审计里的用户与金额就成了「调用方声称的值」，
// 而它们本可以从库里读到真值。
//
// 四步的顺序不可换：
//   - 先锁单再看状态，才能保证看到的是最新状态；
//   - 先锁单再查 payment_no，才能让「查重」与「写凭证」落在同一串行化区间；
//   - CAS 放最后，它的 0 行是被别人抢先处理时的唯一可靠信号。
func (s *ReferralWithdrawalActionService) confirmInTx(
	ctx context.Context, id uint64, voucher string, paidAt, processedAt time.Time, operator string,
) (*ReferralWithdrawalDetail, error) {
	var result *ReferralWithdrawalDetail
	err := s.repo.InTx(ctx, func(txCtx context.Context) error {
		wd, err := s.repo.GetForUpdate(txCtx, id)
		if err != nil {
			return err
		}
		if wd.StatusDB != referralWithdrawalStatusApprovedDB {
			return errs.Newf(errs.CodeFINConcurrentModified,
				"仅审核通过的提现支持打款确认（当前状态 %s），请刷新后确认",
				ReferralWithdrawalStatusFromDB(wd.StatusDB))
		}
		if wd.Method != referralWithdrawalMethodAlipay {
			// 余额方式没有「打款」这个动作：审核通过时钱已进现金余额，
			// 再确认一次只会把状态推到 paid，让运营以为需要线下付款。
			return errs.Newf(errs.CodeFINConcurrentModified,
				"余额提现无需打款确认（收款方式 %q）", wd.Method)
		}

		taken, cerr := s.repo.CountByPaymentNo(txCtx, voucher, wd.ID)
		if cerr != nil {
			return cerr
		}
		if taken > 0 {
			return errs.New(errs.CodeFINConcurrentModified, "该打款流水号已被其他提现单使用")
		}

		// 备注口径与旧库逐字一致：已有备注优先，空则写「后台确认打款」。
		remark := strings.TrimSpace(wd.Remark)
		if remark == "" {
			remark = defaultReferralPaidRemark
		}

		affected, merr := s.repo.MarkPaid(txCtx, &MarkWithdrawalPaid{
			ID:          wd.ID,
			PaymentNo:   voucher,
			PaidAt:      paidAt,
			Operator:    operator,
			Remark:      remark,
			ProcessedAt: processedAt,
		})
		if merr != nil {
			return merr
		}
		if affected == 0 {
			return errs.New(errs.CodeFINConcurrentModified,
				"该提现申请已被其他管理员处理，请刷新后确认")
		}
		result = wd
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// operatorName 解析操作人名称快照。
//
// 查询失败（DB 故障）必须冒泡：把「查不到名字」和「查不了库」混成同一个
// "admin" 会让资金审计里的操作人永久失真。只有「库里确实没有这个人」才回退，
// 与旧库 `$operator->username ?: 'admin'` 一致。
func (s *ReferralWithdrawalActionService) operatorName(ctx context.Context, adminID uint64) (string, error) {
	name, err := s.repo.AdminOperatorName(ctx, adminID)
	if err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "admin"
	}
	if n := utf8.RuneCountInString(name); n > maxReferralOperatorRunes {
		// 列宽 50：登录名本身有 uk_username 且列宽 50，正常不会超；
		// 这里按字符截断而不是报错——操作人快照不该让一笔正确的资金动作失败。
		r := []rune(name)
		name = string(r[:maxReferralOperatorRunes])
	}
	return name, nil
}

// audit 记录审计（旁路）。
//
// 失败只记日志、不改返回值：审计按 platform/audit 的约定不得阻断业务
// （见 doc.go 与 platform/audit 包注释）。但**不能静默**——日志里必须能
// 看到「这次提现确认没有审计行」。
func (s *ReferralWithdrawalActionService) audit(ctx context.Context, ev *ReferralWithdrawalAudit) {
	if err := s.auditor.RecordWithdrawal(ctx, ev); err != nil {
		slog.WarnContext(ctx, "finance: 推荐提现审计写入失败（业务已提交，审计缺失需人工补录）",
			slog.String("action", ev.Action),
			slog.Uint64("target_id", ev.TargetID),
			slog.String("error", err.Error()))
	}
}

// ── HTTP ────────────────────────────────────────────────────────────────

// confirmPaymentBody 是 `POST .../payment_confirmations` 的请求体。
//
// 字段与契约一致：`voucher_no` 必填（maxLength 128，但见列宽说明）、
// `paid_at` 可选（RFC 3339）。**不允许未知字段**（httpx.DecodeJSON 的
// DisallowUnknownFields）：多传一个 `amount` 之类的字段必须 422，
// 而不是被静默忽略——运营会以为自己改成功了。
type confirmPaymentBody struct {
	VoucherNo string `json:"voucher_no"`
	PaidAt    string `json:"paid_at"`
}

// handleAdminConfirmReferralWithdrawalPayment 处理
// POST /admin/referral_withdrawals/{id}/payment_confirmations。
//
// 顺序：鉴权 → 未接线 → 幂等键 → 路径 ID → 请求体 → 服务层。
// 成功返回 **204 No Content**（契约如此，不能走 httpx.WriteJSON 的 200 信封）。
func (h *Handler) handleAdminConfirmReferralWithdrawalPayment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}
	if h.referralWithdrawalActions == nil {
		h.writeError(w, r, errs.New(errs.CodePLTNotFound, "推荐提现打款确认尚未接线"))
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
	operatorID, err := h.claimsSubjectID(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	var body confirmPaymentBody
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	var paidAt *time.Time
	if raw := strings.TrimSpace(body.PaidAt); raw != "" {
		t, perr := time.Parse(time.RFC3339, raw)
		if perr != nil {
			h.writeError(w, r, invalidField("paid_at", "必须是 RFC 3339 时间"))
			return
		}
		paidAt = &t
	}

	err = h.referralWithdrawalActions.ConfirmPayment(ctx, &ConfirmPaymentRequest{
		ID:             id,
		OperatorID:     operatorID,
		VoucherNo:      body.VoucherNo,
		PaidAt:         paidAt,
		IdempotencyKey: strings.TrimSpace(r.Header.Get("Idempotency-Key")),
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.NoContent(w)
}
