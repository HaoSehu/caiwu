package catalog

// 商品分组写路径的领域层单测（覆盖 group_write.go）。
//
// # 覆盖重点
//
// 写路径最危险的失败不是「返回 500」，而是**写错了对象**：
//
//  1. **层级歧义被猜掉**：三张分组表同号共存时，按「最浅/最深」猜一个
//     会让分组建到错误层级或删错分组。这里逐一验证：唯一命中才放行、
//     多处命中 422、零命中 404。
//  2. **父指针越级**：二级分组挂到二级父下会形成同层链，树组装时会被报成
//     「越级挂载」，但那时数据已经写进去了。必须写前拒绝。
//  3. **删除前置漏检**：子分组与商品都是 ON DELETE RESTRICT 外键，
//     漏检会让物理 DELETE 撞外键变成 500；系统内置分组不可删。
//  4. **字段级 422**：name 空/超长、sort 越界、parent_id 指向不可挂载层。

import (
	"context"
	"errors"
	"strings"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// stubGroupWriter 是 GroupWriter 的内存替身。
//
// `candidates` 按 ID 给出跨层命中结果，用来驱动歧义分支；
// 其余字段分别记录最后一次调用的入参与注入错误。
type stubGroupWriter struct {
	candidates map[uint64][]GroupRef
	resolveErr error

	created  *ProductGroup
	createIn GroupCreateInput
	createOK int

	updated  *ProductGroup
	updateIn GroupUpdateInput
	updateAt GroupRef
	updateOK int

	deleteRef GroupRef
	deleteOK  int

	createErr error
	updateErr error
	deleteErr error
}

func (s *stubGroupWriter) ResolveGroupCandidates(_ context.Context, id uint64) ([]GroupRef, error) {
	if s.resolveErr != nil {
		return nil, s.resolveErr
	}
	return append([]GroupRef(nil), s.candidates[id]...), nil
}

func (s *stubGroupWriter) CreateGroup(_ context.Context, in GroupCreateInput) (*ProductGroup, error) {
	s.createOK++
	s.createIn = in
	if s.createErr != nil {
		return nil, s.createErr
	}
	return s.created, nil
}

func (s *stubGroupWriter) UpdateGroup(_ context.Context, ref GroupRef, in GroupUpdateInput) (*ProductGroup, error) {
	s.updateOK++
	s.updateAt = ref
	s.updateIn = in
	if s.updateErr != nil {
		return nil, s.updateErr
	}
	return s.updated, nil
}

func (s *stubGroupWriter) DeleteGroup(_ context.Context, ref GroupRef) error {
	s.deleteOK++
	s.deleteRef = ref
	return s.deleteErr
}

// 编译期断言：替身必须实现消费方契约。
var _ GroupWriter = (*stubGroupWriter)(nil)

// hasErrFieldError 报告错误链里的业务错误是否携带指定字段级错误。
func hasErrFieldError(err error, field string) bool {
	e := errs.As(err)
	if e == nil {
		return false
	}
	for _, fe := range e.Fields {
		if fe.Field == field {
			return true
		}
	}
	return false
}

// mustGroupWriteService 构造服务，失败直接终止用例。
func mustGroupWriteService(t *testing.T, repo GroupWriter) *GroupWriteService {
	t.Helper()
	svc, err := NewGroupWriteService(repo)
	if err != nil {
		t.Fatalf("构造 GroupWriteService 失败: %v", err)
	}
	return svc
}

// ── 构造器 ──────────────────────────────────────────────────────────────

// TestNewGroupWriteServiceRejectsNil 构造器 fail-closed。
func TestNewGroupWriteServiceRejectsNil(t *testing.T) {
	if _, err := NewGroupWriteService(nil); err == nil {
		t.Fatal("nil repo 应被拒绝")
	}
}

// TestGroupWriteServiceZeroValueRejected 零值服务拒绝服务而不是 panic。
func TestGroupWriteServiceZeroValueRejected(t *testing.T) {
	var svc *GroupWriteService
	if _, err := svc.Create(context.Background(), GroupCreateInput{Name: "x"}); err == nil {
		t.Fatal("零值 Create 应返回错误")
	}
	if _, err := svc.Update(context.Background(), 1, GroupUpdateInput{}, 0); err == nil {
		t.Fatal("零值 Update 应返回错误")
	}
	if err := svc.Delete(context.Background(), 1, 0); err == nil {
		t.Fatal("零值 Delete 应返回错误")
	}
}

// ── 新建：层级推断 ──────────────────────────────────────────────────────

// TestGroupCreateInfersLevelFromParent 无父 → 1；父在一级 → 2；父在二级 → 3。
func TestGroupCreateInfersLevelFromParent(t *testing.T) {
	cases := []struct {
		name      string
		parent    *uint64
		parents   []GroupRef
		wantLevel uint8
	}{
		{"无父 → 一级", nil, nil, 1},
		{"父在一级 → 二级", ptrGroupID(5), []GroupRef{{Level: 1, ID: 5}}, 2},
		{"父在二级 → 三级", ptrGroupID(6), []GroupRef{{Level: 2, ID: 6}}, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &stubGroupWriter{candidates: map[uint64][]GroupRef{}}
			if tc.parent != nil {
				repo.candidates[*tc.parent] = tc.parents
			}
			repo.created = &ProductGroup{ID: 99, Level: tc.wantLevel, Name: "新分组"}
			svc := mustGroupWriteService(t, repo)

			if _, err := svc.Create(context.Background(), GroupCreateInput{Name: "新分组", ParentID: tc.parent}); err != nil {
				t.Fatalf("Create: %v", err)
			}
			if repo.createIn.Level != tc.wantLevel {
				t.Fatalf("应推断出 %d 级，实际 %d", tc.wantLevel, repo.createIn.Level)
			}
		})
	}
}

// TestGroupCreateRejectsThirdLevelParent 父在三级 → 422（没有第四级）。
func TestGroupCreateRejectsThirdLevelParent(t *testing.T) {
	repo := &stubGroupWriter{candidates: map[uint64][]GroupRef{
		7: {{Level: 3, ID: 7}},
	}}
	svc := mustGroupWriteService(t, repo)

	_, err := svc.Create(context.Background(), GroupCreateInput{Name: "新分组", ParentID: ptrGroupID(7)})
	requireErrCode(t, err, errs.CodePLTValidationFailed, "三级分组不能当父")
	if repo.createOK != 0 {
		t.Fatal("校验失败时不得调用仓储写")
	}
}

// TestGroupCreateRejectsAmbiguousParent 父 ID 在一级与二级同号 → 422（不猜）。
func TestGroupCreateRejectsAmbiguousParent(t *testing.T) {
	repo := &stubGroupWriter{candidates: map[uint64][]GroupRef{
		5: {{Level: 1, ID: 5}, {Level: 2, ID: 5}},
	}}
	svc := mustGroupWriteService(t, repo)

	_, err := svc.Create(context.Background(), GroupCreateInput{Name: "新分组", ParentID: ptrGroupID(5)})
	requireErrCode(t, err, errs.CodePLTValidationFailed, "父分组跨层歧义必须拒绝")
	if repo.createOK != 0 {
		t.Fatal("歧义时不得写库")
	}
}

// TestGroupCreateExplicitLevelMustMatchParent 显式 level 与 parent 矛盾时报 422。
func TestGroupCreateExplicitLevelMustMatchParent(t *testing.T) {
	repo := &stubGroupWriter{candidates: map[uint64][]GroupRef{
		5: {{Level: 1, ID: 5}},
	}}
	svc := mustGroupWriteService(t, repo)

	// level=3 要求父在二级，但 id=5 是一级
	_, err := svc.Create(context.Background(), GroupCreateInput{
		Name: "新分组", ParentID: ptrGroupID(5), Level: 3,
	})
	requireErrCode(t, err, errs.CodePLTValidationFailed, "level 与父层级不匹配")

	// level=1 不允许带父
	_, err = svc.Create(context.Background(), GroupCreateInput{
		Name: "新分组", ParentID: ptrGroupID(5), Level: 1,
	})
	requireErrCode(t, err, errs.CodePLTValidationFailed, "一级分组不能有父")

	// level=2 要求父在一级——这条是合法的
	repo.created = &ProductGroup{ID: 100, Level: 2, Name: "新分组"}
	if _, err := svc.Create(context.Background(), GroupCreateInput{
		Name: "新分组", ParentID: ptrGroupID(5), Level: 2,
	}); err != nil {
		t.Fatalf("合法组合不应报错: %v", err)
	}
}

// TestGroupCreateRejectsInvalidLevel 非法 level 一律 422。
func TestGroupCreateRejectsInvalidLevel(t *testing.T) {
	for _, level := range []uint8{4, 200} {
		repo := &stubGroupWriter{}
		svc := mustGroupWriteService(t, repo)
		_, err := svc.Create(context.Background(), GroupCreateInput{Name: "x", Level: level})
		requireErrCode(t, err, errs.CodePLTValidationFailed, "非法 level 应拒绝")
	}
}

// ── 新建：字段校验 ──────────────────────────────────────────────────────

// TestGroupCreateValidatesName name 空 / 全空白 / 超 64 字符 → 422 且指向 name。
func TestGroupCreateValidatesName(t *testing.T) {
	cases := []struct{ name, input string }{
		{"空串", ""},
		{"全空白", "   \t "},
		{"超长", strings.Repeat("云", 65)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &stubGroupWriter{}
			svc := mustGroupWriteService(t, repo)
			_, err := svc.Create(context.Background(), GroupCreateInput{Name: tc.input})
			requireErrCode(t, err, errs.CodePLTValidationFailed, "name 非法应拒绝")
			if !hasErrFieldError(err, "name") {
				t.Fatalf("422 应带 name 字段错误")
			}
			if repo.createOK != 0 {
				t.Fatal("校验失败时不得写库")
			}
		})
	}
}

// TestGroupCreateTrimsName 首尾空白被裁掉（不是直接拒绝）。
func TestGroupCreateTrimsName(t *testing.T) {
	repo := &stubGroupWriter{created: &ProductGroup{ID: 1, Level: 1, Name: "云计算"}}
	svc := mustGroupWriteService(t, repo)
	if _, err := svc.Create(context.Background(), GroupCreateInput{Name: "  云计算  "}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if repo.createIn.Name != "云计算" {
		t.Fatalf("name 应被裁剪，实际 %q", repo.createIn.Name)
	}
}

// TestGroupCreateValidatesSortSort 边界：0 与 999999 合法，负数与越界 422。
func TestGroupCreateValidatesSortSort(t *testing.T) {
	for _, ok := range []int32{0, 1, maxGroupSortOrder} {
		repo := &stubGroupWriter{created: &ProductGroup{ID: 1, Level: 1}}
		svc := mustGroupWriteService(t, repo)
		if _, err := svc.Create(context.Background(), GroupCreateInput{Name: "x", SortOrder: ok}); err != nil {
			t.Fatalf("sort=%d 应合法: %v", ok, err)
		}
	}
	for _, bad := range []int32{-1, maxGroupSortOrder + 1} {
		repo := &stubGroupWriter{}
		svc := mustGroupWriteService(t, repo)
		_, err := svc.Create(context.Background(), GroupCreateInput{Name: "x", SortOrder: bad})
		requireErrCode(t, err, errs.CodePLTValidationFailed, "sort 越界应拒绝")
		if !hasErrFieldError(err, "sort") {
			t.Fatalf("422 应带 sort 字段错误")
		}
	}
}

// ── 修改：目标解析 ──────────────────────────────────────────────────────

// TestGroupUpdateResolvesUniqueTarget 唯一命中时按该层操作。
func TestGroupUpdateResolvesUniqueTarget(t *testing.T) {
	repo := &stubGroupWriter{
		candidates: map[uint64][]GroupRef{3: {{Level: 2, ID: 3}}},
		updated:    &ProductGroup{ID: 3, Level: 2, Name: "改名后"},
	}
	svc := mustGroupWriteService(t, repo)
	if _, err := svc.Update(context.Background(), 3, GroupUpdateInput{}, 0); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if repo.updateAt != (GroupRef{Level: 2, ID: 3}) {
		t.Fatalf("目标引用不正确: %+v", repo.updateAt)
	}
}

// TestGroupUpdateRejectsAmbiguousTarget 多处命中 → 422，不猜。
func TestGroupUpdateRejectsAmbiguousTarget(t *testing.T) {
	repo := &stubGroupWriter{candidates: map[uint64][]GroupRef{
		3: {{Level: 1, ID: 3}, {Level: 3, ID: 3}},
	}}
	svc := mustGroupWriteService(t, repo)
	_, err := svc.Update(context.Background(), 3, GroupUpdateInput{}, 0)
	requireErrCode(t, err, errs.CodePLTValidationFailed, "跨层歧义必须拒绝")
	if repo.updateOK != 0 {
		t.Fatal("歧义时不得写库")
	}
}

// TestGroupUpdateUnknownTargetIs404 零命中 → 404。
func TestGroupUpdateUnknownTargetIs404(t *testing.T) {
	repo := &stubGroupWriter{}
	svc := mustGroupWriteService(t, repo)
	_, err := svc.Update(context.Background(), 404, GroupUpdateInput{}, 0)
	requireErrCode(t, err, errs.CodePLTNotFound, "不存在的分组应 404")
}

// TestGroupUpdateExplicitLevelBypassesProbe 显式 level 时不探测三表（节省三次查询）。
func TestGroupUpdateExplicitLevelBypassesProbe(t *testing.T) {
	repo := &stubGroupWriter{updated: &ProductGroup{ID: 3, Level: 3}}
	svc := mustGroupWriteService(t, repo)
	if _, err := svc.Update(context.Background(), 3, GroupUpdateInput{}, 3); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if repo.updateAt != (GroupRef{Level: 3, ID: 3}) {
		t.Fatalf("应直接使用显式 level，实际 %+v", repo.updateAt)
	}
}

// TestGroupUpdateRejectsReparentAcrossLevels 换父必须低一级。
func TestGroupUpdateRejectsReparentAcrossLevels(t *testing.T) {
	repo := &stubGroupWriter{
		candidates: map[uint64][]GroupRef{
			8: {{Level: 2, ID: 8}},                    // 目标：二级分组
			9: {{Level: 2, ID: 9}, {Level: 1, ID: 9}}, // 新父以一级优先命中 → 合法
			7: {{Level: 3, ID: 7}},                    // 新父是三级 → 非法
		},
		updated: &ProductGroup{ID: 8, Level: 2},
	}
	svc := mustGroupWriteService(t, repo)

	// 二级换到一级父下：合法
	newParent := uint64(9)
	if _, err := svc.Update(context.Background(), 8, GroupUpdateInput{ParentID: &newParent}, 0); err != nil {
		t.Fatalf("同层换父应合法: %v", err)
	}

	// 二级换到三级父下：非法
	badParent := uint64(7)
	_, err := svc.Update(context.Background(), 8, GroupUpdateInput{ParentID: &badParent}, 0)
	requireErrCode(t, err, errs.CodePLTValidationFailed, "越级换父必须拒绝")
}

// TestGroupUpdateRejectsReparentToRoot 一级分组不能有父。
func TestGroupUpdateRejectsReparentToRoot(t *testing.T) {
	repo := &stubGroupWriter{
		candidates: map[uint64][]GroupRef{
			1: {{Level: 1, ID: 1}},
			2: {{Level: 1, ID: 2}},
		},
	}
	svc := mustGroupWriteService(t, repo)
	parent := uint64(2)
	_, err := svc.Update(context.Background(), 1, GroupUpdateInput{ParentID: &parent}, 0)
	requireErrCode(t, err, errs.CodePLTValidationFailed, "一级分组不能有父")
}

// TestGroupUpdateValidatesSubmittedFields 提交了的字段才校验。
func TestGroupUpdateValidatesSubmittedFields(t *testing.T) {
	repo := &stubGroupWriter{
		candidates: map[uint64][]GroupRef{5: {{Level: 1, ID: 5}}},
		updated:    &ProductGroup{ID: 5, Level: 1},
	}
	svc := mustGroupWriteService(t, repo)

	empty := "   "
	_, err := svc.Update(context.Background(), 5, GroupUpdateInput{Name: &empty}, 0)
	requireErrCode(t, err, errs.CodePLTValidationFailed, "空 name 应拒绝")

	tooLong := strings.Repeat("云", 65)
	_, err = svc.Update(context.Background(), 5, GroupUpdateInput{Name: &tooLong}, 0)
	requireErrCode(t, err, errs.CodePLTValidationFailed, "超长 name 应拒绝")

	badSort := int32(-5)
	_, err = svc.Update(context.Background(), 5, GroupUpdateInput{SortOrder: &badSort}, 0)
	requireErrCode(t, err, errs.CodePLTValidationFailed, "负 sort 应拒绝")

	zero := uint64(0)
	_, err = svc.Update(context.Background(), 5, GroupUpdateInput{ParentID: &zero}, 0)
	requireErrCode(t, err, errs.CodePLTValidationFailed, "parent_id=0 应拒绝")

	// 全部合法：一个字段都不提交也是合法 no-op
	if _, err := svc.Update(context.Background(), 5, GroupUpdateInput{}, 0); err != nil {
		t.Fatalf("空 patch 应合法: %v", err)
	}
}

// TestGroupUpdateTrimsName name 被裁剪后再落库。
func TestGroupUpdateTrimsName(t *testing.T) {
	repo := &stubGroupWriter{
		candidates: map[uint64][]GroupRef{5: {{Level: 1, ID: 5}}},
		updated:    &ProductGroup{ID: 5, Level: 1},
	}
	svc := mustGroupWriteService(t, repo)
	raw := "  新名字  "
	if _, err := svc.Update(context.Background(), 5, GroupUpdateInput{Name: &raw}, 0); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if repo.updateIn.Name == nil || *repo.updateIn.Name != "新名字" {
		t.Fatalf("name 应被裁剪，实际 %+v", repo.updateIn.Name)
	}
}

// ── 删除 ────────────────────────────────────────────────────────────────

// TestGroupDeleteResolvesAndCalls 唯一命中后调用仓储删除。
func TestGroupDeleteResolvesAndCalls(t *testing.T) {
	repo := &stubGroupWriter{candidates: map[uint64][]GroupRef{4: {{Level: 3, ID: 4}}}}
	svc := mustGroupWriteService(t, repo)
	if err := svc.Delete(context.Background(), 4, 0); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if repo.deleteRef != (GroupRef{Level: 3, ID: 4}) {
		t.Fatalf("删除引用不正确: %+v", repo.deleteRef)
	}
}

// TestGroupDeleteAmbiguous 多处命中 → 422 且不删。
func TestGroupDeleteAmbiguous(t *testing.T) {
	repo := &stubGroupWriter{candidates: map[uint64][]GroupRef{
		4: {{Level: 2, ID: 4}, {Level: 3, ID: 4}},
	}}
	svc := mustGroupWriteService(t, repo)
	err := svc.Delete(context.Background(), 4, 0)
	requireErrCode(t, err, errs.CodePLTValidationFailed, "跨层歧义必须拒绝")
	if repo.deleteOK != 0 {
		t.Fatal("歧义时不得删库")
	}
}

// TestGroupDeleteUnknownIs404 不存在 → 404。
func TestGroupDeleteUnknownIs404(t *testing.T) {
	repo := &stubGroupWriter{}
	svc := mustGroupWriteService(t, repo)
	err := svc.Delete(context.Background(), 404, 0)
	requireErrCode(t, err, errs.CodePLTNotFound, "不存在的分组应 404")
}

// TestGroupDeleteTranslatesSentinels 仓储哨兵错误被翻译成对应状态码。
func TestGroupDeleteTranslatesSentinels(t *testing.T) {
	cases := []struct {
		name     string
		sentinel error
		want     errs.Code
	}{
		{"仍有子分组", ErrGroupHasChildren, errs.CodeIDNConflict},
		{"仍有商品", ErrGroupHasProducts, errs.CodeIDNConflict},
		{"系统内置", ErrGroupSystem, errs.CodeIDNConflict},
		{"slug 冲突", ErrGroupSlugConflict, errs.CodeIDNConflict},
		{"不存在", ErrGroupNotFound, errs.CodePLTNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &stubGroupWriter{
				candidates: map[uint64][]GroupRef{4: {{Level: 1, ID: 4}}},
				deleteErr:  tc.sentinel,
			}
			svc := mustGroupWriteService(t, repo)
			err := svc.Delete(context.Background(), 4, 0)
			requireErrCode(t, err, tc.want, tc.name)
		})
	}
}

// TestGroupDeleteUnrecognisedIs500 未识别错误归一成 500（不是某个 4xx）。
func TestGroupDeleteUnrecognisedIs500(t *testing.T) {
	repo := &stubGroupWriter{
		candidates: map[uint64][]GroupRef{4: {{Level: 1, ID: 4}}},
		deleteErr:  errors.New("connection reset by peer"),
	}
	svc := mustGroupWriteService(t, repo)
	err := svc.Delete(context.Background(), 4, 0)
	requireErrCode(t, err, errs.CodePLTInternal, "连接故障应 500")
}

// TestGroupZeroIDRejected ID=0 一律 422（0 不是合法主键）。
func TestGroupZeroIDRejected(t *testing.T) {
	repo := &stubGroupWriter{}
	svc := mustGroupWriteService(t, repo)
	if _, err := svc.Update(context.Background(), 0, GroupUpdateInput{}, 0); err == nil {
		t.Fatal("Update id=0 应拒绝")
	}
	if err := svc.Delete(context.Background(), 0, 0); err == nil {
		t.Fatal("Delete id=0 应拒绝")
	}
	if repo.updateOK != 0 || repo.deleteOK != 0 {
		t.Fatal("id=0 不得触达仓储")
	}
}

// TestGroupWriteRepoErrorBecomes500 仓储读错误（非哨兵）归一成 500。
func TestGroupWriteRepoErrorBecomes500(t *testing.T) {
	repo := &stubGroupWriter{resolveErr: errors.New("db is down")}
	svc := mustGroupWriteService(t, repo)
	_, err := svc.Update(context.Background(), 5, GroupUpdateInput{}, 0)
	requireErrCode(t, err, errs.CodePLTInternal, "仓储故障应 500")
}
