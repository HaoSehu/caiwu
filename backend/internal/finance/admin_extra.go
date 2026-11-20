package finance

// admin_extra.go —— 管理端「财务运营」补充端点的域服务与传输层。
//
// # 覆盖范围
//
// `api/openapi.yaml` 里 `/api/v1/admin/finance/` 下 `x-implemented: false` 的九条
// 契约中，**由既有表支撑**的六条：
//
//	GET  /admin/finance/reconciliation_diffs                 对账差异列表
//	POST /admin/finance/reconciliation_diffs/{id}/resolve    处理对账差异
//	GET  /admin/finance/ack_pending_operations               待核销幂等记录
//	POST /admin/finance/ack_pending_operations/{id}/resolve  核销 ack_pending
//	GET  /admin/finance/reports/product_income               商品收入报表
//	GET  /admin/finance/reports/new_customer_daily           新客日报
//
// # 刻意跳过（需要当前 schema 里**不存在**的表，写 handler 只会产出永远 500 的假端点）
//
//   - POST /admin/finance/accounts/{id}/manual_adjustments
//     领域模型 `ManualAdjustmentRepository`（adjustment.go）要求
//     `finance_manual_adjustments` 表承载双人复核状态机，迁移目录里没有这张表；
//     没有表就没有 CAS（pending → approved → executed），双人复核会退化成一句注释。
//
//   - GET  /admin/finance/stuck_payments、POST /admin/finance/stuck_payments/{id}/replay
//     `billing.PendingRestore`（mix_payment.go）是「滞留回补」的一等实体，注释明确
//     「旧系统只把失败写进 details.last_replay_error，没有独立可枚举的记录」。
//     新 schema 里没有 pending_restore 表，也没有 replay_attempts / last_replay_error
//     列（全仓 grep 零命中），列表与重放都没有数据源。且该能力的数据归 billing 域，
//     不属于 finance 的单表读写，需要跨域迁移表 + adapter 编排，须单独一个任务。
//
// 六条已实现端点全部只读「既有表」，不需要新增迁移：
//
//	finance_reconciliation_diffs（000001 §6）、finance_operations（000001 §5）+
//	报表读 billing_invoices / finance_refunds / identity_users / catalog_*（只读投影）。
//
// # 分层
//
//	DiffAdminService  —— 对账差异分页查询（校验 + 归一）
//	AckAdminService   —— ack_pending 分页查询 + 人工核销（双人复核 + 依据）
//	ReportService     —— 商品收入 / 新客日报（口径校验 + 日序列补全）
//	AdminExtraHandler —— 仅传输层：解析参数 → 调服务 → 写响应
//
// 报表必然读到 billing / identity / catalog 的表，按域隔离硬规则**不能在 finance 域内
// 查**，因此它们只是消费方接口（`ReportRepository`），由 `cmd/adapter` 用只读投影实现
// （与 identity 的 `UserServiceLister` 同一先例）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ─────────────────────────────────────────────────────────────
// 1. 对账差异（运营查询 + 处理）
// ─────────────────────────────────────────────────────────────

// DiffListQuery 是对账差异列表的查询条件。
type DiffListQuery struct {
	// Status 为空表示**不限状态**（`?status=` 缺省）。
	//
	// 允许查全部而不只查 open：运营需要回看「上周那条差异是谁、以什么理由关掉的」，
	// 这也是审计 FIN-RECON-1 要求「差异必须有运营面」的一部分。
	Status DiffStatus
	// Limit / Offset 分页
	Limit  int
	Offset int
}

// DiffLister 是对账差异的运营查询能力（分页 + 总数）。
//
// 与 `DiffRepository.List` 的区别：后者按状态取「前 N 条」且不返回总数，
// 服务对象是对账任务（只关心有没有差异）；管理端表格必须能翻页并显示总数，
// 否则运营永远只能看到第一页。
type DiffLister interface {
	ListDiffsPage(ctx context.Context, q *DiffListQuery) ([]ReconciliationDiff, int64, error)
}

// DiffResolver 是处理对账差异的能力（由 `*ReconciliationService` 实现）。
//
// 单独抽接口而不是直接依赖 `*ReconciliationService`：
//   - 单测可用替身驱动，不必构造完整仓储；
//   - 显式声明本端点只用到「处理」一个能力，暴露面即审计面。
//
// 复用 `ReconciliationService.Resolve` 而不是另写一遍：它已经强制了
// 「只能处理 open」「必须记录操作人与理由」「affected=0 → 409」三条不变量，
// 重新实现只会让两处口径漂移。
type DiffResolver interface {
	Resolve(ctx context.Context, id, operatorID uint64, status DiffStatus, note string) error
}

// DiffAdminService 是管理端对账差异查询服务。
type DiffAdminService struct {
	repo DiffLister
}

// NewDiffAdminService 构造服务；nil 仓储直接拒绝（fail-closed）。
func NewDiffAdminService(repo DiffLister) (*DiffAdminService, error) {
	if repo == nil {
		return nil, errors.New("finance: DiffLister 不能为 nil（运营查询必须有数据源）")
	}
	return &DiffAdminService{repo: repo}, nil
}

// List 返回一页对账差异与总数。
//
// status 传空表示不限状态；非空必须是 open/resolved/ignored 之一——
// 未知状态直接 422 而不是「查不到」：静默返回空集会让人误以为「没有这类差异」。
func (s *DiffAdminService) List(ctx context.Context, status DiffStatus, limit, offset int) ([]ReconciliationDiff, int64, error) {
	if status != "" && !status.Valid() {
		return nil, 0, invalidField("status", "只能是 open / resolved / ignored")
	}
	if limit <= 0 {
		limit = DefaultQueryLimit
	}
	if limit > MaxQueryLimit {
		limit = MaxQueryLimit
	}
	if offset < 0 {
		offset = 0
	}
	list, total, err := s.repo.ListDiffsPage(ctx, &DiffListQuery{
		Status: status, Limit: limit, Offset: offset,
	})
	if err != nil {
		return nil, 0, err
	}
	if list == nil {
		list = []ReconciliationDiff{}
	}
	return list, total, nil
}

// ─────────────────────────────────────────────────────────────
// 2. ack_pending 核销
// ─────────────────────────────────────────────────────────────

// AckOutcome 是人工核对的结论。
//
// 三值与契约一致（openapi.yaml adminResolveAckPending）。
// **必须写明结论**：资金已提交但终态未确认时，「确认成功 / 确认失败 / 已补偿」
// 三种结论的后续动作完全不同（前者要补终态、后者允许同键重试）——
// 只写一句「已核对」等于没有核对。
type AckOutcome string

const (
	// AckConfirmedSuccess 资金确已生效（补写成功终态）。
	AckConfirmedSuccess AckOutcome = "confirmed_success"
	// AckConfirmedFailure 资金未生效（允许同键重试）。
	AckConfirmedFailure AckOutcome = "confirmed_failure"
	// AckCompensated 已通过其它方式补偿（如线下退款/补扣）。
	AckCompensated AckOutcome = "compensated"
)

// Valid 报告结论是否合法。
func (o AckOutcome) Valid() bool {
	switch o {
	case AckConfirmedSuccess, AckConfirmedFailure, AckCompensated:
		return true
	}
	return false
}

// 核销依据的长度约束。
const (
	// ackEvidenceMinRunes / ackEvidenceMaxRunes 与 OpenAPI 契约一致（10..2000 字符）。
	ackEvidenceMinRunes = 10
	ackEvidenceMaxRunes = 2000
	// ackNoteMaxRunes 是 `finance_operations.error_message` 的列宽（VARCHAR(1000)）。
	//
	// 核销结论必须**整段**写进这一列。超长时拒绝而不是截断：截断后的审计依据
	// 无法复原，而这段文字正是这条记录唯一的事后解释（与调账理由同一原则）。
	// 契约允许 evidence 到 2000 字符，与该列宽冲突——冲突由本层显式拒绝暴露，
	// 而不是静默丢数据（见文件头「已知契约偏差」）。
	ackNoteMaxRunes = 1000
	// AckResolvePrefixFormat 是仓储写核销说明时加的前缀（operator ID 占位）。
	//
	// 导出给 `cmd/adapter` 用：前缀与「预留多少列宽」必须来自**同一份常量**，
	// 否则域层按 1000 校验、仓储再拼上 30 多个字符，超长会变成 500 而不是 422。
	AckResolvePrefixFormat = "[ack_pending 人工核销 by %d] "
	// ackResolvePrefixMaxRunes 是前缀的最坏长度（operator ID 按 uint64 最大 20 位算）。
	//
	// 用「最坏情况」而不是实际长度：校验必须在**写库之前**给出确定结论，
	// 不能因为某个管理员 ID 恰好位数多就变成 500。
	// 按**字符**算而不是字节：列宽 VARCHAR(1000) 在 utf8mb4 下是 1000 字符，
	// 而 Go 的 `len()` 是字节数——混用会让中文依据被过早拒绝。
	// 字面量：`[ack_pending 人工核销 by ` 是 22 字符（ASCII 括号空格 + 4 个汉字），
	// 加 20 位 ID 与 `] ` 共 2 字符 = 44。
	ackResolvePrefixMaxRunes = 22 + 20 + 2
	// ackNoteBodyMaxRunes 是结论 + 依据 + 复核人可用的列宽。
	ackNoteBodyMaxRunes = ackNoteMaxRunes - ackResolvePrefixMaxRunes
)

// AckAdminRepository 是 ack_pending 的运营查询与核销契约。
type AckAdminRepository interface {
	// ListAckPendingPage 返回一页待核销记录与总数。
	ListAckPendingPage(ctx context.Context, limit, offset int) ([]Operation, int64, error)
	// ResolveAckPending 按**核对结论**推进终态，返回受影响行数。
	//
	// **必须是条件更新**（`WHERE id=? AND status='ack_pending'`）：
	// 0 表示已被别人核销，调用方据此返回 409。
	//
	// **终态必须由 outcome 决定，不能一律写 failed**：
	//
	//	confirmed_success → succeeded（钱确已生效，同键重试必须被重放挡死）
	//	confirmed_failure → failed   （钱未生效，允许同键重试）
	//	compensated       → failed   （已线下补偿，原操作不再重试）
	//
	// 若把 confirmed_success 也写成 failed，`OperationService.Begin` 会把
	// 「failed」当作可重新占用——**同一幂等键的下一次请求会真的执行第二笔扣款**。
	// 这正是旧系统 ack_pending 最危险的缺口换个方向重演，因此结论必须落到终态上。
	ResolveAckPending(ctx context.Context, id, operatorID uint64, outcome AckOutcome, note string) (int64, error)
}

// ResolveAckRequest 是一次核销请求。
type ResolveAckRequest struct {
	// ID 是被核销的 finance_operations.id
	ID uint64
	// OperatorID 是**操作人**（取自 JWT，不接受请求体传入）
	OperatorID uint64
	// Outcome 是核对结论
	Outcome AckOutcome
	// Evidence 是核对依据（至少 10 字符）
	Evidence string
	// ReviewerID 是第二位复核人（不得与操作人相同）
	ReviewerID uint64
}

// AckAdminService 是 ack_pending 运营服务。
type AckAdminService struct {
	repo AckAdminRepository
}

// NewAckAdminService 构造服务；nil 仓储直接拒绝（fail-closed）。
func NewAckAdminService(repo AckAdminRepository) (*AckAdminService, error) {
	if repo == nil {
		return nil, errors.New("finance: AckAdminRepository 不能为 nil（核销必须有存储）")
	}
	return &AckAdminService{repo: repo}, nil
}

// List 返回一页待核销记录与总数。
func (s *AckAdminService) List(ctx context.Context, limit, offset int) ([]Operation, int64, error) {
	if limit <= 0 {
		limit = DefaultQueryLimit
	}
	if limit > MaxQueryLimit {
		limit = MaxQueryLimit
	}
	if offset < 0 {
		offset = 0
	}
	list, total, err := s.repo.ListAckPendingPage(ctx, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	if list == nil {
		list = []Operation{}
	}
	return list, total, nil
}

// Resolve 核销一条 ack_pending。
//
// 校验顺序（全部在写库之前）：
//  1. ID / 操作人 / 复核人非零
//  2. **复核人 != 操作人**（双人复核的实质；旧系统只有单人即可完成的权限码）
//  3. 结论属于三值白名单
//  4. 依据长度：契约 10..2000；拼装后的核销说明不得突破列宽 1000
//
// 通过后把结论、依据、复核人**写进核销说明**再落库——`finance_operations`
// 没有独立的 resolution 列，`error_message` 是唯一可承载这段审计文字的地方
// （仓储层还会再前缀 `[ack_pending 人工核销 by <operator>]`）。
//
// **结论决定终态**（见 `AckAdminRepository.ResolveAckPending` 的注释）：
// confirmed_success 必须推进到 succeeded，否则同键重试会再扣一次钱。
func (s *AckAdminService) Resolve(ctx context.Context, req *ResolveAckRequest) error {
	if req == nil {
		return errors.New("finance: 核销请求不能为 nil")
	}
	if req.ID == 0 {
		return errs.New(errs.CodeFINAmountInvalid, "记录 ID 不能为 0")
	}
	if req.OperatorID == 0 {
		return errs.New(errs.CodeIDNForbidden, "核销 ack_pending 必须记录操作人")
	}
	if req.ReviewerID == 0 {
		return errs.New(errs.CodeFINAmountInvalid, "必须提供第二位复核人（reviewer_id 不能为空）")
	}
	if req.ReviewerID == req.OperatorID {
		return errs.New(errs.CodeIDNForbidden,
			"复核人不得是操作人本人（双人复核的实质要求）")
	}
	if !req.Outcome.Valid() {
		return invalidField("outcome",
			"只能是 confirmed_success / confirmed_failure / compensated")
	}
	evidence := strings.TrimSpace(req.Evidence)
	if n := utf8.RuneCountInString(evidence); n < ackEvidenceMinRunes || n > ackEvidenceMaxRunes {
		return invalidField("evidence", fmt.Sprintf("长度必须在 %d..%d 字符之间",
			ackEvidenceMinRunes, ackEvidenceMaxRunes))
	}

	note := fmt.Sprintf("[%s] %s (reviewer=%d)", req.Outcome, evidence, req.ReviewerID)
	if n := utf8.RuneCountInString(note); n > ackNoteBodyMaxRunes {
		// 不截断：被截掉的那半句话可能正是「为什么这笔钱可以不算」。
		//
		// 上限减去仓储前缀的**最坏长度**：落库的最终值是「前缀 + note」，
		// 只按 1000 校验会让恰好 990 字符的依据在拼上前缀后超列宽，
		// 表现为 500（本该是 422）。
		return invalidField("evidence", fmt.Sprintf(
			"依据过长：连同结论与复核人拼装后不得超过 %d 字符（当前 %d），请精简后重试",
			ackNoteBodyMaxRunes, n))
	}

	affected, err := s.repo.ResolveAckPending(ctx, req.ID, req.OperatorID, req.Outcome, note)
	if err != nil {
		return err
	}
	if affected == 0 {
		return errs.New(errs.CodeFINConcurrentModified,
			"该记录已被其他管理员核销（或不是 ack_pending），请刷新后确认")
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 3. 报表
// ─────────────────────────────────────────────────────────────

// ReportGroupBy 是商品收入报表的分组维度。
type ReportGroupBy string

const (
	// ReportGroupByProduct 按商品分组
	ReportGroupByProduct ReportGroupBy = "product"
	// ReportGroupByProductGroup 按商品分组（三级分组，商品表上的直接归属）
	ReportGroupByProductGroup ReportGroupBy = "product_group"
	// ReportGroupByDay 按天分组
	ReportGroupByDay ReportGroupBy = "day"
)

// Valid 报告分组维度是否合法。
func (g ReportGroupBy) Valid() bool {
	switch g {
	case ReportGroupByProduct, ReportGroupByProductGroup, ReportGroupByDay:
		return true
	}
	return false
}

// MaxReportSpanDays 是报表区间上限（含首尾）。
//
// 上限不是性能优化，而是**正确性约束**：日报表按天补全序列，
// 无上限的区间会让一次请求生成上百万行（并可被用来打满内存）。
const MaxReportSpanDays = 366

// IncomeReportRow 是商品收入报表的一行。
type IncomeReportRow struct {
	// Label 是展示名：商品名 / 分组名 / 日期（YYYY-MM-DD）
	Label string
	// ProductID 仅在按商品分组时非 nil
	ProductID *uint64
	// IncomeCents 是已付账单的实收合计（分）
	IncomeCents int64
	// RefundCents 是同窗口内已完成退款的合计（分）
	RefundCents int64
	// OrderCount 是产生收入的订单数（无订单号的账单不计入，但仍计入收入）
	OrderCount int64
}

// NewCustomerDailyRow 是新客日报的一行。
type NewCustomerDailyRow struct {
	// Date 是 YYYY-MM-DD（UTC）
	Date string
	// NewUsers 是当日新增会员数
	NewUsers int64
	// PaidUsers 是当日有已付商品账单的会员数（去重）
	PaidUsers int64
	// IncomeCents 是当日实收合计（分）
	IncomeCents int64
}

// DayNewUsers 是某一天的新增会员数（仓储返回的稀疏结果）。
type DayNewUsers struct {
	// Day 是 YYYY-MM-DD
	Day   string
	Count int64
}

// DayPaidStat 是某一天的付费统计（仓储返回的稀疏结果）。
type DayPaidStat struct {
	// Day 是 YYYY-MM-DD
	Day         string
	PaidUsers   int64
	IncomeCents int64
}

// ProductIncomeQuery 是商品收入报表的查询条件。
//
// From / To 是**UTC 零点日期，闭区间**（含 To 当天）。服务层负责换算成
// `[From, To+1day)` 的半开窗口再交给仓储——闭区间的日期语义与
// `format: date` 的契约一致，而 SQL 用半开窗口才不会漏掉当天 23:59:59.999。
type ProductIncomeQuery struct {
	From    time.Time
	To      time.Time
	GroupBy ReportGroupBy
}

// ReportRepository 是报表的只读数据源。
//
// 所有方法接收**半开区间** `[from, toExclusive)`，由服务层统一换算，
// 避免每个实现各写一遍「+1 天」而出现日期漂移。
type ReportRepository interface {
	// ProductIncome 按分组维度汇总已付账单与已完成退款。
	ProductIncome(ctx context.Context, groupBy ReportGroupBy, from, toExclusive time.Time) ([]IncomeReportRow, error)
	// NewUsersByDay 返回区间内每天的新增会员数（无数据的日期不返回）。
	NewUsersByDay(ctx context.Context, from, toExclusive time.Time) ([]DayNewUsers, error)
	// PaidByDay 返回区间内每天的付费会员数与实收（无数据的日期不返回）。
	PaidByDay(ctx context.Context, from, toExclusive time.Time) ([]DayPaidStat, error)
}

// ReportService 是财务报表服务。
type ReportService struct {
	repo ReportRepository
}

// NewReportService 构造服务；nil 仓储直接拒绝（fail-closed）。
func NewReportService(repo ReportRepository) (*ReportService, error) {
	if repo == nil {
		return nil, errors.New("finance: ReportRepository 不能为 nil（报表必须有数据源）")
	}
	return &ReportService{repo: repo}, nil
}

// ProductIncome 汇总商品收入。
//
// 口径（与 `cmd/adapter` 的 SQL 注释逐条对应）：
//   - 收入：`billing_invoices.status='paid'` 且类型属于**商品销售类**
//     （new/renew/upgrade），金额取 `paid_cents`（实收，不是目录价）；
//     充值（recharge）、手工（manual）、返利（referral_credit）、红字（refund）
//     都不是商品销售收入，混进来会让「商品收入」等于「所有资金流入」。
//   - 退款：`finance_refunds.status='completed'` 且按退款发生时间落入窗口，
//     通过 `invoice_id` 归到商品；没有账单的退款无法归因，不计入任何行。
//   - 订单数：`COUNT(DISTINCT order_id)`；无订单号的账单仍计入收入但不计入订单数。
func (s *ReportService) ProductIncome(ctx context.Context, q *ProductIncomeQuery) ([]IncomeReportRow, error) {
	if q == nil {
		return nil, errors.New("finance: 报表查询不能为 nil")
	}
	groupBy := q.GroupBy
	if groupBy == "" {
		groupBy = ReportGroupByProduct
	}
	if !groupBy.Valid() {
		return nil, invalidField("group_by", "只能是 product / product_group / day")
	}
	from, toExclusive, err := reportWindow(q.From, q.To)
	if err != nil {
		return nil, err
	}
	rows, err := s.repo.ProductIncome(ctx, groupBy, from, toExclusive)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []IncomeReportRow{}
	}
	return rows, nil
}

// NewCustomerDaily 生成新客日报。
//
// **必须补全日序列**：仓储只返回「有数据的那几天」，而日报表的语义是
// 「每天一行」。缺行会让人把「当天零新增」误读成「数据缺失」。
func (s *ReportService) NewCustomerDaily(ctx context.Context, from, to time.Time) ([]NewCustomerDailyRow, error) {
	start, end, err := reportWindow(from, to)
	if err != nil {
		return nil, err
	}
	newUsers, err := s.repo.NewUsersByDay(ctx, start, end)
	if err != nil {
		return nil, err
	}
	paid, err := s.repo.PaidByDay(ctx, start, end)
	if err != nil {
		return nil, err
	}

	newByDay := make(map[string]int64, len(newUsers))
	for i := range newUsers {
		newByDay[newUsers[i].Day] = newUsers[i].Count
	}
	paidByDay := make(map[string]DayPaidStat, len(paid))
	for i := range paid {
		paidByDay[paid[i].Day] = paid[i]
	}

	rows := make([]NewCustomerDailyRow, 0, MaxReportSpanDays)
	for day := start; day.Before(end); day = day.AddDate(0, 0, 1) {
		key := day.Format(reportDayLayout)
		row := NewCustomerDailyRow{Date: key, NewUsers: newByDay[key]}
		if stat, ok := paidByDay[key]; ok {
			row.PaidUsers = stat.PaidUsers
			row.IncomeCents = stat.IncomeCents
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// reportDayLayout 是报表日期键的格式（UTC 日期）。
const reportDayLayout = "2006-01-02"

// reportWindow 把闭区间日期换算成半开时间窗，并校验区间。
//
// 返回的 `from` 是「from 当天 00:00 UTC」，`toExclusive` 是「to 次日 00:00 UTC」。
func reportWindow(from, to time.Time) (time.Time, time.Time, error) {
	if from.IsZero() || to.IsZero() {
		return time.Time{}, time.Time{}, invalidField("from", "必须同时提供 from 与 to（YYYY-MM-DD）")
	}
	start := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
	last := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, time.UTC)
	if last.Before(start) {
		return time.Time{}, time.Time{}, invalidField("to", "必须不早于 from")
	}
	// 用 Duration 的整数除法算天数（**不经 float**）：UTC 日期之间恒为 24h 的整数倍，
	// 而 `Hours()/24` 会引入浮点，区间一大就可能因舍入差出一天。
	const day = 24 * time.Hour
	days := int(last.Sub(start)/day) + 1
	if days > MaxReportSpanDays {
		return time.Time{}, time.Time{}, invalidField("to",
			fmt.Sprintf("区间不得超过 %d 天（当前 %d 天）", MaxReportSpanDays, days))
	}
	return start, last.AddDate(0, 0, 1), nil
}

// ─────────────────────────────────────────────────────────────
// 4. 传输层
// ─────────────────────────────────────────────────────────────

// AdminExtraDeps 是管理端财务运营补充端点的依赖集合。
//
// 全部字段必须非 nil：资金运营面缺任一环都应启动失败，而不是运行时 500。
type AdminExtraDeps struct {
	// Diffs 对账差异分页查询
	Diffs *DiffAdminService
	// DiffResolve 对账差异处理（复用 *ReconciliationService）
	DiffResolve DiffResolver
	// Acks ack_pending 查询与核销
	Acks *AckAdminService
	// Reports 财务报表
	Reports *ReportService
	// ClaimsFrom 从 context 读取已校验 claims（装配层注入 authz.ClaimsFrom 等价实现）
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// AdminExtraHandler 是管理端财务运营补充端点的 HTTP 处理器。
//
// 与 `Handler`（http.go）分开：那个持有账户与流水查询，本类型持有运营面能力。
// 分开的好处是 `Handler` 的构造契约（余额/流水必填）不被运营面依赖污染，
// 运营面缺失时也不会拖垮客户端余额接口。
type AdminExtraHandler struct {
	diffs       *DiffAdminService
	diffResolve DiffResolver
	acks        *AckAdminService
	reports     *ReportService
	claimsFrom  func(ctx context.Context) (*authz.Claims, bool)
}

// NewAdminExtraHandler 构造；任一依赖为 nil 即拒绝（fail-closed）。
func NewAdminExtraHandler(deps AdminExtraDeps) (*AdminExtraHandler, error) {
	switch {
	case deps.Diffs == nil:
		return nil, errors.New("finance: AdminExtraDeps.Diffs 不能为 nil")
	case deps.DiffResolve == nil:
		return nil, errors.New("finance: AdminExtraDeps.DiffResolve 不能为 nil（否则差异无法处理）")
	case deps.Acks == nil:
		return nil, errors.New("finance: AdminExtraDeps.Acks 不能为 nil")
	case deps.Reports == nil:
		return nil, errors.New("finance: AdminExtraDeps.Reports 不能为 nil")
	case deps.ClaimsFrom == nil:
		return nil, errors.New("finance: AdminExtraDeps.ClaimsFrom 不能为 nil（否则无法取操作人）")
	}
	return &AdminExtraHandler{
		diffs:       deps.Diffs,
		diffResolve: deps.DiffResolve,
		acks:        deps.Acks,
		reports:     deps.Reports,
		claimsFrom:  deps.ClaimsFrom,
	}, nil
}

// MountAdmin 注册管理端路由（装配层负责套 `requireAuth(manager, authz.TypAdmin)`）。
//
// 路径相对 `/api/v1`，与 `Handler.MountAdmin` 的口径一致。
func (h *AdminExtraHandler) MountAdmin(r chi.Router) {
	r.Get("/admin/finance/reconciliation_diffs", h.handleListDiffs)
	r.Post("/admin/finance/reconciliation_diffs/{id}/resolve", h.handleResolveDiff)
	r.Get("/admin/finance/ack_pending_operations", h.handleListAckPending)
	r.Post("/admin/finance/ack_pending_operations/{id}/resolve", h.handleResolveAckPending)
	r.Get("/admin/finance/reports/product_income", h.handleProductIncomeReport)
	r.Get("/admin/finance/reports/new_customer_daily", h.handleNewCustomerDailyReport)
}

// ── 对账差异 ───────────────────────────────────────────────────

// handleListDiffs 处理 GET /admin/finance/reconciliation_diffs。
func (h *AdminExtraHandler) handleListDiffs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, err := h.adminID(ctx); err != nil {
		writeAdminExtraError(w, r, err)
		return
	}
	page, err := httpx.ParsePage(r, adminLedgerDefaultPageSize, nil)
	if err != nil {
		writeAdminExtraError(w, r, err)
		return
	}
	page = clampPage(page)

	status := DiffStatus(strings.TrimSpace(r.URL.Query().Get("status")))
	list, total, err := h.diffs.List(ctx, status, page.PageSize, page.Offset())
	if err != nil {
		writeAdminExtraError(w, r, err)
		return
	}
	items := make([]reconciliationDiffDTO, 0, len(list))
	for i := range list {
		dto, derr := newReconciliationDiffDTO(&list[i])
		if derr != nil {
			writeAdminExtraError(w, r, derr)
			return
		}
		items = append(items, dto)
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, pageTotal(total), items, r))
}

// handleResolveDiff 处理 POST /admin/finance/reconciliation_diffs/{id}/resolve。
func (h *AdminExtraHandler) handleResolveDiff(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	operatorID, err := h.adminID(ctx)
	if err != nil {
		writeAdminExtraError(w, r, err)
		return
	}
	id, err := positiveUint64(chi.URLParam(r, "id"), "id")
	if err != nil {
		writeAdminExtraError(w, r, err)
		return
	}

	var body struct {
		Status string `json:"status"`
		Note   string `json:"note"`
	}
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		writeAdminExtraError(w, r, derr)
		return
	}
	status := DiffStatus(strings.TrimSpace(body.Status))
	if status != DiffResolved && status != DiffIgnored {
		writeAdminExtraError(w, r, invalidField("status", "只能是 resolved 或 ignored"))
		return
	}
	note := strings.TrimSpace(body.Note)
	// 契约要求 note 至少 5 字符（union 的唯一事后解释）；上限由域服务校验
	// （resolution_note 列宽 1000，超长会被拒绝且不截断）。
	if utf8.RuneCountInString(note) < 5 {
		writeAdminExtraError(w, r, invalidField("note", "至少 5 个字符（处理结论必须留依据）"))
		return
	}

	if err := h.diffResolve.Resolve(ctx, id, operatorID, status, note); err != nil {
		writeAdminExtraError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// ── ack_pending ────────────────────────────────────────────────

// handleListAckPending 处理 GET /admin/finance/ack_pending_operations。
func (h *AdminExtraHandler) handleListAckPending(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, err := h.adminID(ctx); err != nil {
		writeAdminExtraError(w, r, err)
		return
	}
	page, err := httpx.ParsePage(r, adminLedgerDefaultPageSize, nil)
	if err != nil {
		writeAdminExtraError(w, r, err)
		return
	}
	page = clampPage(page)

	list, total, err := h.acks.List(ctx, page.PageSize, page.Offset())
	if err != nil {
		writeAdminExtraError(w, r, err)
		return
	}
	items := make([]financeOperationDTO, 0, len(list))
	for i := range list {
		dto, derr := newFinanceOperationDTO(&list[i])
		if derr != nil {
			writeAdminExtraError(w, r, derr)
			return
		}
		items = append(items, dto)
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, pageTotal(total), items, r))
}

// handleResolveAckPending 处理 POST /admin/finance/ack_pending_operations/{id}/resolve。
//
// **必须带 Idempotency-Key**（契约强制）。核销本身的幂等性最终由仓储的
// 条件更新保证：重复核销返回 409 而不是第二次成功——这比「静默重放 204」
// 更安全，因为第二次调用通常意味着运营没看到第一次的结果。
// 请求头仍按契约校验：它是资金类写操作的统一入口约束，缺失应在参数层拒绝。
func (h *AdminExtraHandler) handleResolveAckPending(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	operatorID, err := h.adminID(ctx)
	if err != nil {
		writeAdminExtraError(w, r, err)
		return
	}
	if err := requireIdempotencyKey(r); err != nil {
		writeAdminExtraError(w, r, err)
		return
	}
	id, err := positiveUint64(chi.URLParam(r, "id"), "id")
	if err != nil {
		writeAdminExtraError(w, r, err)
		return
	}

	var body struct {
		Outcome    string `json:"outcome"`
		Evidence   string `json:"evidence"`
		ReviewerID string `json:"reviewer_id"`
	}
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		writeAdminExtraError(w, r, derr)
		return
	}
	reviewerID, err := positiveUint64(body.ReviewerID, "reviewer_id")
	if err != nil {
		writeAdminExtraError(w, r, err)
		return
	}

	err = h.acks.Resolve(ctx, &ResolveAckRequest{
		ID:         id,
		OperatorID: operatorID,
		Outcome:    AckOutcome(strings.TrimSpace(body.Outcome)),
		Evidence:   body.Evidence,
		ReviewerID: reviewerID,
	})
	if err != nil {
		writeAdminExtraError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// ── 报表 ───────────────────────────────────────────────────────

// handleProductIncomeReport 处理 GET /admin/finance/reports/product_income。
func (h *AdminExtraHandler) handleProductIncomeReport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, err := h.adminID(ctx); err != nil {
		writeAdminExtraError(w, r, err)
		return
	}
	from, to, err := parseReportRange(r)
	if err != nil {
		writeAdminExtraError(w, r, err)
		return
	}
	groupBy := ReportGroupBy(strings.TrimSpace(r.URL.Query().Get("group_by")))
	if groupBy == "" {
		groupBy = ReportGroupByProduct
	}

	rows, err := h.reports.ProductIncome(ctx, &ProductIncomeQuery{From: from, To: to, GroupBy: groupBy})
	if err != nil {
		writeAdminExtraError(w, r, err)
		return
	}
	items := make([]incomeReportRowDTO, 0, len(rows))
	for i := range rows {
		items = append(items, incomeReportRowDTO{
			Label:       rows[i].Label,
			ProductID:   formatOptID(rows[i].ProductID),
			IncomeCents: rows[i].IncomeCents,
			RefundCents: rows[i].RefundCents,
			OrderCount:  rows[i].OrderCount,
		})
	}
	// 契约：响应体是 `{data: [...]}`（无分页元数据）。写成 map 而不是自定义
	// 结构体：顶层 data 会被 httpx.WriteJSON 的信封再包一层，最终形状
	// `{code,message,data:{data:[...]}}`——与 spec 的嵌套一致，也与
	// billing 的 requiring_refund 队列端点保持一致。
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": items})
}

// handleNewCustomerDailyReport 处理 GET /admin/finance/reports/new_customer_daily。
func (h *AdminExtraHandler) handleNewCustomerDailyReport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, err := h.adminID(ctx); err != nil {
		writeAdminExtraError(w, r, err)
		return
	}
	from, to, err := parseReportRange(r)
	if err != nil {
		writeAdminExtraError(w, r, err)
		return
	}

	rows, err := h.reports.NewCustomerDaily(ctx, from, to)
	if err != nil {
		writeAdminExtraError(w, r, err)
		return
	}
	items := make([]newCustomerDailyRowDTO, 0, len(rows))
	for i := range rows {
		items = append(items, newCustomerDailyRowDTO{
			Date:        rows[i].Date,
			NewUsers:    rows[i].NewUsers,
			PaidUsers:   rows[i].PaidUsers,
			IncomeCents: rows[i].IncomeCents,
		})
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": items})
}

// ── 身份与参数 ─────────────────────────────────────────────────

// adminID 返回当前管理员 ID。
//
// 先校验令牌端（防止装配层漏套中间件时 client 令牌混入），再解析 subject。
// 解析失败一律 403——**不得回退到 0**：0 在服务层会被当成「系统」，
// 等于把匿名请求提权成系统操作。
func (h *AdminExtraHandler) adminID(ctx context.Context) (uint64, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return 0, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	if err := authz.RequireType(c, authz.TypAdmin); err != nil {
		return 0, err
	}
	return subjectID(c)
}

// adminIdempotencyPattern 是 Idempotency-Key 的字符集约束（API-DESIGN §1.5）。
var adminIdempotencyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

// requireIdempotencyKey 校验资金类写操作的幂等键请求头。
func requireIdempotencyKey(r *http.Request) error {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" {
		return errs.New(errs.CodePLTIdempotencyKeyInvalid, "资金类写操作必须提供 Idempotency-Key").
			WithFields(errs.FieldError{Field: "Idempotency-Key", Message: "缺失"})
	}
	if !adminIdempotencyPattern.MatchString(key) {
		return errs.New(errs.CodePLTIdempotencyKeyInvalid,
			"Idempotency-Key 必须是 16..128 位字母、数字、下划线或连字符").
			WithFields(errs.FieldError{Field: "Idempotency-Key", Message: "格式非法"})
	}
	return nil
}

// parseReportRange 解析报表必需的 from / to 日期参数（YYYY-MM-DD）。
func parseReportRange(r *http.Request) (time.Time, time.Time, error) {
	q := r.URL.Query()
	from, err := parseReportDate(q.Get("from"), "from")
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	to, err := parseReportDate(q.Get("to"), "to")
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return from, to, nil
}

// parseReportDate 解析单个日期参数。
func parseReportDate(raw, field string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, invalidField(field, "必填，格式 YYYY-MM-DD")
	}
	t, err := time.Parse(reportDayLayout, raw)
	if err != nil {
		return time.Time{}, invalidField(field, "必须是 YYYY-MM-DD 日期")
	}
	return t, nil
}

// writeAdminExtraError 把错误映射为 RFC 9457 problem+json。
//
// 与 `Handler.writeError` 同构，只是不含「账户不存在」哨兵——本文件没有任何
// 账户维度（差异/幂等记录/报表都不是按用户定位的资源），账户哨兵不可能出现。
// 仍然只经 `errs.WriteProblem` 出口，禁止手写错误 JSON。
func writeAdminExtraError(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil {
		errs.WriteProblem(w, r, e)
		return
	}
	errs.WriteProblem(w, r, errs.From(err))
}

// ─────────────────────────────────────────────────────────────
// 5. 响应 DTO 与映射
// ─────────────────────────────────────────────────────────────
//
// 约定与 http.go 一致：ID 一律十进制字符串、金额一律整数分、空值渲染 null。

// reconciliationDiffDTO 是 `ReconciliationDiff` 的对外表示。
type reconciliationDiffDTO struct {
	ID            string          `json:"id"`
	ObjectType    string          `json:"object_type"`
	ObjectID      string          `json:"object_id"`
	ExpectedValue string          `json:"expected_value"`
	ActualValue   string          `json:"actual_value"`
	Status        string          `json:"status"`
	Details       json.RawMessage `json:"details"`
	CreatedAt     string          `json:"created_at"`
	ResolvedAt    *string         `json:"resolved_at"`
}

// newReconciliationDiffDTO 映射一行差异。
//
// details 是 JSON 列，直接透传而不是解成 map：差异明细的结构随对账器演进而变，
// 服务端不应假设它的形状。非法 JSON 属于数据异常，返回错误而不是渲染成 null
// （渲染 null 会让「明细读不出来」看起来像「没有明细」）。
func newReconciliationDiffDTO(d *ReconciliationDiff) (reconciliationDiffDTO, error) {
	if d == nil {
		return reconciliationDiffDTO{}, errs.New(errs.CodePLTInternal, "差异记录不能为 nil")
	}
	details, err := decodeJSONColumn(d.Details, "finance_reconciliation_diffs.details")
	if err != nil {
		return reconciliationDiffDTO{}, err
	}
	var resolvedAt *string
	if d.ResolvedAt != nil {
		s := formatTime(*d.ResolvedAt)
		resolvedAt = &s
	}
	return reconciliationDiffDTO{
		ID:            formatID(d.ID),
		ObjectType:    d.ObjectType,
		ObjectID:      formatID(d.ObjectID),
		ExpectedValue: d.ExpectedValue,
		ActualValue:   d.ActualValue,
		Status:        string(d.Status),
		Details:       details,
		CreatedAt:     formatTime(d.CreatedAt),
		ResolvedAt:    resolvedAt,
	}, nil
}

// financeOperationDTO 是 `FinanceOperation` 的对外表示。
type financeOperationDTO struct {
	ID          string          `json:"id"`
	Scope       string          `json:"scope"`
	ActorType   string          `json:"actor_type"`
	ActorID     string          `json:"actor_id"`
	RequestKey  string          `json:"request_key"`
	RequestHash string          `json:"request_hash"`
	Status      string          `json:"status"`
	Result      json.RawMessage `json:"result"`
	Error       *string         `json:"error"`
	CreatedAt   string          `json:"created_at"`
	FinishedAt  *string         `json:"finished_at"`
}

// newFinanceOperationDTO 映射一行幂等操作记录。
func newFinanceOperationDTO(o *Operation) (financeOperationDTO, error) {
	if o == nil {
		return financeOperationDTO{}, errs.New(errs.CodePLTInternal, "幂等记录不能为 nil")
	}
	result, err := decodeJSONColumn(o.ResultJSON, "finance_operations.result_json")
	if err != nil {
		return financeOperationDTO{}, err
	}
	var finishedAt *string
	if o.FinishedAt != nil {
		s := formatTime(*o.FinishedAt)
		finishedAt = &s
	}
	return financeOperationDTO{
		ID:          formatID(o.ID),
		Scope:       o.Scope,
		ActorType:   o.ActorType,
		ActorID:     formatID(o.ActorID),
		RequestKey:  o.RequestKey,
		RequestHash: o.RequestHash,
		Status:      string(o.Status),
		Result:      result,
		Error:       optString(o.ErrorMessage),
		CreatedAt:   formatTime(o.CreatedAt),
		FinishedAt:  finishedAt,
	}, nil
}

// incomeReportRowDTO 是商品收入报表的一行。
type incomeReportRowDTO struct {
	Label       string  `json:"label"`
	ProductID   *string `json:"product_id"`
	IncomeCents int64   `json:"income_cents"`
	RefundCents int64   `json:"refund_cents"`
	OrderCount  int64   `json:"order_count"`
}

// newCustomerDailyRowDTO 是新客日报的一行。
type newCustomerDailyRowDTO struct {
	Date        string `json:"date"`
	NewUsers    int64  `json:"new_users"`
	PaidUsers   int64  `json:"paid_users"`
	IncomeCents int64  `json:"income_cents"`
}

// decodeJSONColumn 把数据库 JSON 列透传为响应字段。
//
// 空值（NULL）→ nil（序列化为 `null`）；非空但非法 → 500。
// 不能把非法 JSON 渲染为 null：那会把「数据坏了」伪装成「本来没有」。
func decodeJSONColumn(raw []byte, column string) (json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if !json.Valid(raw) {
		return nil, errs.Newf(errs.CodePLTInternal, "数据库列 %s 不是合法 JSON（数据异常）", column)
	}
	return json.RawMessage(raw), nil
}
