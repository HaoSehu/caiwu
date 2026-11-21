package sms

// 消息（发送批次）只读用例层的单测（不触库）。
//
// # 覆盖的四类
//
//  1. 成功路径：列表 / 详情 / 号码明细 / 聚合，含 spec 字段映射与状态词表；
//  2. 参数校验：status 与 group_by 词表外的值 422、from/to 必填与区间倒置、
//     ID 为 0 → 422；
//  3. 越权：适配器返回 ErrMessageNotFound → 404 语义；明细端点**先判归属**
//     再查明细（不得凭 message_id 直接查别人的号码）；
//  4. 错误冒泡：仓储错误原样透传。
//
// # 脱敏测试（本文件重点）
//
// 三重断言，缺一不可：
//
//	TestRecipientJSONNeverContainsRawPhone     端到端：响应 JSON 里不含完整号码
//	TestRecipientRecordCarriesNoRawPhoneField 结构守卫：RecipientRecord 没有
//	                                           任何可能承载完整号码的字段
//	TestMessageViewOmitsForbiddenColumns      结构守卫：MessageView 不含
//	                                           request_snapshot / provider_message_id
//
// 第一重证明「当前实现是对的」，第二三重证明「后来者加一个字段也会立刻变红」。
// 单靠第一重不够：如果有人在 RecipientRecord 上加 `Recipient string` 但暂时
// 没有映射到 DTO，端到端测试仍然全绿，而隐患已经写进代码。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// fakeMessageRepo 实现 MessageReadRepository。
type fakeMessageRepo struct {
	listRecords  []MessageRecord
	listTotal    int64
	listErr      error
	listGotQuery MessageListQuery

	getRecord *MessageRecord
	getErr    error
	// getCalls 记录 GetMessage 被调用的 (userID, id) 序列，用于断言归属判定顺序。
	getCalls [][2]uint64

	recipientRecords []RecipientRecord
	recipientTotal   int64
	recipientErr     error
	recipientBatchID uint64
	recipientLimit   int
	recipientOffset  int
	// recipientCalled 在 ListRecipients 被调用时置真（用于断言「先判归属」）。
	recipientCalled bool

	aggregateRecords []AggregateRecord
	aggregateErr     error
	aggregateGot     MessageAggregateQuery
}

func (f *fakeMessageRepo) ListMessages(
	_ context.Context, q MessageListQuery,
) ([]MessageRecord, int64, error) {
	f.listGotQuery = q
	return f.listRecords, f.listTotal, f.listErr
}

func (f *fakeMessageRepo) GetMessage(
	_ context.Context, userID, id uint64,
) (*MessageRecord, error) {
	f.getCalls = append(f.getCalls, [2]uint64{userID, id})
	return f.getRecord, f.getErr
}

func (f *fakeMessageRepo) ListRecipients(
	_ context.Context, messageID uint64, limit, offset int,
) ([]RecipientRecord, int64, error) {
	f.recipientCalled = true
	f.recipientBatchID = messageID
	f.recipientLimit, f.recipientOffset = limit, offset
	return f.recipientRecords, f.recipientTotal, f.recipientErr
}

func (f *fakeMessageRepo) AggregateMessages(
	_ context.Context, q MessageAggregateQuery,
) ([]AggregateRecord, error) {
	f.aggregateGot = q
	return f.aggregateRecords, f.aggregateErr
}

// mustMessageService 构造服务（替身非 nil）。
func mustMessageService(t *testing.T, repo MessageReadRepository) *MessageReadService {
	t.Helper()
	svc, err := NewMessageReadService(repo)
	if err != nil {
		t.Fatalf("NewMessageReadService: %v", err)
	}
	return svc
}

// messageSampleTime 是固定的批次创建时刻。
var messageSampleTime = time.Date(2026, 11, 18, 10, 15, 0, 0, time.UTC)

// ── 构造 ────────────────────────────────────────────────────────────────

// TestNewMessageReadServiceRejectsNilRepo 构造器必须 fail-closed。
func TestNewMessageReadServiceRejectsNilRepo(t *testing.T) {
	if _, err := NewMessageReadService(nil); err == nil {
		t.Fatal("nil repo 应拒绝构造")
	}
}

// TestMessageServiceZeroValueReturnsInternal 零值服务必须报 PLT_INTERNAL。
func TestMessageServiceZeroValueReturnsInternal(t *testing.T) {
	var svc MessageReadService
	_, _, err := svc.List(context.Background(), 508, "", nil, nil, 20, 0)
	assertSMSReadErrCode(t, err, errs.CodePLTInternal)

	_, err = svc.Get(context.Background(), 508, 1)
	assertSMSReadErrCode(t, err, errs.CodePLTInternal)

	_, _, err = svc.ListRecipients(context.Background(), 508, 1, 20, 0)
	assertSMSReadErrCode(t, err, errs.CodePLTInternal)

	_, err = svc.Aggregates(context.Background(), 508, messageSampleTime, messageSampleTime, "")
	assertSMSReadErrCode(t, err, errs.CodePLTInternal)
}

// ── 列表 ────────────────────────────────────────────────────────────────

// TestMessageListMapsSpecFieldsAndVocabulary 列表必须按 spec 输出字段与状态。
func TestMessageListMapsSpecFieldsAndVocabulary(t *testing.T) {
	sigID := uint64(7)
	tplID := uint64(31)
	tplName := "通知模板"
	from := messageSampleTime.Add(-24 * time.Hour)
	to := messageSampleTime

	repo := &fakeMessageRepo{
		listTotal: 2,
		listRecords: []MessageRecord{
			{
				ID: 101, BatchNo: "SMS261118ABCD1234",
				SignatureID: &sigID, SignatureName: "【云平台】",
				TemplateID: &tplID, TemplateName: &tplName,
				Status:         "partial",
				RecipientCount: 10, SuccessCount: 7, BlockedCount: 1,
				BillableCount: 7, ChargeCents: 70,
				CreatedAt: messageSampleTime,
			},
			{
				// 直发正文批次：没有模板，也没有签名。
				ID: 102, BatchNo: "SMS261118EFGH5678",
				Status:         "success",
				RecipientCount: 1, SuccessCount: 1,
				BillableCount: 1, ChargeCents: 10,
				CreatedAt: messageSampleTime,
			},
		},
	}
	svc := mustMessageService(t, repo)

	views, total, err := svc.List(context.Background(), 508, "partially_failed", &from, &to, 20, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if total != 2 || len(views) != 2 {
		t.Fatalf("total/len = %d/%d，期望 2/2", total, len(views))
	}
	// spec 的 partially_failed → 落库 partial。
	if len(repo.listGotQuery.Statuses) != 1 || repo.listGotQuery.Statuses[0] != "partial" {
		t.Fatalf("筛选状态应翻译为 [partial]，实际 %v", repo.listGotQuery.Statuses)
	}
	if repo.listGotQuery.From == nil || !repo.listGotQuery.From.Equal(from) {
		t.Fatalf("from 透传错误: %v", repo.listGotQuery.From)
	}
	if repo.listGotQuery.To == nil || !repo.listGotQuery.To.Equal(to) {
		t.Fatalf("to 透传错误: %v", repo.listGotQuery.To)
	}

	first := views[0]
	if first.ID != "101" || first.BatchNo != "SMS261118ABCD1234" {
		t.Fatalf("主字段映射错误: %+v", first)
	}
	if first.SignatureID != "7" || first.SignatureName != "【云平台】" {
		t.Fatalf("签名映射错误: %+v", first)
	}
	if first.TemplateID != "31" || first.TemplateName == nil || *first.TemplateName != "通知模板" {
		t.Fatalf("模板映射错误: %+v", first)
	}
	if first.Status != "partially_failed" {
		t.Fatalf("DB partial 应映射为 partially_failed，实际 %q", first.Status)
	}
	// 列序漂移的典型症状：三个相邻计数被读成邻居的值。
	if first.RecipientCount != 10 || first.SuccessCount != 7 || first.BlockedCount != 1 {
		t.Fatalf("计数映射错误（列序漂移？）: %d/%d/%d",
			first.RecipientCount, first.SuccessCount, first.BlockedCount)
	}
	if first.BillableCount != 7 || first.ChargeCents != 70 {
		t.Fatalf("计费映射错误: billable=%d charge=%d", first.BillableCount, first.ChargeCents)
	}
	if first.CreatedAt != "2026-11-18T10:15:00Z" {
		t.Fatalf("created_at 格式错误: %q", first.CreatedAt)
	}

	// 直发正文：spec 必填 string 但 DB 是 NULL → 空串（不编造 0，见 message.go 差异 2）。
	second := views[1]
	if second.SignatureID != "" || second.TemplateID != "" {
		t.Fatalf("NULL ID 应输出空串，实际 signature=%q template=%q",
			second.SignatureID, second.TemplateID)
	}
	if second.TemplateName != nil {
		t.Fatalf("无模板时 template_name 应为 null，实际 %v", *second.TemplateName)
	}
	if second.Status != "succeeded" {
		t.Fatalf("DB success 应映射为 succeeded，实际 %q", second.Status)
	}
}

// TestMessageStatusFailedFilterCoversAllTerminalFailures spec 的 failed 必须覆盖
// 落库 failed / blocked / unknown 三个状态。
//
// 三条状态在列表里都呈现为 failed；若筛选只查 failed 一列，用户会看到
// 「列表里有 failed，按 failed 筛却少了几条」。
func TestMessageStatusFailedFilterCoversAllTerminalFailures(t *testing.T) {
	repo := &fakeMessageRepo{}
	svc := mustMessageService(t, repo)

	if _, _, err := svc.List(context.Background(), 508, "failed", nil, nil, 20, 0); err != nil {
		t.Fatalf("List: %v", err)
	}
	got := repo.listGotQuery.Statuses
	want := map[string]bool{"failed": true, "blocked": true, "unknown": true}
	if len(got) != len(want) {
		t.Fatalf("failed 筛选应覆盖 %d 个落库状态，实际 %v", len(want), got)
	}
	for _, s := range got {
		if !want[s] {
			t.Fatalf("failed 筛选出现意外状态 %q（全量 %v）", s, got)
		}
	}
}

// TestMessageStatusSendingAndAcceptedMapToPending sending 与 accepted 都落到 pending。
func TestMessageStatusSendingAndAcceptedMapToPending(t *testing.T) {
	for _, spec := range []string{"accepted", "sending"} {
		repo := &fakeMessageRepo{}
		svc := mustMessageService(t, repo)
		if _, _, err := svc.List(context.Background(), 508, spec, nil, nil, 20, 0); err != nil {
			t.Fatalf("List(%s): %v", spec, err)
		}
		if len(repo.listGotQuery.Statuses) != 1 || repo.listGotQuery.Statuses[0] != "pending" {
			t.Fatalf("%s 应映射为 [pending]，实际 %v", spec, repo.listGotQuery.Statuses)
		}
	}
}

// TestMessageListUnknownDBStatusPassesThrough 未登记的 DB 状态原样透传。
func TestMessageListUnknownDBStatusPassesThrough(t *testing.T) {
	repo := &fakeMessageRepo{
		listTotal: 1,
		listRecords: []MessageRecord{
			{ID: 103, BatchNo: "SMS-LEGACY", Status: "queued_v2", CreatedAt: messageSampleTime},
		},
	}
	svc := mustMessageService(t, repo)

	views, _, err := svc.List(context.Background(), 508, "", nil, nil, 20, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if views[0].Status != "queued_v2" {
		t.Fatalf("未知状态必须原样透传，实际 %q", views[0].Status)
	}
}

// TestMessageListRejectsBadParams 筛选词表 / 时间区间 / user_id 的校验。
func TestMessageListRejectsBadParams(t *testing.T) {
	repo := &fakeMessageRepo{}
	svc := mustMessageService(t, repo)
	early, late := messageSampleTime, messageSampleTime.Add(-time.Hour)

	cases := []struct {
		name   string
		userID uint64
		status string
		from   *time.Time
		to     *time.Time
		field  string
	}{
		{"未知状态", 508, "blocked", nil, nil, "status"},
		{"user_id 为 0", 0, "", nil, nil, ""},
		{"区间倒置", 508, "", &early, &late, "to"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := svc.List(context.Background(), tc.userID, tc.status, tc.from, tc.to, 20, 0)
			assertSMSReadErrCode(t, err, errs.CodePLTValidationFailed)
			if tc.field != "" {
				var e *errs.Error
				if !errors.As(err, &e) || len(e.Fields) == 0 || e.Fields[0].Field != tc.field {
					t.Fatalf("应带 %s 字段级错误，实际 %+v", tc.field, err)
				}
			}
		})
	}
	if repo.listGotQuery.UserID != 0 {
		t.Fatal("参数校验失败时不得调用仓储")
	}
}

// TestMessageListPropagatesRepoError 仓储错误必须冒泡。
func TestMessageListPropagatesRepoError(t *testing.T) {
	boom := fmt.Errorf("adapter: 查询失败: %w", errors.New("timeout"))
	repo := &fakeMessageRepo{listErr: boom}
	svc := mustMessageService(t, repo)

	_, _, err := svc.List(context.Background(), 508, "", nil, nil, 20, 0)
	if !errors.Is(err, boom) {
		t.Fatalf("仓储错误必须冒泡，实际 %v", err)
	}
}

// ── 详情 ────────────────────────────────────────────────────────────────

// TestMessageGetSuccess 详情成功路径与参数顺序。
func TestMessageGetSuccess(t *testing.T) {
	repo := &fakeMessageRepo{
		getRecord: &MessageRecord{
			ID: 201, BatchNo: "SMS261118ZZZZ9999", Status: "blocked",
			RecipientCount: 5, BlockedCount: 5, CreatedAt: messageSampleTime,
		},
	}
	svc := mustMessageService(t, repo)

	view, err := svc.Get(context.Background(), 508, 201)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if repo.getCalls[0] != [2]uint64{508, 201} {
		t.Fatalf("仓储参数应为 (userID=508, id=201)，实际 %v", repo.getCalls[0])
	}
	if view.ID != "201" || view.Status != "failed" {
		t.Fatalf("blocked 应映射为 failed，实际 %+v", view)
	}
}

// TestMessageGetNotFound 无行 → 404 语义且哨兵可判定。
func TestMessageGetNotFound(t *testing.T) {
	repo := &fakeMessageRepo{getErr: ErrMessageNotFound}
	svc := mustMessageService(t, repo)

	_, err := svc.Get(context.Background(), 508, 202)
	assertSMSReadErrCode(t, err, errs.CodePLTNotFound)
	if !errors.Is(err, ErrMessageNotFound) {
		t.Fatalf("必须可用 errors.Is 判定 ErrMessageNotFound，实际 %v", err)
	}
}

// TestMessageGetRejectsZeroIDs ID / user_id 为 0 都必须 422。
func TestMessageGetRejectsZeroIDs(t *testing.T) {
	repo := &fakeMessageRepo{getRecord: &MessageRecord{ID: 1}}
	svc := mustMessageService(t, repo)

	_, err := svc.Get(context.Background(), 508, 0)
	assertSMSReadErrCode(t, err, errs.CodePLTValidationFailed)

	_, err = svc.Get(context.Background(), 0, 1)
	assertSMSReadErrCode(t, err, errs.CodePLTValidationFailed)

	if len(repo.getCalls) != 0 {
		t.Fatal("参数校验失败时不得调用仓储")
	}
}

// TestMessageGetNilRecordIsInternalError 适配器返回 (nil, nil) 视为实现缺陷。
func TestMessageGetNilRecordIsInternalError(t *testing.T) {
	repo := &fakeMessageRepo{}
	svc := mustMessageService(t, repo)

	_, err := svc.Get(context.Background(), 508, 203)
	assertSMSReadErrCode(t, err, errs.CodePLTInternal)
}

// TestMessageGetPropagatesRepoError 非哨兵错误必须冒泡。
func TestMessageGetPropagatesRepoError(t *testing.T) {
	boom := errors.New("adapter: 读库失败")
	repo := &fakeMessageRepo{getErr: boom}
	svc := mustMessageService(t, repo)

	_, err := svc.Get(context.Background(), 508, 204)
	if !errors.Is(err, boom) {
		t.Fatalf("仓储错误必须冒泡，实际 %v", err)
	}
}

// ── 号码明细 ────────────────────────────────────────────────────────────

// TestMessageRecipientsChecksOwnershipBeforeListing 明细端点必须**先判归属**再查明细。
//
// 若直接按 message_id 查明细，越权请求会在返回 404 之前就已经读过别人的
// 号码数据——即便响应里没有，也是一次未被授权的数据访问。
func TestMessageRecipientsChecksOwnershipBeforeListing(t *testing.T) {
	repo := &fakeMessageRepo{getErr: ErrMessageNotFound}
	svc := mustMessageService(t, repo)

	_, _, err := svc.ListRecipients(context.Background(), 508, 301, 20, 0)
	assertSMSReadErrCode(t, err, errs.CodePLTNotFound)
	if repo.recipientCalled {
		t.Fatal("归属判定失败时必须**不得**查询号码明细")
	}
}

// TestMessageRecipientsUsesBatchPrimaryKey 明细必须按批次**主键**（而非路径里的任意值）查询。
func TestMessageRecipientsUsesBatchPrimaryKey(t *testing.T) {
	repo := &fakeMessageRepo{
		getRecord:      &MessageRecord{ID: 77, Status: "success"},
		recipientTotal: 1,
		recipientRecords: []RecipientRecord{
			{ID: 9001, PhoneMasked: "138****1234", Status: "success", BillableCount: 2},
		},
	}
	svc := mustMessageService(t, repo)

	views, total, err := svc.ListRecipients(context.Background(), 508, 77, 20, 0)
	if err != nil {
		t.Fatalf("ListRecipients: %v", err)
	}
	if repo.getCalls[0] != [2]uint64{508, 77} {
		t.Fatalf("必须先按 (userID, id) 判归属，实际 %v", repo.getCalls[0])
	}
	if repo.recipientBatchID != 77 || repo.recipientLimit != 20 || repo.recipientOffset != 0 {
		t.Fatalf("明细查询参数错误: batch=%d limit=%d offset=%d",
			repo.recipientBatchID, repo.recipientLimit, repo.recipientOffset)
	}
	if total != 1 || len(views) != 1 {
		t.Fatalf("total/len = %d/%d", total, len(views))
	}

	got := views[0]
	if got.ID != "9001" || got.PhoneMasked != "138****1234" {
		t.Fatalf("主字段映射错误: %+v", got)
	}
	if got.Status != "sent" {
		t.Fatalf("DB success 应映射为 sent，实际 %q", got.Status)
	}
	if !got.Billable || got.BillableCount != 2 || got.Segments != 2 {
		t.Fatalf("计费映射错误（长短信按段）: billable=%v count=%d segments=%d",
			got.Billable, got.BillableCount, got.Segments)
	}
	// 空串原因/错误码 → null。
	if got.BlockedReason != nil || got.UpstreamCode != nil {
		t.Fatalf("空 reason/provider_code 应输出 null，实际 %v/%v", got.BlockedReason, got.UpstreamCode)
	}
}

// TestMessageRecipientSegmentsAtLeastOne 未计费的号码 segments 至少为 1（spec minimum: 1）。
func TestMessageRecipientSegmentsAtLeastOne(t *testing.T) {
	repo := &fakeMessageRepo{
		getRecord: &MessageRecord{ID: 78},
		recipientRecords: []RecipientRecord{
			{ID: 9101, PhoneMasked: "139****0000", Status: "blocked", ReasonText: "触发频控", BillableCount: 0},
		},
	}
	svc := mustMessageService(t, repo)

	views, _, err := svc.ListRecipients(context.Background(), 508, 78, 20, 0)
	if err != nil {
		t.Fatalf("ListRecipients: %v", err)
	}
	got := views[0]
	if got.Billable {
		t.Fatal("0 计费条数时 billable 必须为 false")
	}
	if got.Segments != 1 {
		t.Fatalf("未计费号码 segments 应为 1，实际 %d", got.Segments)
	}
	if got.Status != "blocked" || got.BlockedReason == nil || *got.BlockedReason != "触发频控" {
		t.Fatalf("拦截原因映射错误: %+v", got)
	}
}

// TestMessageRecipientsPropagatesRepoError 明细查询错误必须冒泡。
func TestMessageRecipientsPropagatesRepoError(t *testing.T) {
	boom := errors.New("adapter: 明细查询失败")
	repo := &fakeMessageRepo{
		getRecord:    &MessageRecord{ID: 79},
		recipientErr: boom,
	}
	svc := mustMessageService(t, repo)

	_, _, err := svc.ListRecipients(context.Background(), 508, 79, 20, 0)
	if !errors.Is(err, boom) {
		t.Fatalf("仓储错误必须冒泡，实际 %v", err)
	}
}

// ── 聚合 ────────────────────────────────────────────────────────────────

// TestMessageAggregatesDefaultsToDay group_by 缺省为 day，并可透传区间。
func TestMessageAggregatesDefaultsToDay(t *testing.T) {
	from := messageSampleTime.Add(-7 * 24 * time.Hour)
	repo := &fakeMessageRepo{
		aggregateRecords: []AggregateRecord{
			{Key: "2026-11-17", Total: 30, Success: 25, Failed: 3, Blocked: 2, BillableCount: 25},
		},
	}
	svc := mustMessageService(t, repo)

	views, err := svc.Aggregates(context.Background(), 508, from, messageSampleTime, "")
	if err != nil {
		t.Fatalf("Aggregates: %v", err)
	}
	if repo.aggregateGot.GroupBy != GroupByDay {
		t.Fatalf("缺省 group_by 应为 day，实际 %q", repo.aggregateGot.GroupBy)
	}
	if !repo.aggregateGot.From.Equal(from) || !repo.aggregateGot.To.Equal(messageSampleTime) {
		t.Fatalf("区间透传错误: %+v", repo.aggregateGot)
	}
	if len(views) != 1 || views[0].Key != "2026-11-17" || views[0].Total != 30 {
		t.Fatalf("聚合映射错误: %+v", views)
	}
	if views[0].BillableCount != 25 || views[0].Blocked != 2 {
		t.Fatalf("计费/拦截映射错误: %+v", views[0])
	}
}

// TestMessageAggregatesRejectsBadGroupBy 词表外的 group_by 必须 422。
func TestMessageAggregatesRejectsBadGroupBy(t *testing.T) {
	repo := &fakeMessageRepo{}
	svc := mustMessageService(t, repo)

	_, err := svc.Aggregates(context.Background(), 508, messageSampleTime, messageSampleTime, "status")
	assertSMSReadErrCode(t, err, errs.CodePLTValidationFailed)
	var e *errs.Error
	if !errors.As(err, &e) || len(e.Fields) == 0 || e.Fields[0].Field != "group_by" {
		t.Fatalf("应带 group_by 字段级错误，实际 %+v", err)
	}
	if repo.aggregateGot.GroupBy != "" {
		t.Fatal("参数校验失败时不得调用仓储")
	}
}

// TestMessageAggregatesRequiresRange from / to 必填且不得倒置。
func TestMessageAggregatesRequiresRange(t *testing.T) {
	repo := &fakeMessageRepo{}
	svc := mustMessageService(t, repo)

	_, err := svc.Aggregates(context.Background(), 508, time.Time{}, messageSampleTime, "")
	assertSMSReadErrCode(t, err, errs.CodePLTValidationFailed)

	later := messageSampleTime.Add(time.Hour)
	_, err = svc.Aggregates(context.Background(), 508, later, messageSampleTime, "")
	assertSMSReadErrCode(t, err, errs.CodePLTValidationFailed)

	_, err = svc.Aggregates(context.Background(), 0, messageSampleTime, messageSampleTime, "")
	assertSMSReadErrCode(t, err, errs.CodePLTValidationFailed)

	if repo.aggregateGot.UserID != 0 {
		t.Fatal("参数校验失败时不得调用仓储")
	}
}

// TestMessageAggregatesClampsNegative 负计数必须收敛为 0（spec minimum: 0）。
func TestMessageAggregatesClampsNegative(t *testing.T) {
	repo := &fakeMessageRepo{
		aggregateRecords: []AggregateRecord{
			{Key: "2026-11-17", Total: -1, Success: -2, Failed: -3, Blocked: -4, BillableCount: -5},
		},
	}
	svc := mustMessageService(t, repo)

	views, err := svc.Aggregates(context.Background(), 508, messageSampleTime, messageSampleTime, "template")
	if err != nil {
		t.Fatalf("Aggregates: %v", err)
	}
	got := views[0]
	if got.Total != 0 || got.Success != 0 || got.Failed != 0 || got.Blocked != 0 || got.BillableCount != 0 {
		t.Fatalf("负计数必须收敛为 0，实际 %+v", got)
	}
}

// TestMessageAggregatesPropagatesRepoError 聚合查询错误必须冒泡。
func TestMessageAggregatesPropagatesRepoError(t *testing.T) {
	boom := errors.New("adapter: 聚合失败")
	repo := &fakeMessageRepo{aggregateErr: boom}
	svc := mustMessageService(t, repo)

	_, err := svc.Aggregates(context.Background(), 508, messageSampleTime, messageSampleTime, "")
	if !errors.Is(err, boom) {
		t.Fatalf("仓储错误必须冒泡，实际 %v", err)
	}
}

// ── 脱敏（本文件重点）──────────────────────────────────────────────────

// rawPhone 是测试用的完整号码（11 位，真实手机号格式）。
//
// 刻意选一个不会在任何 ID / 计数 / 时间戳里偶然出现的值：若它出现在 JSON
// 里，只可能来自「完整号码被下发」这一条路径。
const rawPhone = "13812341234"

// TestRecipientJSONNeverContainsRawPhone 端到端：号码明细的响应 JSON 里
// **不得**出现完整号码。
//
// 构造一条「DB 里 recipient 是完整号码」的数据（模拟真实存储：recipient 列
// 存完整号码或其密文，recipient_masked 存展示值），服务层只拿到 masked，
// 序列化后断言整个 JSON 文本不含完整号码、也不含其连续子串。
func TestRecipientJSONNeverContainsRawPhone(t *testing.T) {
	repo := &fakeMessageRepo{
		getRecord:      &MessageRecord{ID: 401, Status: "success"},
		recipientTotal: 1,
		recipientRecords: []RecipientRecord{
			{
				ID: 5501,
				// 适配器只读 recipient_masked（见 cmd/adapter/sms_message.go）。
				PhoneMasked: "138****1234",
				Status:      "success", BillableCount: 1,
			},
		},
	}
	svc := mustMessageService(t, repo)

	views, _, err := svc.ListRecipients(context.Background(), 508, 401, 20, 0)
	if err != nil {
		t.Fatalf("ListRecipients: %v", err)
	}

	// 单个对象与整页响应都要检查：分页信封会再包一层，任何一层泄露都算失败。
	one, err := json.Marshal(views[0])
	if err != nil {
		t.Fatalf("marshal RecipientView: %v", err)
	}
	page, err := json.Marshal(map[string]any{"data": views, "total": 1})
	if err != nil {
		t.Fatalf("marshal page: %v", err)
	}
	for _, payload := range []struct {
		name string
		body []byte
	}{
		{"单项", one},
		{"分页", page},
	} {
		text := string(payload.body)
		if strings.Contains(text, rawPhone) {
			t.Fatalf("%s响应出现完整号码 %s：%s", payload.name, rawPhone, text)
		}
		// 掩码前的 3 位 + 4 位连续片段也不得出现（防止「拼接还原」的近似泄露）。
		for _, fragment := range []string{"1381234", "2341234", "12341234"} {
			if strings.Contains(text, fragment) {
				t.Fatalf("%s响应出现号码片段 %s：%s", payload.name, fragment, text)
			}
		}
	}

	// 正向断言：脱敏值必须在响应里（脱敏不能靠「什么都不给」实现）。
	if !strings.Contains(string(page), `"phone_masked":"138****1234"`) {
		t.Fatalf("响应应包含 recipient_masked 原值，实际 %s", page)
	}
}

// TestRecipientRecordCarriesNoRawPhoneField 结构守卫：RecipientRecord 不得有
// 任何可能承载完整号码的字段。
//
// 命名白名单极窄：只允许 masked 形式。允许一个泛化的 `Recipient string`
// 就等于给未来某次「顺手透传」留下入口——而端到端测试不会红（因为 DTO
// 没映射它），直到有人真把它接进 DTO。
func TestRecipientRecordCarriesNoRawPhoneField(t *testing.T) {
	allowed := map[string]bool{
		"ID":            true,
		"PhoneMasked":   true,
		"Status":        true,
		"ReasonText":    true,
		"ProviderCode":  true,
		"BillableCount": true,
	}
	typ := reflect.TypeOf(RecipientRecord{})
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		if !allowed[name] {
			t.Fatalf("RecipientRecord 新增了字段 %q：完整号码与内部标识不得进入领域模型，"+
				"如确需新字段请先更新本守卫并在报告里说明理由", name)
		}
	}
	// 反向确认：最终 JSON 里也只有 masked 形态。
	view := RecipientView{ID: "1", PhoneMasked: "138****1234", Status: "sent", Segments: 1}
	body, err := json.Marshal(view)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(body), `"recipient"`) || strings.Contains(string(body), `"recipient_hash"`) {
		t.Fatalf("RecipientView 不得含 recipient / recipient_hash 字段：%s", body)
	}
}

// TestMessageViewOmitsForbiddenColumns 结构守卫：批次响应不得含敏感/内部列。
//
// 三条硬约束：
//   - `request_snapshot_json`：请求原文（可能含号码明文与客户参数）；
//   - `provider_message_id`：上游内部批次号；
//   - `content_rendered`：渲染后正文（可能含验证码）。
func TestMessageViewOmitsForbiddenColumns(t *testing.T) {
	forbidden := []string{
		"request_snapshot", "snapshot_json", "provider_message_id",
		"content_rendered", "idempotency_key", "request_hash",
		"api_key_id", "ip_address", "trace_id", "error_message",
		"unit_price_cents", "consumed_count", "package_consumed",
	}
	typ := reflect.TypeOf(MessageView{})
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		lower := strings.ToLower(name)
		for _, bad := range forbidden {
			norm := strings.ReplaceAll(bad, "_", "")
			if strings.Contains(strings.ReplaceAll(lower, "_", ""), norm) {
				t.Fatalf("MessageView 出现禁止字段 %q（对应列 %s）", name, bad)
			}
		}
	}

	// JSON 键名同样不能出现（含 omitempty 的字段也算）。
	view := MessageView{ID: "1", BatchNo: "SMS-X", Status: "succeeded", CreatedAt: "2026-11-18T00:00:00Z"}
	body, err := json.Marshal(view)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, bad := range forbidden {
		if strings.Contains(string(body), bad) {
			t.Fatalf("MessageView JSON 出现禁止键 %q：%s", bad, body)
		}
	}
}
