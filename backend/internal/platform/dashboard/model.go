package dashboard

// 本文件是「管理端仪表盘摘要」的领域模型（端点 `adminGetDashboardSummary`）。
//
// # 覆盖范围（api/openapi.yaml）
//
//	GET /api/v1/admin/dashboard/summary     adminGetDashboardSummary
//
// # 八个数字，八个来源，没有一个来源在本域
//
// 契约 `DashboardSummary` 是**跨域聚合**：告警、工单、提现、幂等待核销、
// 对账差异、待退款账单、当日收入、当日充值，分别住在 8 张表里。
// 按「域之间不互相 import」的硬规则，本域**不**依赖任何业务域包的模型，
// 只定义一个计数器契约（`Repository`），由 `cmd/adapter` 用只读 SQL 实现。
//
// 这样做的三个后果，都是刻意的：
//
//  1. 本域没有业务规则，只有「数字怎么算」的**口径说明**与一致性约束；
//  2. 口径细节（哪些状态算「待处理」）写在 SQL 注释与本文档里，
//     而不是散落在 8 个业务域的服务层；
//  3. 若某个域改了状态口径，改的是本域的 SQL 与注释——
//     这比「仪表盘悄悄跟着别的域漂移」可追踪得多。
//
// # 时间口径（最容易错的一处）
//
// 「今日」不是 UTC 今日，也不是「最近 24 小时」。旧系统用
// `now()->startOfDay()`（`app.timezone` = Asia/Shanghai）。本域沿用：
// **今日 = 服务端配置时区下当天 00:00 起**，由 `Service` 注入的
// `*time.Location` 决定。
//
// 为什么必须显式注入而不是默认 UTC：UTC+8 的「今日收入」在 UTC 口径下
// 会把前一天 16:00–24:00 的收入算进来、把当天 00:00–08:00 的漏掉——
// 运营看到的数字与财务对不上，且没有任何报错。因此 `NewService` 在
// Location 为 nil 时**拒绝构造**（与 schedule 域同一 fail-closed 策略）。
//
// # 金额
//
// 一律 int64 分（`Money`）。**禁止 float**：0.1+0.2 在分账汇总里会变成
// 分位的 1 分钱误差，而对账要的是精确值。契约里 `Money` 也是 integer。
//
// # 数字为 0 与「取不到」的区别
//
// 契约里八个字段都是 `integer, minimum: 0`（非可空），因此**单点失败**
// 不能让整个页面 500：一个计数器查不到（例如某张表尚未迁移）时，
// 该字段取 0 并记一条 warn——但同时必须让调用方知道「这不是真的 0」，
// 否则运营会以为「今天没有收入」。因此 `Summary` 带一个
// `Degraded []string` 字段（**不在契约里**），列出本次降级为 0 的字段。
// 这是契约缺口，已记入 coordinatorTodo。

import (
	"context"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// Counts 是八个计数器（`Repository.Counts` 的返回）。
//
// 全部用 uint64 而不是 int：SQL 的 COUNT(*) / SUM 结果非负，
// 用有符号类型会让「负数」成为一个必须处理的非法状态。
//
// 金额字段用 int64：虽然本域口径非负（GREATEST(...,0)），但金额在
// 全仓统一是 int64，混用 uint64 会在跨域比较时引入转换噪音。
type Counts struct {
	// OpenAlerts 未处理告警数（platform_alerts.status='open'）。
	//
	// 只算 open 不算 acknowledged：已确认的告警有人在看，
	// 把它算进「待处理」会让红点永远清不掉。
	OpenAlerts uint64
	// PendingTickets 待处理工单数（tickets.status IN (0,1,2)）。
	//
	// 0=开启 1=客户回复 2=员工回复，3=已关闭。与旧系统同口径。
	PendingTickets uint64
	// PendingWithdrawals 待审提现数（referral_referral_withdrawals.status=0）。
	PendingWithdrawals uint64
	// AckPendingOperations 待人工核销的幂等操作数
	// （finance_operations.status='ack_pending'）。
	AckPendingOperations uint64
	// ReconciliationDiffsOpen 未处理的对账差异数
	// （finance_reconciliation_diffs.status='open'）。
	ReconciliationDiffsOpen uint64
	// RequiresRefund 待退款账单数（billing_invoices.requires_refund_state='flagged'）。
	//
	// 用 `requires_refund_state` 而不是 `requires_refund`：后者是
	// 「曾被打标」的审计痕迹，置 1 后不复位（见 000010 的列注释）。
	// 用错列会让这个数字只增不减。
	RequiresRefund uint64
	// TodayIncomeCents 今日收入（分）= 已付账单实收 − 已退款，按日切分。
	TodayIncomeCents int64
	// TodayRechargeCents 今日充值（分）= 充值流水的入账方向汇总。
	TodayRechargeCents int64
}

// Summary 是一次摘要查询的结果。
type Summary struct {
	// GeneratedAt 是生成时刻（UTC）。
	GeneratedAt time.Time
	// Counts 是八个计数器。
	Counts Counts
	// Degraded 是本次降级为 0 的字段名（仓储故障或表不存在时）。
	//
	// 契约没有这个字段（见文件头），但**必须**有：
	// 「今日收入 0 元」与「查不到今日收入」对运营是两个完全不同的结论。
	Degraded []string
}

// View 是契约 `DashboardSummary` 的对外形状。
//
// 字段与契约逐字对齐；`generated_at` 必填，其余 optional（本实现全部输出，
// 便于前端一次拿全）。金额字段是 int64 分。
//
// `Degraded` 刻意放在**信封层之外**的同一对象里（`degraded`）：
// 它不属于契约的 `DashboardSummary`，但与本对象同源，分开输出会让前端
// 需要两次请求才能知道「这个 0 可不可信」。
type View struct {
	GeneratedAt             time.Time `json:"generated_at"`
	OpenAlerts              uint64    `json:"open_alerts"`
	PendingTickets          uint64    `json:"pending_tickets"`
	PendingWithdrawals      uint64    `json:"pending_withdrawals"`
	AckPendingOperations    uint64    `json:"ack_pending_operations"`
	ReconciliationDiffsOpen uint64    `json:"reconciliation_diffs_open"`
	RequiresRefundCount     uint64    `json:"requires_refund_count"`
	TodayIncomeCents        int64     `json:"today_income_cents"`
	TodayRechargeCents      int64     `json:"today_recharge_cents"`
	// Degraded 列出本次降级为 0 的字段（契约外字段，见文件头）。
	Degraded []string `json:"degraded"`
}

// View 把结果映射为对外 DTO。
func (s *Summary) View() View {
	if s == nil {
		return View{}
	}
	degraded := s.Degraded
	if degraded == nil {
		degraded = []string{} // 序列化成 [] 而不是 null
	}
	return View{
		GeneratedAt:             s.GeneratedAt.UTC(),
		OpenAlerts:              s.Counts.OpenAlerts,
		PendingTickets:          s.Counts.PendingTickets,
		PendingWithdrawals:      s.Counts.PendingWithdrawals,
		AckPendingOperations:    s.Counts.AckPendingOperations,
		ReconciliationDiffsOpen: s.Counts.ReconciliationDiffsOpen,
		RequiresRefundCount:     s.Counts.RequiresRefund,
		TodayIncomeCents:        s.Counts.TodayIncomeCents,
		TodayRechargeCents:      s.Counts.TodayRechargeCents,
		Degraded:                degraded,
	}
}

// Repository 是八个计数器的只读契约，由 `cmd/adapter` 实现。
//
// # 为什么是一个方法而不是八个
//
// 八个方法各自往返一次数据库，与「一次聚合查询」相比只多出 7 次往返，
// 但让「同一个时刻」这个前提更容易被破坏（各查询之间可能跨过日切）。
// 而单方法实现里，适配器用**同一批 SQL** 在同一个事务/连接上执行，
// 能保证 `generated_at` 与各数字来自同一个快照点。
//
// # 失败语义
//
// 返回 `(Counts, map[string]error)`：**单个计数失败不影响其余计数**。
// 空 map 表示全部成功。键是字段名（`open_alerts` 等），供 Service 生成
// `Degraded` 列表。只有「所有计数都失败」才返回 error（整体不可用 → 500）。
type Repository interface {
	// Snapshot 读取八个计数器。
	//
	// dayStart / dayEnd 是**已按服务端时区**切好的今日边界（dayEnd 可为
	// 未来时刻，实现只需用它做 `>= dayStart` 的比较）。
	Snapshot(ctx context.Context, dayStart, dayEnd time.Time) (Counts, map[string]error, error)
}

// NewServiceDepsError 是本域构造失败的统一文案前缀（便于测试断言）。
const serviceName = "dashboard"

// missingDep 是构造期缺依赖的错误。
func missingDep(detail string) error {
	return errs.New(errs.CodePLTInternal, serviceName+": "+detail)
}
