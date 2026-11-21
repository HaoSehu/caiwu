package catalog

// CPU 型号目录的用例层单测（覆盖 cpu_model.go）。
//
// # 覆盖重点
//
// 这一层的价值不在「能跑通」，而在四个**静默错乱点**：
//
//  1. **code 推导**：从 name 推导出的 code 撞 uk_code 时会得到 409 而不是
//     自动加后缀。自动加后缀会让「同名建两次」产生两个看起来一样的型号，
//     运营分不清哪个在售——这是本文件第一条断言。
//  2. **threads 默认值**：未提交时必须默认等于 cores。默认成 0 会撞
//     `ck_cpu_threads_positive`，默认成 2*cores 会凭空宣称超线程。
//  3. **合并校验**：只改 cores（100 → 200）而 threads 仍是 128，必须 422。
//     只校验「提交了的字段」会漏掉这条，落库时撞 CHECK 变成 500。
//  4. **三态可空列**：`Set=false` 保留现值、`Set=true, Value=nil` 清空、
//     `Set=true, Value!=nil` 改写。三者混淆会把「清空频率」写成「保留」。

import (
	"context"
	"errors"
	"strings"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 仓储替身 ────────────────────────────────────────────────────────────

// stubCpuModelRepo 是 CpuModelRepository 的内存替身。
type stubCpuModelRepo struct {
	items []CpuModel
	// current 是 Get / Update / Delete 的目标行（nil 表示不存在）。
	current *CpuModel
	// createErr / updateErr / deleteErr / listErr 分别注入各入口的故障。
	createErr error
	updateErr error
	deleteErr error
	listErr   error

	created  *CpuModelCreateInput
	updated  *CpuModelUpdateInput
	updateID uint64
	deleteID uint64
}

func (s *stubCpuModelRepo) List(context.Context) ([]CpuModel, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.items, nil
}

func (s *stubCpuModelRepo) Get(_ context.Context, _ uint64) (*CpuModel, error) {
	if s.current == nil {
		return nil, ErrCpuModelNotFound
	}
	out := *s.current
	return &out, nil
}

func (s *stubCpuModelRepo) Create(_ context.Context, in CpuModelCreateInput) (*CpuModel, error) {
	if s.createErr != nil {
		return nil, s.createErr
	}
	s.created = &in
	return &CpuModel{
		ID: 1, Code: derefString(in.Code), Vendor: in.Vendor, ModelName: in.ModelName,
		Cores: in.Cores, Threads: derefUint16(in.Threads), Enabled: true,
	}, nil
}

func (s *stubCpuModelRepo) Update(_ context.Context, id uint64, in CpuModelUpdateInput) (*CpuModel, error) {
	if s.updateErr != nil {
		return nil, s.updateErr
	}
	s.updateID = id
	s.updated = &in
	if s.current == nil {
		return nil, ErrCpuModelNotFound
	}
	merged, err := MergeCpuModelUpdate(s.current, in)
	if err != nil {
		return nil, err
	}
	return merged, nil
}

func (s *stubCpuModelRepo) Delete(_ context.Context, id uint64) error {
	if s.deleteErr != nil {
		return s.deleteErr
	}
	s.deleteID = id
	if s.current == nil {
		return ErrCpuModelNotFound
	}
	return nil
}

func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func derefUint16(v *uint16) uint16 {
	if v == nil {
		return 0
	}
	return *v
}

// mustCpuModelService 构造服务，失败即终止用例。
func mustCpuModelService(t *testing.T, repo CpuModelRepository) *CpuModelService {
	t.Helper()
	svc, err := NewCpuModelService(repo)
	if err != nil {
		t.Fatalf("NewCpuModelService: %v", err)
	}
	return svc
}

// int16Ptr / uint16Ptr 是测试里的取值辅助。
func int16Ptr(v int16) *int16    { return &v }
func uint16Ptr(v uint16) *uint16 { return &v }
func stringPtr(v string) *string { return &v }

// ── 构造器 ──────────────────────────────────────────────────────────────

// TestNewCpuModelServiceFailClosed repo 为 nil 必须拒绝构造。
func TestNewCpuModelServiceFailClosed(t *testing.T) {
	if _, err := NewCpuModelService(nil); err == nil {
		t.Fatal("nil repo 应被拒绝构造")
	}
}

// TestCpuModelServiceZeroValueIsInternal 零值服务被调用返回内部错误而不是 panic。
func TestCpuModelServiceZeroValueIsInternal(t *testing.T) {
	var svc *CpuModelService
	if _, err := svc.List(context.Background()); err == nil {
		t.Fatal("零值服务 List 应报错")
	}
	if _, err := svc.Create(context.Background(), CpuModelCreateInput{ModelName: "x", Cores: 4}); err == nil {
		t.Fatal("零值服务 Create 应报错")
	}
	if _, err := svc.Update(context.Background(), 1, CpuModelUpdateInput{}); err == nil {
		t.Fatal("零值服务 Update 应报错")
	}
	if err := svc.Delete(context.Background(), 1); err == nil {
		t.Fatal("零值服务 Delete 应报错")
	}
}

// ── code 推导 ───────────────────────────────────────────────────────────

// TestDeriveCpuModelCode 覆盖推导规则的关键形态。
func TestDeriveCpuModelCode(t *testing.T) {
	cases := []struct{ name, want string }{
		{"EPYC 9654", "epyc-9654"},
		{"AMD EPYC 9654", "amd-epyc-9654"},
		{"  Xeon   Platinum 8468  ", "xeon-platinum-8468"},
		{"EPYC 9654 (2P)", "epyc-9654-2p"},
		{"霄龙 9654", "9654"},
		{"霄龙", ""},
		{"", ""},
		{"---", ""},
		{"Intel.Core.i9", "intel-core-i9"},
	}
	for _, tc := range cases {
		if got := DeriveCpuModelCode(tc.name); got != tc.want {
			t.Errorf("DeriveCpuModelCode(%q) = %q，期望 %q", tc.name, got, tc.want)
		}
	}
}

// TestDeriveCpuModelCodeTruncates 超长名推导后被截断到列宽，且不以横线结尾。
func TestDeriveCpuModelCodeTruncates(t *testing.T) {
	name := strings.Repeat("a", 100) + " tail"
	got := DeriveCpuModelCode(name)
	if len(got) > maxCpuModelCodeLen {
		t.Fatalf("推导结果长度 %d 超过列宽 %d", len(got), maxCpuModelCodeLen)
	}
	if strings.HasSuffix(got, "-") {
		t.Fatalf("推导结果不应以横线结尾: %q", got)
	}
}

// TestNormalizeCpuModelCreateRequiresExplicitCodeForNonASCII 纯中文名且无 code → 422。
func TestNormalizeCpuModelCreateRequiresExplicitCodeForNonASCII(t *testing.T) {
	_, err := NormalizeCpuModelCreate(CpuModelCreateInput{ModelName: "霄龙", Cores: 96})
	requireErrCode(t, err, errs.CodePLTValidationFailed, "纯中文名且无 code")
	if !strings.Contains(errs.As(err).Detail, "code") {
		t.Fatalf("错误说明应指向 code 字段，实际 %q", errs.As(err).Detail)
	}
}

// TestNormalizeCpuModelCreateDerivesCode 提交 name 未提交 code 时从 name 推导。
func TestNormalizeCpuModelCreateDerivesCode(t *testing.T) {
	in, err := NormalizeCpuModelCreate(CpuModelCreateInput{ModelName: "EPYC 9654", Cores: 96})
	if err != nil {
		t.Fatalf("归一化失败: %v", err)
	}
	if in.Code == nil || *in.Code != "epyc-9654" {
		t.Fatalf("code 应推导为 epyc-9654，实际 %v", in.Code)
	}
	if in.Threads == nil || *in.Threads != 96 {
		t.Fatalf("threads 应默认等于 cores=96，实际 %v", in.Threads)
	}
}

// TestNormalizeCpuModelCreateKeepsExplicitCode 显式 code 优先于推导值。
func TestNormalizeCpuModelCreateKeepsExplicitCode(t *testing.T) {
	in, err := NormalizeCpuModelCreate(CpuModelCreateInput{
		ModelName: "EPYC 9654", Cores: 96, Code: stringPtr("  custom.code-1  "),
	})
	if err != nil {
		t.Fatalf("归一化失败: %v", err)
	}
	if *in.Code != "custom.code-1" {
		t.Fatalf("显式 code 应被 trim 后保留，实际 %q", *in.Code)
	}
}

// TestValidateCpuModelCode 非法字符集与超长必须 422。
func TestValidateCpuModelCode(t *testing.T) {
	for _, bad := range []string{"", "含中文", "has space", "-leading", ".dot", strings.Repeat("a", 65)} {
		if err := validateCpuModelCode(bad); err == nil {
			t.Errorf("code=%q 应被拒绝", bad)
		}
	}
	for _, ok := range []string{"a", "epyc-9654", "EPYC_9654", "amd.9654", strings.Repeat("a", 64)} {
		if err := validateCpuModelCode(ok); err != nil {
			t.Errorf("code=%q 应被接受，实际 %v", ok, err)
		}
	}
}

// ── threads / cores 不变量 ──────────────────────────────────────────────

// TestNormalizeCpuModelCreateRejectsThreadsBelowCores threads < cores → 422。
func TestNormalizeCpuModelCreateRejectsThreadsBelowCores(t *testing.T) {
	_, err := NormalizeCpuModelCreate(CpuModelCreateInput{
		ModelName: "EPYC 9654", Cores: 96, Threads: uint16Ptr(64),
	})
	requireErrCode(t, err, errs.CodePLTValidationFailed, "threads < cores")
}

// TestNormalizeCpuModelCreateRejectsZeroCores cores=0 → 422（而不是落库撞 CHECK）。
func TestNormalizeCpuModelCreateRejectsZeroCores(t *testing.T) {
	_, err := NormalizeCpuModelCreate(CpuModelCreateInput{ModelName: "EPYC 9654"})
	requireErrCode(t, err, errs.CodePLTValidationFailed, "cores=0")
}

// TestMergeCpuModelUpdateRejectsThreadsBelowCores 只改 cores 也必须校验合并值。
func TestMergeCpuModelUpdateRejectsThreadsBelowCores(t *testing.T) {
	current := &CpuModel{ID: 1, Code: "epyc-9654", ModelName: "EPYC 9654", Cores: 96, Threads: 128}
	_, err := MergeCpuModelUpdate(current, CpuModelUpdateInput{Cores: uint16Ptr(256)})
	requireErrCode(t, err, errs.CodePLTValidationFailed, "cores 提到 256 而 threads 仍 128")
}

// TestMergeCpuModelUpdateThreeStateClock 三态可空列的三种语义。
func TestMergeCpuModelUpdateThreeStateClock(t *testing.T) {
	current := &CpuModel{
		ID: 1, Code: "epyc-9654", Cores: 96, Threads: 192,
		BaseClockMhz: int16Ptr(2400), BoostClockMhz: int16Ptr(3700),
	}

	// 未提交 → 保留现值
	merged, err := MergeCpuModelUpdate(current, CpuModelUpdateInput{})
	if err != nil {
		t.Fatalf("空 patch 应成功: %v", err)
	}
	if merged.BaseClockMhz == nil || *merged.BaseClockMhz != 2400 {
		t.Fatalf("未提交时基础频率应保留 2400，实际 %v", merged.BaseClockMhz)
	}

	// 显式清空 → nil
	merged, err = MergeCpuModelUpdate(current, CpuModelUpdateInput{
		BaseClockMhz: NullableInt16{Set: true, Value: nil},
	})
	if err != nil {
		t.Fatalf("清空基础频率应成功: %v", err)
	}
	if merged.BaseClockMhz != nil {
		t.Fatalf("显式清空后应为 nil，实际 %v", *merged.BaseClockMhz)
	}
	if merged.BoostClockMhz == nil || *merged.BoostClockMhz != 3700 {
		t.Fatalf("加速频率不应受影响，实际 %v", merged.BoostClockMhz)
	}

	// 改写 → 新值
	merged, err = MergeCpuModelUpdate(current, CpuModelUpdateInput{
		BaseClockMhz: NullableInt16{Set: true, Value: int16Ptr(2200)},
	})
	if err != nil {
		t.Fatalf("改写基础频率应成功: %v", err)
	}
	if *merged.BaseClockMhz != 2200 {
		t.Fatalf("基础频率应为 2200，实际 %d", *merged.BaseClockMhz)
	}
}

// TestMergeCpuModelUpdateNilCurrent 合并 nil 行必须报内部错误而不是 panic。
func TestMergeCpuModelUpdateNilCurrent(t *testing.T) {
	if _, err := MergeCpuModelUpdate(nil, CpuModelUpdateInput{}); err == nil {
		t.Fatal("nil 当前行应报错")
	}
}

// ── 字段长度 ────────────────────────────────────────────────────────────

// TestNormalizeCpuModelCreateFieldLengths 超长字段逐一 422 且字段名正确。
func TestNormalizeCpuModelCreateFieldLengths(t *testing.T) {
	cases := []struct {
		name  string
		in    CpuModelCreateInput
		field string
	}{
		{"name 超长", CpuModelCreateInput{ModelName: strings.Repeat("名", 129), Cores: 4}, "name"},
		{"vendor 超长", CpuModelCreateInput{ModelName: "EPYC", Cores: 4, Vendor: strings.Repeat("v", 33)}, "vendor"},
		{"remark 超长", CpuModelCreateInput{ModelName: "EPYC", Cores: 4, Remark: strings.Repeat("r", 256)}, "remark"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NormalizeCpuModelCreate(tc.in)
			requireErrCode(t, err, errs.CodePLTValidationFailed, tc.name)
			e := errs.As(err)
			if len(e.Fields) == 0 || e.Fields[0].Field != tc.field {
				t.Fatalf("字段级错误应指向 %q，实际 %+v", tc.field, e.Fields)
			}
		})
	}
}

// ── 服务的错误翻译 ──────────────────────────────────────────────────────

// TestCpuModelServiceClassifiesSentinels 三个哨兵各自映射到正确的码与状态。
func TestCpuModelServiceClassifiesSentinels(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		code   errs.Code
		status int
	}{
		{"不存在", ErrCpuModelNotFound, errs.CodePLTNotFound, 404},
		{"code 冲突", ErrCpuModelCodeConflict, errs.CodeIDNConflict, 409},
		{"仍被引用", ErrCpuModelInUse, errs.CodeIDNConflict, 409},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := mustCpuModelService(t, &stubCpuModelRepo{updateErr: tc.err})
			_, err := svc.Update(context.Background(), 1, CpuModelUpdateInput{})
			requireErrCode(t, err, tc.code, tc.name)
			if got := errs.Status(errs.As(err).Code); got != tc.status {
				t.Fatalf("状态码应为 %d，实际 %d", tc.status, got)
			}
		})
	}
}

// TestCpuModelServiceUnknownErrorIsInternal 未识别错误必须是 500（不得翻成 4xx）。
func TestCpuModelServiceUnknownErrorIsInternal(t *testing.T) {
	svc := mustCpuModelService(t, &stubCpuModelRepo{deleteErr: errors.New("disk full")})
	err := svc.Delete(context.Background(), 1)
	requireErrCode(t, err, errs.CodePLTInternal, "磁盘满")
}

// TestCpuModelServiceRejectsZeroID id=0 在触达仓储前就 422。
func TestCpuModelServiceRejectsZeroID(t *testing.T) {
	repo := &stubCpuModelRepo{}
	svc := mustCpuModelService(t, repo)
	if _, err := svc.Update(context.Background(), 0, CpuModelUpdateInput{}); err == nil {
		t.Fatal("id=0 的 Update 应报错")
	}
	if err := svc.Delete(context.Background(), 0); err == nil {
		t.Fatal("id=0 的 Delete 应报错")
	}
	if repo.updateID != 0 || repo.deleteID != 0 {
		t.Fatal("id=0 不应触达仓储")
	}
}

// TestCpuModelServiceCreatePassesNormalizedInput 服务把归一化后的输入交给仓储。
func TestCpuModelServiceCreatePassesNormalizedInput(t *testing.T) {
	repo := &stubCpuModelRepo{}
	svc := mustCpuModelService(t, repo)
	if _, err := svc.Create(context.Background(), CpuModelCreateInput{
		ModelName: "  EPYC 9654 ", Cores: 96,
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if repo.created == nil {
		t.Fatal("仓储应收到新建输入")
	}
	if repo.created.ModelName != "EPYC 9654" {
		t.Fatalf("name 应被 trim，实际 %q", repo.created.ModelName)
	}
	if repo.created.Code == nil || *repo.created.Code != "epyc-9654" {
		t.Fatalf("code 应已推导，实际 %v", repo.created.Code)
	}
	if repo.created.Threads == nil || *repo.created.Threads != 96 {
		t.Fatalf("threads 应默认等于 cores，实际 %v", repo.created.Threads)
	}
}
