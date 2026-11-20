package upstream

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 测试替身 ──

// fakeBindingRepo 是 BindingRepository 的内存实现。
type fakeBindingRepo struct {
	byID       map[uint64]*SupplierPluginBinding
	getErr     error
	listErr    error
	findErr    error
	insertErr  error
	statusErr  error
	checkErr   error
	insertCall int
	// lastCheck 记录最近一次 RecordCheck 的入参，便于断言。
	lastCheck struct {
		id      uint64
		status  CheckStatus
		summary *string
		at      time.Time
	}
}

func newFakeBindingRepo(items ...*SupplierPluginBinding) *fakeBindingRepo {
	r := &fakeBindingRepo{byID: map[uint64]*SupplierPluginBinding{}}
	for _, b := range items {
		r.byID[b.ID] = b
	}
	return r
}

func (r *fakeBindingRepo) GetByID(_ context.Context, id uint64) (*SupplierPluginBinding, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	if b, ok := r.byID[id]; ok {
		return b, nil
	}
	return nil, ErrBindingNotFound
}

func (r *fakeBindingRepo) ListBySupplier(_ context.Context, supplierID uint64) ([]SupplierPluginBinding, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	out := make([]SupplierPluginBinding, 0, len(r.byID))
	for _, b := range r.byID {
		if b.SupplierID == supplierID {
			out = append(out, *b)
		}
	}
	return out, nil
}

func (r *fakeBindingRepo) FindByTriple(_ context.Context, supplierID, pluginID uint64, env string) (*SupplierPluginBinding, error) {
	if r.findErr != nil {
		return nil, r.findErr
	}
	for _, b := range r.byID {
		if b.SupplierID == supplierID && b.PluginID == pluginID && b.Environment == env {
			return b, nil
		}
	}
	return nil, ErrBindingNotFound
}

func (r *fakeBindingRepo) Insert(_ context.Context, b *SupplierPluginBinding) error {
	r.insertCall++
	if r.insertErr != nil {
		return r.insertErr
	}
	if b.ID == 0 {
		//nolint:gosec // G115: 测试替身里 len(byID) 远小于 math.MaxUint64，转换不会溢出
		b.ID = uint64(len(r.byID) + 1)
	}
	clone := *b
	r.byID[b.ID] = &clone
	return nil
}

func (r *fakeBindingRepo) UpdateStatus(_ context.Context, id uint64, status BindingStatus, updatedBy *uint64, now time.Time) error {
	if r.statusErr != nil {
		return r.statusErr
	}
	b, ok := r.byID[id]
	if !ok {
		return ErrBindingNotFound
	}
	b.Status = status
	b.UpdatedBy = updatedBy
	b.UpdatedAt = &now
	return nil
}

func (r *fakeBindingRepo) RecordCheck(_ context.Context, id uint64, status CheckStatus, summary *string, checkedAt time.Time) error {
	if r.checkErr != nil {
		return r.checkErr
	}
	if _, ok := r.byID[id]; !ok {
		return ErrBindingNotFound
	}
	r.lastCheck.id, r.lastCheck.status, r.lastCheck.summary, r.lastCheck.at = id, status, summary, checkedAt
	return nil
}

// fakeSupplierLookup 是 SupplierLookup 的内存实现。
type fakeSupplierLookup struct {
	byID map[uint64]*Supplier
	err  error
}

func (f *fakeSupplierLookup) LookupSupplier(_ context.Context, id uint64) (*Supplier, error) {
	if f.err != nil {
		return nil, f.err
	}
	if s, ok := f.byID[id]; ok {
		return s, nil
	}
	return nil, ErrSupplierNotFound
}

func lookupWith(items ...*Supplier) *fakeSupplierLookup {
	l := &fakeSupplierLookup{byID: map[uint64]*Supplier{}}
	for _, s := range items {
		l.byID[s.ID] = s
	}
	return l
}

func newBindingService(t *testing.T, repo BindingRepository, suppliers SupplierLookup) *BindingService {
	t.Helper()
	s, err := NewBindingService(repo, suppliers)
	if err != nil {
		t.Fatalf("构造 BindingService 失败: %v", err)
	}
	return s
}

// ── 构造器 ──

func TestNewBindingServiceRejectsNil(t *testing.T) {
	if _, err := NewBindingService(nil, lookupWith()); err == nil {
		t.Fatal("nil 仓储应报错（fail-closed）")
	}
	if _, err := NewBindingService(newFakeBindingRepo(), nil); err == nil {
		t.Fatal("nil SupplierLookup 应报错（无法判定供应商状态）")
	}
}

// TestBindingServiceZeroValueRejected 零值服务不得放行。
func TestBindingServiceZeroValueRejected(t *testing.T) {
	var s BindingService
	if _, err := s.ListBySupplier(context.Background(), 1); err == nil {
		t.Fatal("零值服务应报初始化错误")
	}
	if _, err := s.Get(context.Background(), 1); err == nil {
		t.Fatal("零值服务应报初始化错误")
	}
	if _, err := s.Create(context.Background(), okBinding()); err == nil {
		t.Fatal("零值服务应报初始化错误")
	}
	if _, err := s.SetStatus(context.Background(), 1, BindingEnabled, nil); err == nil {
		t.Fatal("零值服务应报初始化错误")
	}
	if err := s.RecordCheck(context.Background(), 1, CheckSuccess, nil, time.Now()); err == nil {
		t.Fatal("零值服务应报初始化错误")
	}
}

// ── 读取 ──

func TestBindingListBySupplier(t *testing.T) {
	b := okBinding()
	b.ID = 1
	svc := newBindingService(t, newFakeBindingRepo(b), lookupWith(okSupplier(7, "mcloud")))
	items, err := svc.ListBySupplier(context.Background(), 7)
	if err != nil {
		t.Fatalf("列出绑定失败: %v", err)
	}
	if len(items) != 1 || items[0].ID != 1 {
		t.Fatalf("绑定列表不符: %+v", items)
	}
}

// TestBindingListEmptyIsNotNil 空列表必须是 []。
func TestBindingListEmptyIsNotNil(t *testing.T) {
	svc := newBindingService(t, newFakeBindingRepo(), lookupWith(okSupplier(7, "mcloud")))
	items, err := svc.ListBySupplier(context.Background(), 7)
	if err != nil {
		t.Fatalf("列出绑定失败: %v", err)
	}
	if items == nil {
		t.Fatal("空列表不能是 nil")
	}
}

func TestBindingListRejectsMissingSupplier(t *testing.T) {
	svc := newBindingService(t, newFakeBindingRepo(), lookupWith())
	_, err := svc.ListBySupplier(context.Background(), 404)
	if codeOf(t, err) != errs.CodeUPSSupplierNotFound {
		t.Fatalf("期望 UPS_SUPPLIER_NOT_FOUND，实际 %v", err)
	}
}

func TestBindingListRejectsZeroSupplierID(t *testing.T) {
	svc := newBindingService(t, newFakeBindingRepo(), lookupWith())
	_, err := svc.ListBySupplier(context.Background(), 0)
	if codeOf(t, err) != errs.CodePLTValidationFailed {
		t.Fatalf("期望 PLT_VALIDATION_FAILED，实际 %v", err)
	}
}

func TestBindingListRepoErrors(t *testing.T) {
	repo := newFakeBindingRepo()
	repo.listErr = errors.New("db down")
	svc := newBindingService(t, repo, lookupWith(okSupplier(7, "mcloud")))
	if _, err := svc.ListBySupplier(context.Background(), 7); err == nil {
		t.Fatal("ListBySupplier 故障应上抛")
	}

	lookup := lookupWith(okSupplier(7, "mcloud"))
	lookup.err = errors.New("identity lookup down")
	svc2 := newBindingService(t, newFakeBindingRepo(), lookup)
	if _, err := svc2.ListBySupplier(context.Background(), 7); err == nil {
		t.Fatal("供应商读取故障应上抛")
	}
}

func TestBindingGet(t *testing.T) {
	b := okBinding()
	b.ID = 5
	svc := newBindingService(t, newFakeBindingRepo(b), lookupWith(okSupplier(7, "mcloud")))
	got, err := svc.Get(context.Background(), 5)
	if err != nil {
		t.Fatalf("读取绑定失败: %v", err)
	}
	if got.ID != 5 {
		t.Fatalf("ID 不符: %d", got.ID)
	}
}

func TestBindingGetRejects(t *testing.T) {
	svc := newBindingService(t, newFakeBindingRepo(), lookupWith())
	if _, err := svc.Get(context.Background(), 0); codeOf(t, err) != errs.CodePLTValidationFailed {
		t.Fatalf("ID=0 应报 422，实际 %v", err)
	}
	if _, err := svc.Get(context.Background(), 9); codeOf(t, err) != errs.CodePLTNotFound {
		t.Fatalf("不存在应报 404，实际 %v", err)
	}
}

// TestBindingGetAdapterViolation 适配器返回 (nil,nil) 不得透出 nil。
type nilBindingRepo struct{ *fakeBindingRepo }

func (r *nilBindingRepo) GetByID(context.Context, uint64) (*SupplierPluginBinding, error) {
	return nil, nil
}

func TestBindingGetAdapterViolation(t *testing.T) {
	svc := newBindingService(t, &nilBindingRepo{newFakeBindingRepo()}, lookupWith())
	if _, err := svc.Get(context.Background(), 1); codeOf(t, err) != errs.CodePLTNotFound {
		t.Fatalf("期望 404，实际 %v", err)
	}
}

func TestBindingGetRepoError(t *testing.T) {
	repo := newFakeBindingRepo()
	repo.getErr = errors.New("db down")
	svc := newBindingService(t, repo, lookupWith())
	if _, err := svc.Get(context.Background(), 1); err == nil || errs.As(err) != nil {
		t.Fatalf("仓储故障应作为内部错误，实际 %v", err)
	}
}

// TestRequireSupplierAdapterViolation (nil,nil) 不得被当成「存在」。
type nilLookup struct{}

func (nilLookup) LookupSupplier(context.Context, uint64) (*Supplier, error) { return nil, nil }

func TestRequireSupplierAdapterViolation(t *testing.T) {
	svc := newBindingService(t, newFakeBindingRepo(), nilLookup{})
	_, err := svc.ListBySupplier(context.Background(), 1)
	if codeOf(t, err) != errs.CodeUPSSupplierNotFound {
		t.Fatalf("期望 UPS_SUPPLIER_NOT_FOUND，实际 %v", err)
	}
}

// ── Create（最关键的拒绝路径） ──

func TestBindingCreateHappy(t *testing.T) {
	repo := newFakeBindingRepo()
	svc := newBindingService(t, repo, lookupWith(okSupplier(7, "mcloud")))
	fixed := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return fixed }

	b := okBinding()
	got, err := svc.Create(context.Background(), b)
	if err != nil {
		t.Fatalf("创建绑定失败: %v", err)
	}
	if got.ID == 0 {
		t.Fatal("插入后应回填 ID")
	}
	if got.CreatedAt == nil || !got.CreatedAt.Equal(fixed) {
		t.Fatalf("CreatedAt 应取注入时钟，实际 %v", got.CreatedAt)
	}
	if repo.insertCall != 1 {
		t.Fatalf("应调用一次 Insert，实际 %d", repo.insertCall)
	}
}

// TestBindingCreateRejectsNil 提交 nil 必须 422，不能 panic。
func TestBindingCreateRejectsNil(t *testing.T) {
	svc := newBindingService(t, newFakeBindingRepo(), lookupWith(okSupplier(7, "mcloud")))
	_, err := svc.Create(context.Background(), nil)
	if codeOf(t, err) != errs.CodePLTValidationFailed {
		t.Fatalf("期望 PLT_VALIDATION_FAILED，实际 %v", err)
	}
}

// TestBindingCreateDefaultsEnvironment 未指定环境时落到 production（与旧实现一致），
// 而不是空串——空串会让 uk_supplier_plugin_env 出现一个「看不见的环境」。
func TestBindingCreateDefaultsEnvironment(t *testing.T) {
	repo := newFakeBindingRepo()
	svc := newBindingService(t, repo, lookupWith(okSupplier(7, "mcloud")))
	b := okBinding()
	b.Environment = ""

	got, err := svc.Create(context.Background(), b)
	if err != nil {
		t.Fatalf("空环境应被补成 production: %v", err)
	}
	if got.Environment != EnvironmentProduction {
		t.Fatalf("environment 应为 %q，实际 %q", EnvironmentProduction, got.Environment)
	}
}

// TestBindingCreateRejectsInvalidModel 模型校验失败必须在触库前拒绝。
func TestBindingCreateRejectsInvalidModel(t *testing.T) {
	repo := newFakeBindingRepo()
	svc := newBindingService(t, repo, lookupWith(okSupplier(7, "mcloud")))
	b := okBinding()
	b.PluginID = 0
	_, err := svc.Create(context.Background(), b)
	if codeOf(t, err) != errs.CodePLTValidationFailed {
		t.Fatalf("期望 PLT_VALIDATION_FAILED，实际 %v", err)
	}
	if repo.insertCall != 0 {
		t.Fatal("模型非法时不应触库")
	}
}

// TestBindingCreateRejectsMissingSupplier 供应商不存在必须是 404，而不是 FK 500。
func TestBindingCreateRejectsMissingSupplier(t *testing.T) {
	svc := newBindingService(t, newFakeBindingRepo(), lookupWith())
	b := okBinding()
	_, err := svc.Create(context.Background(), b)
	if codeOf(t, err) != errs.CodeUPSSupplierNotFound {
		t.Fatalf("期望 UPS_SUPPLIER_NOT_FOUND，实际 %v", err)
	}
	if !errors.Is(err, ErrSupplierNotFound) {
		t.Fatal("错误链应保留仓储哨兵")
	}
}

// TestBindingCreateRejectsDisabledSupplier 停用供应商不得新增绑定（fail-closed）。
func TestBindingCreateRejectsDisabledSupplier(t *testing.T) {
	supplier := okSupplier(7, "mcloud")
	supplier.Status = SupplierDisabled
	repo := newFakeBindingRepo()
	svc := newBindingService(t, repo, lookupWith(supplier))

	_, err := svc.Create(context.Background(), okBinding())
	if codeOf(t, err) != errs.CodePLTValidationFailed {
		t.Fatalf("期望 PLT_VALIDATION_FAILED，实际 %v", err)
	}
	if !strings.Contains(errs.As(err).Detail, "停用") {
		t.Fatalf("详情应指出供应商已停用，实际 %q", errs.As(err).Detail)
	}
	if repo.insertCall != 0 {
		t.Fatal("停用供应商不应触库")
	}
}

// TestBindingCreateRejectsDuplicateByPrecheck 预检查命中必须 409 UPS_BINDING_EXISTS。
func TestBindingCreateRejectsDuplicateByPrecheck(t *testing.T) {
	existing := okBinding()
	existing.ID = 3
	repo := newFakeBindingRepo(existing)
	svc := newBindingService(t, repo, lookupWith(okSupplier(7, "mcloud")))

	_, err := svc.Create(context.Background(), okBinding())
	e := errs.As(err)
	if e == nil || e.Code != errs.CodeUPSBindingExists {
		t.Fatalf("期望 UPS_BINDING_EXISTS，实际 %v", err)
	}
	if !errors.Is(err, ErrBindingExists) {
		t.Fatal("错误链应保留哨兵")
	}
	if len(e.Fields) != 1 || e.Fields[0].Field != "environment" {
		t.Fatalf("应携带 environment 字段错误，实际 %+v", e.Fields)
	}
	if repo.insertCall != 0 {
		t.Fatal("预检查命中后不应再触库")
	}
}

// TestBindingCreateRejectsDuplicateByUniqueKey 并发窗口下唯一键冲突也必须 409。
func TestBindingCreateRejectsDuplicateByUniqueKey(t *testing.T) {
	repo := newFakeBindingRepo()
	repo.insertErr = ErrBindingExists
	svc := newBindingService(t, repo, lookupWith(okSupplier(7, "mcloud")))

	_, err := svc.Create(context.Background(), okBinding())
	if codeOf(t, err) != errs.CodeUPSBindingExists {
		t.Fatalf("期望 UPS_BINDING_EXISTS，实际 %v", err)
	}
}

// TestBindingCreateTranslatesConcurrentSupplierDelete 插入时 FK 失败也应 404。
func TestBindingCreateTranslatesConcurrentSupplierDelete(t *testing.T) {
	repo := newFakeBindingRepo()
	repo.insertErr = ErrSupplierNotFound
	svc := newBindingService(t, repo, lookupWith(okSupplier(7, "mcloud")))

	_, err := svc.Create(context.Background(), okBinding())
	if codeOf(t, err) != errs.CodeUPSSupplierNotFound {
		t.Fatalf("期望 UPS_SUPPLIER_NOT_FOUND，实际 %v", err)
	}
}

func TestBindingCreateRepoErrors(t *testing.T) {
	// FindByTriple 非「不存在」的错误必须上抛，不能当成「没有重复」继续插入。
	repo := newFakeBindingRepo()
	repo.findErr = errors.New("db down")
	svc := newBindingService(t, repo, lookupWith(okSupplier(7, "mcloud")))
	if _, err := svc.Create(context.Background(), okBinding()); err == nil {
		t.Fatal("唯一键查询故障应上抛")
	}

	// Insert 的未知错误必须包装上抛。
	repo2 := newFakeBindingRepo()
	repo2.insertErr = errors.New("disk full")
	svc2 := newBindingService(t, repo2, lookupWith(okSupplier(7, "mcloud")))
	if _, err := svc2.Create(context.Background(), okBinding()); err == nil {
		t.Fatal("插入故障应上抛")
	}
}

// TestBindingCreateSupplierLookupError 供应商读取故障不能被吞成 404。
func TestBindingCreateSupplierLookupError(t *testing.T) {
	lookup := lookupWith(okSupplier(7, "mcloud"))
	lookup.err = errors.New("lookup down")
	svc := newBindingService(t, newFakeBindingRepo(), lookup)
	_, err := svc.Create(context.Background(), okBinding())
	if err == nil || errs.As(err) != nil {
		t.Fatalf("应作为内部错误上抛，实际 %v", err)
	}
}

// ── SetStatus ──

func TestBindingSetStatus(t *testing.T) {
	b := okBinding()
	b.ID = 4
	repo := newFakeBindingRepo(b)
	svc := newBindingService(t, repo, lookupWith(okSupplier(7, "mcloud")))
	op := uint64(9)

	got, err := svc.SetStatus(context.Background(), 4, BindingDisabled, &op)
	if err != nil {
		t.Fatalf("停用绑定失败: %v", err)
	}
	if got.Status != BindingDisabled {
		t.Fatalf("状态未更新: %v", got.Status)
	}
	if got.UpdatedBy == nil || *got.UpdatedBy != 9 {
		t.Fatal("操作人未回写")
	}
	if repo.byID[4].Status != BindingDisabled {
		t.Fatal("仓储中的状态未更新")
	}
}

// TestBindingSetStatusIdempotent 目标状态与当前一致时不写库、不报错。
func TestBindingSetStatusIdempotent(t *testing.T) {
	b := okBinding()
	b.ID = 4
	repo := newFakeBindingRepo(b)
	svc := newBindingService(t, repo, lookupWith(okSupplier(7, "mcloud")))
	// 把仓储改成「一写就报错」，若服务仍成功则说明没写库。
	repo.statusErr = errors.New("should not be called")

	if _, err := svc.SetStatus(context.Background(), 4, BindingEnabled, nil); err != nil {
		t.Fatalf("幂等调用不应失败: %v", err)
	}
}

func TestBindingSetStatusRejects(t *testing.T) {
	b := okBinding()
	b.ID = 4
	svc := newBindingService(t, newFakeBindingRepo(b), lookupWith(okSupplier(7, "mcloud")))

	if _, err := svc.SetStatus(context.Background(), 0, BindingDisabled, nil); codeOf(t, err) != errs.CodePLTValidationFailed {
		t.Fatalf("ID=0 应报 422，实际 %v", err)
	}
	if _, err := svc.SetStatus(context.Background(), 4, BindingStatus(5), nil); codeOf(t, err) != errs.CodePLTValidationFailed {
		t.Fatalf("非法状态应报 422，实际 %v", err)
	}
	zero := uint64(0)
	if _, err := svc.SetStatus(context.Background(), 4, BindingDisabled, &zero); codeOf(t, err) != errs.CodePLTValidationFailed {
		t.Fatalf("operator_id=0 应报 422，实际 %v", err)
	}
	if _, err := svc.SetStatus(context.Background(), 99, BindingDisabled, nil); codeOf(t, err) != errs.CodePLTNotFound {
		t.Fatalf("不存在应报 404，实际 %v", err)
	}
}

// TestBindingSetStatusRepoNotFound 读取成功但更新时行已消失，也应 404。
func TestBindingSetStatusRepoNotFound(t *testing.T) {
	b := okBinding()
	b.ID = 4
	repo := &staleStatusRepo{fakeBindingRepo: newFakeBindingRepo(b)}
	svc := newBindingService(t, repo, lookupWith(okSupplier(7, "mcloud")))
	if _, err := svc.SetStatus(context.Background(), 4, BindingDisabled, nil); codeOf(t, err) != errs.CodePLTNotFound {
		t.Fatalf("期望 404，实际 %v", err)
	}
}

// staleStatusRepo 模拟「读完即被删」。
type staleStatusRepo struct{ *fakeBindingRepo }

func (r *staleStatusRepo) UpdateStatus(context.Context, uint64, BindingStatus, *uint64, time.Time) error {
	return ErrBindingNotFound
}

func TestBindingSetStatusRepoError(t *testing.T) {
	b := okBinding()
	b.ID = 4
	repo := newFakeBindingRepo(b)
	repo.statusErr = errors.New("db down")
	svc := newBindingService(t, repo, lookupWith(okSupplier(7, "mcloud")))
	if _, err := svc.SetStatus(context.Background(), 4, BindingDisabled, nil); err == nil || errs.As(err) != nil {
		t.Fatalf("仓储故障应作为内部错误，实际 %v", err)
	}
}

// ── RecordCheck ──

func TestBindingRecordCheck(t *testing.T) {
	b := okBinding()
	b.ID = 2
	repo := newFakeBindingRepo(b)
	svc := newBindingService(t, repo, lookupWith(okSupplier(7, "mcloud")))
	at := time.Date(2026, 11, 17, 8, 0, 0, 0, time.FixedZone("CST", 8*3600))

	if err := svc.RecordCheck(context.Background(), 2, CheckSuccess, nil, at); err != nil {
		t.Fatalf("记录检查结果失败: %v", err)
	}
	if repo.lastCheck.id != 2 || repo.lastCheck.status != CheckSuccess {
		t.Fatalf("记录内容不符: %+v", repo.lastCheck)
	}
	if repo.lastCheck.at.Location() != time.UTC {
		t.Fatal("检查时间应统一转 UTC 存储")
	}

	msg := "connection refused"
	if err := svc.RecordCheck(context.Background(), 2, CheckFailed, &msg, at); err != nil {
		t.Fatalf("记录失败结果不应报错: %v", err)
	}
	if repo.lastCheck.summary == nil || *repo.lastCheck.summary != msg {
		t.Fatal("失败摘要未写入")
	}
}

func TestBindingRecordCheckRejects(t *testing.T) {
	b := okBinding()
	b.ID = 2
	svc := newBindingService(t, newFakeBindingRepo(b), lookupWith(okSupplier(7, "mcloud")))
	now := time.Now()
	empty := "   "
	long := strings.Repeat("e", maxCheckErrorLen+1)
	msg := "boom"

	cases := []struct {
		name    string
		id      uint64
		status  CheckStatus
		summary *string
		at      time.Time
	}{
		{"ID 为 0", 0, CheckSuccess, nil, now},
		{"状态未知", 2, CheckStatus("timeout"), nil, now},
		{"时间为零值", 2, CheckSuccess, nil, time.Time{}},
		{"失败无摘要", 2, CheckFailed, nil, now},
		{"失败摘要为空白", 2, CheckFailed, &empty, now},
		{"成功带摘要", 2, CheckSuccess, &msg, now},
		{"摘要超长", 2, CheckFailed, &long, now},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := svc.RecordCheck(context.Background(), tc.id, tc.status, tc.summary, tc.at)
			if err == nil {
				t.Fatal("期望校验失败")
			}
			if codeOf(t, err) != errs.CodePLTValidationFailed {
				t.Fatalf("期望 PLT_VALIDATION_FAILED，实际 %s", codeOf(t, err))
			}
		})
	}
}

func TestBindingRecordCheckNotFound(t *testing.T) {
	svc := newBindingService(t, newFakeBindingRepo(), lookupWith())
	if err := svc.RecordCheck(context.Background(), 8, CheckSuccess, nil, time.Now()); codeOf(t, err) != errs.CodePLTNotFound {
		t.Fatalf("期望 404，实际 %v", err)
	}
}

func TestBindingRecordCheckRepoError(t *testing.T) {
	b := okBinding()
	b.ID = 2
	repo := newFakeBindingRepo(b)
	repo.checkErr = errors.New("db down")
	svc := newBindingService(t, repo, lookupWith(okSupplier(7, "mcloud")))
	if err := svc.RecordCheck(context.Background(), 2, CheckSuccess, nil, time.Now()); err == nil || errs.As(err) != nil {
		t.Fatalf("仓储故障应作为内部错误，实际 %v", err)
	}
}

// TestBindingExistsErrorMessageContainsTriple 冲突详情要能让运营直接定位三元组。
func TestBindingExistsErrorMessageContainsTriple(t *testing.T) {
	b := okBinding()
	err := bindingExistsError(b)
	detail := errs.As(err).Detail
	for _, want := range []string{"7", "11", EnvironmentProduction} {
		if !strings.Contains(detail, want) {
			t.Fatalf("详情缺少 %q：%s", want, detail)
		}
	}
}

// TestBindingNoDeleteCapability 记录「本域不提供删除」的契约：
// 若将来有人补上 Delete，这里会因为找不到方法而编译失败，提醒复核跨域引用检查。
//
// 该断言以类型断言的形式表达：*BindingService 不应实现含 Delete 的接口。
type bindingDeleter interface {
	Delete(context.Context, uint64) error
}

func TestBindingNoDeleteCapability(t *testing.T) {
	var svc any = newBindingService(t, newFakeBindingRepo(), lookupWith())
	if _, ok := svc.(bindingDeleter); ok {
		t.Fatal("upstream 不应提供绑定删除：跨域引用检查不在本域，删除会让在线服务指向空气")
	}
}
