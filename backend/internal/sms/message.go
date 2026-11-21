package sms

// 本文件是 sms 域「消息（发送批次）」只读能力的领域层（并行批次 3-D 的只读部分）。
//
// # 覆盖范围（api/openapi.yaml）
//
//	GET /api/v1/client/sms/messages                     clientListSmsMessages
//	GET /api/v1/client/sms/messages/{id}                clientGetSmsMessage
//	GET /api/v1/client/sms/messages/{id}/recipients     clientListSmsMessageRecipients
//	GET /api/v1/client/sms/messages/aggregates          clientGetSmsMessageAggregates
//
// 写路径（POST /client/sms/test_sends、open API 发送）不在本文件。
//
// # 列裁剪（本文件头号约束）
//
// `sms_messages` 有 34 列。spec 的 `SmsMessage` 只声明 13 个字段，因此仓储
// **只** SELECT 下列列（`sms_templates` 的 `name` 经 LEFT JOIN 取 `template_name`）：
//
//	id, message_id, signature_id, signature_name_snapshot,
//	template_id, template.name, status, total_count, success_count,
//	blocked_count, billable_count, balance_cost_cents, created_at
//
// **绝不读取、绝不进入 Go 内存、绝不进入响应**：
//
//   - `request_snapshot_json`：请求原文快照，可能含号码明文与客户参数；
//   - `provider_message_id`：上游内部批次 ID（可被用来向上游侧探测）；
//   - `content_rendered`：渲染后正文（可能含验证码等一次性凭据）；
//   - `idempotency_key` / `request_hash`：客户侧幂等键与内容摘要；
//   - `api_key_id` / `ip_address` / `trace_id`：内部审计维度；
//   - `error_message` / `error_code`：上游错误原文按批次级聚合，需脱敏后再开放，
//     本批不做；
//   - `unit_price_cents` / `consumed_count` / `package_consumed`：成本口径，
//     对客户只给 `charge_cents`（见下）。
//
// # `sms_message_recipients` 的号码脱敏（硬约束）
//
// `recipient` 列是**完整号码**（密文或明文），`recipient_masked` 是脱敏展示值。
// 本文件的 `RecipientRecord` **没有**承载完整号码的字段，适配器也只 SELECT
// `recipient_masked`——完整号码在整条读路径上不会进入 Go 内存，更不会进入
// 响应。message_test.go 用三重断言钉死这条约束（SQL 列、结构体字段、JSON 输出）。
//
// # spec 与数据库的字段口径差异（显式记录，不静默编造）
//
//  1. **状态词表**：DB CHECK 约束是 `pending / partial / success / failed /
//     blocked / unknown`（迁移 000039），spec 是 `accepted / sending /
//     succeeded / partially_failed / failed`。映射见 `messageStatusToAPI`：
//       - pending → sending（旧系统 `SmsQueryService::statusLabel` 把 pending
//         标为「发送中」，语义以旧实现为准）
//       - partial → partially_failed
//       - success → succeeded
//       - blocked → failed（整批被风控拦截；spec 无 blocked，逐号原因在
//         recipients 的 blocked_reason）
//       - unknown → failed（上游超时导致结果未知；spec 无 unknown。保守呈现
//         为失败而非「发送中」——后者会让客户端无限轮询）
//       - `accepted` 不会被产出：DB 没有「已受理但未开始发送」的独立状态。
//     DB 之外的未知值**原样透传**（历史数据可能有自定义状态）。
//  2. **`signature_id` / `template_id` 在 spec 里是必填 `string`，但 DB 列可空**
//     （直发正文批次没有 template_id；未指定签名的批次没有 signature_id）。
//     NULL 时输出空字符串 `""`：`null` 违反 spec 的 `type: string`，而编造 `0`
//     会让前端把它当成真实 ID 去跳转。**这是 spec 的缺口**，已在任务报告里
//     登记，建议协调者把这两个字段改为 `['string','null']`。
//  3. **`charge_cents` 取 `balance_cost_cents`**（本次实际从余额扣除的金额）。
//     资源包抵扣的条数只体现在 `billable_count`，spec 没有对应字段；
//     把包内条数折算成金额会凭空造出一个「没扣过的钱」。
//  4. **`template_name` 来自 LEFT JOIN**：`sms_messages` 只存 `template_id`
//     与 `template_code`，没有名称快照。模板被删除后 `template_name` 为空
//     （spec 中该字段可选，空时省略）。
//  5. **`phone_masked` 直接取 `recipient_masked`**；该列为空串时保留空串，
//     不在 Go 侧重新拼接掩码——掩码算法只能有一份（写入路径），读路径重算会
//     出现列表与导出结果不一致。
//
// # 聚合
//
// `group_by` 三值（day / template / signature，缺省 day）与 spec 一致。
// 聚合行数天然有限，spec 也未给分页参数，因此**不分页**。日期分组按 UTC
// 自然日（连接 DSN 已固定 `+00:00`，`DATE(created_at)` 与存储口径一致）。
// `template` / `signature` 分组时 NULL 归为 key = `""`（直发正文批次没有模板）。

import (
	"context"
	"errors"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ErrMessageNotFound 表示批次不存在或不属于当前租户。
//
// 越权与不存在同形（404）：区分它们等于承认「这个批次存在但不是你的」，
// 会把批次 ID 变成可枚举的资源（旧控制器同口径）。
var ErrMessageNotFound = errors.New("sms: 发送批次不存在")

// 批次状态词表（DB 与 spec 两套）。
const (
	messageStatusPending = "pending"
	messageStatusPartial = "partial"
	messageStatusSuccess = "success"
	messageStatusFailed  = "failed"
	messageStatusBlocked = "blocked"
	messageStatusUnknown = "unknown"

	messageAPIAccepted        = "accepted"
	messageAPISending         = "sending"
	messageAPISucceeded       = "succeeded"
	messageAPIPartiallyFailed = "partially_failed"
	messageAPIFailed          = "failed"
)

// messageStatusToAPI 是 DB → spec 的状态映射。
var messageStatusToAPI = map[string]string{
	messageStatusPending: messageAPISending,
	messageStatusPartial: messageAPIPartiallyFailed,
	messageStatusSuccess: messageAPISucceeded,
	messageStatusBlocked: messageAPIFailed,
	messageStatusUnknown: messageAPIFailed,
}

// messageStatusFilterDB 是 spec 筛选值 → DB 值集合的映射。
//
//   - `accepted` 与 `sending` 都落到 DB 的 `pending`：DB 只有一个中间态，
//     无法区分两者。返回空集会让「按 accepted 筛」永远看不到任何数据，
//     比两个筛选有重叠更难解释。
//   - `failed` 覆盖 DB 的三个终态失败：failed / blocked / unknown，与
//     `messageStatusToAPI` 把它们都呈现为 failed 保持一致——筛选结果必须与
//     列表里显示的状态自洽。
var messageStatusFilterDB = map[string][]string{
	messageAPIAccepted:        {messageStatusPending},
	messageAPISending:         {messageStatusPending},
	messageAPISucceeded:       {messageStatusSuccess},
	messageAPIPartiallyFailed: {messageStatusPartial},
	messageAPIFailed:          {messageStatusFailed, messageStatusBlocked, messageStatusUnknown},
}

// 收件人状态词表（DB → spec）。
//
// DB CHECK：pending / success / failed / blocked；spec：accepted / sent /
// delivered / blocked / failed。
//
//   - pending → accepted（平台已接收、尚未得到上游结果）
//   - success → sent（上游受理成功。DB 没有投递回执，映射成 delivered 会
//     谎称「已送达」）
//   - failed → failed、blocked → blocked
//   - 未知值原样透传
const (
	recipientStatusPending = "pending"
	recipientStatusSuccess = "success"
	recipientStatusFailed  = "failed"
	recipientStatusBlocked = "blocked"

	recipientAPIAccepted = "accepted"
	recipientAPISent     = "sent"
	recipientAPIFailed   = "failed"
	recipientAPIBlocked  = "blocked"
)

var recipientStatusToAPI = map[string]string{
	recipientStatusPending: recipientAPIAccepted,
	recipientStatusSuccess: recipientAPISent,
	recipientStatusFailed:  recipientAPIFailed,
	recipientStatusBlocked: recipientAPIBlocked,
}

// 聚合维度。
const (
	GroupByDay       = "day"
	GroupByTemplate  = "template"
	GroupBySignature = "signature"
)

// MessageRecord 是仓储返回的批次行（已裁剪，见文件头）。
type MessageRecord struct {
	ID uint64
	// BatchNo 是平台批次号（DB `message_id`），全局唯一。
	BatchNo string
	// SignatureID 可为 nil（未指定签名 / 直发正文）。
	SignatureID *uint64
	// SignatureName 是签名原文快照（DB `signature_name_snapshot`）。
	SignatureName string
	// TemplateID 可为 nil（直发正文批次）。
	TemplateID *uint64
	// TemplateName 来自 LEFT JOIN sms_templates；模板已删除或直发正文时为 nil。
	TemplateName *string
	// Status 是 DB 词表。
	Status string
	// RecipientCount 是去重后的号码数（DB `total_count`）。
	RecipientCount int64
	// SuccessCount 是发送成功的号码数。
	SuccessCount int64
	// BlockedCount 是被风控/黑名单拦截的号码数。
	BlockedCount int64
	// BillableCount 是平台计费条数（按受理成功条数）。
	BillableCount int64
	// ChargeCents 是本次从余额实际扣除的金额（DB `balance_cost_cents`，分）。
	ChargeCents int64
	CreatedAt   time.Time
}

// RecipientRecord 是号码级明细行。
//
// **刻意没有完整号码字段**：适配器只 SELECT `recipient_masked`，完整号码
// 不进入 Go 内存。新增字段时若想加 `Recipient`，message_test.go 的结构体
// 守卫测试会立即变红（见 TestRecipientRecordCarriesNoRawPhone）。
type RecipientRecord struct {
	ID uint64
	// PhoneMasked 是 DB `recipient_masked`（如 `138****1234`）。
	PhoneMasked string
	// Status 是 DB 词表（pending / success / failed / blocked）。
	Status string
	// ReasonText 是面向用户的拦截/失败原因（DB `reason_text`，非空串）。
	ReasonText string
	// ProviderCode 是上游错误码（DB `provider_code`，非空串）。
	ProviderCode string
	// BillableCount 是该号码的计费条数（成功且 > 0；长短信按段计）。
	BillableCount int64
}

// AggregateRecord 是一个聚合桶（仓储已按维度 GROUP BY）。
type AggregateRecord struct {
	// Key 是维度取值：日期（YYYY-MM-DD）/ 模板 ID / 签名 ID；NULL 归为 ""。
	Key           string
	Total         int64
	Success       int64
	Failed        int64
	Blocked       int64
	BillableCount int64
}

// MessageListQuery 是批次列表的查询条件。
//
// UserID **必须**由调用方据 claims 得出。Statuses 是 **DB 词表集合**（服务层
// 已完成 spec→DB 映射），空集合表示不过滤。From / To 为闭区间。
type MessageListQuery struct {
	UserID   uint64
	Statuses []string
	From     *time.Time
	To       *time.Time
	Limit    int
	Offset   int
}

// MessageAggregateQuery 是聚合查询条件（From / To 均为闭区间）。
type MessageAggregateQuery struct {
	UserID  uint64
	From    time.Time
	To      time.Time
	GroupBy string
}

// MessageReadRepository 是批次只读的持久化契约。
//
// 实现方必须保证：
//   - 所有查询按 `user_id` 收敛（`ListRecipients` 由服务层先做归属判定）；
//   - 无行时返回 `ErrMessageNotFound`（不是裸 `sql.ErrNoRows`）；
//   - 列表与配对数使用**逐字一致**的 WHERE；
//   - 收件人查询**只 SELECT `recipient_masked`**，不得读取 `recipient`。
type MessageReadRepository interface {
	ListMessages(ctx context.Context, q MessageListQuery) ([]MessageRecord, int64, error)
	GetMessage(ctx context.Context, userID, id uint64) (*MessageRecord, error)
	// ListRecipients 按批次主键分页读取号码明细（按 seq 升序）。
	ListRecipients(ctx context.Context, messageID uint64, limit, offset int) ([]RecipientRecord, int64, error)
	// AggregateMessages 按 q.GroupBy 分组汇总；结果顺序由适配器保证确定性。
	AggregateMessages(ctx context.Context, q MessageAggregateQuery) ([]AggregateRecord, error)
}

// MessageView 是 spec `SmsMessage` 的 JSON 形状。
//
// `signature_id` / `template_id` 为必填 string：DB 为 NULL 时输出 `""`
// （见文件头差异 2）。
type MessageView struct {
	ID             string  `json:"id"`
	BatchNo        string  `json:"batch_no"`
	SignatureID    string  `json:"signature_id"`
	SignatureName  string  `json:"signature_name"`
	TemplateID     string  `json:"template_id"`
	TemplateName   *string `json:"template_name,omitempty"`
	Status         string  `json:"status"`
	RecipientCount int64   `json:"recipient_count"`
	BillableCount  int64   `json:"billable_count"`
	SuccessCount   int64   `json:"success_count"`
	BlockedCount   int64   `json:"blocked_count"`
	ChargeCents    int64   `json:"charge_cents"`
	CreatedAt      string  `json:"created_at"`
}

// RecipientView 是 spec `SmsMessageRecipient` 的 JSON 形状。
//
// `phone_masked` 是唯一可下发的号码表示（硬约束）。
type RecipientView struct {
	ID            string  `json:"id"`
	PhoneMasked   string  `json:"phone_masked"`
	Status        string  `json:"status"`
	BlockedReason *string `json:"blocked_reason"`
	UpstreamCode  *string `json:"upstream_code"`
	Billable      bool    `json:"billable"`
	BillableCount int64   `json:"billable_count"`
	// Segments 取该号码的计费条数（长短信按段计），未计费时至少为 1
	// （spec `minimum: 1`）。
	Segments int64 `json:"segments"`
}

// AggregateBucketView 是 spec `SmsAggregateBucket` 的 JSON 形状。
type AggregateBucketView struct {
	Key           string `json:"key"`
	Total         int64  `json:"total"`
	Success       int64  `json:"success"`
	Failed        int64  `json:"failed"`
	Blocked       int64  `json:"blocked"`
	BillableCount int64  `json:"billable_count"`
}

// MessageReadService 是消息只读用例层。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewMessageReadService 构造。
type MessageReadService struct {
	repo MessageReadRepository
}

// NewMessageReadService 构造消息只读服务；repo 为 nil 直接拒绝（fail-closed）。
func NewMessageReadService(repo MessageReadRepository) (*MessageReadService, error) {
	if repo == nil {
		return nil, errors.New("sms: MessageReadRepository 不能为 nil（服务装配缺失）")
	}
	return &MessageReadService{repo: repo}, nil
}

// List 分页列出当前租户的发送批次。
//
// status 是 spec 值（accepted / sending / succeeded / partially_failed /
// failed），空串表示不过滤，其它值返回 422。from / to 为可空闭区间。
func (s *MessageReadService) List(
	ctx context.Context,
	userID uint64,
	status string,
	from, to *time.Time,
	limit, offset int,
) ([]MessageView, int64, error) {
	if err := s.ready(); err != nil {
		return nil, 0, err
	}
	if err := smsReadRequireUserID(userID, "发送记录列表"); err != nil {
		return nil, 0, err
	}
	statuses, err := messageStatusFilter(status)
	if err != nil {
		return nil, 0, err
	}
	if rerr := validateTimeRange(from, to); rerr != nil {
		return nil, 0, rerr
	}
	records, total, err := s.repo.ListMessages(ctx, MessageListQuery{
		UserID:   userID,
		Statuses: statuses,
		From:     from,
		To:       to,
		Limit:    limit,
		Offset:   offset,
	})
	if err != nil {
		return nil, 0, err
	}
	out := make([]MessageView, 0, len(records))
	for i := range records {
		out = append(out, newMessageView(&records[i]))
	}
	return out, total, nil
}

// Get 读取单个发送批次。
//
// 返回错误已带 404 语义且 `errors.Is(err, ErrMessageNotFound)` 成立。
func (s *MessageReadService) Get(ctx context.Context, userID, id uint64) (*MessageView, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if err := smsReadRequireUserID(userID, "发送记录详情"); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, smsReadInvalidID("批次 ID 必须为正整数")
	}
	rec, err := s.repo.GetMessage(ctx, userID, id)
	if err != nil {
		return nil, mapMessageReadError(err)
	}
	if rec == nil {
		return nil, errs.New(errs.CodePLTInternal, "批次读取未返回数据（实现缺陷）").
			WithCause(ErrMessageNotFound)
	}
	if rec.ID == 0 {
		return nil, errs.New(errs.CodePLTInternal, "批次缺少主键（适配器未填充 ID）").
			WithCause(ErrMessageNotFound)
	}
	view := newMessageView(rec)
	return &view, nil
}

// ListRecipients 分页读取批次下的号码级明细。
//
// **先按 user_id 读批次**：归属判定由 GetMessage 完成，随后才按批次主键查
// 明细。这样「他人批次的 recipient 行存在」也不会被读出来——若直接按
// message_id 查明细，越权会变成「404 但内部已经查过别人的数据」。
func (s *MessageReadService) ListRecipients(
	ctx context.Context, userID, id uint64, limit, offset int,
) ([]RecipientView, int64, error) {
	if err := s.ready(); err != nil {
		return nil, 0, err
	}
	if err := smsReadRequireUserID(userID, "号码明细"); err != nil {
		return nil, 0, err
	}
	if id == 0 {
		return nil, 0, smsReadInvalidID("批次 ID 必须为正整数")
	}
	rec, err := s.repo.GetMessage(ctx, userID, id)
	if err != nil {
		return nil, 0, mapMessageReadError(err)
	}
	if rec == nil || rec.ID == 0 {
		return nil, 0, errs.New(errs.CodePLTInternal, "批次读取未返回数据（实现缺陷）").
			WithCause(ErrMessageNotFound)
	}
	records, total, err := s.repo.ListRecipients(ctx, rec.ID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	out := make([]RecipientView, 0, len(records))
	for i := range records {
		out = append(out, newRecipientView(&records[i]))
	}
	return out, total, nil
}

// Aggregates 按维度汇总发送数据。
//
// from / to 为必填闭区间；groupBy 缺省 `day`，其它值返回 422。
func (s *MessageReadService) Aggregates(
	ctx context.Context, userID uint64, from, to time.Time, groupBy string,
) ([]AggregateBucketView, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if err := smsReadRequireUserID(userID, "发送聚合"); err != nil {
		return nil, err
	}
	if from.IsZero() || to.IsZero() {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"from 与 to 均为必填时间").
			WithFields(errs.FieldError{Field: "from", Message: "必填"})
	}
	if err := validateTimeRange(&from, &to); err != nil {
		return nil, err
	}
	if groupBy == "" {
		groupBy = GroupByDay
	}
	switch groupBy {
	case GroupByDay, GroupByTemplate, GroupBySignature:
	default:
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"group_by 只允许 day / template / signature，实际 %q", groupBy).
			WithFields(errs.FieldError{Field: "group_by", Message: "取值不在允许的维度内"})
	}
	records, err := s.repo.AggregateMessages(ctx, MessageAggregateQuery{
		UserID:  userID,
		From:    from,
		To:      to,
		GroupBy: groupBy,
	})
	if err != nil {
		return nil, err
	}
	out := make([]AggregateBucketView, 0, len(records))
	for i := range records {
		out = append(out, AggregateBucketView{
			Key:           records[i].Key,
			Total:         smsReadNonNegative(records[i].Total),
			Success:       smsReadNonNegative(records[i].Success),
			Failed:        smsReadNonNegative(records[i].Failed),
			Blocked:       smsReadNonNegative(records[i].Blocked),
			BillableCount: smsReadNonNegative(records[i].BillableCount),
		})
	}
	return out, nil
}

// ready 拒绝未初始化/绕过构造器的服务。
func (s *MessageReadService) ready() error {
	if s == nil || s.repo == nil {
		return errs.New(errs.CodePLTInternal,
			"sms: MessageReadService 未初始化（必须用 NewMessageReadService 构造）")
	}
	return nil
}

// messageStatusFilter 校验并翻译列表筛选的 status（spec 值 → DB 值集合）。
func messageStatusFilter(raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	dbStatuses, ok := messageStatusFilterDB[raw]
	if !ok {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"status 只允许 accepted / sending / succeeded / partially_failed / failed，实际 %q", raw).
			WithFields(errs.FieldError{Field: "status", Message: "取值不在允许的状态词表内"})
	}
	// 复制一份：调用方/适配器不得修改包级映射表。
	out := make([]string, len(dbStatuses))
	copy(out, dbStatuses)
	return out, nil
}

// validateTimeRange 校验可空时间区间。
func validateTimeRange(from, to *time.Time) error {
	if from != nil && to != nil && to.Before(*from) {
		return errs.New(errs.CodePLTValidationFailed, "to 不能早于 from").
			WithFields(errs.FieldError{Field: "to", Message: "不能早于 from"})
	}
	return nil
}

// newMessageView 把仓储行映射为 spec 形状。
func newMessageView(rec *MessageRecord) MessageView {
	return MessageView{
		ID:             smsReadFormatID(rec.ID),
		BatchNo:        rec.BatchNo,
		SignatureID:    smsReadIDOrEmpty(rec.SignatureID),
		SignatureName:  rec.SignatureName,
		TemplateID:     smsReadIDOrEmpty(rec.TemplateID),
		TemplateName:   rec.TemplateName,
		Status:         toAPIStatus(messageStatusToAPI, rec.Status),
		RecipientCount: smsReadNonNegative(rec.RecipientCount),
		BillableCount:  smsReadNonNegative(rec.BillableCount),
		SuccessCount:   smsReadNonNegative(rec.SuccessCount),
		BlockedCount:   smsReadNonNegative(rec.BlockedCount),
		ChargeCents:    rec.ChargeCents,
		CreatedAt:      rec.CreatedAt.UTC().Format(time.RFC3339),
	}
}

// newRecipientView 把明细行映射为 spec 形状。
//
// blocked_reason 取面向用户的原因文本（`reason_text`），为空时输出 null；
// upstream_code 取上游错误码，为空时输出 null。
func newRecipientView(rec *RecipientRecord) RecipientView {
	billable := rec.BillableCount > 0
	segments := rec.BillableCount
	if segments < 1 {
		segments = 1
	}
	return RecipientView{
		ID:            smsReadFormatID(rec.ID),
		PhoneMasked:   rec.PhoneMasked,
		Status:        toAPIStatus(recipientStatusToAPI, rec.Status),
		BlockedReason: smsReadOptionalString(rec.ReasonText),
		UpstreamCode:  smsReadOptionalString(rec.ProviderCode),
		Billable:      billable,
		BillableCount: smsReadNonNegative(rec.BillableCount),
		Segments:      segments,
	}
}

// mapMessageReadError 把仓储错误归一为对外错误。
func mapMessageReadError(err error) error {
	if errors.Is(err, ErrMessageNotFound) {
		return smsReadNotFound("发送记录不存在", ErrMessageNotFound)
	}
	return err
}

// smsReadInvalidID 构造 ID 参数校验错误（422）。
func smsReadInvalidID(detail string) error {
	return errs.New(errs.CodePLTValidationFailed, detail).
		WithFields(errs.FieldError{Field: "id", Message: "必须是正整数"})
}

// smsReadIDOrEmpty 把可空 ID 渲染为十进制字符串；nil 输出空串（spec 必填 string）。
func smsReadIDOrEmpty(id *uint64) string {
	if id == nil {
		return ""
	}
	return smsReadFormatID(*id)
}

// smsReadNonNegative 把计数收敛到 >= 0（spec 的 `minimum: 0`）。
//
// SUM() 在 MySQL 里返回 DECIMAL，驱动扫进 int64 不会为负；本函数是
// 「实现缺陷不得让响应带负号」的最后一道防线。
func smsReadNonNegative(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

// ── 装配清单（协调者在串行收口阶段必须完成）────────────────────────────
//
//  1. `buildHandlers` 里构造（与模板服务共用同一适配器）：
//
//     smsRead, err := adapter.NewSMSReadRepo(db)
//     smsMessages, err := sms.NewMessageReadService(smsRead)
//     smsTemplates, err := sms.NewTemplateReadService(smsRead)
//
//  2. client 路由组挂四条 GET（domain `"sms"`、wired=true）：
//
//     GET /client/sms/messages
//     GET /client/sms/messages/aggregates        ← 必须在 /messages/{id} 之前注册
//     GET /client/sms/messages/{id}
//     GET /client/sms/messages/{id}/recipients
//
//  3. spec 中 clientListSmsMessages / clientGetSmsMessage /
//     clientListSmsMessageRecipients / clientGetSmsMessageAggregates 四个
//     operation 的 `x-implemented` 改为 true。
//
//  4. 本文件导出的符号（协调者登记进 api.go 的导出清单）：
//     MessageRecord / RecipientRecord / AggregateRecord /
//     MessageListQuery / MessageAggregateQuery / MessageReadRepository /
//     MessageReadService / NewMessageReadService /
//     MessageView / RecipientView / AggregateBucketView /
//     ErrMessageNotFound / GroupByDay / GroupByTemplate / GroupBySignature
//
//  5. HTTP 层的参数解析约定（http.go 由另一位 agent 建立）：
//     - `status` 原样传 string，由服务层校验词表（非法即 422）；
//     - `from` / `to` 解析为 *time.Time（列表）或 time.Time（聚合，必填）；
//       解析失败应返回 422 而不是零值时间；
//     - `group_by` 原样传 string，空串表示 day；
//     - `page` / `page_size` 用 httpx.ParsePage，再取 Limit()/Offset()。
//     响应：列表用 `httpx.NewPage(page, total, views, r)`；聚合与
//     「platform 模板」这类不分页集合用 `map[string]any{"data": views}`。
