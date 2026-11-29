package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// BalanceOperator 是「余额扣减 / 回补」能力，由 finance 域实现、`cmd/` 注入。
//
// 本域**不 import** `internal/finance`（域隔离硬规则）：接口在消费方定义，
// 实现方按结构满足。同一份 finance 适配器可以同时满足本接口与
// `InvoicePaymentService` 使用的 BalanceCharger——Go 接口是结构化的。
//
// **Deduct 直接嵌入 BalanceCharger**：本文件原先把同一方法**重复声明一遍**，
// 两份签名只要漂移（比如新增 invoiceID 参数）就会让同一实现只满足其中一个，
// 装配期才炸。嵌入让「扣款」只有一个声明来源，两条支付路径不可能要求不同的契约。
type BalanceOperator interface {
	BalanceCharger

	// Restore 按 Deduct 返回的 ref 回补已扣余额。
	//
	// **必须按 ref 幂等**：重放任务（ReplayPending）可能在「回补成功但标记失败」后
	// 再次调用同一个 ref。若实现方不幂等，一次滞留会被补成两次，等于凭空造钱。
	Restore(ctx context.Context, userID uint64, amountCents int64, ref string) error
}

// MixGateway 负责创建「网关侧的待支付单」，含第三方预下单与 `payments` 落库。
//
// 为什么把两步合成一个方法：本服务在网关部分失败时必须**无条件回补余额**。
// 若拆成「网关预下单」「写 payments」两次调用，第一步成功、第二步失败时网关侧
// 已存在一张可支付的订单，而 billing 域无权关闭它——用户仍可能支付，
// 形成「余额已回补 + 网关被付款」的重复收款。契约因此要求实现方：
// **要么两步都成功，要么不留下任何可支付的网关单**（失败即关闭或不创建）。
//
// 实现还必须在 `p` 已落库后填好 paymentID；返回 paymentID=0 而 err=nil 视为违约，
// 本服务会按失败处理并回补余额（拿不到支付单号就无法在回调里对账）。
type MixGateway interface {
	CreatePendingPayment(ctx context.Context, p *Payment, idempotencyKey string) (paymentID uint64, payURL string, err error)
}

// PendingRestore 是一条**滞留的余额回补**记录（C-BIL-009）。
//
// 旧系统只把失败写进 JSON 的 `details.last_replay_error`（`MixPaymentService.php:300-301`），
// 没有独立可枚举的记录，也没有人工入口。这里把它建模成一等实体：
// 运营能列出、能手动重放、能看到每条最后一次失败原因。
type PendingRestore struct {
	// ID 是记录主键（重放时用于回写状态）。
	ID uint64
	// InvoiceID 是触发回补的账单；人工核对的入口。
	InvoiceID uint64
	// UserID 是被预扣余额的用户。
	UserID uint64
	// AmountCents 是**应回补**的金额（整数分），不是账单金额。
	AmountCents int64
	// Ref 是 Deduct 返回的资金流水号；Restore 的唯一凭据。
	//
	// 任务卡只列了 invoiceID/userID/amountCents/lastError，但没有 ref 就无法重放——
	// 回补不是按 (user, amount) 猜的，必须对应到那笔扣减。
	Ref string
	// LastError 是最近一次回补失败的原因，供运营判断是否需要人工冲正。
	LastError string
	// ReplayedAt 非 nil 表示已成功回补闭环。
	ReplayedAt *time.Time
	CreatedAt  time.Time
}

// PendingRestoreRepository 是滞留回补记录的持久化契约。
//
// 与其它仓储一样只描述能力，不出现 SQL。实现方要求：
//   - Insert 在回补失败的同一条错误路径上调用，失败必须让调用方看到（不能吞）；
//   - ListPending 只返回 `replayed_at IS NULL` 的记录，按主键升序（先进先出）；
//   - MarkReplayed / RecordError 必须带主键条件，避免并发重放互相覆盖。
type PendingRestoreRepository interface {
	Insert(ctx context.Context, p *PendingRestore) error
	// ListPending 返回未闭环的滞留记录（最多 limit 条）。
	ListPending(ctx context.Context, limit int32) ([]PendingRestore, error)
	// MarkReplayed 标记为已回补，写入闭环时间。
	MarkReplayed(ctx context.Context, id uint64, replayedAt time.Time) error
	// RecordError 更新最近一次失败原因（不改变记录的存在性）。
	RecordError(ctx context.Context, id uint64, lastError string) error
}

const (
	// defaultPendingRestoreLimit 是滞留列表/重放的默认条数。
	//
	// 与待退款队列的 50 对齐：这是人工处理队列，一次拉太多会让管理端变慢，
	// 太少又增加翻页/重放次数。
	defaultPendingRestoreLimit int32 = 50

	// maxMixAmountCents 是单侧金额上限（2^53，与安全整数一致）。
	//
	// 不是业务上限，而是**算术安全线**：超过它之后与浮点/JSON 互操作会丢精度，
	// 且多笔累加可能回绕。真实业务金额远小于此。
	maxMixAmountCents = int64(1) << 53

	// maxIdempotencyKeyLen 与 finance 域的幂等键长度约束保持一致。
	maxIdempotencyKeyLen = 128
)

// MixPayRequest 是混合支付入参：余额部分 + 网关部分补足。
type MixPayRequest struct {
	InvoiceID uint64
	UserID    uint64
	// BalanceCents 是**本次用余额支付**的金额（整数分），必须 > 0 且严格小于尚欠金额。
	//
	// 等于尚欠金额时属于「纯余额支付」，应走 InvoicePaymentService：
	// 混在这里会产生金额为 0 的网关单，既浪费一次预下单，也让回调对账多一条噪声。
	BalanceCents int64
	// Gateway 是补足余额差额的**真实第三方通道**（alipay/wechat/yipay）。
	Gateway PaymentChannel
	// PaymentType 是网关内部的支付方式（易支付的 `alipay` / `wxpay`）。
	// 为空的语义同 `CreatePaymentInput.PaymentType`。
	PaymentType string
	// IdempotencyKey 必填：同一笔支付的重试必须复用同一个 key。
	//
	// 幂等键作用于两侧：余额侧派生出带前缀的扣款键，网关侧原样传给 CreatePendingPayment。
	// 注意：若上一次尝试**已回补成功**，那次扣款已闭环，调用方重试时必须换新 key——
	// 域内无法区分「同 key 的重放」与「一次全新的尝试」，而换 key 才不会与
	// finance 的幂等记录冲突。
	IdempotencyKey string
}

// MixPayResult 是混合支付成功的返回值。
type MixPayResult struct {
	InvoiceID    uint64
	BalanceCents int64
	GatewayCents int64
	Channel      PaymentChannel
	PaymentID    uint64
	PayURL       string
}

// MixReplayResult 是一次重放的执行摘要。
//
// 重放**不会因单条失败而中止**（旧系统 E-14 的教训：循环必须继续，否则
// 一条坏记录会永久堵住后面所有滞留资金）。因此失败以计数与告警形式返回，
// 而不是把整批变成一个 error。
type MixReplayResult struct {
	// Attempted 是本次尝试处理的记录数。
	Attempted int
	// Replayed 是回补并成功闭环的记录数。
	Replayed int
	// Failed 是回补失败、标记失败或数据非法的记录数。
	Failed int
	// Warnings 记录「资金已处理但账务动作没做全」的问题（如回补成功但
	// RecordError/MarkReplayed 写失败、审计写失败），供上层告警。
	Warnings []string
}

// MixPaymentService 是混合支付用例（C-BIL-007 / 009 / 009b）。
//
// 顺序契约（DOMAIN-MODEL §2.2.3，与旧 `MixPaymentService.php:58-140` 一致）：
// 账单锁 → [事务：读账单校验 → 预扣余额] → 创建网关待支付单 → 失败则回补。
//
// 为什么余额必须先扣：网关单一旦创建，用户就能付款；若先建单后扣余额，
// 余额不足时网关侧已经有可支付订单，用户付款后账单却收不到余额部分。
// 反过来先扣余额则失败可补偿——回补是幂等的，重复建单不是。
//
// 为什么网关建单在**事务外**（FIN-TX-2）：第三方预下单不可回滚，
// 放进事务会出现「网关已建单、本地回滚」的对账黑洞。事务只覆盖
// 「读账单 + 扣余额」这两个必须原子的数据库动作；网关失败走回补。
type MixPaymentService struct {
	// locked 是事务内行锁读账单能力（`SELECT ... FOR UPDATE`），由 `invoices`
	// 构造期断言得来。
	//
	// **为什么不能直接用普通读**：`LockManager` 在多实例（进程内实现）
	// 或 Redis 租约丢失时失去互斥；行锁把「读到 unpaid」与「扣余额」之间的
	// 窗口关死。混付还会在事务提交后创建网关单，CAS 兜不住。
	locked  InvoiceLockedReader
	balance BalanceOperator
	gateway MixGateway
	pending PendingRestoreRepository
	locks   LockManager
	auditor Auditor
	// tx 提供数据库事务边界（FIN-TX-2）。
	//
	// 余额预扣走 `ApplyDeltaWithLock`，要求 ctx 带活跃事务；`LockManager`
	// 只做互斥、不开事务。缺了它每次混合支付都在扣款前以 PLT_INTERNAL 失败。
	// 网关侧（第三方预下单）是**外部副作用**，不能回滚，因此它仍排在事务提交之后
	// ——见 Pay 的注释。
	tx TxRunner
	// now 可在测试中替换；生产由构造函数设为 time.Now。
	now func() time.Time
}

// NewMixPaymentService 构造服务。
//
// 所有依赖**必须非 nil**（fail-closed）：混合支付同时动余额与第三方资金，
// 缺任何一环都会留下「钱扣了单没建」「失败了没人知道」的静默故障，
// 宁可在启动期炸掉。
func NewMixPaymentService(
	invoices InvoiceRepository,
	balance BalanceOperator,
	gateway MixGateway,
	pending PendingRestoreRepository,
	locks LockManager,
	auditor Auditor,
	tx TxRunner,
) (*MixPaymentService, error) {
	if invoices == nil {
		return nil, errors.New("billing: InvoiceRepository 不能为 nil")
	}
	// `invoices` **必须同时实现 `InvoiceLockedReader`**（行锁读）。
	// 混付在事务提交后还要创建网关单，CAS 兜不住并发：两个请求都通过预检时
	// 会各扣一次余额、各建一张可支付的网关单。构造期断言把这类装配错误
	// 变成启动失败，而不是运行期偶发的重复扣款。
	locked, ok := invoices.(InvoiceLockedReader)
	if !ok {
		return nil, errors.New(
			"billing: InvoiceRepository 必须同时实现 InvoiceLockedReader（混付必须在 SELECT ... FOR UPDATE 内重读账单）")
	}
	if balance == nil {
		return nil, errors.New("billing: BalanceOperator 不能为 nil")
	}
	if gateway == nil {
		return nil, errors.New("billing: MixGateway 不能为 nil")
	}
	if pending == nil {
		// 没有滞留记录仓储，回补失败时就只能丢掉错误——等于允许用户余额永久滞留。
		return nil, errors.New("billing: PendingRestoreRepository 不能为 nil")
	}
	if locks == nil {
		// 同一账单的并发支付必须串行化（C-BIL-008），否则可能双扣余额。
		return nil, errors.New("billing: LockManager 不能为 nil")
	}
	if auditor == nil {
		return nil, errors.New("billing: Auditor 不能为 nil（资金操作必须留痕）")
	}
	if tx == nil {
		// 余额预扣没有事务就必然失败（ApplyDeltaWithLock 要求活跃事务）。
		return nil, errors.New("billing: TxRunner 不能为 nil（余额预扣必须与滞留记录同事务）")
	}
	return &MixPaymentService{
		locked:  locked,
		balance: balance,
		gateway: gateway,
		pending: pending,
		locks:   locks,
		auditor: auditor,
		tx:      tx,
		now:     time.Now,
	}, nil
}

// Pay 执行一次混合支付：余额部分先扣，网关部分补足差额。
//
// 失败语义（C-BIL-009）：
//   - 余额扣减失败 → 整体失败，此时网关侧尚未创建任何单据，**不留半成品**；
//   - 网关部分失败 → 立即按 ref 回补余额，再把原始错误返回（余额已回补）；
//   - 回补也失败 → 写 PendingRestore，等人工/定时重放（返回的错误里带 ref 便于核对）。
//
// 成功时账单**仍为未付**：余额只是预扣，待网关回调确认到账后才把账单置为已付。
// 这是混合支付固有的「中间态」，不是半成品——预扣有对应的 pending 支付单与回补路径。
func (s *MixPaymentService) Pay(ctx context.Context, req *MixPayRequest) (*MixPayResult, error) {
	if req == nil {
		return nil, errors.New("billing: 混合支付请求不能为 nil")
	}
	if req.InvoiceID == 0 {
		return nil, errs.New(errs.CodeBILInvoiceStatusInvalid, "账单 ID 不能为 0")
	}
	if err := validateUserID(req.UserID); err != nil {
		return nil, err
	}

	// 资金写操作必须幂等；空 key 会让重复请求变成重复扣款。
	key := strings.TrimSpace(req.IdempotencyKey)
	if key == "" {
		// 用平台幂等码而非 BIL_*：问题出在请求缺 key，复用账单业务码会误导客户端。
		return nil, errs.New(errs.CodePLTIdempotencyKeyInvalid, "混合支付必须提供幂等键")
	}
	if len(key) > maxIdempotencyKeyLen {
		return nil, errs.Newf(errs.CodePLTIdempotencyKeyInvalid,
			"幂等键超过 %d 字符", maxIdempotencyKeyLen)
	}

	// 网关侧只允许真实第三方资金流入（C-BIL-003）。
	// balance/free/manual 由 finance 台账记录，不可能出现在混合支付的网关部分。
	if !req.Gateway.IsRealGateway() {
		return nil, errs.Newf(errs.CodeBILPaymentGatewayDisabled,
			"通道 %q 不是真实第三方支付通道，不能作为混合支付的网关部分", req.Gateway)
	}
	if req.BalanceCents <= 0 {
		return nil, errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
			"余额支付额 %d 必须大于 0（全额余额请走纯余额支付）", req.BalanceCents)
	}
	if req.BalanceCents > maxMixAmountCents {
		return nil, errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
			"余额支付额 %d 超出允许范围", req.BalanceCents)
	}

	var (
		result *MixPayResult
		// ref/balanceCents 只在「事务内的 Deduct 已成功」后赋值，
		// 供事务回滚时清理幂等缓存。
		ref          string
		balanceCents int64
	)
	// 锁必须在**读账单之前**获取：锁外快照可能已被并发支付推进，
	// 用它计算尚欠金额会多扣或少扣。
	err := s.locks.WithInvoiceLock(ctx, req.InvoiceID, func(lockedCtx context.Context) error {
		// 第一段：**纯数据库动作**放进事务——读账单、预扣余额、落滞留记录。
		//
		// 预扣必须在事务里：`ApplyDeltaWithLock` 的账户行锁要靠它持有到提交，
		// 否则「行锁 + CAS」对本路径无效（FIN-TX-2）。
		var (
			gatewayCents int64
			payment      *Payment
		)
		txErr := s.tx.RunInTx(lockedCtx, func(txCtx context.Context) error {
			// **行锁读**：混付的临界区包含「读账单 → 预扣余额」，两者之间
			// 任何并发推进（另一笔混付、余额支付、取消）都必须被行锁挡住。
			inv, err := s.locked.GetForUpdate(txCtx, req.InvoiceID)
			if err != nil {
				return err
			}
			// 账单快照缺主键时，预扣的台账/消费映射没有可写的账单来源，
			// 且无法证明扣款与校验的是同一张账单——动钱之前拒付。
			if inv.ID == 0 {
				return errs.New(errs.CodeBILInvoiceStatusInvalid,
					"账单快照缺少主键，拒绝混合支付")
			}
			// 归属校验放在锁内：任何调用方都不能用别人的账单号扣自己的余额。
			// 错误用「状态不允许」而非「不存在」，避免把归属关系泄露成可枚举信号。
			if inv.UserID != req.UserID {
				return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
					"账单 %d 不属于用户 %d", req.InvoiceID, req.UserID)
			}
			switch inv.Status {
			case InvoicePaid:
				return errs.Newf(errs.CodeBILPaymentAlreadySucceeded,
					"账单 %s 已支付完成，不可重复支付", inv.InvoiceNo)
			case InvoiceUnpaid:
				// 唯一允许发起的入口状态。
			case InvoiceCancelled:
				return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
					"账单 %s 已取消，不允许混合支付", inv.InvoiceNo)
			case InvoiceRefunded:
				return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
					"账单 %s 已退款，不允许混合支付", inv.InvoiceNo)
			default:
				return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
					"账单 %s 状态为 %q，不允许混合支付", inv.InvoiceNo, inv.Status)
			}

			// OutstandingCents 同时校验金额恒等式：恒等式破损说明数据已坏，
			// 必须报错而不是算出一个「尚欠」再去扣钱。
			outstanding, err := inv.OutstandingCents()
			if err != nil {
				return err
			}
			if outstanding <= 0 {
				return errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
					"账单 %s 尚欠金额为 %d，无可支付金额", inv.InvoiceNo, outstanding)
			}
			// 余额部分必须**严格小于**尚欠金额，否则网关部分为 0：
			// 那是一次纯余额支付，不该产生网关单。
			if req.BalanceCents >= outstanding {
				return errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
					"余额支付额 %d 必须小于账单尚欠 %d（全额余额请走纯余额支付）",
					req.BalanceCents, outstanding)
			}
			gatewayCents = outstanding - req.BalanceCents
			if gatewayCents > maxMixAmountCents {
				return errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
					"网关支付额 %d 超出允许范围", gatewayCents)
			}

			payment = &Payment{
				InvoiceID: inv.ID,
				UserID:    req.UserID,
				Channel:   req.Gateway,
				// 支付方式随单下传（易支付的 alipay/wxpay），否则混付也会
				// 「选微信下支付宝单」。
				PaymentType: req.PaymentType,
				Status:      PaymentPending,
				AmountCents: gatewayCents,
				Currency:    mixCurrency(inv),
			}
			// 在扣款**之前**校验支付记录：通道非法/金额非正应该在这里被拒，
			// 而不是等余额已经扣掉、网关已经建单后才发现要回补。
			if verr := payment.ValidateForInsert(); verr != nil {
				return verr
			}

			// 账单维度同样以**锁内读到的 inv.ID** 为准：预扣的台账/消费映射
			// 必须指向本次校验过归属的那张账单，而不是请求参数里的数字；
			// 扣款幂等键同样按它派生，否则「同一账单的同一请求」在号段替换后
			// 会映射到另一个键，重试就变成重复扣款。
			deductRef, err := s.balance.Deduct(txCtx, inv.ID, req.UserID, req.BalanceCents,
				mixDeductKey(inv.ID, key))
			if err != nil {
				// 余额侧错误（如余额不足）原样透传并保留下游错误码，
				// 包成 BIL_* 会让客户端看不到真正原因。
				return fmt.Errorf("billing: 账单 %d 余额预扣失败，支付未发起: %w", req.InvoiceID, err)
			}
			ref, balanceCents = deductRef, req.BalanceCents
			return nil
		})
		if txErr != nil {
			// 事务已回滚：余额变动与台账行都没留下，资金侧的幂等缓存也必须撤掉，
			// 否则同 key 重试会「不扣款但建单」。
			if ref != "" {
				if derr := discardBalanceCache(ctx, s.balance, ref); derr != nil {
					return fmt.Errorf(
						"billing: 账单 %d 事务失败且扣款缓存清理失败（ref=%s），需人工核对: %w",
						req.InvoiceID, ref, errors.Join(txErr, derr))
				}
			}
			return txErr
		}

		// 事务已提交：先把扣款缓存标记为已确认，之后才能按 ref 回补
		// （未确认的 ref 代表「扣款是否落库未知」，Restore 会拒绝）。
		if cerr := commitBalanceCache(ctx, s.balance, ref); cerr != nil {
			// 余额已真实扣掉但凭据未确认：网关单还没建，用户拿不到任何支付入口。
			// 落滞留记录，让人工/重放按 ref 核对并回补，不能只返回一个错误了事。
			return s.recordPendingRestore(ctx, req.InvoiceID, req.UserID, balanceCents, ref,
				fmt.Errorf("余额预扣已提交但扣款凭据确认失败: %w", cerr))
		}

		// 第二段：**外部副作用**在事务提交之后。第三方预下单不可回滚，
		// 放进事务会让「网关已建单、本地回滚」变成对账黑洞。
		paymentID, payURL, gerr := s.gateway.CreatePendingPayment(ctx, payment, key)
		if gerr != nil {
			return s.compensate(ctx, req.InvoiceID, req.UserID, balanceCents, ref, gerr)
		}
		if paymentID == 0 {
			// 网关实现违约：没有支付单号，回调侧无法对账。按失败处理并回补，
			// 绝不能返回一个「成功但查不到」的结果。
			return s.compensate(ctx, req.InvoiceID, req.UserID, balanceCents, ref,
				errors.New("网关未返回支付单号（实现违约，支付单不可对账）"))
		}

		if aerr := s.auditor.Record(ctx, "billing.mix_payment.pay", "invoice", req.InvoiceID,
			fmt.Sprintf("混合支付：余额 %d 分（ref=%s）+ 网关 %s %d 分（payment=%d），幂等键 %s",
				balanceCents, ref, req.Gateway, gatewayCents, paymentID, key)); aerr != nil {
			// 资金事实已成立（余额已扣、网关单已建），审计失败不能回滚；
			// 返回错误让上层告警并补记，避免「钱动了但账上没有痕迹」。
			return fmt.Errorf(
				"billing: 账单 %d 混合支付已发起但审计写入失败，需补记（balance=%d gateway=%d payment=%d）: %w",
				req.InvoiceID, balanceCents, gatewayCents, paymentID, aerr)
		}

		result = &MixPayResult{
			InvoiceID:    req.InvoiceID,
			BalanceCents: balanceCents,
			GatewayCents: gatewayCents,
			Channel:      req.Gateway,
			PaymentID:    paymentID,
			PayURL:       payURL,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// compensate 处理「余额已扣、网关部分失败」的补偿路径（C-BIL-009）。
//
// 分三种结局：
//  1. 回补成功 → 整体失败，余额已回到用户账上；
//  2. 回补失败 → 写滞留记录，等 ReplayPending（必须有 ref 才能重放）；
//  3. 回补失败且滞留记录也写不进 → 把全部错误交给上层，必须立即人工介入。
func (s *MixPaymentService) compensate(
	ctx context.Context,
	invoiceID, userID uint64,
	amountCents int64,
	ref string,
	cause error,
) error {
	if ref == "" {
		// Deduct 成功却没有流水号属于实现违约：没有 ref 无法精确回补。
		// 仍然记滞留记录，让运营能按 invoice+user+amount 人工核对。
		cause = errors.Join(cause, errors.New("余额扣减成功但未返回流水号（依赖方违约，无法自动回补）"))
		return s.recordPendingRestore(ctx, invoiceID, userID, amountCents, ref, cause)
	}
	// 回补同样要事务：finance 的 `ApplyDeltaWithLock` 要求活跃事务
	// （行锁 + 台账凭据都依赖它），无事务的 Restore 只会再失败一次。
	if rerr := s.tx.RunInTx(ctx, func(txCtx context.Context) error {
		return s.balance.Restore(txCtx, userID, amountCents, ref)
	}); rerr != nil {
		return s.recordPendingRestore(ctx, invoiceID, userID, amountCents, ref,
			errors.Join(cause, fmt.Errorf("余额回补失败: %w", rerr)))
	}
	return fmt.Errorf(
		"billing: 账单 %d 网关部分失败，余额 %d 分已回补（ref=%s）: %w",
		invoiceID, amountCents, ref, cause)
}

// recordPendingRestore 落滞留记录并留审计。
//
// 注意：这里已经是错误路径，**绝不能再把错误吞掉**。
// 滞留记录写失败意味着用户的预扣余额无人跟踪——必须连同原始错误一起上抛。
func (s *MixPaymentService) recordPendingRestore(
	ctx context.Context,
	invoiceID, userID uint64,
	amountCents int64,
	ref string,
	cause error,
) error {
	pr := &PendingRestore{
		InvoiceID:   invoiceID,
		UserID:      userID,
		AmountCents: amountCents,
		Ref:         ref,
		LastError:   cause.Error(),
		CreatedAt:   s.now(),
	}
	if ierr := s.pending.Insert(ctx, pr); ierr != nil {
		return fmt.Errorf(
			"billing: 余额回补失败且滞留记录写入失败，预扣余额需立即人工核对（invoice=%d user=%d amount=%d ref=%s）: %w",
			invoiceID, userID, amountCents, ref, errors.Join(cause, ierr))
	}
	if aerr := s.auditor.Record(ctx, "billing.mix_payment.restore_pending", "invoice", invoiceID,
		fmt.Sprintf("余额回补失败已记录待重放：user=%d amount=%d ref=%s 原因=%s",
			userID, amountCents, ref, cause)); aerr != nil {
		return fmt.Errorf(
			"billing: 余额回补失败已记录待重放，但审计写入失败（invoice=%d ref=%s）: %w",
			invoiceID, ref, errors.Join(cause, aerr))
	}
	return fmt.Errorf(
		"billing: 账单 %d 网关部分失败且余额回补失败，已记录待重放（user=%d amount=%d ref=%s）: %w",
		invoiceID, userID, amountCents, ref, cause)
}

// ReplayPending 重放滞留的余额回补（C-BIL-009b，红队 B-2）。
//
// 旧系统只有心跳任务 `mix-restore-replay`，失败仅回写 `details.last_replay_error`：
// 不告警、无人工入口——任务挂掉则用户预扣余额永久滞留。
// 本方法就是「可手动触发」的那一环：管理端可以直接调用它，也可以由定时任务调用；
// 枚举入口是 ListPending。两者共用同一份仓储契约，保证人工补跑与定时补跑行为一致。
//
// 单条失败**不中止整批**：继续处理后续记录，并把失败写回 RecordError。
// 返回值永远是执行摘要（Attempted/Replayed/Failed/Warnings）；只有「列表都读不出来」
// 才返回 error——那种情况下一条都重放不了，应让调度器告警。
func (s *MixPaymentService) ReplayPending(ctx context.Context, limit int32) (*MixReplayResult, error) {
	list, err := s.listPending(ctx, limit)
	if err != nil {
		return nil, err
	}

	res := &MixReplayResult{}
	for i := range list {
		item := list[i]
		res.Attempted++

		// 数据非法时**不调用 Restore**：宁可让人工核对，也不能把金额补到
		// 错误的用户或补错金额（那会变成一次真实的资金错误）。
		if item.UserID == 0 || item.AmountCents <= 0 || item.Ref == "" {
			res.Failed++
			msg := fmt.Sprintf("滞留记录数据非法，拒绝自动重放：user=%d amount=%d ref=%q",
				item.UserID, item.AmountCents, item.Ref)
			if rerr := s.pending.RecordError(ctx, item.ID, msg); rerr != nil {
				res.Warnings = append(res.Warnings,
					fmt.Sprintf("滞留记录 %d 数据非法且错误回写失败: %v", item.ID, rerr))
			}
			continue
		}

		// 回补本身也必须走事务：Restore → ApplyDeltaWithLock 拒绝无事务 ctx。
		rerr := s.tx.RunInTx(ctx, func(txCtx context.Context) error {
			return s.balance.Restore(txCtx, item.UserID, item.AmountCents, item.Ref)
		})
		if rerr != nil {
			res.Failed++
			if werr := s.pending.RecordError(ctx, item.ID, rerr.Error()); werr != nil {
				res.Warnings = append(res.Warnings,
					fmt.Sprintf("滞留记录 %d 回补失败且错误回写失败: %v", item.ID, werr))
			}
			continue
		}

		// 回补成功。标记失败时**如实计为失败**并记录：下一次重放会再次调用
		// Restore——因此 Restore 必须按 ref 幂等（见 BalanceOperator 契约）。
		if merr := s.pending.MarkReplayed(ctx, item.ID, s.now()); merr != nil {
			res.Failed++
			if werr := s.pending.RecordError(ctx, item.ID,
				fmt.Sprintf("回补成功但标记闭环失败: %v", merr)); werr != nil {
				res.Warnings = append(res.Warnings,
					fmt.Sprintf("滞留记录 %d 标记失败且错误回写失败: %v", item.ID, werr))
			}
			continue
		}

		res.Replayed++
		if aerr := s.auditor.Record(ctx, "billing.mix_payment.replay_restore", "invoice",
			item.InvoiceID,
			fmt.Sprintf("重放滞留回补成功：user=%d amount=%d ref=%s",
				item.UserID, item.AmountCents, item.Ref)); aerr != nil {
			// 资金已回补，审计失败不能回滚；计入 Warnings 让上层告警。
			res.Warnings = append(res.Warnings,
				fmt.Sprintf("滞留记录 %d 已回补但审计写入失败: %v", item.ID, aerr))
		}
	}
	return res, nil
}

// ListPending 枚举未闭环的滞留回补（管理端入口，C-BIL-009b）。
func (s *MixPaymentService) ListPending(ctx context.Context, limit int32) ([]PendingRestore, error) {
	return s.listPending(ctx, limit)
}

// listPending 归一化 limit 并保证返回非 nil 切片。
//
// 空结果返回 `[]` 而不是 nil：管理端直接把结果序列化成 JSON，
// nil 会变成 `null` 而不是 `[]`，前端要为此多写一条分支。
func (s *MixPaymentService) listPending(ctx context.Context, limit int32) ([]PendingRestore, error) {
	limit = normalizePendingLimit(limit)
	list, err := s.pending.ListPending(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("billing: 查询滞留回补记录失败: %w", err)
	}
	if list == nil {
		list = []PendingRestore{}
	}
	return list, nil
}

// normalizePendingLimit 归一化滞留队列的批量大小。
func normalizePendingLimit(limit int32) int32 {
	if limit <= 0 {
		return defaultPendingRestoreLimit
	}
	if limit > MaxPageSize {
		return MaxPageSize
	}
	return limit
}

// mixDeductKey 为余额侧派生独立的幂等键。
//
// 前缀 + 账单 ID 的理由：同一用户可能对同一账单先后走纯余额支付、混合支付、
// 重试等不同路径，直接复用调用方的 key 会让 finance 把不同业务动作判成同一次重放。
// 反向也要保证「同一账单的同一请求」稳定映射到同一个键，否则重试会重复扣款。
func mixDeductKey(invoiceID uint64, idempotencyKey string) string {
	return fmt.Sprintf("mix:balance:%d:%s", invoiceID, idempotencyKey)
}

// mixCurrency 返回账单币种；历史数据可能为空，支付记录统一兜底为 CNY。
func mixCurrency(inv *Invoice) string {
	if inv.Currency == "" {
		return CurrencyCNY
	}
	return inv.Currency
}
