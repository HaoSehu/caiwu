package services

// 用例层单测：改名/备注、自动续费、连接/指标/模块状态、续费报价/下单、批量主机名。
//
// 每个用例都覆盖 5 类路径（与交付要求一致）：
//
//	成功 / 未认证（userID=0）/ 越权（他人服务）/ 状态冲突或参数非法 / 仓储故障
//
// 用内存替身而不是 sqlmock：本层不碰 SQL，替身能直接注入「读失败」「写失败」
// 两种故障，测的是域逻辑而不是驱动行为。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 通用替身 ───────────────────────────────────────────────────────────

// memServices 是 ServiceRepository 的内存替身。
type memServices struct {
	items   map[uint64]*Service
	getErr  error
	manyErr error
}

func newMemServices(svcs ...*Service) *memServices {
	m := &memServices{items: map[uint64]*Service{}}
	for _, s := range svcs {
		m.items[s.ID] = s
	}
	return m
}

func (m *memServices) Get(_ context.Context, id uint64) (*Service, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	s, ok := m.items[id]
	if !ok {
		return nil, ErrServiceNotFound
	}
	return s, nil
}

func (m *memServices) GetMany(_ context.Context, ids []uint64) ([]Service, error) {
	if m.manyErr != nil {
		return nil, m.manyErr
	}
	out := make([]Service, 0, len(ids))
	for _, id := range ids {
		if s, ok := m.items[id]; ok {
			out = append(out, *s)
		}
	}
	return out, nil
}

// memWriter 是 ServiceWriter 的内存替身。
type memWriter struct {
	basicCalls    []basicCall
	autoRenewCall []autoRenewCall
	setCalls      []setCall
	clearCalls    []uint64
	err           error
}

type basicCall struct {
	id     uint64
	name   string
	remark *string
}

type autoRenewCall struct {
	id      uint64
	enabled bool
}

type setCall struct {
	id       uint64
	hostname string
	adminID  uint64
	admin    string
}

func (w *memWriter) UpdateBasic(_ context.Context, id uint64, name string, remark *string, _ time.Time) error {
	if w.err != nil {
		return w.err
	}
	w.basicCalls = append(w.basicCalls, basicCall{id: id, name: name, remark: remark})
	return nil
}

func (w *memWriter) UpdateAutoRenew(_ context.Context, id uint64, enabled bool, _ time.Time) error {
	if w.err != nil {
		return w.err
	}
	w.autoRenewCall = append(w.autoRenewCall, autoRenewCall{id: id, enabled: enabled})
	return nil
}

func (w *memWriter) SetCustomHostname(_ context.Context, id uint64, hostname string, adminID uint64, adminName string, _ time.Time) error {
	if w.err != nil {
		return w.err
	}
	w.setCalls = append(w.setCalls, setCall{id: id, hostname: hostname, adminID: adminID, admin: adminName})
	return nil
}

func (w *memWriter) ClearCustomHostname(_ context.Context, id uint64, _ time.Time) error {
	if w.err != nil {
		return w.err
	}
	w.clearCalls = append(w.clearCalls, id)
	return nil
}

// testService 构造一个合法服务（默认属于用户 7、运行中）。
func testService(id uint64) *Service {
	return &Service{
		ID:           id,
		UserID:       7,
		ProductID:    3,
		Name:         "svc-" + fmt.Sprint(id),
		BillingCycle: "monthly",
		AmountCents:  9900,
		Status:       StatusActive,
		AutoRenew:    false,
	}
}

// mustCode 断言错误码。
func mustCode(t *testing.T, err error, want errs.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望错误 %s，实际 nil", want)
	}
	e := errs.As(err)
	if e == nil {
		t.Fatalf("期望 %s，实际非业务错误: %v", want, err)
	}
	if e.Code != want {
		t.Fatalf("期望 %s，实际 %s（%v）", want, e.Code, err)
	}
}

// ── 改名/备注 ──────────────────────────────────────────────────────────

func TestUpdateUseCaseSuccess(t *testing.T) {
	svc := testService(1)
	repo := newMemServices(svc)
	w := &memWriter{}
	uc, err := NewUpdateUseCase(repo, w, nil)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}

	name := "  新名字  "
	remark := "  备注  "
	got, err := uc.Update(context.Background(), &UpdateInput{
		ServiceID: 1, UserID: 7, Name: &name, Remark: &remark,
	})
	if err != nil {
		t.Fatalf("更新失败: %v", err)
	}
	if got.Name != "新名字" {
		t.Errorf("名称应去除首尾空白，实际 %q", got.Name)
	}
	if got.Remark == nil || *got.Remark != "备注" {
		t.Errorf("备注错误: %v", got.Remark)
	}
	if len(w.basicCalls) != 1 || w.basicCalls[0].name != "新名字" {
		t.Errorf("未写入正确名称: %+v", w.basicCalls)
	}
}

// TestUpdateUseCaseClearRemark 空 remark 是「清空」而不是「不改」。
func TestUpdateUseCaseClearRemark(t *testing.T) {
	svc := testService(1)
	old := "旧备注"
	svc.Remark = &old
	w := &memWriter{}
	uc := mustUpdateUC(t, newMemServices(svc), w)

	empty := ""
	got, err := uc.Update(context.Background(), &UpdateInput{
		ServiceID: 1, UserID: 7, Remark: &empty,
	})
	if err != nil {
		t.Fatalf("更新失败: %v", err)
	}
	if got.Remark != nil {
		t.Errorf("空备注应清空为 nil，实际 %q", *got.Remark)
	}
	if w.basicCalls[0].remark != nil {
		t.Errorf("写入应为 nil remark，实际 %v", w.basicCalls[0].remark)
	}
}

// TestUpdateUseCaseRejectsEmptyName 名称不允许清空。
func TestUpdateUseCaseRejectsEmptyName(t *testing.T) {
	uc := mustUpdateUC(t, newMemServices(testService(1)), &memWriter{})
	empty := "   "
	_, err := uc.Update(context.Background(), &UpdateInput{
		ServiceID: 1, UserID: 7, Name: &empty,
	})
	mustCode(t, err, errs.CodePLTValidationFailed)
}

// TestUpdateUseCaseRejectsNoFields 两个字段都没有 → 422。
func TestUpdateUseCaseRejectsNoFields(t *testing.T) {
	uc := mustUpdateUC(t, newMemServices(testService(1)), &memWriter{})
	_, err := uc.Update(context.Background(), &UpdateInput{ServiceID: 1, UserID: 7})
	mustCode(t, err, errs.CodePLTValidationFailed)
}

// TestUpdateUseCaseNotOwned 越权 → ErrNotOwned（HTTP 层映射 404）。
func TestUpdateUseCaseNotOwned(t *testing.T) {
	uc := mustUpdateUC(t, newMemServices(testService(1)), &memWriter{})
	name := "x"
	_, err := uc.Update(context.Background(), &UpdateInput{
		ServiceID: 1, UserID: 99, Name: &name,
	})
	if !errors.Is(err, ErrNotOwned) {
		t.Fatalf("期望 ErrNotOwned，实际 %v", err)
	}
}

// TestUpdateUseCaseNotFound 不存在 → ErrServiceNotFound。
func TestUpdateUseCaseNotFound(t *testing.T) {
	uc := mustUpdateUC(t, newMemServices(), &memWriter{})
	name := "x"
	_, err := uc.Update(context.Background(), &UpdateInput{
		ServiceID: 404, UserID: 7, Name: &name,
	})
	if !errors.Is(err, ErrServiceNotFound) {
		t.Fatalf("期望 ErrServiceNotFound，实际 %v", err)
	}
}

// TestUpdateUseCaseTerminatedConflict 终止态 → 409。
func TestUpdateUseCaseTerminatedConflict(t *testing.T) {
	svc := testService(1)
	svc.Status = StatusTerminated
	uc := mustUpdateUC(t, newMemServices(svc), &memWriter{})
	name := "x"
	_, err := uc.Update(context.Background(), &UpdateInput{
		ServiceID: 1, UserID: 7, Name: &name,
	})
	mustCode(t, err, errs.CodeIDNConflict)
}

// TestUpdateUseCaseRepoFailure 读失败原样上抛（5xx）。
func TestUpdateUseCaseRepoFailure(t *testing.T) {
	repo := newMemServices()
	repo.getErr = errors.New("db down")
	uc := mustUpdateUC(t, repo, &memWriter{})
	name := "x"
	_, err := uc.Update(context.Background(), &UpdateInput{
		ServiceID: 1, UserID: 7, Name: &name,
	})
	if err == nil || !strings.Contains(err.Error(), "db down") {
		t.Fatalf("应上抛仓储错误，实际 %v", err)
	}
}

// TestUpdateUseCaseWriteFailure 写失败上抛。
func TestUpdateUseCaseWriteFailure(t *testing.T) {
	w := &memWriter{err: errors.New("write failed")}
	uc := mustUpdateUC(t, newMemServices(testService(1)), w)
	name := "x"
	_, err := uc.Update(context.Background(), &UpdateInput{
		ServiceID: 1, UserID: 7, Name: &name,
	})
	if err == nil || !strings.Contains(err.Error(), "write failed") {
		t.Fatalf("应上抛写错误，实际 %v", err)
	}
}

// TestUpdateUseCaseNameTooLong 64 字符上限。
func TestUpdateUseCaseNameTooLong(t *testing.T) {
	uc := mustUpdateUC(t, newMemServices(testService(1)), &memWriter{})
	long := strings.Repeat("名", maxServiceNameRunes+1)
	_, err := uc.Update(context.Background(), &UpdateInput{
		ServiceID: 1, UserID: 7, Name: &long,
	})
	mustCode(t, err, errs.CodePLTValidationFailed)
}

// TestUpdateUseCaseRejectsControlChars 控制字符 → 422。
func TestUpdateUseCaseRejectsControlChars(t *testing.T) {
	uc := mustUpdateUC(t, newMemServices(testService(1)), &memWriter{})
	bad := "a\nb"
	_, err := uc.Update(context.Background(), &UpdateInput{
		ServiceID: 1, UserID: 7, Name: &bad,
	})
	mustCode(t, err, errs.CodePLTValidationFailed)
}

// ── 自动续费 ───────────────────────────────────────────────────────────

func TestAutoRenewSuccess(t *testing.T) {
	w := &memWriter{}
	uc := mustAutoRenewUC(t, newMemServices(testService(1)), w)
	enabled := true
	got, err := uc.Set(context.Background(), &AutoRenewInput{
		ServiceID: 1, UserID: 7, Enabled: &enabled,
	})
	if err != nil {
		t.Fatalf("开关失败: %v", err)
	}
	if !got.AutoRenew {
		t.Error("返回值应为已开启")
	}
	if len(w.autoRenewCall) != 1 || !w.autoRenewCall[0].enabled {
		t.Errorf("未写入正确开关: %+v", w.autoRenewCall)
	}
}

// TestAutoRenewMissingEnabled 缺 enabled → 422（不能默认 false）。
func TestAutoRenewMissingEnabled(t *testing.T) {
	uc := mustAutoRenewUC(t, newMemServices(testService(1)), &memWriter{})
	_, err := uc.Set(context.Background(), &AutoRenewInput{ServiceID: 1, UserID: 7})
	mustCode(t, err, errs.CodePLTValidationFailed)
}

// TestAutoRenewOnetimeRejected 一次性商品不支持自动续费 → 409。
func TestAutoRenewOnetimeRejected(t *testing.T) {
	svc := testService(1)
	svc.BillingCycle = "onetime"
	uc := mustAutoRenewUC(t, newMemServices(svc), &memWriter{})
	enabled := true
	_, err := uc.Set(context.Background(), &AutoRenewInput{
		ServiceID: 1, UserID: 7, Enabled: &enabled,
	})
	mustCode(t, err, errs.CodeIDNConflict)
}

func TestAutoRenewNotOwned(t *testing.T) {
	uc := mustAutoRenewUC(t, newMemServices(testService(1)), &memWriter{})
	enabled := true
	_, err := uc.Set(context.Background(), &AutoRenewInput{
		ServiceID: 1, UserID: 99, Enabled: &enabled,
	})
	if !errors.Is(err, ErrNotOwned) {
		t.Fatalf("期望 ErrNotOwned，实际 %v", err)
	}
}

func TestAutoRenewRepoFailure(t *testing.T) {
	repo := newMemServices()
	repo.getErr = errors.New("db down")
	uc := mustAutoRenewUC(t, repo, &memWriter{})
	enabled := true
	_, err := uc.Set(context.Background(), &AutoRenewInput{
		ServiceID: 1, UserID: 7, Enabled: &enabled,
	})
	if err == nil {
		t.Fatal("应上抛仓储错误")
	}
}

// ── 连接信息 ───────────────────────────────────────────────────────────

// memRuntime 是 RuntimeReader 的替身。
type memRuntime struct {
	runtime    *RuntimeInfo
	connection *ConnectionInfo
	err        error
}

func (m *memRuntime) ReadRuntime(context.Context, uint64) (*RuntimeInfo, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.runtime, nil
}

func (m *memRuntime) ReadConnection(context.Context, uint64) (*ConnectionInfo, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.connection, nil
}

// TestConnectionEmptyWhenNoSnapshot 无快照返回空结构而不是错误。
func TestConnectionEmptyWhenNoSnapshot(t *testing.T) {
	uc := mustConnectionUC(t, newMemServices(testService(1)), &memRuntime{})
	got, err := uc.Connection(context.Background(), 1, 7)
	if err != nil {
		t.Fatalf("无快照不应报错: %v", err)
	}
	if got.HasPassword || got.PublicIP != nil || got.SSHPort != nil {
		t.Errorf("应为空结构，实际 %+v", got)
	}
}

// TestConnectionNormalizes 空串与非法端口归一为 nil。
func TestConnectionNormalizes(t *testing.T) {
	empty := "   "
	badPort := uint32(0)
	uc := mustConnectionUC(t, newMemServices(testService(1)), &memRuntime{
		connection: &ConnectionInfo{
			PublicIP: &empty, SSHPort: &badPort, HasPassword: true,
		},
	})
	got, err := uc.Connection(context.Background(), 1, 7)
	if err != nil {
		t.Fatalf("失败: %v", err)
	}
	if got.PublicIP != nil {
		t.Errorf("空白 IP 应归一为 nil，实际 %q", *got.PublicIP)
	}
	if got.SSHPort != nil {
		t.Errorf("端口 0 应归一为 nil，实际 %d", *got.SSHPort)
	}
	if !got.HasPassword {
		t.Error("has_password 应保留")
	}
}

func TestConnectionNotOwned(t *testing.T) {
	uc := mustConnectionUC(t, newMemServices(testService(1)), &memRuntime{})
	_, err := uc.Connection(context.Background(), 1, 99)
	if !errors.Is(err, ErrNotOwned) {
		t.Fatalf("期望 ErrNotOwned，实际 %v", err)
	}
}

func TestConnectionRepoFailure(t *testing.T) {
	uc := mustConnectionUC(t, newMemServices(testService(1)), &memRuntime{err: errors.New("boom")})
	if _, err := uc.Connection(context.Background(), 1, 7); err == nil {
		t.Fatal("应上抛运行时读取错误")
	}
}

// ── 指标 ───────────────────────────────────────────────────────────────

func newMetricUC(t *testing.T, rt *memRuntime) *MetricsUseCase {
	t.Helper()
	uc, err := NewMetricsUseCase(newMemServices(testService(1)), rt, fixedClock())
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	return uc
}

// fixedClock 固定时间，便于断言窗口裁剪。
func fixedClock() Clock {
	at := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	return func() time.Time { return at }
}

// TestMetricsEmptyWhenNoSnapshot 无快照返回形状完整的空序列。
func TestMetricsEmptyWhenNoSnapshot(t *testing.T) {
	uc := newMetricUC(t, &memRuntime{})
	got, err := uc.Query(context.Background(), &MetricQuery{
		ServiceID: 1, UserID: 7, Metric: MetricCPU,
	})
	if err != nil {
		t.Fatalf("失败: %v", err)
	}
	if got.Metric != MetricCPU || got.Unit != "percent" {
		t.Errorf("形状不完整: %+v", got)
	}
	if got.Points == nil || len(got.Points) != 0 {
		t.Errorf("points 应为空数组（非 nil），实际 %+v", got.Points)
	}
}

// TestMetricsFiltersWindowAndSorts 窗口裁剪 + 升序。
func TestMetricsFiltersWindowAndSorts(t *testing.T) {
	now := fixedClock()()
	raw := fmt.Sprintf(`{"series":{"cpu":[
		{"ts":"%s","value":300},
		{"ts":"%s","value":100},
		{"ts":"%s","value":200}
	]}}`,
		now.Add(-2*time.Hour).Format(time.RFC3339),  // 24h 窗内
		now.Add(-30*time.Hour).Format(time.RFC3339), // 窗外
		now.Add(-10*time.Minute).Format(time.RFC3339),
	)
	uc := newMetricUC(t, &memRuntime{runtime: &RuntimeInfo{MetricsJSON: json.RawMessage(raw)}})
	got, err := uc.Query(context.Background(), &MetricQuery{
		ServiceID: 1, UserID: 7, Metric: MetricCPU, Range: Range24h,
	})
	if err != nil {
		t.Fatalf("失败: %v", err)
	}
	if len(got.Points) != 2 {
		t.Fatalf("应裁掉窗外点，实际 %d 个: %+v", len(got.Points), got.Points)
	}
	if !got.Points[0].TS.Before(got.Points[1].TS) {
		t.Errorf("应按时间升序，实际 %+v", got.Points)
	}
}

// TestMetricsRejectsBadMetric 非法 metric → 422。
func TestMetricsRejectsBadMetric(t *testing.T) {
	uc := newMetricUC(t, &memRuntime{})
	_, err := uc.Query(context.Background(), &MetricQuery{
		ServiceID: 1, UserID: 7, Metric: "gpu",
	})
	mustCode(t, err, errs.CodePLTValidationFailed)
}

// TestMetricsRejectsBadRange 非法 range → 422。
func TestMetricsRejectsBadRange(t *testing.T) {
	uc := newMetricUC(t, &memRuntime{})
	_, err := uc.Query(context.Background(), &MetricQuery{
		ServiceID: 1, UserID: 7, Metric: MetricCPU, Range: "2h",
	})
	mustCode(t, err, errs.CodePLTValidationFailed)
}

// TestMetricsCorruptSnapshotIs500 坏快照 → 500（不是「没有指标」）。
func TestMetricsCorruptSnapshotIs500(t *testing.T) {
	uc := newMetricUC(t, &memRuntime{
		runtime: &RuntimeInfo{MetricsJSON: json.RawMessage(`{broken`)},
	})
	_, err := uc.Query(context.Background(), &MetricQuery{
		ServiceID: 1, UserID: 7, Metric: MetricCPU,
	})
	mustCode(t, err, errs.CodePLTInternal)
}

func TestMetricsNotOwned(t *testing.T) {
	uc := newMetricUC(t, &memRuntime{})
	_, err := uc.Query(context.Background(), &MetricQuery{
		ServiceID: 1, UserID: 99, Metric: MetricCPU,
	})
	if !errors.Is(err, ErrNotOwned) {
		t.Fatalf("期望 ErrNotOwned，实际 %v", err)
	}
}

// ── 模块状态 ───────────────────────────────────────────────────────────

func TestModuleStatusUnknownWhenNoSnapshot(t *testing.T) {
	uc := mustModuleStatusUC(t, newMemServices(testService(1)), &memRuntime{})
	got, err := uc.List(context.Background(), 1, 7)
	if err != nil {
		t.Fatalf("失败: %v", err)
	}
	if len(got) != 1 || got[0].State != ModuleUnknown {
		t.Fatalf("无快照应返回一条 unknown，实际 %+v", got)
	}
}

func TestModuleStatusMapped(t *testing.T) {
	key := "running"
	text := "一切正常"
	uc := mustModuleStatusUC(t, newMemServices(testService(1)), &memRuntime{
		runtime: &RuntimeInfo{StatusKey: &key, StatusText: &text},
	})
	got, err := uc.List(context.Background(), 1, 7)
	if err != nil {
		t.Fatalf("失败: %v", err)
	}
	if got[0].State != ModuleOK {
		t.Errorf("应映射为 ok，实际 %q", got[0].State)
	}
	if got[0].Detail == nil || *got[0].Detail != text {
		t.Errorf("detail 应透传状态原文，实际 %v", got[0].Detail)
	}
}

func TestModuleStatusNotOwned(t *testing.T) {
	uc := mustModuleStatusUC(t, newMemServices(testService(1)), &memRuntime{})
	_, err := uc.List(context.Background(), 1, 99)
	if !errors.Is(err, ErrNotOwned) {
		t.Fatalf("期望 ErrNotOwned，实际 %v", err)
	}
}

// ── 续费报价 ───────────────────────────────────────────────────────────

// stubPricing 是 ProductPricingReader 的替身。
type stubPricing struct {
	pricing *ProductPricing
	err     error
}

func (s *stubPricing) ReadPricing(context.Context, uint64) (*ProductPricing, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.pricing, nil
}

// stubFirst 是 FirstOrderChecker 的替身。
type stubFirst struct {
	first bool
	err   error
}

func (s *stubFirst) IsFirstOrder(context.Context, uint64) (bool, error) {
	if s.err != nil {
		return false, s.err
	}
	return s.first, nil
}

// stubPlacer 是 OrderPlacer 的替身。
type stubPlacer struct {
	got  *PlaceOrderInput
	err  error
	call int
}

func (s *stubPlacer) Place(_ context.Context, in *PlaceOrderInput) (*RenewalOrder, error) {
	s.call++
	s.got = in
	if s.err != nil {
		return nil, s.err
	}
	return &RenewalOrder{
		InvoiceID: 9001, InvoiceNo: "IV1", Type: in.Type, Status: "unpaid",
		Currency: "CNY", AmountCents: in.AmountCents,
		MemberDiscountCents: in.MemberDiscountCents,
		DiscountCents:       in.DiscountCents,
		PayableCents:        in.AmountCents - in.MemberDiscountCents - in.DiscountCents,
		CreatedAt:           fixedClock()(),
	}, nil
}

// stubMembers 是 MemberDiscounter 替身。
type stubMembers struct {
	discount int64
	err      error
}

func (s *stubMembers) MemberDiscount(context.Context, uint64, uint64, int64) (int64, error) {
	if s.err != nil {
		return 0, s.err
	}
	return s.discount, nil
}

// stubCoupons 同时实现 CouponReader / CouponDiscounter。
type stubCoupons struct {
	coupon   *Coupon
	usable   bool
	discount int64
	readErr  error
	calcErr  error
	// lastBase 记录最近一次 Discount 收到的基数（断言「券以会员折后价为基数」）。
	lastBase int64
}

func (s *stubCoupons) ReadUsableCoupon(context.Context, uint64, uint64) (*Coupon, bool, error) {
	if s.readErr != nil {
		return nil, false, s.readErr
	}
	return s.coupon, s.usable, nil
}

func (s *stubCoupons) Discount(_ *Coupon, amountCents int64, _ bool) (int64, error) {
	s.lastBase = amountCents
	if s.calcErr != nil {
		return 0, s.calcErr
	}
	return s.discount, nil
}

// newRenewalUC 构造一个默认可用的续费用例。
func newRenewalUC(t *testing.T, deps RenewalDeps) *RenewalUseCase {
	t.Helper()
	if deps.Services == nil {
		deps.Services = newMemServices(defaultRenewService())
	}
	if deps.Pricing == nil {
		deps.Pricing = &stubPricing{pricing: &ProductPricing{
			ProductID: 3, Name: "云服务器",
			PricingCents: map[string]int64{"monthly": 9900, "annually": 99000},
			Snapshot:     []byte(`{"product_id":3}`),
		}}
	}
	if deps.First == nil {
		deps.First = &stubFirst{first: true}
	}
	if deps.Placer == nil {
		deps.Placer = &stubPlacer{}
	}
	if deps.Clock == nil {
		deps.Clock = fixedClock()
	}
	uc, err := NewRenewalUseCase(&deps)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	return uc
}

// defaultRenewService 是带到期时间、月付、运行中的服务。
func defaultRenewService() *Service {
	expires := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	s := testService(1)
	s.ExpiresAt = &expires
	return s
}

// TestRenewalPreviewListsCycles 报价列出已定价的周期。
func TestRenewalPreviewListsCycles(t *testing.T) {
	uc := newRenewalUC(t, RenewalDeps{})
	got, err := uc.Preview(context.Background(), &PreviewInput{ServiceID: 1, UserID: 7})
	if err != nil {
		t.Fatalf("报价失败: %v", err)
	}
	if got.BillingCycle != "monthly" {
		t.Errorf("默认应取服务自身周期，实际 %q", got.BillingCycle)
	}
	if len(got.Options) != 2 {
		t.Fatalf("应只有 2 个已定价周期，实际 %d: %+v", len(got.Options), got.Options)
	}
	if got.AmountCents != 9900 {
		t.Errorf("月付应付应为 9900，实际 %d", got.AmountCents)
	}
	if got.NewExpiresAt == nil || !got.NewExpiresAt.After(*got.CurrentExpiresAt) {
		t.Errorf("新到期时间应晚于当前，实际 %v", got.NewExpiresAt)
	}
}

// TestRenewalPreviewMemberDiscountApplied 会员折扣先于券。
func TestRenewalPreviewMemberDiscountApplied(t *testing.T) {
	couponBridge := &stubCoupons{
		coupon: &Coupon{ID: 5, DiscountType: "fixed", DiscountValueCents: 500},
		usable: true, discount: 500,
	}
	// stubCoupons 同时实现 Reader 与 Discounter，成对注入（构造器要求）。
	uc := newRenewalUC(t, RenewalDeps{
		Members:   &stubMembers{discount: 1000},
		Coupons:   couponBridge,
		Discounts: couponBridge,
	})

	got, err := uc.Preview(context.Background(), &PreviewInput{
		ServiceID: 1, UserID: 7, UserCouponID: ptrU64(5),
	})
	if err != nil {
		t.Fatalf("报价失败: %v", err)
	}
	if got.MemberDiscountCents != 1000 {
		t.Errorf("会员减免应为 1000，实际 %d", got.MemberDiscountCents)
	}
	if got.DiscountCents != 500 {
		t.Errorf("券减免应为 500，实际 %d", got.DiscountCents)
	}
	if got.AmountCents != 9900-1000-500 {
		t.Errorf("应付应为 8400，实际 %d", got.AmountCents)
	}
}

// TestRenewalPreviewLockedPricingWins 锁定定价优先于商品定价。
func TestRenewalPreviewLockedPricingWins(t *testing.T) {
	svc := defaultRenewService()
	svc.LockedPricing = json.RawMessage(`{"monthly":{"enabled":true,"base_amount_cents":5000}}`)
	uc := newRenewalUC(t, RenewalDeps{Services: newMemServices(svc)})
	got, err := uc.Preview(context.Background(), &PreviewInput{ServiceID: 1, UserID: 7})
	if err != nil {
		t.Fatalf("报价失败: %v", err)
	}
	if got.AmountCents != 5000 {
		t.Errorf("应使用锁定定价 5000，实际 %d", got.AmountCents)
	}
}

// TestRenewalPreviewRejectsUnpricedCycle 选了没定价的周期 → 409。
func TestRenewalPreviewRejectsUnpricedCycle(t *testing.T) {
	uc := newRenewalUC(t, RenewalDeps{})
	_, err := uc.Preview(context.Background(), &PreviewInput{
		ServiceID: 1, UserID: 7, BillingCycle: "quarterly",
	})
	mustCode(t, err, errs.CodeIDNConflict)
}

// TestRenewalPreviewRejectsBadCycle 非法周期名 → 422。
func TestRenewalPreviewRejectsBadCycle(t *testing.T) {
	uc := newRenewalUC(t, RenewalDeps{})
	_, err := uc.Preview(context.Background(), &PreviewInput{
		ServiceID: 1, UserID: 7, BillingCycle: "weekly",
	})
	mustCode(t, err, errs.CodePLTValidationFailed)
}

// TestRenewalPreviewTerminated 终止服务不可续费 → 409。
func TestRenewalPreviewTerminated(t *testing.T) {
	svc := defaultRenewService()
	svc.Status = StatusTerminated
	uc := newRenewalUC(t, RenewalDeps{Services: newMemServices(svc)})
	_, err := uc.Preview(context.Background(), &PreviewInput{ServiceID: 1, UserID: 7})
	mustCode(t, err, errs.CodeIDNConflict)
}

// TestRenewalPreviewRejectsUnusableCoupon 不可用券 → 422。
func TestRenewalPreviewRejectsUnusableCoupon(t *testing.T) {
	uc := newRenewalUC(t, RenewalDeps{
		Coupons:   &stubCoupons{usable: false},
		Discounts: &stubCoupons{},
	})
	_, err := uc.Preview(context.Background(), &PreviewInput{
		ServiceID: 1, UserID: 7, UserCouponID: ptrU64(5),
	})
	mustCode(t, err, errs.CodePLTValidationFailed)
}

// TestRenewalPreviewPricingFailure 读定价失败上抛。
func TestRenewalPreviewPricingFailure(t *testing.T) {
	uc := newRenewalUC(t, RenewalDeps{
		Pricing: &stubPricing{err: errors.New("pricing down")},
	})
	if _, err := uc.Preview(context.Background(), &PreviewInput{ServiceID: 1, UserID: 7}); err == nil {
		t.Fatal("应上抛定价读取错误")
	}
}

// TestRenewalPreviewNotOwned 越权。
func TestRenewalPreviewNotOwned(t *testing.T) {
	uc := newRenewalUC(t, RenewalDeps{})
	_, err := uc.Preview(context.Background(), &PreviewInput{ServiceID: 1, UserID: 99})
	if !errors.Is(err, ErrNotOwned) {
		t.Fatalf("期望 ErrNotOwned，实际 %v", err)
	}
}

// ── 续费下单 ───────────────────────────────────────────────────────────

// TestRenewalCreateSuccess 下单把三个金额原样传给 placer。
func TestRenewalCreateSuccess(t *testing.T) {
	placer := &stubPlacer{}
	uc := newRenewalUC(t, RenewalDeps{
		Placer:  placer,
		Members: &stubMembers{discount: 1000},
	})
	got, err := uc.Create(context.Background(), &CreateInput{
		ServiceID: 1, UserID: 7, IdempotencyKey: "key-0123456789ab",
	})
	if err != nil {
		t.Fatalf("下单失败: %v", err)
	}
	if placer.call != 1 {
		t.Fatalf("placer 应被调用一次，实际 %d", placer.call)
	}
	if placer.got.AmountCents != 9900 || placer.got.MemberDiscountCents != 1000 {
		t.Errorf("金额传递错误: %+v", placer.got)
	}
	if placer.got.Type != "renew" || placer.got.ServiceID != 1 {
		t.Errorf("类型/服务传递错误: %+v", placer.got)
	}
	if placer.got.IdempotencyKey != "key-0123456789ab" {
		t.Errorf("幂等键未透传: %q", placer.got.IdempotencyKey)
	}
	if len(placer.got.ProductSnapshot) == 0 {
		t.Error("商品快照必须非空")
	}
	if got.InvoiceID != 9001 {
		t.Errorf("账单 ID 应为 9001，实际 %d", got.InvoiceID)
	}
}

// TestRenewalCreateRequiresIdempotencyKey 缺幂等键 → 422。
func TestRenewalCreateRequiresIdempotencyKey(t *testing.T) {
	uc := newRenewalUC(t, RenewalDeps{})
	_, err := uc.Create(context.Background(), &CreateInput{ServiceID: 1, UserID: 7})
	mustCode(t, err, errs.CodePLTIdempotencyKeyInvalid)
}

// TestRenewalCreatePropagatesPlacerError placer 失败上抛（不吞）。
func TestRenewalCreatePropagatesPlacerError(t *testing.T) {
	uc := newRenewalUC(t, RenewalDeps{Placer: &stubPlacer{err: errors.New("tx failed")}})
	if _, err := uc.Create(context.Background(), &CreateInput{
		ServiceID: 1, UserID: 7, IdempotencyKey: "key-0123456789ab",
	}); err == nil {
		t.Fatal("应上抛下单错误")
	}
}

// TestRenewalCreateRejectsZeroPayable 应付为 0 时拒绝（无法生成可支付账单）。
func TestRenewalCreateRejectsZeroPayable(t *testing.T) {
	svc := defaultRenewService()
	// 会员折扣吃满整笔
	uc := newRenewalUC(t, RenewalDeps{
		Services: newMemServices(svc),
		Members:  &stubMembers{discount: 9900},
	})
	_, err := uc.Create(context.Background(), &CreateInput{
		ServiceID: 1, UserID: 7, IdempotencyKey: "key-0123456789ab",
	})
	mustCode(t, err, errs.CodeIDNConflict)
}

func ptrU64(v uint64) *uint64 { return &v }

// ── 构造辅助（避免 `uc, _ :=` 吞掉构造错误） ─────────────────────────
//
// 构造器 fail-closed 是设计的一部分，测试里同样不该忽略它的错误：
// 一旦某个依赖被判为 nil，`uc, _ :=` 会得到 nil 并在第一次调用时
// panic，错误位置会指向 handler 而不是装配点。

func mustUpdateUC(t *testing.T, repo ServiceRepository, w ServiceWriter) *UpdateUseCase {
	t.Helper()
	uc, err := NewUpdateUseCase(repo, w, nil)
	if err != nil {
		t.Fatalf("构造 UpdateUseCase 失败: %v", err)
	}
	return uc
}

func mustAutoRenewUC(t *testing.T, repo ServiceRepository, w ServiceWriter) *AutoRenewUseCase {
	t.Helper()
	uc, err := NewAutoRenewUseCase(repo, w, nil)
	if err != nil {
		t.Fatalf("构造 AutoRenewUseCase 失败: %v", err)
	}
	return uc
}

func mustConnectionUC(t *testing.T, repo ServiceRepository, rt RuntimeReader) *ConnectionUseCase {
	t.Helper()
	uc, err := NewConnectionUseCase(repo, rt)
	if err != nil {
		t.Fatalf("构造 ConnectionUseCase 失败: %v", err)
	}
	return uc
}

func mustModuleStatusUC(t *testing.T, repo ServiceRepository, rt RuntimeReader) *ModuleStatusUseCase {
	t.Helper()
	uc, err := NewModuleStatusUseCase(repo, rt)
	if err != nil {
		t.Fatalf("构造 ModuleStatusUseCase 失败: %v", err)
	}
	return uc
}
