package billing

// 管理端计费补全：`/api/v1/admin/billing/*` 下最后 8 个未实现端点。
//
// # 覆盖范围（api/openapi.yaml 里 x-implemented:false 的全部 admin/billing 操作）
//
//	GET    /admin/billing/orders                        adminListOrders
//	GET    /admin/billing/orders/{id}                   adminGetOrder
//	POST   /admin/billing/orders/{id}/refunds           adminCreateOrderRefund
//	GET    /admin/billing/invoices                      adminListInvoices
//	GET    /admin/billing/invoices/{id}                 adminGetInvoice
//	POST   /admin/billing/invoices/{id}/refunds         adminCreateInvoiceRefund
//	POST   /admin/billing/invoices/{id}/manual_reversal adminManualReversal
//	DELETE /admin/billing/invoices/{id}/refund_requirement adminClearRefundRequirement
//
// 已实现的 `requiring_refund` / `refund_claim` / `refund` / `offset` 四个操作
// （C-BIL-031b/031d 的运营闭环）保持原样，本文件不重复实现也不改写它们。
//
// # 为什么单独一个 Handler 而不是往 http.go 里加
//
// 并行批次在 `cmd/api/routes.go`、`internal/billing/http.go` 这类共享文件上
// 会互相踩死（见 BATCH-PLAN.md「并行硬约束」）。本文件自带 `AdminExtraHandler`
// 与 `MountAdminExtra`，装配层只需构造并挂载，不必改动既有 `MountAdmin`。
//
// **退款标记清除是第二个 Mount**（`MountAdminRefundRequirement`）：它尚未登记进
// `apiRoutes`，若与已在表中的七条同处一个 Mount，协调者补表之前
// `verifyRouteTable` 就会 panic。理由与接线顺序见该方法注释。
//
// # 三条资金红线（本文件的全部设计都围绕它们）
//
//  1. **身份只来自 JWT claims**：操作人一律 `claims.sub`，路径/查询里的
//     `user_id` 只用于**筛选**，绝不用于判定"我是谁"。
//  2. **退款必须回收权益**：本文件不提供任何绕过 `EntitlementRevoker` 的通道。
//     `revoke_entitlements=false` 一律拒绝（fail-closed）——本版本没有
//     "高危权限"的判定设施，无法证明调用方有权关闭回收，因此宁可拒绝。
//  3. **只做整单退款**：唯一会累加 `billing_invoices.refund_cents` 的写入点
//     （`RefundSettlementAdapter.markInvoiceRefundedSQL`）同时把账单
//     `status` 置为 `refunded`，而该写入点的复核只允许 `paid` 账单退款。
//     若接受部分退款，账单立刻变 refunded，剩余额度再也退不出来。
//     因此本文件只接受**金额恰等于剩余可退额**的整单退款，
//     部分退款返回 422 并说明原因（要支持部分退款必须先让写入点
//     在不改 status 的前提下累加 refund_cents）。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ─────────────────────────────────────────────────────────────
// 跨域只读视图（依赖倒置）
// ─────────────────────────────────────────────────────────────

// UserBrief 是账单/订单列表里展示的会员摘要（PII 已脱敏）。
//
// 由 `cmd/` 注入实现（读 `identity_users` 的只读投影）。billing 不 import
// identity：跨域同步调用一律走消费方定义接口 + 装配层注入。
type UserBrief struct {
	ID           uint64
	Account      string
	DisplayName  string
	PhoneMasked  string
	CustomerType string
}

// UserBriefReader 批量读取会员摘要。
//
// **批量而非单条**：列表页每页最多 100 行，逐行查询会打出 N+1。
type UserBriefReader interface {
	// GetBriefs 返回 id → 摘要。不存在的 id 不出现在结果里（调用方按缺失处理，
	// 绝不伪造一个空账号——那会把"用户已删除"显示成"账号为空串"）。
	GetBriefs(ctx context.Context, ids []uint64) (map[uint64]UserBrief, error)
}

// AdminProvisionStatus 是账单的「开通状态」投影（AdminInvoice.provision_status）。
//
// 它**不是**账单状态：账单只管钱，开通是履约侧的事实。这里按
// `billing_invoices.fulfillment_pending` 与 `provisioning_service_provision_attempts`
// 的最近一次尝试推导，推导不出来就是 `none`（绝不猜 succeeded）。
type AdminProvisionStatus string

const (
	// ProvisionStatusNone 没有履约事实可依据（未挂服务实例，或从未尝试）
	ProvisionStatusNone AdminProvisionStatus = "none"
	// ProvisionStatusPending 已付款但开通未完成
	ProvisionStatusPending AdminProvisionStatus = "pending"
	// ProvisionStatusSucceeded 最近一次开通尝试成功
	ProvisionStatusSucceeded AdminProvisionStatus = "succeeded"
	// ProvisionStatusFailed 最近一次开通尝试失败
	ProvisionStatusFailed AdminProvisionStatus = "failed"
)

// Valid 报告开通状态是否合法。
func (s AdminProvisionStatus) Valid() bool {
	switch s {
	case ProvisionStatusNone, ProvisionStatusPending, ProvisionStatusSucceeded, ProvisionStatusFailed:
		return true
	}
	return false
}

// ─────────────────────────────────────────────────────────────
// 管理端读模型
// ─────────────────────────────────────────────────────────────

// AdminOrderRecord 是管理端订单行（订单 + 旧库 remark）。
//
// 嵌入 `Order` 而不是复制字段：副本会在 `Order` 新增字段时静默漏搬，
// 管理端与客户端看到的同一张订单就不一致了。
type AdminOrderRecord struct {
	Order
	// Remark 来自 `billing_orders.remark`（域模型 Order 不携带该列）
	Remark string
}

// AdminInvoiceRecord 是管理端账单行。
type AdminInvoiceRecord struct {
	Invoice
	// ServiceID 来自 `billing_invoices.service_id`（域模型 Invoice 不携带该列）。
	// 用于推导开通状态，也用于把红字账单挂回实例账单页签。
	ServiceID *uint64
	// RequiresRefundReason 来自 `billing_invoices.requires_refund_note`
	// （运营认领/冲抵/清除时写下的处理依据）。
	RequiresRefundReason string
	// ProvisionStatus 由仓储/服务按履约事实推导后填入
	ProvisionStatus AdminProvisionStatus
}

// AdminRefundRecord 是账单下的退款单（`finance_refunds` 的只读投影）。
type AdminRefundRecord struct {
	ID          uint64
	InvoiceID   uint64
	AmountCents int64
	Status      string
	Reason      string
	CreatedAt   time.Time
}

// AdminInvoiceItemRecord 是账单明细行（`billing_invoice_items`）。
//
// 金额一律 int64 分。明细是账单的**构成项**（商品本体、配置项、附加项、
// 优惠行），与账单头部的 amount/discount 汇总口径对应。
type AdminInvoiceItemRecord struct {
	ID                  uint64
	ItemName            string
	ItemType            string
	Quantity            uint32
	UnitPriceCents      int64
	DiscountAmountCents int64
	LineAmountCents     int64
}

// AdminInvoicePaymentRecord 是账单关联的支付记录（`billing_payments`）。
//
// 只投影展示需要的列：网关快照、金额、状态、流水号与时间。
// `plugin_*` 为空表示该笔支付没有走第三方插件（余额支付等）。
type AdminInvoicePaymentRecord struct {
	ID             uint64
	PaymentNo      string
	GatewayKey     string
	PluginKey      string
	PluginName     string
	PaymentType    string
	OptionName     string
	AmountCents    int64
	Status         string
	GatewayTradeNo string
	PaidAt         *time.Time
	CreatedAt      time.Time
}

// 排序键。**只允许这两列**：`sort` 参数直接进 ORDER BY 的话就是注入面。
const (
	// AdminSortByCreatedAt 按创建时间排序
	AdminSortByCreatedAt = "created_at"
	// AdminSortByID 按主键排序（与自增顺序一致）
	AdminSortByID = "id"
)

// normalizeAdminSort 校验并归一排序键。
//
// 空值走默认（id 倒序：最新在前，与其它管理端列表一致）；
// 非法值返回 false，由 handler 转 422——**不静默回落**，
// 否则前端把 sort 字段拼错后会看到一份"看起来对"却顺序错误的数据。
func normalizeAdminSort(field string) (string, bool) {
	switch field {
	case "":
		return AdminSortByID, true
	case AdminSortByCreatedAt, AdminSortByID:
		return field, true
	default:
		return "", false
	}
}

// ─────────────────────────────────────────────────────────────
// 列表筛选条件
// ─────────────────────────────────────────────────────────────

// AdminOrderFilter 是管理端订单列表的筛选条件。
//
// 全部字段都是"可选"：nil 表示不筛。**不含 Limit/Offset**——
// 分页是服务层的事，和"筛什么"分开，避免调用方漏设分页参数时
// 悄悄退化成"全表最多 0 行"或"全表"。
type AdminOrderFilter struct {
	Status      *OrderStatus
	Type        *string
	UserID      *uint64
	Query       string
	CreatedFrom *time.Time
	CreatedTo   *time.Time
	SortBy      string
	SortDesc    bool
}

// AdminInvoiceFilter 是管理端账单列表的筛选条件。
type AdminInvoiceFilter struct {
	Status *InvoiceStatus
	Type   *string
	UserID *uint64
	// RequiresRefundState 按**状态机**筛，不按布尔 flag 筛。
	// flag 置 1 后永不复位（审计痕迹），按它筛会把已处理完的单调出来。
	RequiresRefundState *RequiresRefundState
	Query               string
	SortBy              string
	SortDesc            bool
}

// ─────────────────────────────────────────────────────────────
// 仓储契约
// ─────────────────────────────────────────────────────────────

// AdminOrderRepository 是管理端订单查询的持久化契约。
type AdminOrderRepository interface {
	ListAdmin(ctx context.Context, f *AdminOrderFilter, limit, offset int32) ([]AdminOrderRecord, error)
	CountAdmin(ctx context.Context, f *AdminOrderFilter) (int64, error)
	// GetAdmin 读单张订单；不存在返回 `ErrOrderNotFound`。
	GetAdmin(ctx context.Context, id uint64) (*AdminOrderRecord, error)
}

// AdminInvoiceRepository 是管理端账单查询与退款标记写的持久化契约。
type AdminInvoiceRepository interface {
	ListAdmin(ctx context.Context, f *AdminInvoiceFilter, limit, offset int32) ([]AdminInvoiceRecord, error)
	CountAdmin(ctx context.Context, f *AdminInvoiceFilter) (int64, error)
	// GetAdmin 读单张账单；不存在返回 `ErrInvoiceNotFound`。
	GetAdmin(ctx context.Context, id uint64) (*AdminInvoiceRecord, error)
	// ListRefunds 返回账单下的退款单（主键倒序）。
	ListRefunds(ctx context.Context, invoiceID uint64) ([]AdminRefundRecord, error)
	// ListItems 返回账单明细行（按 ID 升序，即录入顺序）。
	//
	// 空结果返回空切片而不是 nil：详情页直接 `v-for`，null 会让模板分支抛错。
	ListItems(ctx context.Context, invoiceID uint64) ([]AdminInvoiceItemRecord, error)
	// ListPayments 返回账单关联的支付记录（主键升序，即支付先后）。
	ListPayments(ctx context.Context, invoiceID uint64) ([]AdminInvoicePaymentRecord, error)
	// ProvisionStatuses 批量返回服务实例的最近一次开通尝试结果。
	// 没有尝试记录的服务不出现在结果里。
	ProvisionStatuses(ctx context.Context, serviceIDs []uint64) (map[uint64]AdminProvisionStatus, error)
}

// ErrRedLetterExists 表示原账单已有有效红字账单。
//
// 同原单**至多一张**红字：多张会让"冲正了多少"无法从单据本身判定，
// 也会让对账把同一笔冲抵算两次。
var ErrRedLetterExists = errors.New("billing: 原账单已有有效红字账单")

// ErrInvoiceNotReversible 表示账单当前状态/类型不允许冲正。
//
// 适配器在行锁内复核时用它包装冲突原因：锁内事实优先于服务层预读的快照
// （预读到写之间原单可能已被退款或已被别人冲正）。
var ErrInvoiceNotReversible = errors.New("billing: 账单不允许冲正")

// ManualReversalMeta 是红字冲正的处理依据（不进金额计算，只进审计与快照）。
type ManualReversalMeta struct {
	Reason     string
	ReviewerID uint64
	OperatorID uint64
}

// AdminReversalRepository 是红字冲正与退款标记清除的持久化契约。
type AdminReversalRepository interface {
	// InsertManualReversal 在同一事务内完成：
	//
	//	原单行锁 → 状态/类型复核 → 同原单红字复查 → 写入负数红字账单
	//
	// 返回落库后的红字账单（ID 已回填）；已有红字时返回 `ErrRedLetterExists`。
	InsertManualReversal(ctx context.Context, rev *Invoice, meta *ManualReversalMeta) (*Invoice, error)
	// ClearRefundRequirement 以 CAS 把 `requires_refund_state` 从 from 之一
	// 推进到 `cleared`，并写入处理依据。返回受影响行数（0 = 状态已变）。
	ClearRefundRequirement(ctx context.Context, invoiceID uint64, from []RequiresRefundState, note string) (int64, error)
}

// InvoiceLookup 是退款路径需要的账单只读能力（`*InvoiceService` 满足）。
type InvoiceLookup interface {
	Get(ctx context.Context, id uint64) (*Invoice, error)
	ListByOrder(ctx context.Context, orderID uint64) ([]Invoice, error)
}

// 编译期断言：现有服务满足本文件的消费面。
var _ InvoiceLookup = (*InvoiceService)(nil)

// OrderLookup 是订单只读能力（`*OrderService` 满足）。
type OrderLookup interface {
	Get(ctx context.Context, id uint64) (*Order, error)
}

// 编译期断言。
var _ OrderLookup = (*OrderService)(nil)

// ─────────────────────────────────────────────────────────────
// 查询服务
// ─────────────────────────────────────────────────────────────

// AdminOrderQueryService 是管理端订单查询用例。
type AdminOrderQueryService struct {
	repo  AdminOrderRepository
	users UserBriefReader
}

// NewAdminOrderQueryService 构造。
//
// users **不得为 nil**：列表要展示账号，缺失时应启动失败而不是
// 悄悄返回一份"没有用户信息"的列表（运营会以为数据丢了）。
func NewAdminOrderQueryService(repo AdminOrderRepository, users UserBriefReader) (*AdminOrderQueryService, error) {
	if repo == nil {
		return nil, errors.New("billing: AdminOrderRepository 不能为 nil")
	}
	if users == nil {
		return nil, errors.New("billing: UserBriefReader 不能为 nil（列表需要展示会员摘要）")
	}
	return &AdminOrderQueryService{repo: repo, users: users}, nil
}

// AdminOrderView 是订单 + 会员摘要的组合视图。
type AdminOrderView struct {
	Record AdminOrderRecord
	User   *UserBrief
}

// List 分页列订单。
func (s *AdminOrderQueryService) List(ctx context.Context, f *AdminOrderFilter, page, size int32) (*Page[AdminOrderView], error) {
	if f == nil {
		return nil, errors.New("billing: 订单筛选条件不能为 nil")
	}
	sortBy, ok := normalizeAdminSort(f.SortBy)
	if !ok {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "不支持按 %s 排序", f.SortBy).
			WithFields(errs.FieldError{Field: "sort", Message: "不支持的排序字段: " + f.SortBy})
	}
	f.SortBy = sortBy

	page, size = normalizePaging(page, size)
	total, err := s.repo.CountAdmin(ctx, f)
	if err != nil {
		return nil, fmt.Errorf("billing: 统计订单数失败: %w", err)
	}
	out := &Page[AdminOrderView]{Data: []AdminOrderView{}, Meta: metaFor(page, size, 0)}
	if total == 0 {
		out.Meta = metaFor(page, size, total)
		return out, nil
	}

	rows, err := s.repo.ListAdmin(ctx, f, size, (page-1)*size)
	if err != nil {
		return nil, fmt.Errorf("billing: 查询订单失败: %w", err)
	}
	items, err := s.attachUsers(ctx, rows)
	if err != nil {
		return nil, err
	}
	out.Data = items
	out.Meta = metaFor(page, size, total)
	return out, nil
}

// Get 读单张订单（含会员摘要）。
func (s *AdminOrderQueryService) Get(ctx context.Context, id uint64) (*AdminOrderView, error) {
	if id == 0 {
		return nil, errs.New(errs.CodeBILOrderStatusInvalid, "订单 ID 不能为 0")
	}
	// 主键读是 `AdminOrderRepository` 的必需方法，不是可选扩展：
	// 用列表 + 主键筛选去模拟详情会强制调用方接受一份"最多 1 条"的语义，
	// 而且详情与列表的列集一旦分叉就会静默漂移。
	rec, err := s.repo.GetAdmin(ctx, id)
	if err != nil {
		return nil, err
	}
	views, err := s.attachUsers(ctx, []AdminOrderRecord{*rec})
	if err != nil {
		return nil, err
	}
	if len(views) != 1 {
		return nil, errs.New(errs.CodePLTInternal, "billing: 订单视图组装结果数量异常")
	}
	return &views[0], nil
}

// attachUsers 为一批订单补上会员摘要。
func (s *AdminOrderQueryService) attachUsers(ctx context.Context, rows []AdminOrderRecord) ([]AdminOrderView, error) {
	return attachUserBriefs(ctx, s.users, rows,
		func(r AdminOrderRecord) uint64 { return r.UserID },
		func(r AdminOrderRecord, b *UserBrief) AdminOrderView {
			return AdminOrderView{Record: r, User: b}
		})
}

// attachUserBriefs 是订单/账单列表共用的「补会员摘要」骨架。
//
// 两处的逻辑（去重取 ID → 批量查询 → 逐行挂载）完全一致，
// 各写一遍会带来「一处加了去重、另一处忘了」的漂移，
// 而 N+1 查询与重复 ID 索引正是这类列表最容易踩的两个坑。
//
// **去重是必要的**：同一用户在一页里有多个订单/账单很常见，
// 不去重会让 IN 列表膨胀、并让数据库对同一行扫多次。
// **缺失的 ID 不伪造**：`GetBriefs` 不返回的 id 保持 `User=nil`，
// 前端据此显示「用户已注销」；伪造一个空账号会让它看起来像数据丢了。
func attachUserBriefs[T any, V any](
	ctx context.Context,
	users UserBriefReader,
	rows []T,
	userID func(T) uint64,
	build func(T, *UserBrief) V,
) ([]V, error) {
	ids := make([]uint64, 0, len(rows))
	seen := make(map[uint64]struct{}, len(rows))
	for _, row := range rows {
		uid := userID(row)
		if uid == 0 {
			continue
		}
		if _, ok := seen[uid]; ok {
			continue
		}
		seen[uid] = struct{}{}
		ids = append(ids, uid)
	}
	briefs, err := users.GetBriefs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("billing: 读取会员摘要失败: %w", err)
	}
	views := make([]V, len(rows))
	for i, row := range rows {
		var brief *UserBrief
		if b, ok := briefs[userID(row)]; ok {
			cp := b
			brief = &cp
		}
		views[i] = build(row, brief)
	}
	return views, nil
}

// AdminInvoiceQueryService 是管理端账单查询用例。
type AdminInvoiceQueryService struct {
	repo  AdminInvoiceRepository
	users UserBriefReader
}

// NewAdminInvoiceQueryService 构造。
func NewAdminInvoiceQueryService(repo AdminInvoiceRepository, users UserBriefReader) (*AdminInvoiceQueryService, error) {
	if repo == nil {
		return nil, errors.New("billing: AdminInvoiceRepository 不能为 nil")
	}
	if users == nil {
		return nil, errors.New("billing: UserBriefReader 不能为 nil（列表需要展示会员摘要）")
	}
	return &AdminInvoiceQueryService{repo: repo, users: users}, nil
}

// AdminInvoiceView 是账单 + 会员摘要（+ 详情才有的退款列表）的组合视图。
type AdminInvoiceView struct {
	Record   AdminInvoiceRecord
	User     *UserBrief
	Refunds  []AdminRefundRecord
	Items    []AdminInvoiceItemRecord
	Payments []AdminInvoicePaymentRecord
}

// List 分页列账单。
func (s *AdminInvoiceQueryService) List(ctx context.Context, f *AdminInvoiceFilter, page, size int32) (*Page[AdminInvoiceView], error) {
	if f == nil {
		return nil, errors.New("billing: 账单筛选条件不能为 nil")
	}
	sortBy, ok := normalizeAdminSort(f.SortBy)
	if !ok {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "不支持按 %s 排序", f.SortBy).
			WithFields(errs.FieldError{Field: "sort", Message: "不支持的排序字段: " + f.SortBy})
	}
	f.SortBy = sortBy

	page, size = normalizePaging(page, size)
	total, err := s.repo.CountAdmin(ctx, f)
	if err != nil {
		return nil, fmt.Errorf("billing: 统计账单数失败: %w", err)
	}
	out := &Page[AdminInvoiceView]{Data: []AdminInvoiceView{}, Meta: metaFor(page, size, total)}
	if total == 0 {
		return out, nil
	}

	rows, err := s.repo.ListAdmin(ctx, f, size, (page-1)*size)
	if err != nil {
		return nil, fmt.Errorf("billing: 查询账单失败: %w", err)
	}
	if perr := s.fillProvisionStatuses(ctx, rows); perr != nil {
		return nil, perr
	}
	views, err := s.attachUsers(ctx, rows)
	if err != nil {
		return nil, err
	}
	out.Data = views
	return out, nil
}

// Get 读单张账单（含会员摘要与退款列表）。
func (s *AdminInvoiceQueryService) Get(ctx context.Context, id uint64) (*AdminInvoiceView, error) {
	if id == 0 {
		return nil, errs.New(errs.CodeBILInvoiceStatusInvalid, "账单 ID 不能为 0")
	}
	rec, err := s.repo.GetAdmin(ctx, id)
	if err != nil {
		return nil, err
	}
	rows := []AdminInvoiceRecord{*rec}
	if perr := s.fillProvisionStatuses(ctx, rows); perr != nil {
		return nil, perr
	}
	views, err := s.attachUsers(ctx, rows)
	if err != nil {
		return nil, err
	}
	refunds, err := s.repo.ListRefunds(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("billing: 查询账单退款记录失败: %w", err)
	}
	if refunds == nil {
		refunds = []AdminRefundRecord{}
	}
	views[0].Refunds = refunds

	// 明细与支付记录只在**详情**读取：列表页逐条查会让 N 条账单变成 2N 次查询。
	items, err := s.repo.ListItems(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("billing: 查询账单明细失败: %w", err)
	}
	if items == nil {
		items = []AdminInvoiceItemRecord{}
	}
	views[0].Items = items

	payments, err := s.repo.ListPayments(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("billing: 查询账单支付记录失败: %w", err)
	}
	if payments == nil {
		payments = []AdminInvoicePaymentRecord{}
	}
	views[0].Payments = payments

	return &views[0], nil
}

// attachUsers 为一批账单补上会员摘要。
func (s *AdminInvoiceQueryService) attachUsers(ctx context.Context, rows []AdminInvoiceRecord) ([]AdminInvoiceView, error) {
	return attachUserBriefs(ctx, s.users, rows,
		func(r AdminInvoiceRecord) uint64 { return r.UserID },
		func(r AdminInvoiceRecord, b *UserBrief) AdminInvoiceView {
			return AdminInvoiceView{Record: r, User: b}
		})
}

// fillProvisionStatuses 为一批账单推导开通状态（就地修改）。
//
// 规则（顺序即优先级）：
//  1. `fulfillment_pending=1` → pending（钱已收、开通未完成，这是最需要运营看到的事实）
//  2. 没挂服务实例 → none
//  3. 有尝试记录 → 最近一次结果（success→succeeded / failed→failed / 其它→pending）
//  4. 什么都没有 → none
func (s *AdminInvoiceQueryService) fillProvisionStatuses(ctx context.Context, rows []AdminInvoiceRecord) error {
	serviceIDs := make([]uint64, 0, len(rows))
	seen := make(map[uint64]struct{}, len(rows))
	for i := range rows {
		if rows[i].ServiceID == nil {
			continue
		}
		sid := *rows[i].ServiceID
		if sid == 0 {
			continue
		}
		if _, ok := seen[sid]; ok {
			continue
		}
		seen[sid] = struct{}{}
		serviceIDs = append(serviceIDs, sid)
	}

	var attempts map[uint64]AdminProvisionStatus
	if len(serviceIDs) > 0 {
		var err error
		attempts, err = s.repo.ProvisionStatuses(ctx, serviceIDs)
		if err != nil {
			return fmt.Errorf("billing: 读取开通尝试失败: %w", err)
		}
	}

	for i := range rows {
		switch {
		case rows[i].FulfillmentPending:
			rows[i].ProvisionStatus = ProvisionStatusPending
		case rows[i].ServiceID == nil:
			rows[i].ProvisionStatus = ProvisionStatusNone
		case attempts[*rows[i].ServiceID] != "":
			rows[i].ProvisionStatus = attempts[*rows[i].ServiceID]
		default:
			rows[i].ProvisionStatus = ProvisionStatusNone
		}
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 退款（管理端）
// ─────────────────────────────────────────────────────────────

// 允许退款的账单类型（正向白名单，不是黑名单）。
//
// 与旧 `InvoiceRefundService::isInvoiceRefundToBalanceAllowed` 同源：
// 只有真实购买类账单存在"钱付出去了"的资金流出，退回余额才是等额返还。
// recharge（充值到账即加余额）、manual（系统外凭证）、deduction（平台划扣）、
// referral_credit（返利入账）都没有对应的资金流出，退到余额等于凭空造钱。
var refundableInvoiceTypes = map[string]bool{
	"new":     true,
	"renew":   true,
	"upgrade": true,
}

// InvoiceTypeRedLetter 是红字账单的类型（`ck_invoice_type` 的允许值之一）。
//
// 导出是因为适配器也要用它作校验（`rev.Type != billing.InvoiceTypeRedLetter`），
// 且它同时出现在 DB 约束（红字单必须挂原单）、服务校验（红字单不能再冲正）
// 与插入语句三处——拼错一处就会绕过对应检查。
const InvoiceTypeRedLetter = "refund"

// AdminRefundClaim 是管理端发起退款的入参（两条路由共用）。
type AdminRefundClaim struct {
	AmountCents int64
	Reason      string
	// ReviewerID 是第二位复核人（0 = 未提供）。提供时必须与操作人不同。
	ReviewerID uint64
	// RevokeEntitlements 是请求体原值（nil = 未提供，按默认 true 处理）。
	RevokeEntitlements *bool
	// NoRevokeJustification 是"不回收权益"的说明。本版本仍拒绝，
	// 保留字段是为了在错误信息里如实告诉调用方缺什么。
	NoRevokeJustification string
	IdempotencyKey        string
	OperatorID            uint64
}

// 退款原因长度（与 CreateRefundRequest 的 minLength/maxLength 一致）。
const (
	adminRefundReasonMinLen = 5
	adminRefundReasonMaxLen = 500
)

// AdminRefundService 是管理端退款用例。
//
// 它复用 `billing.Refunder`（即 `RefundService`）——**不另写一条入账通道**：
// 退款必须走唯一通道，否则"钱确实花过又退回"与"从未花过"在账上无法区分，
// 权益回收、幂等键、账单锁也会被绕开。
type AdminRefundService struct {
	invoices InvoiceLookup
	orders   OrderLookup
	refunds  Refunder
	auditor  Auditor
}

// NewAdminRefundService 构造。四个依赖都拒绝 nil（fail-closed）。
func NewAdminRefundService(invoices InvoiceLookup, orders OrderLookup, refunds Refunder, auditor Auditor) (*AdminRefundService, error) {
	if invoices == nil {
		return nil, errors.New("billing: InvoiceLookup 不能为 nil")
	}
	if orders == nil {
		return nil, errors.New("billing: OrderLookup 不能为 nil")
	}
	if refunds == nil {
		return nil, errors.New("billing: Refunder 不能为 nil（退款必须走唯一入账通道）")
	}
	if auditor == nil {
		return nil, errors.New("billing: Auditor 不能为 nil（退款必须有审计痕迹）")
	}
	return &AdminRefundService{
		invoices: invoices, orders: orders, refunds: refunds, auditor: auditor,
	}, nil
}

// RefundInvoice 对单张账单发起**整单**退款。
func (s *AdminRefundService) RefundInvoice(ctx context.Context, invoiceID uint64, claim *AdminRefundClaim) (*RefundRecord, error) {
	if invoiceID == 0 {
		return nil, errs.New(errs.CodeBILInvoiceStatusInvalid, "退款必须指明账单")
	}
	inv, err := s.invoices.Get(ctx, invoiceID)
	if err != nil {
		return nil, err
	}
	return s.refundLocked(ctx, inv, claim)
}

// RefundOrder 对订单发起退款：先解析出该订单的可退账单，再走同一条退款通道。
//
// 一个订单可能有多张账单（首付 + 补差）。这里选**主键最大且仍有可退额**的
// 已付账单：与"最新一笔结算凭证"一致。找不到就 409，而不是猜一张去退。
func (s *AdminRefundService) RefundOrder(ctx context.Context, orderID uint64, claim *AdminRefundClaim) (*RefundRecord, error) {
	if orderID == 0 {
		return nil, errs.New(errs.CodeBILOrderStatusInvalid, "退款必须指明订单")
	}
	if _, err := s.orders.Get(ctx, orderID); err != nil {
		return nil, err
	}
	invs, err := s.invoices.ListByOrder(ctx, orderID)
	if err != nil {
		return nil, fmt.Errorf("billing: 查询订单账单失败: %w", err)
	}
	var target *Invoice
	for i := range invs {
		inv := &invs[i]
		if inv.Status != InvoicePaid {
			continue
		}
		if inv.PaidCents-inv.RefundCents <= 0 {
			continue
		}
		if target == nil || inv.ID > target.ID {
			target = inv
		}
	}
	if target == nil {
		return nil, errs.Newf(errs.CodeBILOrderStatusInvalid,
			"订单 %d 没有可退款的已付账单（可能需要按账单退款，或账单已全额退完）", orderID)
	}
	return s.refundLocked(ctx, target, claim)
}

// refundLocked 执行退款前的全部校验，然后交给 RefundService。
func (s *AdminRefundService) refundLocked(ctx context.Context, inv *Invoice, claim *AdminRefundClaim) (*RefundRecord, error) {
	if claim == nil {
		return nil, errors.New("billing: 退款入参不能为 nil")
	}
	if claim.OperatorID == 0 {
		return nil, errs.New(errs.CodeIDNForbidden, "退款必须记录操作人")
	}
	if err := validateAdminRefundClaim(claim); err != nil {
		return nil, err
	}
	if err := assertRefundableInvoice(inv); err != nil {
		return nil, err
	}

	// 剩余可退 = 已付 - 已退。用减法而不是"已退 + 本次"比较：
	// 两个接近 MaxInt64 的值相加会回绕成负数。
	remaining := inv.PaidCents - inv.RefundCents
	if remaining <= 0 {
		return nil, errs.Newf(errs.CodeBILInvoiceStatusInvalid,
			"账单 %s 无可退金额（已付 %d 分，已退 %d 分）", inv.InvoiceNo, inv.PaidCents, inv.RefundCents)
	}
	if claim.AmountCents != remaining {
		return nil, errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
			"当前仅支持整单退款：本次金额 %d 必须等于剩余可退 %d（唯一会累加 refund_cents 的写入点同时把账单置为 refunded，部分退款会锁死剩余额度）",
			claim.AmountCents, remaining)
	}

	clear, from := refundStateClearPlan(inv.RequiresRefundState)
	rec, err := s.refunds.Create(ctx, &RefundRequest{
		InvoiceID:                inv.ID,
		AmountCents:              claim.AmountCents,
		Reason:                   claim.Reason,
		OperatorID:               claim.OperatorID,
		IdempotencyKey:           claim.IdempotencyKey,
		RefundableCents:          remaining,
		ClearRequiresRefundState: clear,
		StateFrom:                from,
		MarkInvoiceRefunded:      true,
	})
	if err != nil {
		return nil, err
	}

	// 审计放在退款落库之后：钱已经动了，审计失败必须让人看到（需人工补录），
	// 但不能反过来因为审计失败就否认"已退款"这一事实。
	detail := fmt.Sprintf(
		"refund_id=%d invoice_no=%s amount_cents=%d operator=%d reviewer=%d reason=%s",
		rec.ID, inv.InvoiceNo, claim.AmountCents, claim.OperatorID, claim.ReviewerID, claim.Reason)
	if aerr := s.auditor.Record(ctx, "billing.admin.refund", "invoice", inv.ID, detail); aerr != nil {
		return rec, errs.New(errs.CodePLTInternal,
			"退款单已落库，但审计写入失败，需人工补录").WithCause(aerr)
	}
	return rec, nil
}

// validateAdminRefundClaim 校验与账单无关的入参。
func validateAdminRefundClaim(claim *AdminRefundClaim) error {
	if claim.AmountCents <= 0 {
		return errs.New(errs.CodeBILPaymentAmountOutOfRange, "退款金额必须大于 0")
	}
	reason := strings.TrimSpace(claim.Reason)
	if len(reason) < adminRefundReasonMinLen || len(reason) > adminRefundReasonMaxLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"退款原因长度必须在 %d..%d 之间", adminRefundReasonMinLen, adminRefundReasonMaxLen).
			WithFields(errs.FieldError{Field: "reason", Message: "长度不合法"})
	}
	claim.Reason = reason
	if claim.ReviewerID != 0 && claim.ReviewerID == claim.OperatorID {
		return errs.New(errs.CodePLTValidationFailed, "复核人不得与操作人相同").
			WithFields(errs.FieldError{Field: "reviewer_id", Message: "不得与操作人相同"})
	}
	// fail-closed：本版本没有"高危权限"判定设施，无法证明调用方有权关闭权益回收。
	// 明确拒绝而不是静默改写为 true——后者会让调用方以为自己的要求被执行了。
	if claim.RevokeEntitlements != nil && !*claim.RevokeEntitlements {
		msg := "本版本不支持关闭权益回收（退款必须回收该账单授予的权益）"
		if claim.NoRevokeJustification != "" {
			msg += "；no_revoke_justification 已收到，但高危权限判定尚未实现，仍拒绝"
		}
		return errs.New(errs.CodePLTValidationFailed, msg).
			WithFields(errs.FieldError{Field: "revoke_entitlements", Message: msg})
	}
	return nil
}

// assertRefundableInvoice 校验账单本身是否允许退款。
func assertRefundableInvoice(inv *Invoice) error {
	switch inv.Status {
	case InvoicePaid:
		// 正常路径
	case InvoiceUnpaid:
		return errs.Newf(errs.CodeBILInvoiceStatusInvalid, "账单 %s 尚未支付，不能退款", inv.InvoiceNo)
	case InvoiceCancelled:
		return errs.Newf(errs.CodeBILInvoiceStatusInvalid, "账单 %s 已取消，不能退款", inv.InvoiceNo)
	case InvoiceRefunded:
		return errs.Newf(errs.CodeBILInvoiceStatusInvalid, "账单 %s 已是 refunded 状态，不能再次退款", inv.InvoiceNo)
	default:
		return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
			"账单 %s 状态为 %s，只有已支付的账单可退款", inv.InvoiceNo, inv.Status)
	}
	if !refundableInvoiceTypes[inv.Type] {
		return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
			"账单 %s 类型为 %s，只有新购/续费/附加配置可退回余额（充值/补录/扣款/返利没有对应的资金流出）",
			inv.InvoiceNo, inv.Type)
	}
	return nil
}

// refundStateClearPlan 决定退款时要不要顺带清 `requires_refund_state`。
//
// `flag`（requires_refund）永不复位，是审计痕迹；当前状态才是权威。
// 只有 flagged / in_progress 需要推进到 resolved（退款成功）。
// 已经是 resolved/offset/cleared 的不能再 CAS（否则会覆盖别人的处理结果），
// `none` 表示从未打标，不需要处理。
func refundStateClearPlan(state RequiresRefundState) (clear bool, from RequiresRefundState) {
	switch state {
	case RefundStateFlagged:
		return true, RefundStateFlagged
	case RefundStateInProgress:
		return true, RefundStateInProgress
	case RefundStateNone, RefundStateResolved, RefundStateOffset, RefundStateCleared:
		return false, ""
	default:
		return false, ""
	}
}

// ─────────────────────────────────────────────────────────────
// 手工冲正（红字账单）
// ─────────────────────────────────────────────────────────────

// 冲正原因长度（与 spec 的 minLength/maxLength 一致）。
const (
	manualReversalReasonMinLen = 10
	manualReversalReasonMaxLen = 500
)

// ManualReversalInput 是手工冲正入参。
type ManualReversalInput struct {
	InvoiceID   uint64
	AmountCents int64
	Reason      string
	ReviewerID  uint64
	OperatorID  uint64
}

// AdminReversalService 是手工冲正用例（生成负数红字账单）。
//
// **只记账，不动钱**：不触碰原单、不删行、不动余额与台账（spec 明确口径）。
// 需要把钱退回余额时走退款端点；冲正只用于"账面纠错"。
type AdminReversalService struct {
	invoices InvoiceLookup
	repo     AdminReversalRepository
	auditor  Auditor
	clock    func() time.Time
}

// NewAdminReversalService 构造。
func NewAdminReversalService(invoices InvoiceLookup, repo AdminReversalRepository, auditor Auditor) (*AdminReversalService, error) {
	if invoices == nil {
		return nil, errors.New("billing: InvoiceLookup 不能为 nil")
	}
	if repo == nil {
		return nil, errors.New("billing: AdminReversalRepository 不能为 nil")
	}
	if auditor == nil {
		return nil, errors.New("billing: Auditor 不能为 nil（冲正必须有审计痕迹）")
	}
	return &AdminReversalService{invoices: invoices, repo: repo, auditor: auditor, clock: time.Now}, nil
}

// Reverse 生成红字账单。
func (s *AdminReversalService) Reverse(ctx context.Context, in *ManualReversalInput) (*Invoice, error) {
	if in == nil {
		return nil, errors.New("billing: 冲正入参不能为 nil")
	}
	if in.InvoiceID == 0 {
		return nil, errs.New(errs.CodeBILInvoiceStatusInvalid, "冲正必须指明原账单")
	}
	if in.OperatorID == 0 {
		return nil, errs.New(errs.CodeIDNForbidden, "冲正必须记录操作人")
	}
	if in.ReviewerID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "冲正必须指定第二位复核人").
			WithFields(errs.FieldError{Field: "reviewer_id", Message: "不能为空"})
	}
	if in.ReviewerID == in.OperatorID {
		return nil, errs.New(errs.CodePLTValidationFailed, "复核人不得与操作人相同").
			WithFields(errs.FieldError{Field: "reviewer_id", Message: "不得与操作人相同"})
	}
	reason := strings.TrimSpace(in.Reason)
	if len(reason) < manualReversalReasonMinLen || len(reason) > manualReversalReasonMaxLen {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"冲正原因长度必须在 %d..%d 之间", manualReversalReasonMinLen, manualReversalReasonMaxLen).
			WithFields(errs.FieldError{Field: "reason", Message: "长度不合法"})
	}
	if in.AmountCents <= 0 {
		return nil, errs.New(errs.CodeBILPaymentAmountOutOfRange, "冲正金额必须大于 0（落库为负数）")
	}

	orig, err := s.invoices.Get(ctx, in.InvoiceID)
	if err != nil {
		return nil, err
	}
	if orig.Status != InvoicePaid {
		return nil, errs.Newf(errs.CodeBILInvoiceStatusInvalid,
			"账单 %s 状态为 %s，只有已支付的账单可冲正", orig.InvoiceNo, orig.Status)
	}
	if orig.Type == InvoiceTypeRedLetter {
		return nil, errs.Newf(errs.CodeBILInvoiceStatusInvalid,
			"账单 %s 本身是红字账单，不能再冲正", orig.InvoiceNo)
	}
	if in.AmountCents > orig.PaidCents {
		return nil, errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
			"冲正金额 %d 超过原单入账金额 %d", in.AmountCents, orig.PaidCents)
	}

	now := s.clock().UTC()
	// 红字账单用负数金额：`ck_invoice_amounts` 只允许 type='refund' 的
	// payable_cents <= 0，其余类型必须 >= 0。因此这里必须同时把
	// amount / payable / paid 写成负数（恒等式 payable = amount - 0 - 0 成立）。
	neg := -in.AmountCents
	rev := &Invoice{
		InvoiceNo:           newInvoiceNo(now, orig.UserID),
		UserID:              orig.UserID,
		OriginInvoiceID:     &orig.ID,
		Type:                InvoiceTypeRedLetter,
		Status:              InvoicePaid,
		Currency:            orig.Currency,
		Quantity:            1,
		AmountCents:         neg,
		PayableCents:        neg,
		PaidCents:           neg,
		RequiresRefundState: RefundStateNone,
		PaidAt:              &now,
		CreatedAt:           now,
		UpdatedAt:           now,
	}

	created, err := s.repo.InsertManualReversal(ctx, rev, &ManualReversalMeta{
		Reason:     reason,
		ReviewerID: in.ReviewerID,
		OperatorID: in.OperatorID,
	})
	if err != nil {
		// spec 明确：同原单已有红字 → 409（不是 500，也不是 404）。
		if errors.Is(err, ErrRedLetterExists) {
			return nil, errs.Newf(errs.CodeBILInvoiceStatusInvalid,
				"账单 %s 已有有效红字账单（同原单至多一张冲正）", orig.InvoiceNo).WithCause(err)
		}
		// 锁内复核发现状态已变（预读到写之间被别人退款/冲正）→ 409。
		if errors.Is(err, ErrInvoiceNotReversible) {
			return nil, errs.Newf(errs.CodeBILInvoiceStatusInvalid,
				"账单 %s 在冲正过程中状态已变，请刷新后重试", orig.InvoiceNo).WithCause(err)
		}
		return nil, err
	}

	detail := fmt.Sprintf(
		"reversal_invoice_id=%d reversal_no=%s origin_invoice_no=%s amount_cents=%d operator=%d reviewer=%d reason=%s",
		created.ID, created.InvoiceNo, orig.InvoiceNo, in.AmountCents,
		in.OperatorID, in.ReviewerID, reason)
	if aerr := s.auditor.Record(ctx, "billing.invoice.manual_reversal", "invoice", orig.ID, detail); aerr != nil {
		return created, errs.New(errs.CodePLTInternal,
			"红字账单已生成，但审计写入失败，需人工补录").WithCause(aerr)
	}
	return created, nil
}

// ─────────────────────────────────────────────────────────────
// 退款标记清除（生命周期闭环）
// ─────────────────────────────────────────────────────────────

// RefundRequirementResolution 是清除标记的处理方式。
type RefundRequirementResolution string

const (
	// ResolutionRefunded 已退款到余额（要求当前状态 resolved）
	ResolutionRefunded RefundRequirementResolution = "refunded"
	// ResolutionOffsetByCreditNote 已用红字账单冲抵（要求当前状态 offset）
	ResolutionOffsetByCreditNote RefundRequirementResolution = "offset_by_credit_note"
	// ResolutionWrittenOff 人工核销（要求当前状态 flagged 或 in_progress）
	ResolutionWrittenOff RefundRequirementResolution = "written_off"
)

// Valid 报告处理方式是否合法。
func (r RefundRequirementResolution) Valid() bool {
	switch r {
	case ResolutionRefunded, ResolutionOffsetByCreditNote, ResolutionWrittenOff:
		return true
	}
	return false
}

// fromStates 返回该处理方式允许的前置状态。
//
// **必须与处理方式对应**：否则运营可以对着"还没退款"的账单声称"已退款"，
// 把 requires_refund_state 直接推到终态——这正是旧系统"标记永不复位"
// 反过来的另一种失真。
func (r RefundRequirementResolution) fromStates() []RequiresRefundState {
	switch r {
	case ResolutionRefunded:
		return []RequiresRefundState{RefundStateResolved}
	case ResolutionOffsetByCreditNote:
		return []RequiresRefundState{RefundStateOffset}
	case ResolutionWrittenOff:
		return []RequiresRefundState{RefundStateFlagged, RefundStateInProgress}
	default:
		return nil
	}
}

// 处理依据长度（与 spec 的 minLength/maxLength 一致）。
const (
	clearEvidenceMinLen = 10
	clearEvidenceMaxLen = 1000
)

// ClearRefundRequirementInput 是清除标记入参。
type ClearRefundRequirementInput struct {
	InvoiceID  uint64
	Resolution RefundRequirementResolution
	Evidence   string
	OperatorID uint64
}

// AdminRefundRequirementService 是退款标记清除用例。
type AdminRefundRequirementService struct {
	invoices InvoiceLookup
	repo     AdminReversalRepository
	auditor  Auditor
}

// NewAdminRefundRequirementService 构造。
func NewAdminRefundRequirementService(invoices InvoiceLookup, repo AdminReversalRepository, auditor Auditor) (*AdminRefundRequirementService, error) {
	if invoices == nil {
		return nil, errors.New("billing: InvoiceLookup 不能为 nil")
	}
	if repo == nil {
		return nil, errors.New("billing: AdminReversalRepository 不能为 nil")
	}
	if auditor == nil {
		return nil, errors.New("billing: Auditor 不能为 nil（清除标记必须有审计痕迹）")
	}
	return &AdminRefundRequirementService{invoices: invoices, repo: repo, auditor: auditor}, nil
}

// Clear 执行 `→ cleared`。
func (s *AdminRefundRequirementService) Clear(ctx context.Context, in *ClearRefundRequirementInput) error {
	if in == nil {
		return errors.New("billing: 清除入参不能为 nil")
	}
	if in.InvoiceID == 0 {
		return errs.New(errs.CodeBILInvoiceStatusInvalid, "必须指明账单")
	}
	if in.OperatorID == 0 {
		return errs.New(errs.CodeIDNForbidden, "清除标记必须记录操作人")
	}
	if !in.Resolution.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "不支持的 resolution: %q", in.Resolution).
			WithFields(errs.FieldError{Field: "resolution", Message: "取值不合法"})
	}
	evidence := strings.TrimSpace(in.Evidence)
	if len(evidence) < clearEvidenceMinLen || len(evidence) > clearEvidenceMaxLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"处理依据长度必须在 %d..%d 之间", clearEvidenceMinLen, clearEvidenceMaxLen).
			WithFields(errs.FieldError{Field: "evidence", Message: "长度不合法"})
	}

	// 先读一次账单：既做存在性判断（404），也把"当前状态是否允许"的
	// 冲突提前到写之前——CAS 的 0 行无法区分"不存在"与"状态不对"。
	inv, err := s.invoices.Get(ctx, in.InvoiceID)
	if err != nil {
		return err
	}
	from := in.Resolution.fromStates()
	allowed := false
	for _, st := range from {
		if inv.RequiresRefundState == st {
			allowed = true
			break
		}
	}
	if !allowed {
		return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
			"账单 %s 当前 requires_refund_state=%s，不能以 %s 清除（需先完成对应处理）",
			inv.InvoiceNo, inv.RequiresRefundState, in.Resolution)
	}

	note := fmt.Sprintf("%s: %s（operator %d）", in.Resolution, evidence, in.OperatorID)
	affected, err := s.repo.ClearRefundRequirement(ctx, in.InvoiceID, from, note)
	if err != nil {
		return fmt.Errorf("billing: 清除退款标记失败: %w", err)
	}
	if affected == 0 {
		// 读到之后、写之前被别的运营改了状态。
		return errs.New(errs.CodeFINConcurrentModified,
			"账单退款标记已被其他操作修改，请刷新后重试")
	}

	detail := fmt.Sprintf("resolution=%s evidence=%s operator=%d", in.Resolution, evidence, in.OperatorID)
	if aerr := s.auditor.Record(ctx, "billing.invoice.refund_requirement_cleared", "invoice", in.InvoiceID, detail); aerr != nil {
		return errs.New(errs.CodePLTInternal,
			"标记已清除，但审计写入失败，需人工补录").WithCause(aerr)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// HTTP 适配层
// ─────────────────────────────────────────────────────────────

// AdminExtraDeps 是 AdminExtraHandler 的依赖。
//
// 全部非 nil：资金链路上缺任何一环都应启动失败，而不是运行时降级。
type AdminExtraDeps struct {
	Orders     *AdminOrderQueryService
	Invoices   *AdminInvoiceQueryService
	Refunds    *AdminRefundService
	Reversals  *AdminReversalService
	Clearance  *AdminRefundRequirementService
	ClaimsFrom func(context.Context) (*authz.Claims, bool)
}

// AdminExtraHandler 是管理端计费补全的 HTTP 处理器。
//
// 无内部可变状态，可并发共享。
type AdminExtraHandler struct {
	orders     *AdminOrderQueryService
	invoices   *AdminInvoiceQueryService
	refunds    *AdminRefundService
	reversals  *AdminReversalService
	clearance  *AdminRefundRequirementService
	claimsFrom func(context.Context) (*authz.Claims, bool)
}

// NewAdminExtraHandler 构造；任一依赖为 nil 即拒绝（fail-closed）。
func NewAdminExtraHandler(deps AdminExtraDeps) (*AdminExtraHandler, error) {
	if deps.Orders == nil {
		return nil, errors.New("billing: AdminExtraDeps.Orders 不能为 nil")
	}
	if deps.Invoices == nil {
		return nil, errors.New("billing: AdminExtraDeps.Invoices 不能为 nil")
	}
	if deps.Refunds == nil {
		return nil, errors.New("billing: AdminExtraDeps.Refunds 不能为 nil")
	}
	if deps.Reversals == nil {
		return nil, errors.New("billing: AdminExtraDeps.Reversals 不能为 nil")
	}
	if deps.Clearance == nil {
		return nil, errors.New("billing: AdminExtraDeps.Clearance 不能为 nil")
	}
	if deps.ClaimsFrom == nil {
		return nil, errors.New("billing: AdminExtraDeps.ClaimsFrom 不能为 nil（否则无法取当前操作人）")
	}
	return &AdminExtraHandler{
		orders:     deps.Orders,
		invoices:   deps.Invoices,
		refunds:    deps.Refunds,
		reversals:  deps.Reversals,
		clearance:  deps.Clearance,
		claimsFrom: deps.ClaimsFrom,
	}, nil
}

// ─────────────────────────────────────────────────────────────
// 路由挂载
// ─────────────────────────────────────────────────────────────

// MountAdminExtra 注册管理端计费补全路由（路径相对 /api/v1）。
//
// 装配层负责套 `requireAuth(manager, authz.TypAdmin)`，与既有 `MountAdmin` 一致；
// 本层不重复做认证（鉴权由中间件统一完成）。
//
// 只挂本文件实现的 7 条。既有 `MountAdmin` 的 4 条（requiring_refund /
// refund_claim / refund / offset）不在这里重复注册——chi 对同一
// pattern 重复注册会 panic。
//
// **不含退款标记清除**：那条走独立的 `MountAdminRefundRequirement`，理由见该方法。
func (h *AdminExtraHandler) MountAdminExtra(r chi.Router) {
	r.Get("/admin/billing/orders", h.listAdminOrders)
	r.Get("/admin/billing/orders/{id}", h.getAdminOrder)
	r.Post("/admin/billing/orders/{id}/refunds", h.createOrderRefund)
	r.Get("/admin/billing/invoices", h.listAdminInvoices)
	r.Get("/admin/billing/invoices/{id}", h.getAdminInvoice)
	r.Post("/admin/billing/invoices/{id}/refunds", h.createInvoiceRefund)
	r.Post("/admin/billing/invoices/{id}/manual_reversal", h.manualReversal)
}

// MountAdminRefundRequirement 注册退款标记清除路由（`adminClearRefundRequirement`）。
//
// # 为什么单独一个 Mount，而不是塞进 MountAdminExtra
//
// 与 ticket 的 `MountAdminReopen`、notification 的 `MountClientNoticeFeed`
// 同一先例：路由的「注册」必须与它在 `cmd/api/routes.go` 的 `apiRoutes`
// 表条目**同批**出现，否则 `verifyRouteTable` 在装配期 panic
// 「已注册但不在 apiRoutes 表中」——整个服务起不来。
//
// 本批的边界不允许改 `cmd/api/routes.go`。若把这条留在 `MountAdminExtra`，
// 协调者补表条目之前服务就已经起不来（而 `MountAdminExtra` 的另外七条
// **已在表中**，不能一起挪走）。拆开后协调者「先加表、再挂载」，中间无空窗。
//
// 接线顺序（协调者）：
//
//  1. `apiRoutes` 追加一条（domain=`billing`、wired=true）：
//     `DELETE /admin/billing/invoices/{id}/refund_requirement`
//  2. admin 路由组追加一次 `MountAdminRefundRequirement`
//     （`probeCovered` 也要同步）
//  3. spec 里 `adminClearRefundRequirement` 的 `x-implemented` 改为 true
func (h *AdminExtraHandler) MountAdminRefundRequirement(r chi.Router) {
	r.Delete("/admin/billing/invoices/{id}/refund_requirement", h.clearRefundRequirement)
}

// ─────────────────────────────────────────────────────────────
// 订单
// ─────────────────────────────────────────────────────────────

// listAdminOrders 处理 GET /admin/billing/orders。
func (h *AdminExtraHandler) listAdminOrders(w http.ResponseWriter, r *http.Request) {
	serveAdminExtraList(w, r,
		parseAdminOrderFilter,
		func(ctx context.Context, f *AdminOrderFilter, page, size int32) (*Page[AdminOrderView], error) {
			return h.orders.List(ctx, f, page, size)
		},
		newAdminOrderDTO)
}

// getAdminOrder 处理 GET /admin/billing/orders/{id}。
func (h *AdminExtraHandler) getAdminOrder(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	view, err := h.orders.Get(ctx, id)
	if err != nil {
		errs.WriteProblem(w, r, notFoundIf(err, ErrOrderNotFound, "订单不存在"))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAdminOrderDTO(view))
}

// createOrderRefund 处理 POST /admin/billing/orders/{id}/refunds。
//
// **必须带 Idempotency-Key**：退款是资金写操作。
// 权益回收无法关闭（见 AdminRefundService 的注释）；关闭请求一律 422。
func (h *AdminExtraHandler) createOrderRefund(w http.ResponseWriter, r *http.Request) {
	h.handleRefund(w, r, true)
}

// ─────────────────────────────────────────────────────────────
// 账单
// ─────────────────────────────────────────────────────────────

// listAdminInvoices 处理 GET /admin/billing/invoices。
func (h *AdminExtraHandler) listAdminInvoices(w http.ResponseWriter, r *http.Request) {
	serveAdminExtraList(w, r,
		parseAdminInvoiceFilter,
		func(ctx context.Context, f *AdminInvoiceFilter, page, size int32) (*Page[AdminInvoiceView], error) {
			return h.invoices.List(ctx, f, page, size)
		},
		newAdminInvoiceDTO)
}

// serveAdminExtraList 是订单/账单列表的共用骨架。
//
// 两端列表只在「筛选解析」「服务方法」「DTO 映射」上不同：分页解析、
// page 上界收敛、空切片归一与响应信封完全一致。各写一遍会在
// 「一处加了 page 上界、另一处忘了」时产生不同的溢出行为。
//
// 泛型参数：F 是筛选条件类型，V 是视图类型，D 是响应 DTO 类型。
func serveAdminExtraList[F any, V any, D any](
	w http.ResponseWriter,
	r *http.Request,
	parseFilter func(*http.Request, httpx.PageRequest) (*F, error),
	list func(context.Context, *F, int32, int32) (*Page[V], error),
	toDTO func(*V) D,
) {
	ctx := r.Context()
	preq, err := httpx.ParsePage(r, adminExtraDefaultPageSize, adminExtraSortFields)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	preq = clampPage(preq)
	page, size, err := pageParams(preq)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	filter, err := parseFilter(r, preq)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	result, err := list(ctx, filter, page, size)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items := make([]D, len(result.Data))
	for i := range result.Data {
		items[i] = toDTO(&result.Data[i])
	}
	httpx.WriteJSON(w, http.StatusOK,
		httpx.NewPage(preq, pageTotal(result.Meta.Total), items, r))
}

// getAdminInvoice 处理 GET /admin/billing/invoices/{id}。
func (h *AdminExtraHandler) getAdminInvoice(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	view, err := h.invoices.Get(ctx, id)
	if err != nil {
		errs.WriteProblem(w, r, notFoundIf(err, ErrInvoiceNotFound, "账单不存在"))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAdminInvoiceDTO(view))
}

// createInvoiceRefund 处理 POST /admin/billing/invoices/{id}/refunds。
func (h *AdminExtraHandler) createInvoiceRefund(w http.ResponseWriter, r *http.Request) {
	h.handleRefund(w, r, false)
}

// handleRefund 是两条退款路由的共用骨架。
//
// byOrder=false：`{id}` 是账单 ID；byOrder=true：`{id}` 是订单 ID。
func (h *AdminExtraHandler) handleRefund(w http.ResponseWriter, r *http.Request, byOrder bool) {
	ctx := r.Context()
	operatorID, err := h.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	key, err := idempotencyKey(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var body adminExtraRefundBody
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	claim, err := body.toClaim(operatorID, key)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var (
		rec  *RefundRecord
		rerr error
	)
	if byOrder {
		rec, rerr = h.refunds.RefundOrder(ctx, id, claim)
	} else {
		rec, rerr = h.refunds.RefundInvoice(ctx, id, claim)
	}
	if rerr != nil {
		errs.WriteProblem(w, r, notFoundIf(
			notFoundIf(rerr, ErrInvoiceNotFound, "账单不存在"),
			ErrOrderNotFound, "订单不存在"))
		return
	}
	httpx.Created(w, r.URL.Path+"/"+formatID(rec.ID), newAdminRefundDTOFromRecord(rec))
}

// ─────────────────────────────────────────────────────────────
// 手工冲正 / 标记清除
// ─────────────────────────────────────────────────────────────

// manualReversal 处理 POST /admin/billing/invoices/{id}/manual_reversal。
func (h *AdminExtraHandler) manualReversal(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	operatorID, err := h.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	// 资金相关，必须带幂等键（spec 显式要求）。
	if _, kerr := idempotencyKey(r); kerr != nil {
		errs.WriteProblem(w, r, kerr)
		return
	}

	var body struct {
		AmountCents int64  `json:"amount_cents"`
		Reason      string `json:"reason"`
		ReviewerID  string `json:"reviewer_id"`
	}
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	reviewerID, err := parseAdminOptionalID(body.ReviewerID, "reviewer_id")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	invoice, err := h.reversals.Reverse(ctx, &ManualReversalInput{
		InvoiceID:   id,
		AmountCents: body.AmountCents,
		Reason:      body.Reason,
		ReviewerID:  reviewerID,
		OperatorID:  operatorID,
	})
	if err != nil {
		errs.WriteProblem(w, r, notFoundIf(err, ErrInvoiceNotFound, "账单不存在"))
		return
	}
	httpx.Created(w, "/api/v1/admin/billing/invoices/"+formatID(invoice.ID),
		newRedLetterDTO(invoice))
}

// clearRefundRequirement 处理 DELETE /admin/billing/invoices/{id}/refund_requirement。
func (h *AdminExtraHandler) clearRefundRequirement(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	operatorID, err := h.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	// 资金相关（表示已处理完一笔待退款），必须带幂等键。
	if _, kerr := idempotencyKey(r); kerr != nil {
		errs.WriteProblem(w, r, kerr)
		return
	}

	var body struct {
		Resolution string `json:"resolution"`
		Evidence   string `json:"evidence"`
	}
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}

	if err := h.clearance.Clear(ctx, &ClearRefundRequirementInput{
		InvoiceID:  id,
		Resolution: RefundRequirementResolution(strings.TrimSpace(body.Resolution)),
		Evidence:   body.Evidence,
		OperatorID: operatorID,
	}); err != nil {
		errs.WriteProblem(w, r, notFoundIf(err, ErrInvoiceNotFound, "账单不存在"))
		return
	}
	httpx.NoContent(w)
}

// ─────────────────────────────────────────────────────────────
// 请求解析
// ─────────────────────────────────────────────────────────────

const (
	// adminExtraDefaultPageSize 是管理端列表的默认每页条数（与通用分页默认一致）。
	adminExtraDefaultPageSize = 20
	// adminExtraMaxQueryLen 是 `q` 的长度上限（spec: maxLength 100）。
	adminExtraMaxQueryLen = 100
)

// adminExtraSortFields 是管理端订单/账单列表的排序白名单。
//
// `created_at` 与 `id` 同向（自增），两者都允许 —— 直接把用户输入拼进
// ORDER BY 是注入面，白名单是唯一的防线。
var adminExtraSortFields = map[string]bool{
	AdminSortByCreatedAt: true,
	AdminSortByID:        true,
}

// sortFromPage 取分页请求里**第一个**排序字段（应用层只支持单列排序）。
//
// 多字段排序在 SQL 侧要拼多列 ORDER BY，而白名单只覆盖两列；
// 取首个字段并把剩余字段忽略会让调用方以为生效了。这里改为：
// 多于一个字段时返回 false，由 handler 转 422。
func sortFromPage(p httpx.PageRequest) (field string, desc, ok bool) {
	if len(p.Sort) == 0 {
		return AdminSortByID, true, true
	}
	if len(p.Sort) > 1 {
		return "", false, false
	}
	return p.Sort[0].Field, p.Sort[0].Desc, true
}

// parseAdminOrderFilter 解析订单列表的查询参数。
func parseAdminOrderFilter(r *http.Request, preq httpx.PageRequest) (*AdminOrderFilter, error) {
	q := r.URL.Query()
	sortBy, sortDesc, ok := sortFromPage(preq)
	if !ok {
		return nil, errs.New(errs.CodePLTValidationFailed, "仅支持单个排序字段").
			WithFields(errs.FieldError{Field: "sort", Message: "仅支持单个排序字段"})
	}
	f := &AdminOrderFilter{SortBy: sortBy, SortDesc: sortDesc}

	if raw := strings.TrimSpace(q.Get("status")); raw != "" {
		st := OrderStatus(raw)
		if !st.Valid() {
			return nil, invalidEnum("status", raw)
		}
		f.Status = &st
	}
	if raw := strings.TrimSpace(q.Get("type")); raw != "" {
		f.Type = &raw
	}
	if raw := strings.TrimSpace(q.Get("user_id")); raw != "" {
		uid, err := parseAdminOptionalID(raw, "user_id")
		if err != nil {
			return nil, err
		}
		if uid == 0 {
			return nil, invalidPositive("user_id")
		}
		f.UserID = &uid
	}
	if raw := strings.TrimSpace(q.Get("q")); raw != "" {
		if utf8.RuneCountInString(raw) > adminExtraMaxQueryLen {
			return nil, invalidLen("q", adminExtraMaxQueryLen)
		}
		f.Query = raw
	}
	var err error
	if f.CreatedFrom, err = parseAdminOptionalTime(q.Get("created_from"), "created_from"); err != nil {
		return nil, err
	}
	if f.CreatedTo, err = parseAdminOptionalTime(q.Get("created_to"), "created_to"); err != nil {
		return nil, err
	}
	if f.CreatedFrom != nil && f.CreatedTo != nil && f.CreatedFrom.After(*f.CreatedTo) {
		return nil, errs.New(errs.CodePLTValidationFailed, "created_from 不得晚于 created_to").
			WithFields(errs.FieldError{Field: "created_from", Message: "不得晚于 created_to"})
	}
	return f, nil
}

// parseAdminInvoiceFilter 解析账单列表的查询参数。
func parseAdminInvoiceFilter(r *http.Request, preq httpx.PageRequest) (*AdminInvoiceFilter, error) {
	q := r.URL.Query()
	sortBy, sortDesc, ok := sortFromPage(preq)
	if !ok {
		return nil, errs.New(errs.CodePLTValidationFailed, "仅支持单个排序字段").
			WithFields(errs.FieldError{Field: "sort", Message: "仅支持单个排序字段"})
	}
	f := &AdminInvoiceFilter{SortBy: sortBy, SortDesc: sortDesc}

	if raw := strings.TrimSpace(q.Get("status")); raw != "" {
		// `partially_paid` 是派生状态，不落库（见 model.go 的 InvoiceStatus 注释）。
		// 传它进来无法落成 SQL 条件，按非法枚举拒绝，而不是悄悄返回空列表。
		st := InvoiceStatus(raw)
		if !st.Valid() {
			return nil, invalidEnum("status", raw)
		}
		f.Status = &st
	}
	if raw := strings.TrimSpace(q.Get("type")); raw != "" {
		f.Type = &raw
	}
	if raw := strings.TrimSpace(q.Get("user_id")); raw != "" {
		uid, err := parseAdminOptionalID(raw, "user_id")
		if err != nil {
			return nil, err
		}
		if uid == 0 {
			return nil, invalidPositive("user_id")
		}
		f.UserID = &uid
	}
	if raw := strings.TrimSpace(q.Get("requires_refund_state")); raw != "" {
		st := RequiresRefundState(raw)
		if !st.Valid() {
			return nil, invalidEnum("requires_refund_state", raw)
		}
		f.RequiresRefundState = &st
	}
	if raw := strings.TrimSpace(q.Get("q")); raw != "" {
		if utf8.RuneCountInString(raw) > adminExtraMaxQueryLen {
			return nil, invalidLen("q", adminExtraMaxQueryLen)
		}
		f.Query = raw
	}
	return f, nil
}

// adminExtraRefundBody 是 CreateRefundRequest 的解析目标。
//
// `amount_cents` 用 int64：金额是整数分，**绝不**经过 float。
type adminExtraRefundBody struct {
	AmountCents           int64  `json:"amount_cents"`
	Reason                string `json:"reason"`
	RevokeEntitlements    *bool  `json:"revoke_entitlements"`
	NoRevokeJustification string `json:"no_revoke_justification"`
	ReviewerID            string `json:"reviewer_id"`
}

// toClaim 把请求体转成退款入参。
func (b *adminExtraRefundBody) toClaim(operatorID uint64, key string) (*AdminRefundClaim, error) {
	reviewerID, err := parseAdminOptionalID(b.ReviewerID, "reviewer_id")
	if err != nil {
		return nil, err
	}
	return &AdminRefundClaim{
		AmountCents:           b.AmountCents,
		Reason:                b.Reason,
		ReviewerID:            reviewerID,
		RevokeEntitlements:    b.RevokeEntitlements,
		NoRevokeJustification: b.NoRevokeJustification,
		IdempotencyKey:        key,
		OperatorID:            operatorID,
	}, nil
}

// parseAdminOptionalID 解析可空 ID 字符串（空串 → 0）。
func parseAdminOptionalID(raw, field string) (uint64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	id, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, errs.Newf(errs.CodePLTValidationFailed, "%s 必须是正整数", field).
			WithFields(errs.FieldError{Field: field, Message: "必须是正整数"})
	}
	return id, nil
}

// parseAdminOptionalTime 解析 RFC 3339 时间（空串 → nil）。
func parseAdminOptionalTime(raw, field string) (*time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "%s 必须是 RFC 3339 时间", field).
			WithFields(errs.FieldError{Field: field, Message: "格式必须是 RFC 3339"})
	}
	return &t, nil
}

// invalidEnum 构造枚举非法错误。
func invalidEnum(field, value string) error {
	return errs.Newf(errs.CodePLTValidationFailed, "%s 的取值 %q 不合法", field, value).
		WithFields(errs.FieldError{Field: field, Message: "取值不合法"})
}

// invalidPositive 构造"必须是正整数"错误。
func invalidPositive(field string) error {
	return errs.Newf(errs.CodePLTValidationFailed, "%s 必须是正整数", field).
		WithFields(errs.FieldError{Field: field, Message: "必须是正整数"})
}

// invalidLen 构造超长错误。
func invalidLen(field string, maxLen int) error {
	return errs.Newf(errs.CodePLTValidationFailed, "%s 不得超过 %d 个字符", field, maxLen).
		WithFields(errs.FieldError{Field: field, Message: "超过长度上限"})
}

// subjectID 返回当前操作人的 ID（claims.sub）。
//
// 与 http.go 的同名方法一致：解析失败一律 403，**不得回退到 0**——
// 0 在服务层会被当作"系统发起"，等于把匿名请求提权成系统操作。
func (h *AdminExtraHandler) subjectID(ctx context.Context) (uint64, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return 0, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	id, err := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if err != nil || id == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "令牌主体无法识别")
	}
	return id, nil
}

// ─────────────────────────────────────────────────────────────
// 响应 DTO
// ─────────────────────────────────────────────────────────────

// adminOrderDTO 是管理端订单视图（AdminOrder = Order + user + remark）。
type adminOrderDTO struct {
	orderDTO
	User   *adminUserBriefDTO `json:"user"`
	Remark *string            `json:"remark"`
}

// adminInvoiceDTO 是管理端账单视图
// （AdminInvoice = Invoice + user + 退款标记 + 开通状态 + 退款列表）。
//
// **不重复声明 `requires_refund`**：内嵌的 `invoiceDTO` 已有该字段
// （值来自同一个 `Invoice.RequiresRefund`）。同名 JSON tag 在外层再声明一次
// 虽然会被 encoding/json 去重（浅层胜出），但读者无法判断哪个是真的。
type adminInvoiceDTO struct {
	invoiceDTO
	User                 *adminUserBriefDTO   `json:"user"`
	RequiresRefundReason *string              `json:"requires_refund_reason"`
	ProvisionStatus      AdminProvisionStatus `json:"provision_status"`
	Refunds              []adminRefundDTO     `json:"refunds"`
	// Items / Payments 只在详情端点有内容；列表端点输出空数组。
	Items    []adminInvoiceItemDTO    `json:"items"`
	Payments []adminInvoicePaymentDTO `json:"payments"`
}

// adminInvoiceItemDTO 是账单明细行。
//
// 金额字段沿用仓内 `*_cents` 命名（整数分），前端负责换算成元展示。
type adminInvoiceItemDTO struct {
	ID                  string `json:"id"`
	ItemName            string `json:"item_name"`
	ItemType            string `json:"item_type"`
	Quantity            uint32 `json:"quantity"`
	UnitPriceCents      int64  `json:"unit_price_cents"`
	DiscountAmountCents int64  `json:"discount_amount_cents"`
	LineAmountCents     int64  `json:"line_amount_cents"`
}

// adminInvoicePaymentDTO 是账单关联的支付记录。
//
// 网关与插件字段允许为空：余额支付没有第三方网关，手工调账也没有。
type adminInvoicePaymentDTO struct {
	ID             string  `json:"id"`
	PaymentNo      string  `json:"payment_no"`
	GatewayKey     *string `json:"gateway_key"`
	PluginKey      *string `json:"plugin_key"`
	PluginName     *string `json:"plugin_name"`
	PaymentType    string  `json:"payment_type"`
	OptionName     *string `json:"option_name"`
	AmountCents    int64   `json:"amount_cents"`
	Status         string  `json:"status"`
	GatewayTradeNo *string `json:"gateway_trade_no"`
	PaidAt         *string `json:"paid_at"`
	CreatedAt      string  `json:"created_at"`
}

// newAdminInvoiceItemDTO 组装明细行。
func newAdminInvoiceItemDTO(it *AdminInvoiceItemRecord) adminInvoiceItemDTO {
	return adminInvoiceItemDTO{
		ID:                  formatID(it.ID),
		ItemName:            it.ItemName,
		ItemType:            it.ItemType,
		Quantity:            it.Quantity,
		UnitPriceCents:      it.UnitPriceCents,
		DiscountAmountCents: it.DiscountAmountCents,
		LineAmountCents:     it.LineAmountCents,
	}
}

// newAdminInvoicePaymentDTO 组装支付记录。
func newAdminInvoicePaymentDTO(p *AdminInvoicePaymentRecord) adminInvoicePaymentDTO {
	return adminInvoicePaymentDTO{
		ID:             formatID(p.ID),
		PaymentNo:      p.PaymentNo,
		GatewayKey:     optionalStringPtr(p.GatewayKey),
		PluginKey:      optionalStringPtr(p.PluginKey),
		PluginName:     optionalStringPtr(p.PluginName),
		PaymentType:    p.PaymentType,
		OptionName:     optionalStringPtr(p.OptionName),
		AmountCents:    p.AmountCents,
		Status:         p.Status,
		GatewayTradeNo: optionalStringPtr(p.GatewayTradeNo),
		PaidAt:         formatOptTime(p.PaidAt),
		CreatedAt:      formatTime(p.CreatedAt),
	}
}

// adminUserBriefDTO 是会员摘要（PII 已脱敏：只回 phone_masked）。
type adminUserBriefDTO struct {
	ID           string `json:"id"`
	Account      string `json:"account"`
	DisplayName  string `json:"display_name"`
	PhoneMasked  string `json:"phone_masked"`
	CustomerType string `json:"customer_type"`
}

// adminRefundDTO 是退款单（status 取值以实现为准：processing/completed/failed）。
type adminRefundDTO struct {
	ID          string `json:"id"`
	InvoiceID   string `json:"invoice_id"`
	AmountCents int64  `json:"amount_cents"`
	Status      string `json:"status"`
	Reason      string `json:"reason"`
	CreatedAt   string `json:"created_at"`
}

// redLetterDTO 是手工冲正生成的红字账单（Invoice 形状的子集 + 冲正要素）。
//
// 不直接复用 adminInvoiceDTO：红字账单没有会员摘要与退款列表可展示
// （它是刚生成的单据，尚未挂任何下游事实），套完整形状会输出一堆
// 看起来"已查询过"的空字段。
type redLetterDTO struct {
	ID              string        `json:"id"`
	InvoiceNo       string        `json:"invoice_no"`
	Type            string        `json:"type"`
	Status          InvoiceStatus `json:"status"`
	Currency        string        `json:"currency"`
	AmountCents     int64         `json:"amount_cents"`
	PayableCents    int64         `json:"payable_cents"`
	PaidCents       int64         `json:"paid_cents"`
	OriginInvoiceID *string       `json:"origin_invoice_id"`
	CreatedAt       string        `json:"created_at"`
}

// newAdminOrderDTO 组装订单视图。
func newAdminOrderDTO(v *AdminOrderView) adminOrderDTO {
	out := adminOrderDTO{
		orderDTO: newOrderDTO(&v.Record.Order),
		Remark:   optionalStringPtr(v.Record.Remark),
	}
	if v.User != nil {
		out.User = newUserBriefDTO(v.User)
	}
	return out
}

// newAdminInvoiceDTO 组装账单视图。
func newAdminInvoiceDTO(v *AdminInvoiceView) adminInvoiceDTO {
	prov := v.Record.ProvisionStatus
	if !prov.Valid() {
		// 未知取值不能让 JSON 里出现一个 spec 枚举外的字符串；
		// 落回 none 并让详情/list 的其它字段照常输出。
		prov = ProvisionStatusNone
	}
	refunds := make([]adminRefundDTO, len(v.Refunds))
	for i := range v.Refunds {
		refunds[i] = newAdminRefundDTO(&v.Refunds[i])
	}
	// 明细与支付只在详情视图里有值（列表不查这两张表），因此这里
	// 对空集合也输出 `[]`，前端无需区分「列表返回」与「详情无数据」。
	items := make([]adminInvoiceItemDTO, len(v.Items))
	for i := range v.Items {
		items[i] = newAdminInvoiceItemDTO(&v.Items[i])
	}
	payments := make([]adminInvoicePaymentDTO, len(v.Payments))
	for i := range v.Payments {
		payments[i] = newAdminInvoicePaymentDTO(&v.Payments[i])
	}
	out := adminInvoiceDTO{
		invoiceDTO:           newInvoiceDTO(&v.Record.Invoice),
		RequiresRefundReason: optionalStringPtr(v.Record.RequiresRefundReason),
		ProvisionStatus:      prov,
		Refunds:              refunds,
		Items:                items,
		Payments:             payments,
	}
	if v.User != nil {
		out.User = newUserBriefDTO(v.User)
	}
	return out
}

// newUserBriefDTO 组装会员摘要。
func newUserBriefDTO(u *UserBrief) *adminUserBriefDTO {
	return &adminUserBriefDTO{
		ID:           formatID(u.ID),
		Account:      u.Account,
		DisplayName:  u.DisplayName,
		PhoneMasked:  u.PhoneMasked,
		CustomerType: u.CustomerType,
	}
}

// newAdminRefundDTO 组装退款单。
func newAdminRefundDTO(r *AdminRefundRecord) adminRefundDTO {
	return adminRefundDTO{
		ID:          formatID(r.ID),
		InvoiceID:   formatID(r.InvoiceID),
		AmountCents: r.AmountCents,
		Status:      r.Status,
		Reason:      r.Reason,
		CreatedAt:   formatTime(r.CreatedAt),
	}
}

// newAdminRefundDTOFromRecord 是 RefundRecord → 响应 DTO 的映射（退款创建响应）。
func newAdminRefundDTOFromRecord(r *RefundRecord) adminRefundDTO {
	return adminRefundDTO{
		ID:          formatID(r.ID),
		InvoiceID:   formatID(r.InvoiceID),
		AmountCents: r.AmountCents,
		// 本域退款走 `finance.RefundSettlement.Settle`，落库即 completed
		// （`finance.RefundService.Create` 固定写 RefundCompleted）。
		// 这里写 completed 而不是编一个"待定"值：编造状态会让前端多一个
		// 永远不出现的分支。
		Status:    "completed",
		Reason:    r.Reason,
		CreatedAt: formatTime(r.CreatedAt),
	}
}

// newRedLetterDTO 组装红字账单。
func newRedLetterDTO(inv *Invoice) redLetterDTO {
	return redLetterDTO{
		ID:              formatID(inv.ID),
		InvoiceNo:       inv.InvoiceNo,
		Type:            inv.Type,
		Status:          inv.Status,
		Currency:        inv.Currency,
		AmountCents:     inv.AmountCents,
		PayableCents:    inv.PayableCents,
		PaidCents:       inv.PaidCents,
		OriginInvoiceID: formatOptID(inv.OriginInvoiceID),
		CreatedAt:       formatTime(inv.CreatedAt),
	}
}

// optionalStringPtr 把空串视为"无值"（输出 null 而不是 ""）。
//
// 空串与 NULL 在业务上等价，前端只需处理一种"无值"形态。
func optionalStringPtr(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}
