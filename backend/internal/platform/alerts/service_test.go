package alerts

// 领域层测试：状态机、CAS 失败的 404/409 区分、参数校验、故障上抛。
//
// # 用什么驱动
//
// 全部用**内存替身**（fakeRepo），不碰数据库。本包的失效模式是
// 「分支漏了或顺序错了」（确认/关闭的前置状态、CAS 失败后如何区分不存在与
// 冲突、校验是否在写库之前），与 SQL 无关——SQL 由
// `cmd/adapter/alerts_test.go` 的 sqlmock 用例单独钉死。
//
// # 必须钉死的几件事
//
//  1. **操作人为 0 必须拒绝**：0 写进 `acknowledged_by` / `resolved_by`
//     就是「无人操作」，闭环留痕永久失效。
//  2. **CAS 0 行 → 先 Get**：不存在给 404、状态不符给 409。顺序错了会把
//     「ID 打错」报成「已被处理」。
//  3. **Get 自身故障不得降级成 404/409**：DB 故障是 500。
//  4. **resolution 校验在写库之前**：太短/太长/空都不得触发仓储调用。
//  5. **limit/offset 越界在调用仓储之前拒绝**。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ─────────────────────────────────────────────────────────────
// 夹具
// ─────────────────────────────────────────────────────────────

var testNow = time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)

// fakeRepo 是 Repository 的内存替身。
type fakeRepo struct {
	// records 按 id 索引。
	records map[uint64]*Record
	// order 是 List 的返回顺序（模拟 SQL 的 created_at DESC, id DESC）。
	order []uint64

	// 故障注入
	listErr    error
	countErr   error
	getErr     error
	ackErr     error
	resolveErr error

	// 调参记录
	listCalls  []listCall
	ackCalls   []ackCall
	rsvCalls   []resolveCall
	countCalls int
	getCalls   int
}

type listCall struct {
	filter        Filter
	limit, offset int
}

type ackCall struct {
	id, adminID uint64
	at          time.Time
}

type resolveCall struct {
	id, adminID uint64
	resolution  string
	at          time.Time
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{records: map[uint64]*Record{}}
}

// add 插入一条记录（同时维护 order）。
func (f *fakeRepo) add(rec *Record) {
	f.records[rec.ID] = rec
	f.order = append([]uint64{rec.ID}, f.order...)
}

func (f *fakeRepo) List(_ context.Context, filter Filter, limit, offset int) ([]Record, error) {
	f.listCalls = append(f.listCalls, listCall{filter: filter, limit: limit, offset: offset})
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]Record, 0, len(f.order))
	for _, id := range f.order {
		rec := f.records[id]
		if rec == nil {
			continue
		}
		if filter.Status != "" && rec.Status != string(filter.Status) {
			continue
		}
		if filter.Severity != "" && rec.Severity != string(filter.Severity) {
			continue
		}
		out = append(out, *rec)
	}
	if offset > len(out) {
		offset = len(out)
	}
	rest := out[offset:]
	if limit < len(rest) {
		rest = rest[:limit]
	}
	return rest, nil
}

func (f *fakeRepo) Count(_ context.Context, filter Filter) (int, error) {
	f.countCalls++
	if f.countErr != nil {
		return 0, f.countErr
	}
	n := 0
	for _, rec := range f.records {
		if filter.Status != "" && rec.Status != string(filter.Status) {
			continue
		}
		if filter.Severity != "" && rec.Severity != string(filter.Severity) {
			continue
		}
		n++
	}
	return n, nil
}

func (f *fakeRepo) Get(_ context.Context, id uint64) (*Record, error) {
	f.getCalls++
	if f.getErr != nil {
		return nil, f.getErr
	}
	rec, ok := f.records[id]
	if !ok {
		return nil, ErrAlertNotFound
	}
	cp := *rec
	return &cp, nil
}

func (f *fakeRepo) Acknowledge(_ context.Context, id, adminID uint64, at time.Time) (bool, error) {
	f.ackCalls = append(f.ackCalls, ackCall{id: id, adminID: adminID, at: at})
	if f.ackErr != nil {
		return false, f.ackErr
	}
	rec, ok := f.records[id]
	if !ok || rec.Status != string(StatusOpen) {
		return false, nil
	}
	by := adminID
	t := at
	rec.Status = string(StatusAcknowledged)
	rec.AcknowledgedBy = &by
	rec.AcknowledgedAt = &t
	return true, nil
}

func (f *fakeRepo) Resolve(_ context.Context, id, adminID uint64, resolution string, at time.Time) (bool, error) {
	f.rsvCalls = append(f.rsvCalls, resolveCall{id: id, adminID: adminID, resolution: resolution, at: at})
	if f.resolveErr != nil {
		return false, f.resolveErr
	}
	rec, ok := f.records[id]
	if !ok || (rec.Status != string(StatusOpen) && rec.Status != string(StatusAcknowledged)) {
		return false, nil
	}
	by := adminID
	t := at
	note := resolution
	rec.Status = string(StatusResolved)
	rec.ResolvedBy = &by
	rec.ResolvedAt = &t
	rec.Resolution = &note
	if rec.AcknowledgedAt == nil {
		ack := at
		rec.AcknowledgedAt = &ack
	}
	return true, nil
}

// mustService 构造用例集；失败即用例失败。
func mustService(t *testing.T, repo Repository) *Service {
	t.Helper()
	svc, err := NewService(ServiceDeps{
		Repository: repo,
		Clock:      func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

// openAlert 返回一条 open 告警。
func openAlert(id uint64) *Record {
	return &Record{
		ID:        id,
		Kind:      string(KindScheduleFailure),
		Severity:  string(SeverityWarning),
		Status:    string(StatusOpen),
		Message:   "定时任务 service-auto-renew 连续失败 3 次",
		CreatedAt: testNow.Add(-time.Hour),
	}
}

// errCode 取业务错误码；非业务错误返回空。
func errCode(t *testing.T, err error) errs.Code {
	t.Helper()
	e := errs.As(err)
	if e == nil {
		return ""
	}
	return e.Code
}

// ─────────────────────────────────────────────────────────────
// 构造器
// ─────────────────────────────────────────────────────────────

// TestNewServiceRejectsNilRepository fail-closed。
func TestNewServiceRejectsNilRepository(t *testing.T) {
	if _, err := NewService(ServiceDeps{}); err == nil {
		t.Fatal("nil 仓储必须拒绝构造")
	}
}

// TestNewServiceDefaultsClock nil Clock 回落 time.Now（不 panic）。
func TestNewServiceDefaultsClock(t *testing.T) {
	svc, err := NewService(ServiceDeps{Repository: newFakeRepo()})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if svc.clock == nil {
		t.Fatal("clock 不得为 nil")
	}
	if got := svc.clock(); got.IsZero() {
		t.Error("默认时钟返回了零值")
	}
}

// ─────────────────────────────────────────────────────────────
// 列表
// ─────────────────────────────────────────────────────────────

// TestListFiltersAndPages 筛选透传 + 分页参数。
func TestListFiltersAndPages(t *testing.T) {
	repo := newFakeRepo()
	a := openAlert(1)
	repo.add(a)
	repo.add(&Record{ID: 2, Kind: string(KindStuckPayments), Severity: string(SeverityCritical),
		Status: string(StatusResolved), Message: "滞留支付 3 笔", CreatedAt: testNow})

	svc := mustService(t, repo)
	page, err := svc.List(context.Background(), Filter{Status: StatusOpen}, 20, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != 1 {
		t.Fatalf("筛选结果错误: %+v", page.Items)
	}
	if page.Total != 1 {
		t.Errorf("total 应为 1，实际 %d", page.Total)
	}
	if len(repo.listCalls) != 1 || repo.listCalls[0].limit != 20 || repo.listCalls[0].offset != 0 {
		t.Errorf("分页参数未透传: %+v", repo.listCalls)
	}
	if repo.countCalls != 1 {
		t.Errorf("Count 应调用一次，实际 %d", repo.countCalls)
	}
}

// TestListRejectsBadPaging 越界在调用仓储之前拒绝（422）。
func TestListRejectsBadPaging(t *testing.T) {
	cases := []struct {
		name          string
		limit, offset int
	}{
		{"limit=0", 0, 0},
		{"limit=101", 101, 0},
		{"offset<0", 20, -1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := newFakeRepo()
			svc := mustService(t, repo)
			_, err := svc.List(context.Background(), Filter{}, c.limit, c.offset)
			if code := errCode(t, err); code != errs.CodePLTValidationFailed {
				t.Fatalf("应为 422，实际 code=%q err=%v", code, err)
			}
			if len(repo.listCalls) != 0 {
				t.Error("参数非法时不得调用仓储")
			}
		})
	}
}

// TestListRejectsBadFilter 非法筛选取值 422（而不是静默返回全部）。
func TestListRejectsBadFilter(t *testing.T) {
	repo := newFakeRepo()
	svc := mustService(t, repo)
	if _, err := svc.List(context.Background(), Filter{Status: "opne"}, 20, 0); err == nil {
		t.Fatal("非法 status 必须报错")
	}
	if _, err := svc.List(context.Background(), Filter{Severity: "fatal"}, 20, 0); err == nil {
		t.Fatal("非法 severity 必须报错")
	}
	if len(repo.listCalls) != 0 {
		t.Error("筛选非法时不得调用仓储")
	}
}

// TestListPropagatesRepoFailure 仓储故障上抛（不得吞成空页）。
func TestListPropagatesRepoFailure(t *testing.T) {
	repo := newFakeRepo()
	repo.listErr = errors.New("connection refused")
	svc := mustService(t, repo)
	_, err := svc.List(context.Background(), Filter{}, 20, 0)
	if err == nil {
		t.Fatal("仓储故障必须上抛")
	}
	if !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("应保留底层原因（供日志排障）: %v", err)
	}
}

// TestListCountFailure 计数故障同上。
func TestListCountFailure(t *testing.T) {
	repo := newFakeRepo()
	repo.countErr = errors.New("deadlock")
	svc := mustService(t, repo)
	if _, err := svc.List(context.Background(), Filter{}, 20, 0); err == nil {
		t.Fatal("计数故障必须上抛")
	}
}

// ─────────────────────────────────────────────────────────────
// 确认
// ─────────────────────────────────────────────────────────────

// TestAcknowledgeOpenSucceeds open → acknowledged，并写入操作人与时刻。
func TestAcknowledgeOpenSucceeds(t *testing.T) {
	repo := newFakeRepo()
	repo.add(openAlert(7))
	svc := mustService(t, repo)

	if err := svc.Acknowledge(context.Background(), 7, 42); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	rec := repo.records[7]
	if rec.Status != string(StatusAcknowledged) {
		t.Errorf("状态应为 acknowledged，实际 %s", rec.Status)
	}
	if rec.AcknowledgedBy == nil || *rec.AcknowledgedBy != 42 {
		t.Errorf("acknowledged_by 应为 42，实际 %v", rec.AcknowledgedBy)
	}
	if len(repo.ackCalls) != 1 || !repo.ackCalls[0].at.Equal(testNow) {
		t.Errorf("时刻应取自注入时钟: %+v", repo.ackCalls)
	}
}

// TestAcknowledgeAlreadyAcknowledged 重复确认 → 409，且不覆盖原操作人。
func TestAcknowledgeAlreadyAcknowledged(t *testing.T) {
	repo := newFakeRepo()
	rec := openAlert(7)
	rec.Status = string(StatusAcknowledged)
	by := uint64(1)
	rec.AcknowledgedBy = &by
	repo.add(rec)
	svc := mustService(t, repo)

	err := svc.Acknowledge(context.Background(), 7, 42)
	if !errors.Is(err, ErrAlertConflict) {
		t.Fatalf("应为 ErrAlertConflict，实际 %v", err)
	}
	if repo.records[7].AcknowledgedBy == nil || *repo.records[7].AcknowledgedBy != 1 {
		t.Error("原确认人不得被覆盖")
	}
}

// TestAcknowledgeResolvedConflicts 已解决再确认 → 409。
func TestAcknowledgeResolvedConflicts(t *testing.T) {
	repo := newFakeRepo()
	rec := openAlert(7)
	rec.Status = string(StatusResolved)
	repo.add(rec)
	svc := mustService(t, repo)
	if err := svc.Acknowledge(context.Background(), 7, 42); !errors.Is(err, ErrAlertConflict) {
		t.Fatalf("应为 ErrAlertConflict，实际 %v", err)
	}
}

// TestAcknowledgeNotFoundByCAS CAS 失败 + Get 不存在 → 404。
func TestAcknowledgeNotFoundByCAS(t *testing.T) {
	repo := newFakeRepo()
	svc := mustService(t, repo)
	err := svc.Acknowledge(context.Background(), 999, 42)
	if !errors.Is(err, ErrAlertNotFound) {
		t.Fatalf("应为 ErrAlertNotFound，实际 %v", err)
	}
	if repo.getCalls != 1 {
		t.Errorf("CAS 失败后必须回读一次（区分 404/409），实际 %d 次", repo.getCalls)
	}
}

// TestAcknowledgeZeroAdmin 操作人为 0 → 403，且不调用仓储。
func TestAcknowledgeZeroAdmin(t *testing.T) {
	repo := newFakeRepo()
	repo.add(openAlert(7))
	svc := mustService(t, repo)
	err := svc.Acknowledge(context.Background(), 7, 0)
	if code := errCode(t, err); code != errs.CodeIDNForbidden {
		t.Fatalf("应为 403（IDN_FORBIDDEN），实际 code=%q err=%v", code, err)
	}
	if len(repo.ackCalls) != 0 {
		t.Error("无操作人时不得写库")
	}
}

// TestAcknowledgeGetFailureNotMasked 回读故障必须上抛，不得伪装成 404/409。
func TestAcknowledgeGetFailureNotMasked(t *testing.T) {
	repo := newFakeRepo()
	repo.add(openAlert(7))
	repo.getErr = errors.New("db down")
	// 让 CAS 也失败，才会走到回读分支。
	repo.records[7].Status = string(StatusResolved)
	svc := mustService(t, repo)

	err := svc.Acknowledge(context.Background(), 7, 42)
	if err == nil {
		t.Fatal("回读故障必须上抛")
	}
	if errors.Is(err, ErrAlertNotFound) || errors.Is(err, ErrAlertConflict) {
		t.Fatalf("DB 故障不得伪装成 404/409: %v", err)
	}
}

// TestAcknowledgeRepoFailure 写入故障上抛（500）。
func TestAcknowledgeRepoFailure(t *testing.T) {
	repo := newFakeRepo()
	repo.add(openAlert(7))
	repo.ackErr = errors.New("lock wait timeout")
	svc := mustService(t, repo)
	if err := svc.Acknowledge(context.Background(), 7, 42); err == nil {
		t.Fatal("写入故障必须上抛")
	}
}

// ─────────────────────────────────────────────────────────────
// 关闭
// ─────────────────────────────────────────────────────────────

// TestResolveFromOpenSucceeds 从 open 直接关闭（跳过确认）必须成功。
func TestResolveFromOpenSucceeds(t *testing.T) {
	repo := newFakeRepo()
	repo.add(openAlert(7))
	svc := mustService(t, repo)

	if err := svc.Resolve(context.Background(), 7, 42, "已扩容并复核对账差异"); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	rec := repo.records[7]
	if rec.Status != string(StatusResolved) {
		t.Errorf("状态应为 resolved，实际 %s", rec.Status)
	}
	if rec.ResolvedBy == nil || *rec.ResolvedBy != 42 {
		t.Errorf("resolved_by 应为 42，实际 %v", rec.ResolvedBy)
	}
	if rec.Resolution == nil || *rec.Resolution != "已扩容并复核对账差异" {
		t.Errorf("resolution 未落库: %v", rec.Resolution)
	}
	if rec.AcknowledgedAt == nil {
		t.Error("跳过确认时 acknowledged_at 必须补齐（ck_alert_ack_consistency）")
	}
	if rec.AcknowledgedBy != nil {
		t.Error("跳过确认时 acknowledged_by 必须保持 NULL（不得伪造确认人）")
	}
}

// TestResolveFromAcknowledgedSucceeds 已确认 → 已解决。
func TestResolveFromAcknowledgedSucceeds(t *testing.T) {
	repo := newFakeRepo()
	rec := openAlert(7)
	rec.Status = string(StatusAcknowledged)
	ackAt := testNow.Add(-time.Minute)
	ackBy := uint64(1)
	rec.AcknowledgedAt = &ackAt
	rec.AcknowledgedBy = &ackBy
	repo.add(rec)
	svc := mustService(t, repo)

	if err := svc.Resolve(context.Background(), 7, 42, "服务商已恢复"); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	// 确认人不得被改成关闭人。
	if repo.records[7].AcknowledgedBy == nil || *repo.records[7].AcknowledgedBy != 1 {
		t.Error("确认人不得被覆盖")
	}
}

// TestResolveAlreadyResolved 已闭环 → 409。
func TestResolveAlreadyResolved(t *testing.T) {
	repo := newFakeRepo()
	rec := openAlert(7)
	rec.Status = string(StatusResolved)
	repo.add(rec)
	svc := mustService(t, repo)
	if err := svc.Resolve(context.Background(), 7, 42, "已经处理过了"); !errors.Is(err, ErrAlertConflict) {
		t.Fatalf("应为 ErrAlertConflict，实际 %v", err)
	}
}

// TestResolveNotFoundByCAS CAS 失败 + Get 不存在 → 404。
func TestResolveNotFoundByCAS(t *testing.T) {
	repo := newFakeRepo()
	svc := mustService(t, repo)
	if err := svc.Resolve(context.Background(), 999, 42, "不存在的告警"); !errors.Is(err, ErrAlertNotFound) {
		t.Fatalf("应为 ErrAlertNotFound，实际 %v", err)
	}
}

// TestResolveValidatesResolution 校验在写库之前，且三种非法值都被拒。
func TestResolveValidatesResolution(t *testing.T) {
	cases := []struct{ name, resolution string }{
		{"空串", ""},
		{"全空白", "   \t\n "},
		{"过短", "好的"},
		{"过长", strings.Repeat("长", ResolutionMaxRunes+1)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := newFakeRepo()
			repo.add(openAlert(7))
			svc := mustService(t, repo)
			err := svc.Resolve(context.Background(), 7, 42, c.resolution)
			if code := errCode(t, err); code != errs.CodePLTValidationFailed {
				t.Fatalf("应为 422，实际 code=%q err=%v", code, err)
			}
			if len(repo.rsvCalls) != 0 {
				t.Error("校验失败时不得写库")
			}
		})
	}
}

// TestResolveTrimsResolution 首尾空白必须去掉（落库值与校验值一致）。
func TestResolveTrimsResolution(t *testing.T) {
	repo := newFakeRepo()
	repo.add(openAlert(7))
	svc := mustService(t, repo)
	if err := svc.Resolve(context.Background(), 7, 42, "  已重启任务并确认恢复  "); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got := repo.rsvCalls[0].resolution; got != "已重启任务并确认恢复" {
		t.Errorf("落库值未去空白: %q", got)
	}
}

// TestResolveZeroAdmin 操作人为 0 → 403。
func TestResolveZeroAdmin(t *testing.T) {
	repo := newFakeRepo()
	repo.add(openAlert(7))
	svc := mustService(t, repo)
	err := svc.Resolve(context.Background(), 7, 0, "已处理完成并复核")
	if code := errCode(t, err); code != errs.CodeIDNForbidden {
		t.Fatalf("应为 403，实际 code=%q err=%v", code, err)
	}
	if len(repo.rsvCalls) != 0 {
		t.Error("无操作人时不得写库")
	}
}

// TestResolveRepoFailure 写入故障上抛。
func TestResolveRepoFailure(t *testing.T) {
	repo := newFakeRepo()
	repo.add(openAlert(7))
	repo.resolveErr = errors.New("check constraint violated")
	svc := mustService(t, repo)
	if err := svc.Resolve(context.Background(), 7, 42, "已处理完成并复核"); err == nil {
		t.Fatal("写入故障必须上抛")
	}
}

// ─────────────────────────────────────────────────────────────
// 枚举与视图
// ─────────────────────────────────────────────────────────────

// TestStatusValid 契约闭集。
func TestStatusValid(t *testing.T) {
	for _, s := range []Status{StatusOpen, StatusAcknowledged, StatusResolved} {
		if !s.Valid() {
			t.Errorf("%s 应合法", s)
		}
	}
	for _, s := range []Status{"", "closed", "OPEN"} {
		if s.Valid() {
			t.Errorf("%q 不应合法", s)
		}
	}
}

// TestSeverityValid 契约闭集。
func TestSeverityValid(t *testing.T) {
	for _, s := range []Severity{SeverityInfo, SeverityWarning, SeverityCritical} {
		if !s.Valid() {
			t.Errorf("%s 应合法", s)
		}
	}
	for _, s := range []Severity{"", "fatal", "WARN"} {
		if s.Valid() {
			t.Errorf("%q 不应合法", s)
		}
	}
}

// TestKindValid 契约闭集（八个值，一个都不能少）。
func TestKindValid(t *testing.T) {
	kinds := []Kind{
		KindScheduleFailure, KindBackupVerifyFailed, KindBackupRestoreDrillFailed,
		KindReconciliationDiffsOpen, KindStuckPayments, KindAckPending,
		KindQuotaExhausted, KindPluginManifestTampered,
	}
	for _, k := range kinds {
		if !k.Valid() {
			t.Errorf("%s 应合法", k)
		}
	}
	if Kind("unknown_kind").Valid() {
		t.Error("未登记 kind 不应合法")
	}
}

// TestViewMapsAllFields 视图字段逐一映射，时刻统一 UTC。
func TestViewMapsAllFields(t *testing.T) {
	resType, resID := "invoice", "123"
	ackBy := uint64(42)
	note := "已处理"
	local := testNow.In(time.FixedZone("CST", 8*3600))
	rec := &Record{
		ID: 7, Kind: string(KindReconciliationDiffsOpen), Severity: string(SeverityCritical),
		Status: string(StatusResolved), Message: "对账差异 3 笔",
		ResourceType: &resType, ResourceID: &resID,
		AcknowledgedBy: &ackBy, ResolvedAt: &local, Resolution: &note,
		CreatedAt: local,
	}
	v := rec.View()
	if v.ID != "7" {
		t.Errorf("id 应为十进制字符串，实际 %q", v.ID)
	}
	if v.AcknowledgedBy == nil || *v.AcknowledgedBy != "42" {
		t.Errorf("acknowledged_by 应为 \"42\"，实际 %v", v.AcknowledgedBy)
	}
	if v.CreatedAt.Location() != time.UTC {
		t.Errorf("created_at 必须转 UTC，实际 %s", v.CreatedAt.Location())
	}
	if v.ResolvedAt == nil || v.ResolvedAt.Location() != time.UTC {
		t.Error("resolved_at 必须转 UTC")
	}
	if v.ResourceType == nil || *v.ResourceType != "invoice" {
		t.Errorf("resource_type 映射错误: %v", v.ResourceType)
	}
}

// TestViewNilSafe nil 记录返回零值（不 panic）。
func TestViewNilSafe(t *testing.T) {
	var rec *Record
	if got := rec.View(); got.ID != "" {
		t.Errorf("nil 记录应返回零值视图，实际 %+v", got)
	}
	if got := rec.StatusEnum(); got != "" {
		t.Errorf("nil 记录的状态应为空，实际 %q", got)
	}
}

// TestViewDoesNotAliasPointers 视图与记录不得共享指针（回避别名问题）。
func TestViewDoesNotAliasPointers(t *testing.T) {
	note := "已处理"
	rec := &Record{ID: 1, Resolution: &note, CreatedAt: testNow}
	v := rec.View()
	*rec.Resolution = "改过了"
	if v.Resolution == nil || *v.Resolution != "已处理" {
		t.Errorf("视图与记录共享了指针: %v", v.Resolution)
	}
}

// TestParseFiltersEmpty 空串表示不筛选。
func TestParseFiltersEmpty(t *testing.T) {
	s, err := ParseStatusFilter("  ")
	if err != nil || s != "" {
		t.Errorf("空串应返回空筛选: %q %v", s, err)
	}
	sev, err := ParseSeverityFilter("")
	if err != nil || sev != "" {
		t.Errorf("空串应返回空筛选: %q %v", sev, err)
	}
}

// TestParseFiltersInvalid 非法值 422（带字段名）。
func TestParseFiltersInvalid(t *testing.T) {
	_, err := ParseStatusFilter("done")
	if code := errCode(t, err); code != errs.CodePLTValidationFailed {
		t.Fatalf("应为 422，实际 %q", code)
	}
	e := errs.As(err)
	if len(e.Fields) != 1 || e.Fields[0].Field != "status" {
		t.Errorf("字段级错误应指向 status: %+v", e.Fields)
	}

	_, err = ParseSeverityFilter("fatal")
	e = errs.As(err)
	if len(e.Fields) != 1 || e.Fields[0].Field != "severity" {
		t.Errorf("字段级错误应指向 severity: %+v", e.Fields)
	}
}
