package adapter

// finance 域退款单写路径适配器。
//
// # 为什么退款单由这个仓储写
//
// `finance.RefundService.Create` 要求一个 `finance.RefundRepository`。
// 没有它，「退款」这件事在库里没有任何落地证据：钱可能经其它路径回到余额，
// 但没有任何一行记录能说明「为什么退、退给谁、对应哪张账单」。
// 对账时这就是一笔无主资金。
//
// # 为什么唯一键是 `(user_id, idempotency_key)`
//
// 退款按账单发起，但**幂等键不能挂在账单维度**：
//   - 同一张账单允许分次退款（部分退款），账单维度唯一会直接堵死这个场景；
//   - 真正需要防的是「同一客户端请求被重复提交」，
//     幂等键正是客户端请求的标识，天然对应 `(user_id, key)`。
//
// 迁移 000002 已建立 `uk_user_idem`。**存量行 idempotency_key 为 NULL**，
// MySQL 唯一索引允许多个 NULL，因此迁移不受影响；但新代码路径必须
// 强制非空（见 Insert 的入参校验），否则唯一约束对新写入形同虚设。
//
// # 事务
//
// 退款单、分摊、余额、台账、账单状态必须同生共死，调用方会用一个事务
// 包住整条链路（见 cmd/adapter/billing_refund_settlement.go）。
// 因此本文件所有 SQL **一律经 `billingConn(ctx, db)` 取连接**：
// 若直接走 `*sql.DB`，事务内的写入会各自自动提交，回滚时也回滚不到它们。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/finance"
)

// ErrRefundIdempotencyConflict 表示 `(user_id, idempotency_key)` 已存在退款单。
//
// **调用方必须用 errors.Is 识别它**：这是「幂等重放」（同一请求重复提交），
// 不是数据库故障。把它当普通错误返回 500，会让客户端不断重试同一个已经
// 退成功的请求；把它当成功静默返回，又会让调用方误以为**本次**退款入账了，
// 从而重复执行后续的资金动作（余额、台账、账单状态）。
// 唯一正确的处理是：识别冲突 → 回读既有退款单 / 明确拒绝本次入账。
var ErrRefundIdempotencyConflict = errors.New(
	"adapter: 退款幂等键冲突（该用户使用同一 Idempotency-Key 已创建过退款单）")

// ErrRefundNoTaken 表示生成的 refund_no 与既有行重复。
//
// 与幂等冲突严格分开：refund_no 由服务端生成（时间戳 + 随机），
// 撞号说明**生成器有 bug 或随机源失效**，属于服务端缺陷，
// 绝不能伪装成幂等重放让调用方以为是「客户端重复提交」。
var ErrRefundNoTaken = errors.New(
	"adapter: 退款单号重复（服务端生成器异常，不是客户端重复提交）")

// FinanceRefundRepo 实现 `finance.RefundRepository`。
type FinanceRefundRepo struct {
	db *sql.DB
}

// NewFinanceRefundRepo 构造退款仓储；nil DB 直接拒绝（fail-closed）。
func NewFinanceRefundRepo(db *sql.DB) (*FinanceRefundRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &FinanceRefundRepo{db: db}, nil
}

// 编译期断言：漏实现任何一个方法都会在编译期暴露。
var _ finance.RefundRepository = (*FinanceRefundRepo)(nil)

// insertRefundSQL 插入一张退款单。
//
// **不写 created_at**：列有 DB 默认值 `CURRENT_TIMESTAMP(3)`。由库生成，
// 多实例部署下不会因为应用时钟偏差让「先发生的退款」在按时间排序时排到后面。
//
// 列顺序与下面 ExecContext 的参数严格一一对应，改动必须两边同时改。
const insertRefundSQL = `
INSERT INTO finance_refunds
  (refund_no, user_id, invoice_id, amount_cents, status, reason, operator_id, idempotency_key)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`

// Insert 写入退款单并返回新 ID。
//
// **不吞唯一键冲突**：契约要求把冲突交给调用方判断（internal/finance/refund.go:64-69）。
// 本函数把它翻译成 `ErrRefundIdempotencyConflict`，其余错误原样包装。
func (r *FinanceRefundRepo) Insert(ctx context.Context, refund *finance.Refund) (uint64, error) {
	if r == nil || r.db == nil {
		return 0, errFinanceRefundRepoNotReady
	}
	if refund == nil {
		return 0, errors.New("adapter: 退款单不能为 nil")
	}
	if refund.RefundNo == "" {
		return 0, errors.New("adapter: refund_no 不能为空（退款单必须有可追溯的单号）")
	}
	// VARCHAR(40)：超长在严格模式下会被 MySQL 拒绝，错误信息不含业务语义，
	// 在边界处直接拒绝更容易定位。
	if utf8.RuneCountInString(refund.RefundNo) > 40 {
		return 0, fmt.Errorf("adapter: refund_no 超过 40 字符（当前 %d）",
			utf8.RuneCountInString(refund.RefundNo))
	}
	if refund.UserID == 0 {
		return 0, errors.New("adapter: 退款单的 user_id 不能为 0（退款必须指明到账用户）")
	}
	if refund.AmountCents <= 0 {
		return 0, errors.New("adapter: 退款金额必须大于 0（分）")
	}
	if !refund.Status.Valid() {
		return 0, fmt.Errorf("adapter: 非法退款状态 %q", refund.Status)
	}
	// **幂等键必填**：列可空是为了兼容存量迁移数据；新写入若为空，
	// `uk_user_idem` 对多行 NULL 不生效，同一请求重放会各自落库 = 重复退款。
	if refund.IdempotencyKey == "" {
		return 0, errors.New(
			"adapter: 退款单必须带 idempotency_key（为空时唯一约束无法生效，重放会重复退款）")
	}
	// VARCHAR(128)
	if utf8.RuneCountInString(refund.IdempotencyKey) > 128 {
		return 0, fmt.Errorf("adapter: idempotency_key 超过 128 字符（当前 %d）",
			utf8.RuneCountInString(refund.IdempotencyKey))
	}

	res, err := billingConn(ctx, r.db).ExecContext(ctx, insertRefundSQL,
		refund.RefundNo,
		refund.UserID,
		ledgerNullID(refund.InvoiceID),
		refund.AmountCents,
		string(refund.Status),
		refund.Reason,
		ledgerNullID(refund.OperatorID),
		refund.IdempotencyKey,
	)
	if err != nil {
		if isDuplicateKey(err) {
			return 0, classifyRefundDuplicateKey(err, refund)
		}
		return 0, fmt.Errorf("adapter: 插入退款单失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取退款单 ID 失败: %w", err)
	}
	return uint64(id), nil //nolint:gosec // LastInsertId 成功时必然 > 0，不会回绕
}

// classifyRefundDuplicateKey 把 MySQL 1062 落到具体的唯一键上。
//
// # 为什么必须区分键名
//
// `finance_refunds` 上有两个业务唯一键：`uk_user_idem (user_id, idempotency_key)`
// 与 `uk_refund_no (refund_no)`。两者含义完全相反：
//   - `uk_user_idem` 冲突 = 幂等重放，可以回读既有退款单；
//   - `uk_refund_no` 冲突 = 服务端单号生成器出错，重试也没用。
//
// 把后者误报成幂等重放，会让上层拿着一张陈旧退款单当「本次已退」，
// 进而跳过余额与账单的入账，形成账实不符。因此这里显式解析键名：
// MySQL 8 报 `'finance_refunds.uk_user_idem'`，MariaDB / 5.7 报 `'uk_user_idem'`，
// 子串匹配对两种格式都成立。
func classifyRefundDuplicateKey(err error, refund *finance.Refund) error {
	var myErr *mysql.MySQLError
	msg := ""
	if errors.As(err, &myErr) {
		msg = myErr.Message
	}

	switch {
	case strings.Contains(msg, "uk_refund_no"):
		return fmt.Errorf("adapter: 退款单号 %q 重复: %w", refund.RefundNo, ErrRefundNoTaken)
	case strings.Contains(msg, "PRIMARY"):
		// AUTO_INCREMENT 主键冲突，理论上不可能发生；若出现说明自增值被外部
		// 改动过。这既不是幂等重放也不是单号问题，单独报出来便于排查。
		return fmt.Errorf("adapter: 退款单主键冲突（自增值可能被外部修改）: %w", err)
	default:
		// 表上除主键外只有 uk_user_idem 一个可被业务数据触发的唯一键，
		// 因此此处落到的就是幂等冲突。不解析出键名时也按幂等冲突处理，
		// 因为要求是「唯一冲突不能归到 500」。
		return fmt.Errorf("adapter: 用户 %d 的退款幂等键 %q 已存在: %w",
			refund.UserID, refund.IdempotencyKey, ErrRefundIdempotencyConflict)
	}
}

// insertRefundAllocationSQL 写入一条退款分摊证据。
//
// **不写 created_at**：同 insertRefundSQL，由 DB 默认值生成。
const insertRefundAllocationSQL = `
INSERT INTO finance_refund_allocations
  (refund_id, consumption_id, amount_cents)
VALUES (?, ?, ?)`

// InsertAllocation 写入一条分摊证据并返回新 ID。
//
// 分摊可能随后续逻辑调整，但**已写入的分摊是审计证据**：
// 本仓储只提供插入，不提供更新/删除（迁移里也对该表做了 append-only 约束），
// 否则「退款来源可说明」可以被事后篡改。
func (r *FinanceRefundRepo) InsertAllocation(ctx context.Context, a *finance.RefundAllocation) (uint64, error) {
	if r == nil || r.db == nil {
		return 0, errFinanceRefundRepoNotReady
	}
	if a == nil {
		return 0, errors.New("adapter: 退款分摊不能为 nil")
	}
	if a.RefundID == 0 {
		return 0, errors.New("adapter: 分摊的 refund_id 不能为 0（证据必须挂在退款单上）")
	}
	if a.ConsumptionID == 0 {
		return 0, errors.New("adapter: 分摊的 consumption_id 不能为 0（必须指向原消费）")
	}
	if a.AmountCents <= 0 {
		return 0, errors.New("adapter: 分摊金额必须大于 0（分）")
	}

	res, err := billingConn(ctx, r.db).ExecContext(ctx, insertRefundAllocationSQL,
		a.RefundID,
		a.ConsumptionID,
		a.AmountCents,
	)
	if err != nil {
		if isForeignKeyViolation(err) {
			return 0, classifyAllocationForeignKey(err, a)
		}
		return 0, fmt.Errorf("adapter: 插入退款分摊失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取退款分摊 ID 失败: %w", err)
	}
	return uint64(id), nil //nolint:gosec // LastInsertId 成功时必然 > 0，不会回绕
}

// classifyAllocationForeignKey 把 MySQL 1452 落到具体的外键上。
//
// 分摊表有两个外键：
//   - `fk_alloc_refund`（refund_id）：退款单不存在，说明调用顺序被改坏
//     （必须先写退款单），是程序缺陷；
//   - `fk_alloc_consumption`（consumption_id，迁移 000032 新增）：
//     分摊指向了不存在的消费记录。**这正是 FIN-REF-2 要挡住的**——
//     旧代码允许写任意 ID，血缘链会断在一个不存在的节点上。
//
// 两者混报成「外键约束失败」会让排查方向跑偏：前者查调用顺序，
// 后者查「调用方从哪拿到的 consumption_id」（通常是查错了账单或传了 0）。
func classifyAllocationForeignKey(err error, a *finance.RefundAllocation) error {
	var myErr *mysql.MySQLError
	msg := ""
	if errors.As(err, &myErr) {
		msg = myErr.Message
	}
	switch {
	case strings.Contains(msg, "fk_alloc_consumption"):
		return fmt.Errorf(
			"adapter: 分摊引用的消费记录 %d 不存在（退款分摊必须指向真实消费，否则血缘链断裂）: %w",
			a.ConsumptionID, err)
	case strings.Contains(msg, "fk_alloc_refund"):
		return fmt.Errorf("adapter: 分摊引用的退款单 %d 不存在（必须先写退款单）: %w",
			a.RefundID, err)
	default:
		// 新增外键后未经本函数适配时走到这里。保留原始错误，便于按约束名定位。
		return fmt.Errorf("adapter: 退款分摊外键约束失败: %w", err)
	}
}

// sumAllocatedSQL 汇总某退款已分摊的金额。
// 表为空时 SUM 返回 NULL，用 COALESCE 折成 0：
// 调用方（RefundService.VerifyAllocationComplete）直接拿它和退款额比较。
const sumAllocatedSQL = `
SELECT COALESCE(SUM(amount_cents), 0)
FROM finance_refund_allocations
WHERE refund_id = ?`

// SumAllocated 返回某退款已分摊的总额（分）。
func (r *FinanceRefundRepo) SumAllocated(ctx context.Context, refundID uint64) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errFinanceRefundRepoNotReady
	}
	if refundID == 0 {
		return 0, errors.New("adapter: refundID 不能为 0")
	}

	var sum int64
	err := billingConn(ctx, r.db).QueryRowContext(ctx, sumAllocatedSQL, refundID).Scan(&sum)
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计退款 %d 的分摊合计失败: %w", refundID, err)
	}
	return sum, nil
}

// SumRefundedForInvoice 返回某账单**已完成**退款的累计金额（分）。
//
// # 为什么只统计 completed
//
// 这个值是「累计退款不得超过账单金额」的唯一数据来源（internal/finance/refund.go:73-79）。
// processing 的退款尚未真正回款，failed 的退款永远不会回款；把它们算进去
// 会让可退额度被凭空占用，用户少退钱。反过来，**completed 的必须算进去**：
// 幂等键只防同一 key 重复提交，防不住「换一个 key 再退一次」。
//
// SQL 复用 `sumRefundedSQL`（billing 退款适配器同款）：两处回答的是同一个问题，
// 各写一份迟早会在状态过滤条件上漂移。
func (r *FinanceRefundRepo) SumRefundedForInvoice(ctx context.Context, invoiceID uint64) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errFinanceRefundRepoNotReady
	}
	if invoiceID == 0 {
		return 0, errors.New("adapter: invoiceID 不能为 0")
	}

	var sum int64
	// COALESCE 已把「无退款」折成 0，无需再判 NULL。
	err := billingConn(ctx, r.db).QueryRowContext(ctx, sumRefundedSQL, invoiceID).Scan(&sum)
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计账单 %d 的已退金额失败: %w", invoiceID, err)
	}
	return sum, nil
}

// errFinanceRefundRepoNotReady 表示零值适配器（绕过构造函数）调用方法。
//
// 返回错误而不是让 nil 指针 panic：panic 会被 handler 兜底成 500，
// 把装配错误伪装成服务端 bug，排查方向直接跑偏。
var errFinanceRefundRepoNotReady = errors.New(
	"adapter: refund 适配器未初始化（请用 NewFinanceRefundRepo 构造）")
