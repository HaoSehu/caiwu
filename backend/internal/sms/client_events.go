package sms

// 本文件是 sms 域**会员端事件查询**：防刷命中与智能检查触发。
//
// # 对应端点
//
//	GET /api/v1/client/sms/settings/anti_abuse/events   clientListSmsAntiAbuseEvents
//	GET /api/v1/client/sms/settings/smart_check/events  clientListSmsSmartCheckEvents
//
// 两者都是只读、按租户收敛（`WHERE user_id = ?`）、分页可选时间范围。
//
// # 两套词表的差异（本文件最需要解释的一节）
//
// 契约与库列**不是同一套枚举**，且不是一一对应：
//
//	契约 SmsGuardEvent.reason         库 sms_guard_events.rule_code
//	─────────────────────────────     ──────────────────────────────
//	daily_limit                       abuse_phone_day / abuse_account_day
//	min_interval                      abuse_interval
//	signature_limit                   （无对应库值）
//	blocklist                         （无对应库值）
//	custom_rule                       （无对应库值）
//
//	契约 SmsAnomalyEvent.kind         库 sms_anomaly_events.rule_code
//	─────────────────────────────     ──────────────────────────────
//	failure_rate                      （无对应库值）
//	volume_spike                      hourly_surge / recipient_surge
//	repeated_template                 （无对应库值）
//	unusual_hour                      （无对应库值）
//	（契约无对应）                     phone_frequency / quota_blocked
//
// 本文件的处理：
//
//  1. **库值 → 契约值**用显式映射表（`guardReasonFromRuleCode` /
//     `anomalyKindFromRuleCode`），**未知库值原样透传**——与
//     `SignatureStatus.ContractValue` 同一策略：折叠成某个合法枚举会让
//     「这条事件到底为什么被记」不可解释。
//  2. `daily_limit` 有两个库值来源（按号码 / 按账号），映射到同一个契约值，
//     并把「按号码还是按账号」写进 `detail`（`scope` 列也一并带出）。
//  3. 库里有、契约没有的值（`phone_frequency` / `quota_blocked`）同样透传，
//     前端按「未知 kind」呈现而不是丢弃事件。
//  4. 契约有、库里没有的值**不伪造**：不会因为契约声明 `blocklist` 就
//     凭空产生一条 `blocklist` 事件。
//
// 缺口已登记在 coordinatorTodo（需契约与库表对齐）。
//
// # PII
//
// `sms_guard_events.recipient_masked` 是脱敏列，但**不信任**上游已脱敏：
// DTO 层再过一次 `MaskPhone`（与 `newAdminUserBriefDTO` 同一理由）。
// `recipient_hash` 与完整 `recipient`（存在于明细表）**不查询**。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ─────────────────────────────────────────────────────────────
// 领域模型
// ─────────────────────────────────────────────────────────────

// GuardEvent 是一条防刷命中记录（`sms_guard_events` 的会员端视图）。
type GuardEvent struct {
	ID     uint64
	UserID uint64
	// Scope 判定维度：phone / account（库列，用于解释 daily_limit 的来源）。
	Scope string
	// RuleCode 库值（abuse_interval / abuse_phone_hour / ...）。
	RuleCode string
	// RecipientMasked 脱敏号码；账号级规则为空。
	//
	// 服务层会再过一次 MaskPhone 才进 DTO。
	RecipientMasked string
	LimitValue      int64
	CurrentValue    int64
	HitAt           time.Time
}

// Reason 返回契约 `SmsGuardEvent.reason` 的取值。
//
// 未知库值原样透传（见文件头）。
func (e *GuardEvent) Reason() string {
	return guardReasonFromRuleCode(e.RuleCode)
}

// AnomalyEvent 是一条智能检查触发记录（`sms_anomaly_events` 的会员端视图）。
type AnomalyEvent struct {
	ID          uint64
	UserID      uint64
	RuleCode    string
	MetricValue int64
	Threshold   int64
	Status      string
	EmailSentAt *time.Time
	CreatedAt   time.Time
}

// Kind 返回契约 `SmsAnomalyEvent.kind` 的取值。
func (e *AnomalyEvent) Kind() string {
	return anomalyKindFromRuleCode(e.RuleCode)
}

// guardReasonFromRuleCode 把库规则码映射为契约 reason。
//
// 未知值原样透传（不折叠）。
func guardReasonFromRuleCode(code string) string {
	switch code {
	case "abuse_interval":
		return "min_interval"
	case "abuse_phone_day", "abuse_account_day":
		// 两个库值共用「日上限」语义；按号码还是按账号由 scope 区分，
		// 这一区别写进 detail（见 guardEventDTO）。
		return "daily_limit"
	case "abuse_phone_hour":
		// 契约没有「每小时上限」这一档；映射到 daily_limit 会撒谎
		// （频次窗口不同），因此原样透传。
		return code
	default:
		return code
	}
}

// anomalyKindFromRuleCode 把库规则码映射为契约 kind。
func anomalyKindFromRuleCode(code string) string {
	switch code {
	case "hourly_surge", "recipient_surge":
		return "volume_spike"
	default:
		// phone_frequency / quota_blocked 在契约里没有对应枚举：原样透传。
		return code
	}
}

// ─────────────────────────────────────────────────────────────
// 仓储契约
// ─────────────────────────────────────────────────────────────

// ClientEventQuery 是事件列表的过滤条件。
//
// `UserID` 由服务层强制写成当前租户（不接受调用方传入的他值）；
// `From` / `To` 为空表示不限。
type ClientEventQuery struct {
	UserID uint64
	From   *time.Time
	To     *time.Time
	Limit  int32
	Offset int32
}

// ClientEventRepository 是会员端事件查询的持久化契约。
type ClientEventRepository interface {
	// ListGuardEvents 按租户列出防刷命中（hit_at 倒序）。
	ListGuardEvents(ctx context.Context, q ClientEventQuery) ([]GuardEvent, error)
	// CountGuardEvents 与 ListGuardEvents **逐字同 WHERE**。
	CountGuardEvents(ctx context.Context, q ClientEventQuery) (int64, error)
	// ListAnomalyEvents 按租户列出智能检查触发（created_at 倒序）。
	ListAnomalyEvents(ctx context.Context, q ClientEventQuery) ([]AnomalyEvent, error)
	// CountAnomalyEvents 与 ListAnomalyEvents **逐字同 WHERE**。
	CountAnomalyEvents(ctx context.Context, q ClientEventQuery) (int64, error)
}

// ─────────────────────────────────────────────────────────────
// 服务
// ─────────────────────────────────────────────────────────────

// ClientEventService 是会员端事件查询的用例层。
type ClientEventService struct {
	repo ClientEventRepository
}

// NewClientEventService 构造服务；nil 仓储即拒绝（fail-closed）。
func NewClientEventService(repo ClientEventRepository) (*ClientEventService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal, "sms: ClientEventRepository 不能为 nil（装配缺失）")
	}
	return &ClientEventService{repo: repo}, nil
}

// 事件列表的分页默认值与上限（与其它 sms 列表一致）。
const (
	clientEventPageSize int32 = 20
	maxClientEventPage  int32 = 1<<31 - 1
)

// normalizeClientEventPaging 归一化分页参数（不报错，与其它 sms 列表一致）。
func normalizeClientEventPaging(page, pageSize int32) (int32, int32) {
	if page < 1 {
		page = 1
	}
	if page > maxClientEventPage {
		page = maxClientEventPage
	}
	if pageSize < 1 {
		pageSize = clientEventPageSize
	}
	if pageSize > maxSignaturePageSize {
		pageSize = maxSignaturePageSize
	}
	return page, pageSize
}

// ListGuardEvents 列出当前租户的防刷命中。
func (s *ClientEventService) ListGuardEvents(
	ctx context.Context, userID uint64, from, to *time.Time, page, pageSize int32,
) ([]GuardEvent, int64, int32, int32, error) {
	if s == nil || s.repo == nil {
		return nil, 0, 0, 0, errs.New(errs.CodePLTInternal, "sms: ClientEventService 未初始化")
	}
	if userID == 0 {
		return nil, 0, 0, 0, errs.New(errs.CodePLTValidationFailed, "用户 ID 不能为 0")
	}
	if from != nil && to != nil && to.Before(*from) {
		return nil, 0, 0, 0, errs.New(errs.CodePLTValidationFailed, "to 不能早于 from").
			WithFields(errs.FieldError{Field: "to", Message: "必须晚于 from"})
	}
	page, pageSize = normalizeClientEventPaging(page, pageSize)
	q := ClientEventQuery{UserID: userID, From: from, To: to, Limit: pageSize}
	total, err := s.repo.CountGuardEvents(ctx, q)
	if err != nil {
		return nil, 0, page, pageSize, fmt.Errorf("sms: 统计防刷事件失败: %w", err)
	}
	if total == 0 {
		return []GuardEvent{}, 0, page, pageSize, nil
	}
	offset := int64(page-1) * int64(pageSize)
	if offset >= total {
		return []GuardEvent{}, total, page, pageSize, nil
	}
	q.Offset = int32(offset) //nolint:gosec // G115: 上面已把 offset 夹在 int32 正区间
	items, err := s.repo.ListGuardEvents(ctx, q)
	if err != nil {
		return nil, 0, page, pageSize, fmt.Errorf("sms: 查询防刷事件失败: %w", err)
	}
	if items == nil {
		items = []GuardEvent{}
	}
	return items, total, page, pageSize, nil
}

// ListAnomalyEvents 列出当前租户的智能检查触发。
func (s *ClientEventService) ListAnomalyEvents(
	ctx context.Context, userID uint64, page, pageSize int32,
) ([]AnomalyEvent, int64, int32, int32, error) {
	if s == nil || s.repo == nil {
		return nil, 0, 0, 0, errs.New(errs.CodePLTInternal, "sms: ClientEventService 未初始化")
	}
	if userID == 0 {
		return nil, 0, 0, 0, errs.New(errs.CodePLTValidationFailed, "用户 ID 不能为 0")
	}
	page, pageSize = normalizeClientEventPaging(page, pageSize)
	q := ClientEventQuery{UserID: userID, Limit: pageSize}
	total, err := s.repo.CountAnomalyEvents(ctx, q)
	if err != nil {
		return nil, 0, page, pageSize, fmt.Errorf("sms: 统计智能检查事件失败: %w", err)
	}
	if total == 0 {
		return []AnomalyEvent{}, 0, page, pageSize, nil
	}
	offset := int64(page-1) * int64(pageSize)
	if offset >= total {
		return []AnomalyEvent{}, total, page, pageSize, nil
	}
	q.Offset = int32(offset) //nolint:gosec // G115: 同上
	items, err := s.repo.ListAnomalyEvents(ctx, q)
	if err != nil {
		return nil, 0, page, pageSize, fmt.Errorf("sms: 查询智能检查事件失败: %w", err)
	}
	if items == nil {
		items = []AnomalyEvent{}
	}
	return items, total, page, pageSize, nil
}

// ─────────────────────────────────────────────────────────────
// HTTP 层
// ─────────────────────────────────────────────────────────────

// ClientEventHandler 是会员端事件查询的两个端点。
//
// 独立 handler：依赖（ClientEventService + claims）与写 handler 不重叠，
// 装配层可以只挂它而不构造任何写仓储。
type ClientEventHandler struct {
	svc        *ClientEventService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// ClientEventHandlerDeps 是 handler 的依赖集合。
type ClientEventHandlerDeps struct {
	Service    *ClientEventService
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewClientEventHandler 构造 handler；nil 依赖即拒绝（fail-closed）。
func NewClientEventHandler(deps ClientEventHandlerDeps) (*ClientEventHandler, error) {
	switch {
	case deps.Service == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: ClientEventHandlerDeps.Service 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: ClientEventHandlerDeps.ClaimsFrom 不能为 nil（否则无法取当前用户）")
	}
	return &ClientEventHandler{svc: deps.Service, claimsFrom: deps.ClaimsFrom}, nil
}

// MountClient 注册两条只读路由。
//
// **静态段在前**：`/settings/anti_abuse/events` 与 WriteHandler 的
// `/settings/anti_abuse` 不冲突（后者是 PATCH + GET，前缀相同但段数不同），
// 但把 events 排在前面能让「这里有个保留字」更显眼。
func (h *ClientEventHandler) MountClient(r chi.Router) {
	r.Get("/client/sms/settings/anti_abuse/events", h.handleListGuardEvents)
	r.Get("/client/sms/settings/smart_check/events", h.handleListAnomalyEvents)
}

// claimsFunc 返回 claims 访问器（供 requireClientUserID 复用同一套校验）。
func (h *ClientEventHandler) claimsFunc() func(context.Context) (*authz.Claims, bool) {
	return h.claimsFrom
}

// guardEventDTO 是契约 `SmsGuardEvent` 的 JSON 形状。
//
// `reason` 是契约枚举；`detail` 说明库里的具体规则（含 scope 与计数），
// 因此「daily_limit 是按号码还是按账号」在响应里可读。
type guardEventDTO struct {
	ID          string  `json:"id"`
	PhoneMasked string  `json:"phone_masked"`
	Reason      string  `json:"reason"`
	Detail      *string `json:"detail"`
	CreatedAt   string  `json:"created_at"`
}

// newGuardEventDTO 映射一条防刷事件。
//
// 手机号再过一次 `MaskPhone`：库列已脱敏，但脏数据可能写入完整号码。
func newGuardEventDTO(e *GuardEvent) guardEventDTO {
	detail := fmt.Sprintf("规则 %s（%s），上限 %d，实际 %d",
		e.RuleCode, guardScopeLabel(e.Scope), e.LimitValue, e.CurrentValue)
	return guardEventDTO{
		ID:          smsFormatID(e.ID),
		PhoneMasked: MaskPhone(e.RecipientMasked),
		Reason:      e.Reason(),
		Detail:      &detail,
		CreatedAt:   e.HitAt.UTC().Format(time.RFC3339),
	}
}

// guardScopeLabel 把 scope 翻成中文说明（写进 detail）。
func guardScopeLabel(scope string) string {
	switch scope {
	case "phone":
		return "按号码"
	case "account":
		return "按账号"
	default:
		return scope
	}
}

// anomalyEventDTO 是契约 `SmsAnomalyEvent` 的 JSON 形状。
type anomalyEventDTO struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Observed  string `json:"observed"`
	Threshold string `json:"threshold"`
	Notified  bool   `json:"notified"`
	CreatedAt string `json:"created_at"`
}

// newAnomalyEventDTO 映射一条智能检查事件。
//
// `notified` 取 `status == 'alerted'`（库语义：已发信）或 `email_sent_at`
// 非空。两者任一成立即视为已通知——只认 status 会漏掉「发了信但状态没推」
// 的历史行。
func newAnomalyEventDTO(e *AnomalyEvent) anomalyEventDTO {
	return anomalyEventDTO{
		ID:        smsFormatID(e.ID),
		Kind:      e.Kind(),
		Observed:  fmt.Sprintf("%d", e.MetricValue),
		Threshold: fmt.Sprintf("%d", e.Threshold),
		Notified:  e.Status == "alerted" || e.EmailSentAt != nil,
		CreatedAt: e.CreatedAt.UTC().Format(time.RFC3339),
	}
}

// handleListGuardEvents 处理 GET /client/sms/settings/anti_abuse/events。
func (h *ClientEventHandler) handleListGuardEvents(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireClientUserID(w, r, h.claimsFunc())
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	from, to, err := parseTimeRange(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	page, err := httpx.ParsePage(r, int(clientEventPageSize), signatureSortFields)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items, total, normPage, normSize, err := h.svc.ListGuardEvents(
		r.Context(), userID, from, to, smsSafeInt32(page.Page), smsSafeInt32(page.PageSize))
	if err != nil {
		errs.WriteProblem(w, r, mapClientEventError(err))
		return
	}
	out := make([]guardEventDTO, 0, len(items))
	for i := range items {
		out = append(out, newGuardEventDTO(&items[i]))
	}
	page.Page, page.PageSize = int(normPage), int(normSize)
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, smsSafeInt(total), out, r))
}

// handleListAnomalyEvents 处理 GET /client/sms/settings/smart_check/events。
func (h *ClientEventHandler) handleListAnomalyEvents(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireClientUserID(w, r, h.claimsFunc())
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	page, err := httpx.ParsePage(r, int(clientEventPageSize), signatureSortFields)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items, total, normPage, normSize, err := h.svc.ListAnomalyEvents(
		r.Context(), userID, smsSafeInt32(page.Page), smsSafeInt32(page.PageSize))
	if err != nil {
		errs.WriteProblem(w, r, mapClientEventError(err))
		return
	}
	out := make([]anomalyEventDTO, 0, len(items))
	for i := range items {
		out = append(out, newAnomalyEventDTO(&items[i]))
	}
	page.Page, page.PageSize = int(normPage), int(normSize)
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, smsSafeInt(total), out, r))
}

// mapClientEventError 把仓储故障保留为 5xx（不被误映射成 404）。
func mapClientEventError(err error) error {
	if e := errs.As(err); e != nil {
		return e
	}
	if errors.Is(err, ErrWriteNotFound) {
		return errs.New(errs.CodePLTNotFound, "资源不存在").WithCause(err)
	}
	return errs.From(err)
}
