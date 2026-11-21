package sms

// 模板只读用例层的单测（不触库：用内存替身实现 TemplateReadRepository）。
//
// # 覆盖的四类
//
//  1. 成功路径：列表 / 平台列表 / 详情，含 spec 字段映射（status / category 词表）；
//  2. 参数校验：status 词表外的值 422、limit/offset 透传、ID 为 0 → 422；
//  3. 越权与不存在：适配器返回 ErrTemplateNotFound → 404 语义；适配器漏了
//     is_platform 条件时服务层要挡住（归属复核）；
//  4. 错误冒泡：仓储返回的包装错误原样冒泡（不吞、不归一成 500）。
//
// # 为什么单独钉「未知状态原样透传」
//
// 历史/自定义状态若被伪装成 draft，运营会以为「这条模板还能改」——而实际
// 状态未知。这条断言防止后来者把 toAPIStatus 改成「未知 → 默认值」。

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// fakeTemplateRepo 实现 TemplateReadRepository（只记录调用参数并回放数据）。
type fakeTemplateRepo struct {
	listRecords  []TemplateRecord
	listTotal    int64
	listErr      error
	listGotQuery TemplateListQuery

	platformRecords []TemplateRecord
	platformErr     error
	platformLimit   int

	getRecord *TemplateRecord
	getErr    error
	getUserID uint64
	getID     uint64
}

func (f *fakeTemplateRepo) ListTemplates(
	_ context.Context, q TemplateListQuery,
) ([]TemplateRecord, int64, error) {
	f.listGotQuery = q
	return f.listRecords, f.listTotal, f.listErr
}

func (f *fakeTemplateRepo) ListPlatformTemplates(
	_ context.Context, limit int,
) ([]TemplateRecord, error) {
	f.platformLimit = limit
	return f.platformRecords, f.platformErr
}

func (f *fakeTemplateRepo) GetTemplate(
	_ context.Context, userID, id uint64,
) (*TemplateRecord, error) {
	f.getUserID, f.getID = userID, id
	return f.getRecord, f.getErr
}

// mustTemplateService 构造服务（替身非 nil）。
func mustTemplateService(t *testing.T, repo TemplateReadRepository) *TemplateReadService {
	t.Helper()
	svc, err := NewTemplateReadService(repo)
	if err != nil {
		t.Fatalf("NewTemplateReadService: %v", err)
	}
	return svc
}

// templateSampleTime 是固定的创建时刻（避免依赖 time.Now）。
var templateSampleTime = time.Date(2026, 11, 18, 9, 30, 0, 0, time.UTC)

// ── 构造 ────────────────────────────────────────────────────────────────

// TestNewTemplateReadServiceRejectsNilRepo 构造器必须 fail-closed。
func TestNewTemplateReadServiceRejectsNilRepo(t *testing.T) {
	if _, err := NewTemplateReadService(nil); err == nil {
		t.Fatal("nil repo 应拒绝构造")
	}
}

// TestTemplateServiceZeroValueReturnsInternal 零值服务必须报 PLT_INTERNAL 而不是 panic。
func TestTemplateServiceZeroValueReturnsInternal(t *testing.T) {
	var svc TemplateReadService
	_, _, err := svc.List(context.Background(), 508, "", 20, 0)
	assertSMSReadErrCode(t, err, errs.CodePLTInternal)

	_, err = svc.ListPlatform(context.Background())
	assertSMSReadErrCode(t, err, errs.CodePLTInternal)

	_, err = svc.Get(context.Background(), 508, 1)
	assertSMSReadErrCode(t, err, errs.CodePLTInternal)
}

// ── 列表 ────────────────────────────────────────────────────────────────

// TestTemplateListMapsSpecVocabulary 列表必须按 spec 词表输出 status / category。
func TestTemplateListMapsSpecVocabulary(t *testing.T) {
	created := templateSampleTime
	repo := &fakeTemplateRepo{
		listTotal: 2,
		listRecords: []TemplateRecord{
			{
				ID: 11, UserID: 508, Name: "验证码模板",
				Content: "您的验证码{code}", Scene: "verify",
				Variables: []string{"code"}, Status: "pending",
				CreatedAt: &created,
			},
			{
				ID: 12, UserID: 508, Name: "营销模板",
				Content:   "限时优惠",
				Scene:     "marketing",
				Variables: []string{},
				Status:    "rejected", RejectReason: "含敏感词",
				CreatedAt: &created,
			},
		},
	}
	svc := mustTemplateService(t, repo)

	views, total, err := svc.List(context.Background(), 508, "pending_review", 20, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if total != 2 || len(views) != 2 {
		t.Fatalf("total/len = %d/%d，期望 2/2", total, len(views))
	}
	// status 筛选：spec 的 pending_review 必须被翻成落库值 pending。
	if repo.listGotQuery.Status != "pending" {
		t.Fatalf("筛选状态应翻译为 pending，实际 %q", repo.listGotQuery.Status)
	}
	if repo.listGotQuery.UserID != 508 || repo.listGotQuery.Limit != 20 || repo.listGotQuery.Offset != 0 {
		t.Fatalf("查询条件透传错误: %+v", repo.listGotQuery)
	}

	first := views[0]
	if first.ID != "11" || first.Name != "验证码模板" || first.Content != "您的验证码{code}" {
		t.Fatalf("主字段映射错误: %+v", first)
	}
	if first.Status != "pending_review" {
		t.Fatalf("DB pending 应映射为 pending_review，实际 %q", first.Status)
	}
	if first.Category != "verification" {
		t.Fatalf("scene verify 应映射为 verification，实际 %q", first.Category)
	}
	if first.SignatureID != nil || first.SignatureName != nil {
		t.Fatalf("signature_* 必须恒为 null（表无此列），实际 %v/%v", first.SignatureID, first.SignatureName)
	}
	if first.RejectReason != nil {
		t.Fatalf("空 reject_reason 应输出 null，实际 %v", *first.RejectReason)
	}
	if first.CreatedAt != "2026-11-18T09:30:00Z" {
		t.Fatalf("created_at 格式错误: %q", first.CreatedAt)
	}
	if len(first.Variables) != 1 || first.Variables[0] != "code" {
		t.Fatalf("variables 映射错误: %v", first.Variables)
	}

	second := views[1]
	if second.Status != "rejected" || second.Category != "marketing" {
		t.Fatalf("第二行词表映射错误: %+v", second)
	}
	if second.RejectReason == nil || *second.RejectReason != "含敏感词" {
		t.Fatalf("reject_reason 应回传原文，实际 %v", second.RejectReason)
	}
}

// TestTemplateListUnknownStatusPassesThrough 未登记的 DB 状态必须原样透传。
//
// 伪装成 draft 会让运营误判「这条模板还能改」；伪装成 approved 更危险。
func TestTemplateListUnknownStatusPassesThrough(t *testing.T) {
	repo := &fakeTemplateRepo{
		listTotal: 1,
		listRecords: []TemplateRecord{
			{ID: 21, UserID: 508, Name: "遗留模板", Scene: "notify", Status: "legacy_review"},
		},
	}
	svc := mustTemplateService(t, repo)

	views, _, err := svc.List(context.Background(), 508, "", 20, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if views[0].Status != "legacy_review" {
		t.Fatalf("未知状态必须原样透传，实际 %q", views[0].Status)
	}
}

// TestTemplateListUnknownScenePassesThrough 未知 scene 必须原样透传（不回落 marketing）。
func TestTemplateListUnknownScenePassesThrough(t *testing.T) {
	repo := &fakeTemplateRepo{
		listTotal: 1,
		listRecords: []TemplateRecord{
			{ID: 22, UserID: 508, Name: "自定义场景", Scene: "custom_scene", Status: "draft"},
		},
	}
	svc := mustTemplateService(t, repo)

	views, _, err := svc.List(context.Background(), 508, "", 20, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if views[0].Category != "custom_scene" {
		t.Fatalf("未知 scene 必须原样透传，实际 %q", views[0].Category)
	}
}

// TestTemplateListEmptyReturnsEmptySlice 无数据必须返回非 nil 空切片（JSON `[]`）。
func TestTemplateListEmptyReturnsEmptySlice(t *testing.T) {
	repo := &fakeTemplateRepo{}
	svc := mustTemplateService(t, repo)

	views, total, err := svc.List(context.Background(), 508, "", 20, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if total != 0 || views == nil || len(views) != 0 {
		t.Fatalf("期望非 nil 空切片与 total=0，实际 total=%d views=%#v", total, views)
	}
}

// TestTemplateListRejectsUnknownStatusFilter spec 词表外的筛选值必须 422（不是静默空列表）。
func TestTemplateListRejectsUnknownStatusFilter(t *testing.T) {
	repo := &fakeTemplateRepo{}
	svc := mustTemplateService(t, repo)

	_, _, err := svc.List(context.Background(), 508, "pending", 20, 0)
	assertSMSReadErrCode(t, err, errs.CodePLTValidationFailed)
	var e *errs.Error
	if !errors.As(err, &e) || len(e.Fields) != 1 || e.Fields[0].Field != "status" {
		t.Fatalf("应带 status 字段级错误，实际 %+v", err)
	}
	// 校验失败不应触达仓储。
	if repo.listGotQuery.UserID != 0 {
		t.Fatal("参数校验失败时不得调用仓储")
	}
}

// TestTemplateListRejectsZeroUserID user_id = 0 必须报错（不能静默返回空列表）。
func TestTemplateListRejectsZeroUserID(t *testing.T) {
	repo := &fakeTemplateRepo{}
	svc := mustTemplateService(t, repo)

	_, _, err := svc.List(context.Background(), 0, "", 20, 0)
	assertSMSReadErrCode(t, err, errs.CodePLTValidationFailed)
	if repo.listGotQuery.UserID != 0 {
		t.Fatal("user_id=0 时不得调用仓储")
	}
}

// TestTemplateListPropagatesRepoError 仓储错误必须原样冒泡（不得归一成 500）。
func TestTemplateListPropagatesRepoError(t *testing.T) {
	boom := fmt.Errorf("adapter: 连接断开: %w", errors.New("driver: bad connection"))
	repo := &fakeTemplateRepo{listErr: boom}
	svc := mustTemplateService(t, repo)

	_, _, err := svc.List(context.Background(), 508, "", 20, 0)
	if !errors.Is(err, boom) {
		t.Fatalf("仓储错误必须冒泡，实际 %v", err)
	}
}

// ── 平台模板 ────────────────────────────────────────────────────────────

// TestTemplatePlatformPassesLimitPlusOne 平台模板查询必须多取一条以检测越界。
func TestTemplatePlatformPassesLimitPlusOne(t *testing.T) {
	repo := &fakeTemplateRepo{
		platformRecords: []TemplateRecord{
			{ID: 1, IsPlatform: true, Name: "平台模板", Scene: "notify", Status: "approved"},
		},
	}
	svc := mustTemplateService(t, repo)

	views, err := svc.ListPlatform(context.Background())
	if err != nil {
		t.Fatalf("ListPlatform: %v", err)
	}
	if repo.platformLimit != templateMaxPlatformEntries+1 {
		t.Fatalf("limit 应为 %d，实际 %d", templateMaxPlatformEntries+1, repo.platformLimit)
	}
	if len(views) != 1 || !views[0].IsPlatform || views[0].Status != "approved" {
		t.Fatalf("平台模板映射错误: %+v", views)
	}
	if views[0].Category != "notification" {
		t.Fatalf("scene notify 应映射为 notification，实际 %q", views[0].Category)
	}
}

// TestTemplatePlatformOverLimitFailsExplicitly 超过上限必须显式失败而不是静默截断。
func TestTemplatePlatformOverLimitFailsExplicitly(t *testing.T) {
	// 用 uint64 计数器从源头避开 int → uint64 的有符号转换（gosec G115）。
	records := make([]TemplateRecord, templateMaxPlatformEntries+1)
	var id uint64
	for i := range records {
		id++
		records[i] = TemplateRecord{ID: id, IsPlatform: true, Status: "approved"}
	}
	repo := &fakeTemplateRepo{platformRecords: records}
	svc := mustTemplateService(t, repo)

	_, err := svc.ListPlatform(context.Background())
	assertSMSReadErrCode(t, err, errs.CodePLTInternal)
}

// TestTemplatePlatformPropagatesRepoError 平台模板查询错误必须冒泡。
func TestTemplatePlatformPropagatesRepoError(t *testing.T) {
	boom := errors.New("adapter: 查询超时")
	repo := &fakeTemplateRepo{platformErr: boom}
	svc := mustTemplateService(t, repo)

	_, err := svc.ListPlatform(context.Background())
	if !errors.Is(err, boom) {
		t.Fatalf("仓储错误必须冒泡，实际 %v", err)
	}
}

// ── 详情 ────────────────────────────────────────────────────────────────

// TestTemplateGetSuccess 详情的成功路径与 ID 传参顺序。
func TestTemplateGetSuccess(t *testing.T) {
	created := templateSampleTime
	repo := &fakeTemplateRepo{
		getRecord: &TemplateRecord{
			ID: 31, UserID: 508, Name: "通知模板", Content: "正文",
			Scene: "notify", Status: "approved", CreatedAt: &created,
		},
	}
	svc := mustTemplateService(t, repo)

	view, err := svc.Get(context.Background(), 508, 31)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if repo.getUserID != 508 || repo.getID != 31 {
		t.Fatalf("仓储参数顺序错误: userID=%d id=%d", repo.getUserID, repo.getID)
	}
	if view.ID != "31" || view.Status != "approved" || view.Category != "notification" {
		t.Fatalf("详情映射错误: %+v", view)
	}
}

// TestTemplateGetNotFound 仓储无行 → 404 语义，且域哨兵可判定。
func TestTemplateGetNotFound(t *testing.T) {
	repo := &fakeTemplateRepo{getErr: ErrTemplateNotFound}
	svc := mustTemplateService(t, repo)

	_, err := svc.Get(context.Background(), 508, 99)
	assertSMSReadErrCode(t, err, errs.CodePLTNotFound)
	if !errors.Is(err, ErrTemplateNotFound) {
		t.Fatalf("必须可用 errors.Is 判定 ErrTemplateNotFound，实际 %v", err)
	}
}

// TestTemplateGetRejectsPlatformTemplate 适配器漏了 is_platform 条件时服务层必须挡住。
//
// 这是归属复核的第二道防线：平台模板只能经 /templates/platform 读全集，
// 详情端点若把平台模板当租户模板下发，用户会看到「我的模板」里多出运营模板。
func TestTemplateGetRejectsPlatformTemplate(t *testing.T) {
	repo := &fakeTemplateRepo{
		getRecord: &TemplateRecord{ID: 41, UserID: 508, IsPlatform: true, Status: "approved"},
	}
	svc := mustTemplateService(t, repo)

	_, err := svc.Get(context.Background(), 508, 41)
	assertSMSReadErrCode(t, err, errs.CodePLTNotFound)
	if !errors.Is(err, ErrTemplateNotFound) {
		t.Fatalf("必须可用 errors.Is 判定 ErrTemplateNotFound，实际 %v", err)
	}
}

// TestTemplateGetRejectsForeignOwner 适配器返回他人模板时必须挡住（防御纵深）。
func TestTemplateGetRejectsForeignOwner(t *testing.T) {
	repo := &fakeTemplateRepo{
		getRecord: &TemplateRecord{ID: 42, UserID: 999, Status: "draft"},
	}
	svc := mustTemplateService(t, repo)

	_, err := svc.Get(context.Background(), 508, 42)
	assertSMSReadErrCode(t, err, errs.CodePLTNotFound)
}

// TestTemplateGetNilRecordIsInternalError 适配器返回 (nil, nil) 视为实现缺陷。
func TestTemplateGetNilRecordIsInternalError(t *testing.T) {
	repo := &fakeTemplateRepo{}
	svc := mustTemplateService(t, repo)

	_, err := svc.Get(context.Background(), 508, 51)
	assertSMSReadErrCode(t, err, errs.CodePLTInternal)
}

// TestTemplateGetRejectsZeroIDAndUser ID 为 0 / user_id 为 0 都必须 422。
func TestTemplateGetRejectsZeroIDAndUser(t *testing.T) {
	repo := &fakeTemplateRepo{getRecord: &TemplateRecord{ID: 1, UserID: 508}}
	svc := mustTemplateService(t, repo)

	_, err := svc.Get(context.Background(), 508, 0)
	assertSMSReadErrCode(t, err, errs.CodePLTValidationFailed)

	_, err = svc.Get(context.Background(), 0, 1)
	assertSMSReadErrCode(t, err, errs.CodePLTValidationFailed)

	if repo.getID != 0 || repo.getUserID != 0 {
		t.Fatal("参数校验失败时不得调用仓储")
	}
}

// TestTemplateGetPropagatesRepoError 非哨兵错误必须冒泡（不得伪装成 404）。
func TestTemplateGetPropagatesRepoError(t *testing.T) {
	boom := errors.New("adapter: 读库失败")
	repo := &fakeTemplateRepo{getErr: boom}
	svc := mustTemplateService(t, repo)

	_, err := svc.Get(context.Background(), 508, 61)
	if !errors.Is(err, boom) {
		t.Fatalf("仓储错误必须冒泡，实际 %v", err)
	}
}

// assertSMSReadErrCode 断言错误是 *errs.Error 且 code 匹配。
func assertSMSReadErrCode(t *testing.T, err error, want errs.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望错误 %s，实际 nil", want)
	}
	e := errs.As(err)
	if e == nil {
		t.Fatalf("期望业务错误 %s，实际非业务错误: %v", want, err)
	}
	if e.Code != want {
		t.Fatalf("错误码 = %s，期望 %s（detail=%s）", e.Code, want, e.Detail)
	}
}
