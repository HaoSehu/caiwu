// manual_entry.go —— 管理端「手工录单 / 手工建账单」的用例层。
//
// # 覆盖的 operationId
//
//	POST /admin/identity/users/{id}/manual_orders      adminCreateManualOrder
//	POST /admin/identity/users/{id}/manual_invoices    adminCreateManualInvoice
//
// 两者都是**资金类写操作**：管理员在系统外收了钱（或需要对账补录），
// 在系统内补一张单/一张账单作为记账凭证。因此：
//   - 必须带 `Idempotency-Key`（API-DESIGN §1.5，资金写操作强制）；
//   - 必须留 `reason`（5..500 字）与操作人（claims.sub）——没有理由的补录
//     在审计上等于无据可查；
//   - 越权与不存在同形：目标会员查不到一律 404，绝不「静默成功一张空单」。
//
// # 为什么写路径是注入的（且当前没有实现）
//
// 真正的落库属于 billing 域：`PlaceOrderService`（订单 + 账单同事务）或
// `InvoiceCreateService`（多行明细 + 服务端定价 + 幂等占用）。identity
// **不得 import billing**（域隔离硬规则），因此这里只定义消费方契约
// `ManualEntryWriter`，由 `cmd/adapter` 或后续批次用 billing 的能力实现。
//
// 本批次**不提供实现**，原因不是「麻烦」，而是三处语义冲突需要先裁定
// （全部写入 coordinatorTodo）：
//
//  1. **manual 支付是否进 `billing_payments`**：旧库 `markPaidManually` 会写
//     `Payment(gateway=manual)`；新库 `internal/billing/payment_model.go` 明确
//     「`balance` / `free` / `manual` 不得进 payments——它们由 finance 台账记录」。
//     两者直接矛盾，写哪一边都有一半对账口径对不上。
//  2. **手工单的金额从哪来**：契约的 `manual_orders` 请求体只有
//     `{items[{product_id, quantity, config}], reason}`，**没有金额字段**，
//     意味着金额要在服务端按 catalog 定价算。identity 既不能查 catalog
//     也不能定价，必须由 billing 侧的 `ProductPricer` 承担。
//  3. **入账与台账**：旧库手工补录刻意「不动余额、无台账」，而新库账单的唯一
//     资金真源是 finance 台账。补一张 `paid` 账单但不记台账，会让
//     `SUM(台账) == 账单已付` 这条不变量当场破掉。
//
// 在裁定之前，端点**挂载并显式拒绝**（参数校验通过后返回 422 + 明确说明），
// 而不是：① 不挂载（前端拿到 404 会去猜端点是否存在）；② 伪造 201（运营会
// 拿着一个不存在的单号去对账）。这与 `client_auth_extra.go` 的发码端点
// （`detailCodeSenderUnwired`）是同一裁决。
package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// 手工录入的校验常量。
//
// 逐项对齐 api/openapi.yaml 的 `adminCreateManualOrder` /
// `adminCreateManualInvoice`；**上限值**（行数、数量）契约未写，取与
// `billing.CreateInvoiceRequest` 同一口径（100 行），理由见各常量注释。
const (
	// maxManualEntryItems 是单次补录的明细行上限。
	//
	// 契约只写了 `minItems: 1`。这里补一个上限不是业务规则，而是算术与
	// 请求体安全线：100 行与客户端下单（`CreateInvoiceRequest.maxItems: 100`）
	// 一致，超过它的补录应当拆单——一张账单挂几百行明细会让对账与展示都失控。
	maxManualEntryItems = 100

	// maxManualQuantityPerItem 是单行数量上限（与 billing 的
	// `maxQuantityPerItem` 同值）。不是业务上限而是算术安全线：
	// 单价 × 数量必须留在 int64 且不超过 2^53。
	maxManualQuantityPerItem = 1_000_000

	// minManualReasonRunes / maxManualReasonRunes 对齐契约的
	// `minLength: 5 / maxLength: 500`。按 **rune** 计数：中文理由按字符算，
	// 否则 167 个汉字就会被误拒。
	minManualReasonRunes = 5
	maxManualReasonRunes = 500

	// maxManualItemDescriptionRunes 对齐 `billing_invoice_items.item_name`
	// 的 VARCHAR(200)。超长会在 INSERT 时被 MySQL 截断或报错，两者都比
	// 在传输层明确拒绝更糟。
	maxManualItemDescriptionRunes = 200

	// maxManualLineAmountCents 是单行/合计金额上限（2^53，与
	// finance/billing 的安全整数线一致）。
	maxManualLineAmountCents = int64(1) << 53
)

// ManualInvoiceType 是手工账单类型（契约 `InvoiceType` 的子集语义）。
//
// 之所以不接受 `refund`：`ck_origin_invoice` 要求 `type='refund'` 必须挂
// `origin_invoice_id`，而本端点的请求体没有这个字段。红字账单有专门入口
// （`adminManualReversal`），用它才是正确的冲正路径。
const (
	ManualInvoiceTypeNew            = "new"
	ManualInvoiceTypeRenew          = "renew"
	ManualInvoiceTypeRecharge       = "recharge"
	ManualInvoiceTypeUpgrade        = "upgrade"
	ManualInvoiceTypeDeduction      = "deduction"
	ManualInvoiceTypeReferralCredit = "referral_credit"
	ManualInvoiceTypeManual         = "manual"
)

// manualInvoiceTypes 是允许的账单类型闭集。
var manualInvoiceTypes = map[string]struct{}{
	ManualInvoiceTypeNew:            {},
	ManualInvoiceTypeRenew:          {},
	ManualInvoiceTypeRecharge:       {},
	ManualInvoiceTypeUpgrade:        {},
	ManualInvoiceTypeDeduction:      {},
	ManualInvoiceTypeReferralCredit: {},
	ManualInvoiceTypeManual:         {},
}

// ── 领域哨兵 ────────────────────────────────────────────────────────────

// ErrManualEntryUnwired 表示补录写能力尚未装配（见文件头的三处语义冲突）。
//
// 用哨兵而不是裸 errors.New：调用方需要把「能力缺口」与「真正的写库失败」
// 分开——前者是部署事实（422 + 明确说明），后者是 500。
var ErrManualEntryUnwired = errors.New("identity: 手工补录写能力尚未接入")

// ── 消费方契约 ──────────────────────────────────────────────────────────

// ManualEntryUserReader 是补录目标的只读能力（`*UserService` 满足）。
//
// 只取 `Get`：补录前必须确认会员存在且未软删，否则会写出一张挂在不存在的
// 用户身上的账单——账单表没有到 identity 的外键，数据库不会替你拦。
type ManualEntryUserReader interface {
	Get(ctx context.Context, id uint64) (*User, error)
}

// ManualOrderItemInput 是一行补录明细（传输层已校验形状，这里再做语义校验）。
type ManualOrderItemInput struct {
	ProductID uint64
	Quantity  uint32
	// Config 是下单配置（原样进快照，不参与定价）。
	Config json.RawMessage
}

// ManualOrderInput 是手工录单的入参。
type ManualOrderInput struct {
	// UserID 是补录目标会员（来自路径参数，经存在性校验）。
	UserID uint64
	// AdminID 是操作人（来自 claims.sub，绝不接受请求体里的操作人）。
	AdminID uint64
	Items   []ManualOrderItemInput
	Reason  string
	// IdempotencyKey 是已校验格式的幂等键（传输层拒绝缺键与非法格式）。
	IdempotencyKey string
	At             time.Time
}

// ManualOrderResult 是手工录单的输出。
//
// 只带对外 DTO 需要的字段，不复用 billing 的 `Order`：identity 不 import
// billing，写路径由装配层适配；这里的字段集与 OpenAPI `AdminOrder`
// （= `Order` + user + remark）的必填项逐一对应。
type ManualOrderResult struct {
	ID            uint64
	OrderNo       string
	Type          string
	Status        string
	Currency      string
	AmountCents   int64
	DiscountCents int64
	PayableCents  int64
	InvoiceID     *uint64
	Remark        *string
	CreatedAt     time.Time
}

// ManualInvoiceItemInput 是一行手工账单明细（对应 OpenAPI `InvoiceItem`）。
type ManualInvoiceItemInput struct {
	Description string
	AmountCents int64
	ProductID   *uint64
	ServiceID   *uint64
}

// ManualInvoiceInput 是手工建账单的入参。
type ManualInvoiceInput struct {
	UserID         uint64
	AdminID        uint64
	Type           string
	Items          []ManualInvoiceItemInput
	Reason         string
	IdempotencyKey string
	At             time.Time
}

// ManualInvoiceResult 是手工建账单的输出。
type ManualInvoiceResult struct {
	ID                  uint64
	InvoiceNo           string
	Type                string
	Status              string
	Currency            string
	AmountCents         int64
	DiscountCents       int64
	MemberDiscountCents int64
	PayableCents        int64
	PaidCents           int64
	OrderID             *uint64
	Items               []ManualInvoiceItemInput
	DueAt               *time.Time
	PaidAt              *time.Time
	CreatedAt           time.Time
}

// ManualEntryWriter 是补录的**写能力**（由装配层用 billing 实现）。
//
// 实现要求（未来接线时必须逐条满足，写入 coordinatorTodo）：
//   - 订单/账单/明细必须同一事务（DOMAIN-MODEL §2.2）；
//   - 幂等键在业务事务**之外**占用（§2.1.3），同键同内容返回首次结果；
//   - 金额恒等式 `payable = amount - discount - member_discount` 必须在生成时
//     保证（`ck_invoice_amounts` 是兜底，不是换算器）；
//   - 失败必须返回错误，**不得**返回一份「看起来创建成功」的零值结果。
type ManualEntryWriter interface {
	CreateManualOrder(ctx context.Context, in *ManualOrderInput) (*ManualOrderResult, error)
	CreateManualInvoice(ctx context.Context, in *ManualInvoiceInput) (*ManualInvoiceResult, error)
}

// ── 服务 ────────────────────────────────────────────────────────────────

// ManualEntryServiceDeps 是 ManualEntryService 的依赖集合。
type ManualEntryServiceDeps struct {
	// Users 取补录目标（必填）。
	Users ManualEntryUserReader
	// Writer 是写能力（可空：空时端点显式拒绝，见文件头）。
	Writer ManualEntryWriter
	// Clock 为 nil 时用 time.Now。
	Clock func() time.Time
}

// ManualEntryService 是手工补录的用例层。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewManualEntryService 构造。
type ManualEntryService struct {
	users  ManualEntryUserReader
	writer ManualEntryWriter
	clock  func() time.Time
}

// NewManualEntryService 构造服务；Users 必填（fail-closed）。
//
// Writer **允许为 nil**：本批次没有可用的写能力（见文件头三处冲突）。
// 这与 `NewLoginAsService` 的「全必填」不同——那里缺依赖会让核心登录链路
// 无法工作，这里缺写能力只是两个补录端点被明确拒绝，其余 identity 能力
// 不受影响。缺依赖时端点仍挂载并给出可执行的错误说明。
func NewManualEntryService(deps ManualEntryServiceDeps) (*ManualEntryService, error) {
	if deps.Users == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: ManualEntryServiceDeps.Users 不能为 nil（补录前必须校验会员存在）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	return &ManualEntryService{users: deps.Users, writer: deps.Writer, clock: clock}, nil
}

// ready 报告服务是否可用。
func (s *ManualEntryService) ready() error {
	if s == nil || s.users == nil || s.clock == nil {
		return errs.New(errs.CodePLTInternal,
			"identity: ManualEntryService 未初始化（必须用 NewManualEntryService 构造）")
	}
	return nil
}

// Wired 报告写能力是否已装配（传输层据此决定是否在拒绝信息里指出缺口）。
func (s *ManualEntryService) Wired() bool {
	return s != nil && s.writer != nil
}

// CreateOrder 手工录单。
//
// 顺序：校验入参 → 校验操作人/目标 → 确认会员存在 → 写能力是否装配 → 写。
// **参数校验先于能力判断**：格式错误永远是 422 字段级错误，不能被
// 「尚未接入」掩盖（否则客户端拿着一个永远修不好的请求反复重试）。
func (s *ManualEntryService) CreateOrder(ctx context.Context, in *ManualOrderInput) (*ManualOrderResult, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "请求体不能为空")
	}
	if in.AdminID == 0 {
		return nil, errs.New(errs.CodeIDNUnauthenticated, "")
	}
	if in.UserID == 0 {
		return nil, invalidField("id", "必须是正整数")
	}
	items, err := normalizeManualOrderItems(in.Items)
	if err != nil {
		return nil, err
	}
	reason, err := normalizeManualReason(in.Reason)
	if err != nil {
		return nil, err
	}
	if err := s.requireUser(ctx, in.UserID); err != nil {
		return nil, err
	}

	normalized := *in
	normalized.Items = items
	normalized.Reason = reason
	normalized.At = s.clock().UTC()
	if in.IdempotencyKey == "" {
		// 传输层已经校验过；服务层再挡一次是为了让「绕过 HTTP 直接调服务」
		// 的路径也不能创建无幂等键的补录。
		return nil, errs.New(errs.CodePLTIdempotencyKeyInvalid, "手工补录必须提供 Idempotency-Key")
	}
	if s.writer == nil {
		s.warnUnwired(ctx, "adminCreateManualOrder", in.AdminID, in.UserID, reason)
		return nil, errs.New(errs.CodePLTValidationFailed,
			"手工录单尚未接入：写能力依赖 billing 的订单/账单事务与幂等占用，"+
				"且 manual 支付是否进 payments 尚未裁定（见 coordinatorTodo）").
			WithCause(ErrManualEntryUnwired)
	}
	res, werr := s.writer.CreateManualOrder(ctx, &normalized)
	if werr != nil {
		return nil, werr
	}
	if res == nil || res.ID == 0 || res.OrderNo == "" {
		return nil, errs.New(errs.CodePLTInternal,
			"手工录单写入未返回有效的单据（实现违约）").WithCause(ErrManualEntryUnwired)
	}
	return res, nil
}

// CreateInvoice 手工建账单。
//
// 顺序与 CreateOrder 一致；额外的类型校验：`refund` 被拒绝（红字账单必须挂
// 原单，本端点没有 `origin_invoice_id`，见 `ck_origin_invoice`）。
func (s *ManualEntryService) CreateInvoice(ctx context.Context, in *ManualInvoiceInput) (*ManualInvoiceResult, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "请求体不能为空")
	}
	if in.AdminID == 0 {
		return nil, errs.New(errs.CodeIDNUnauthenticated, "")
	}
	if in.UserID == 0 {
		return nil, invalidField("id", "必须是正整数")
	}
	typ, err := normalizeManualInvoiceType(in.Type)
	if err != nil {
		return nil, err
	}
	items, _, err := normalizeManualInvoiceItems(in.Items)
	if err != nil {
		return nil, err
	}
	reason, err := normalizeManualReason(in.Reason)
	if err != nil {
		return nil, err
	}
	if err := s.requireUser(ctx, in.UserID); err != nil {
		return nil, err
	}

	normalized := *in
	normalized.Type = typ
	normalized.Items = items
	normalized.Reason = reason
	normalized.At = s.clock().UTC()
	if in.IdempotencyKey == "" {
		return nil, errs.New(errs.CodePLTIdempotencyKeyInvalid, "手工建账单必须提供 Idempotency-Key")
	}
	if s.writer == nil {
		s.warnUnwired(ctx, "adminCreateManualInvoice", in.AdminID, in.UserID, reason)
		return nil, errs.New(errs.CodePLTValidationFailed,
			"手工建账单尚未接入：写能力依赖 billing 的账单/明细事务与幂等占用，"+
				"且补录是否记 finance 台账尚未裁定（见 coordinatorTodo）").
			WithCause(ErrManualEntryUnwired)
	}
	res, werr := s.writer.CreateManualInvoice(ctx, &normalized)
	if werr != nil {
		return nil, werr
	}
	if res == nil || res.ID == 0 || res.InvoiceNo == "" {
		return nil, errs.New(errs.CodePLTInternal,
			"手工建账单写入未返回有效的单据（实现违约）").WithCause(ErrManualEntryUnwired)
	}
	return res, nil
}

// requireUser 确认会员存在且未软删。
//
// 软删同样按不存在处理（仓储契约已保证）：给已删账号补一张账单，
// 等于让一笔钱挂在一个查不到的人身上。
// 只判存在性、不返回会员实体：调用方（两个 Create）都不需要会员字段，
// 返回 *User 会让每个调用点带一个用不上的变量（unparam 也会报）。
func (s *ManualEntryService) requireUser(ctx context.Context, userID uint64) error {
	if _, err := s.users.Get(ctx, userID); err != nil {
		if errors.Is(err, ErrUserNotFound) {
			return errs.New(errs.CodePLTNotFound, "会员不存在").WithCause(err)
		}
		return fmt.Errorf("identity: 查询补录目标会员失败: %w", err)
	}
	return nil
}

// warnUnwired 记录一次「写能力未接入」的补录尝试。
//
// 需求明确要求补录「必须留操作人与原因」。`platform_activity_logs` 已建表但
// `audit.Writer` 尚未实现（本批次不可写 platform 层），因此这里用 WARN 落日志
// 并标 coordinatorTodo：至少能让运维在日志里回答「谁在什么时候想给谁补录什么、
// 为什么被拒」。
func (s *ManualEntryService) warnUnwired(ctx context.Context, action string,
	adminID, userID uint64, reason string) {
	slog.WarnContext(ctx, "identity: 手工补录端点被调用，但写能力未接入（未落库）",
		slog.String("action", action),
		slog.Uint64("admin_id", adminID),
		slog.Uint64("target_user_id", userID),
		slog.String("reason", reason),
		slog.String("request_id", errs.RequestIDFromContext(ctx)))
}

// ── 入参归一与校验 ──────────────────────────────────────────────────────

// normalizeManualOrderItems 校验并归一订单明细。
func normalizeManualOrderItems(items []ManualOrderItemInput) ([]ManualOrderItemInput, error) {
	if len(items) == 0 {
		return nil, invalidField("items", "至少需要一行")
	}
	if len(items) > maxManualEntryItems {
		return nil, invalidField("items", fmt.Sprintf("最多 %d 行", maxManualEntryItems))
	}
	out := make([]ManualOrderItemInput, len(items))
	for i := range items {
		it := items[i]
		field := fmt.Sprintf("items[%d]", i)
		if it.ProductID == 0 {
			return nil, invalidField(field+".product_id", "必须是正整数")
		}
		if it.Quantity == 0 {
			return nil, invalidField(field+".quantity", "必须大于 0")
		}
		if it.Quantity > maxManualQuantityPerItem {
			return nil, invalidField(field+".quantity",
				fmt.Sprintf("不得超过 %d", maxManualQuantityPerItem))
		}
		if len(it.Config) > 0 {
			if !json.Valid(it.Config) {
				return nil, invalidField(field+".config", "必须是合法的 JSON")
			}
			// 契约写的是 `type: object`：数组/标量虽然 JSON 合法，但下游
			// 快照按对象展开时会得到无键结构，等于静默丢配置。
			trimmed := strings.TrimSpace(string(it.Config))
			if !strings.HasPrefix(trimmed, "{") {
				return nil, invalidField(field+".config", "必须是 JSON 对象")
			}
		}
		out[i] = it
	}
	return out, nil
}

// normalizeManualInvoiceItems 校验并归一账单明细，同时返回合计金额。
//
// 合计用「减法式溢出检查」：`line > max - total`，避免 total+line 本身回绕。
func normalizeManualInvoiceItems(items []ManualInvoiceItemInput) ([]ManualInvoiceItemInput, int64, error) {
	if len(items) == 0 {
		return nil, 0, invalidField("items", "至少需要一行")
	}
	if len(items) > maxManualEntryItems {
		return nil, 0, invalidField("items", fmt.Sprintf("最多 %d 行", maxManualEntryItems))
	}
	out := make([]ManualInvoiceItemInput, len(items))
	var total int64
	for i := range items {
		it := items[i]
		field := fmt.Sprintf("items[%d]", i)
		desc := strings.TrimSpace(it.Description)
		if desc == "" {
			return nil, 0, invalidField(field+".description", "不能为空")
		}
		if utf8.RuneCountInString(desc) > maxManualItemDescriptionRunes {
			return nil, 0, invalidField(field+".description",
				fmt.Sprintf("长度不得超过 %d", maxManualItemDescriptionRunes))
		}
		if it.AmountCents <= 0 {
			// 手工账单只接受正金额：`ck_invoice_amounts` 只允许 `refund`
			// 为负，而本端点明确拒绝 refund 类型。
			return nil, 0, invalidField(field+".amount_cents", "必须大于 0")
		}
		if it.AmountCents > maxManualLineAmountCents-total {
			return nil, 0, invalidField("items", "合计金额超出单笔上限（2^53 分）")
		}
		total += it.AmountCents
		it.Description = desc
		out[i] = it
	}
	if total <= 0 {
		return nil, 0, invalidField("items", "合计金额必须大于 0")
	}
	return out, total, nil
}

// normalizeManualReason 校验补录原因（契约 5..500 字）。
func normalizeManualReason(raw string) (string, error) {
	reason := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(reason)
	if n < minManualReasonRunes || n > maxManualReasonRunes {
		return "", invalidField("reason",
			fmt.Sprintf("长度必须在 %d..%d 个字符之间（补录必须留原因）",
				minManualReasonRunes, maxManualReasonRunes))
	}
	return reason, nil
}

// normalizeManualInvoiceType 校验账单类型。
//
// 未知值不静默回落（回落成 `manual` 会把「类型拼错」变成一张看似正常的
// 手工账单，对账时分不清）。
func normalizeManualInvoiceType(raw string) (string, error) {
	typ := strings.TrimSpace(raw)
	if typ == "" {
		return "", invalidField("type", "不能为空")
	}
	if typ == "refund" {
		return "", invalidField("type",
			"红字账单必须挂原账单，请使用 adminManualReversal（本端点不接受 refund）")
	}
	if _, ok := manualInvoiceTypes[typ]; !ok {
		return "", invalidField("type",
			"只支持 new / renew / recharge / upgrade / deduction / referral_credit / manual")
	}
	return typ, nil
}
