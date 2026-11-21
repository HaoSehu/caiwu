package adapter

// 菜单模板桥接适配器的测试。
//
// # 为什么用桩服务而不是 sqlmock
//
// 本适配器**不执行 SQL**：它把读写委托给 `serviceconsole.MenuProfileService`，
// 而 SQL、事务与坏数据检测都在 `cmd/adapter/serviceconsole.go`（已有 sqlmock
// 用例）与 `internal/serviceconsole/menu_test.go` 里被测过。这里要钉死的是
// **桥接语义**：
//
//  1. Get 在「无该分群」时返回 (nil, nil)——不是 404，也不是空模板；
//  2. Get 遇到坏 JSON / 存储故障时原样上抛（不得吞成「没有模板」，
//     否则下一次保存会用 nil 白名单覆盖掉既有配置）；
//  3. 校验失败（*errs.Error 422）原样透传，不被包成普通 error；
//  4. 字段搬运逐字段对齐（ID / 版本 / 时间 / 白名单 nil 与 [] 不归一）。

import (
	"context"
	"errors"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/menuprofiles"
	"caiwu/reconstruction/internal/serviceconsole"
)

// stubMenuService 是 `serviceconsole.MenuProfileService` 的桩。
type stubMenuService struct {
	profiles []serviceconsole.MenuProfile
	listErr  error
	saveFn   func(in serviceconsole.MenuProfileWrite) (*serviceconsole.MenuProfile, error)

	saveCalls int
	lastSave  serviceconsole.MenuProfileWrite
}

func (s *stubMenuService) List(context.Context) ([]serviceconsole.MenuProfile, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.profiles, nil
}

func (s *stubMenuService) Resolve(
	context.Context, serviceconsole.CustomerType,
) (*serviceconsole.ResolvedMenu, error) {
	return &serviceconsole.ResolvedMenu{}, nil
}

func (s *stubMenuService) Save(
	_ context.Context, in serviceconsole.MenuProfileWrite,
) (*serviceconsole.MenuProfile, error) {
	s.saveCalls++
	s.lastSave = in
	if s.saveFn != nil {
		return s.saveFn(in)
	}
	return &serviceconsole.MenuProfile{
		ID:              5,
		CustomerType:    in.CustomerType,
		MenuKeys:        in.MenuKeys,
		ActionWhitelist: in.ActionWhitelist,
		Version:         4,
		CreatedAt:       time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC),
		UpdatedAt:       time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC),
	}, nil
}

// mustMenuProfilesRepo 构造适配器；失败即用例失败。
func mustMenuProfilesRepo(t *testing.T, svc serviceconsole.MenuProfileService) *MenuProfilesRepo {
	t.Helper()
	repo, err := NewMenuProfilesRepo(svc)
	if err != nil {
		t.Fatalf("NewMenuProfilesRepo: %v", err)
	}
	return repo
}

// ── 构造器 ────────────────────────────────────────────────────────

// TestNewMenuProfilesRepoRejectsNil nil 服务即拒绝（fail-closed）。
func TestNewMenuProfilesRepoRejectsNil(t *testing.T) {
	if _, err := NewMenuProfilesRepo(nil); err == nil {
		t.Fatal("nil 服务时 NewMenuProfilesRepo 必须报错")
	}
}

// TestMenuProfilesRepoZeroValueFails 零值适配器报错而不是 panic。
func TestMenuProfilesRepoZeroValueFails(t *testing.T) {
	var repo MenuProfilesRepo
	if _, err := repo.Get(context.Background(), "personal"); err == nil {
		t.Fatal("零值适配器的 Get 必须报错")
	}
	if _, err := repo.Save(context.Background(), menuprofiles.Write{
		CustomerType: "personal", MenuKeys: []string{"dashboard"},
	}); err == nil {
		t.Fatal("零值适配器的 Save 必须报错")
	}
}

// ── Get ───────────────────────────────────────────────────────────

// TestMenuProfilesGetReturnsMatching 命中时逐字段搬运。
func TestMenuProfilesGetReturnsMatching(t *testing.T) {
	created := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	svc := &stubMenuService{profiles: []serviceconsole.MenuProfile{
		{ID: 1, CustomerType: "enterprise", MenuKeys: []string{"services"},
			ActionWhitelist: []string{"power"}, Version: 2, CreatedAt: created, UpdatedAt: created},
		{ID: 2, CustomerType: "personal", MenuKeys: []string{"dashboard", "help"},
			ActionWhitelist: []string{"vnc"}, Version: 3, CreatedAt: created, UpdatedAt: created},
	}}
	repo := mustMenuProfilesRepo(t, svc)

	got, err := repo.Get(context.Background(), "personal")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got == nil {
		t.Fatal("应命中 personal 行")
	}
	if got.ID != 2 || got.CustomerType != "personal" || got.Version != 3 {
		t.Fatalf("字段搬运不符: %+v", got)
	}
	if len(got.MenuKeys) != 2 || got.MenuKeys[0] != "dashboard" {
		t.Fatalf("菜单键不符: %#v", got.MenuKeys)
	}
	if len(got.ActionWhitelist) != 1 || got.ActionWhitelist[0] != "vnc" {
		t.Fatalf("白名单不符: %#v", got.ActionWhitelist)
	}
	if !got.CreatedAt.Equal(created) {
		t.Fatalf("时间搬运不符: %v", got.CreatedAt)
	}
}

// TestMenuProfilesGetMissingIsNilNoError 该分群没有行 → (nil, nil)。
func TestMenuProfilesGetMissingIsNilNoError(t *testing.T) {
	svc := &stubMenuService{profiles: []serviceconsole.MenuProfile{
		{ID: 1, CustomerType: "enterprise", MenuKeys: []string{"services"}, Version: 1},
	}}
	repo := mustMenuProfilesRepo(t, svc)
	got, err := repo.Get(context.Background(), "personal")
	if err != nil {
		t.Fatalf("无该分群时不得报错（否则首次配置会 404）：%v", err)
	}
	if got != nil {
		t.Fatalf("无该分群时应返回 nil，实际 %+v", got)
	}
}

// TestMenuProfilesGetEmptyTypeSkipsQuery 空分群不查库，返回 (nil, nil)。
func TestMenuProfilesGetEmptyTypeSkipsQuery(t *testing.T) {
	svc := &stubMenuService{listErr: errors.New("不应被调用")}
	repo := mustMenuProfilesRepo(t, svc)
	got, err := repo.Get(context.Background(), "")
	if err != nil {
		t.Fatalf("空分群不得触发查询: %v", err)
	}
	if got != nil {
		t.Fatalf("空分群应返回 nil，实际 %+v", got)
	}
}

// TestMenuProfilesGetPropagatesListError 坏 JSON / 存储故障原样上抛。
//
// 关键：**不得**把错误吞成「没有模板」——那会让下一次保存用 nil 白名单
// 覆盖既有配置。
func TestMenuProfilesGetPropagatesListError(t *testing.T) {
	corrupt := errs.New(errs.CodePLTInternal, "serviceconsole: 客户类型 \"personal\" 的 menu_keys_json 无法解析")
	repo := mustMenuProfilesRepo(t, &stubMenuService{listErr: corrupt})
	if _, err := repo.Get(context.Background(), "personal"); !errors.Is(err, corrupt) {
		t.Fatalf("坏数据必须原样上抛，实际 %v", err)
	}
}

// ── Save ──────────────────────────────────────────────────────────

// TestMenuProfilesSavePassesThrough 字段原样交给 serviceconsole.Save。
func TestMenuProfilesSavePassesThrough(t *testing.T) {
	svc := &stubMenuService{}
	repo := mustMenuProfilesRepo(t, svc)
	got, err := repo.Save(context.Background(), menuprofiles.Write{
		CustomerType:    "channel",
		MenuKeys:        []string{"dashboard", "orders"},
		ActionWhitelist: []string{"power"},
	})
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if svc.saveCalls != 1 {
		t.Fatalf("应调用一次 Save，实际 %d", svc.saveCalls)
	}
	if svc.lastSave.CustomerType != "channel" {
		t.Errorf("分群搬运不符: %q", svc.lastSave.CustomerType)
	}
	if len(svc.lastSave.MenuKeys) != 2 || svc.lastSave.MenuKeys[1] != "orders" {
		t.Errorf("菜单键搬运不符: %#v", svc.lastSave.MenuKeys)
	}
	if len(svc.lastSave.ActionWhitelist) != 1 {
		t.Errorf("白名单搬运不符: %#v", svc.lastSave.ActionWhitelist)
	}
	if got == nil || got.ID != 5 || got.Version != 4 {
		t.Fatalf("返回行搬运不符: %+v", got)
	}
}

// TestMenuProfilesSavePreservesNilWhitelist nil 白名单必须原样传下去（落 SQL NULL）。
func TestMenuProfilesSavePreservesNilWhitelist(t *testing.T) {
	svc := &stubMenuService{}
	repo := mustMenuProfilesRepo(t, svc)
	if _, err := repo.Save(context.Background(), menuprofiles.Write{
		CustomerType: "personal", MenuKeys: []string{"dashboard"},
		ActionWhitelist: nil,
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if svc.lastSave.ActionWhitelist != nil {
		t.Fatalf("nil 白名单不得被归一成空切片，实际 %#v", svc.lastSave.ActionWhitelist)
	}
}

// TestMenuProfilesSavePreservesEmptyWhitelist 空切片必须原样传下去（落 JSON `[]`）。
func TestMenuProfilesSavePreservesEmptyWhitelist(t *testing.T) {
	svc := &stubMenuService{}
	repo := mustMenuProfilesRepo(t, svc)
	if _, err := repo.Save(context.Background(), menuprofiles.Write{
		CustomerType: "personal", MenuKeys: []string{"dashboard"},
		ActionWhitelist: []string{},
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if svc.lastSave.ActionWhitelist == nil {
		t.Fatal("空切片不得被归一成 nil（禁止全部动作 ≠ 不额外限制）")
	}
	if len(svc.lastSave.ActionWhitelist) != 0 {
		t.Fatalf("空白名单长度应为 0，实际 %#v", svc.lastSave.ActionWhitelist)
	}
}

// TestMenuProfilesSavePropagatesValidationError 领域 422 原样透传（不包成普通 error）。
func TestMenuProfilesSavePropagatesValidationError(t *testing.T) {
	ve := errs.New(errs.CodePLTValidationFailed, "菜单键 \"Bad\" 含非法字符").
		WithFields(errs.FieldError{Field: "menu_keys", Message: "含非法字符"})
	svc := &stubMenuService{saveFn: func(serviceconsole.MenuProfileWrite) (*serviceconsole.MenuProfile, error) {
		return nil, ve
	}}
	repo := mustMenuProfilesRepo(t, svc)
	_, err := repo.Save(context.Background(), menuprofiles.Write{
		CustomerType: "personal", MenuKeys: []string{"Bad"},
	})
	e := errs.As(err)
	if e == nil {
		t.Fatalf("校验失败必须是 *errs.Error（否则会被归一成 500），实际 %T", err)
	}
	if e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("错误码应为 PLT_VALIDATION_FAILED，实际 %q", e.Code)
	}
	if len(e.Fields) != 1 || e.Fields[0].Field != "menu_keys" {
		t.Fatalf("字段级错误必须保留，实际 %#v", e.Fields)
	}
}

// TestMenuProfilesSaveNilResultIsError 服务违约返回 (nil, nil) 时报错。
func TestMenuProfilesSaveNilResultIsError(t *testing.T) {
	svc := &stubMenuService{saveFn: func(serviceconsole.MenuProfileWrite) (*serviceconsole.MenuProfile, error) {
		return nil, nil
	}}
	repo := mustMenuProfilesRepo(t, svc)
	if _, err := repo.Save(context.Background(), menuprofiles.Write{
		CustomerType: "personal", MenuKeys: []string{"dashboard"},
	}); err == nil {
		t.Fatal("服务返回 (nil, nil) 时必须报错")
	}
}

// TestMenuProfilesSaveAlwaysForwardsWhitelist 白名单无论 nil / [] / 非空都原样转发。
//
// 复制责任在域层（`menuprofiles.Service.Save` 已 clone），本适配器只做字段
// 搬运——这里逐种形态断言「没有被归一」，而不是断言适配器做拷贝。
func TestMenuProfilesSaveAlwaysForwardsWhitelist(t *testing.T) {
	cases := []struct {
		name string
		in   []string
	}{
		{"nil 不额外限制", nil},
		{"空切片禁止全部动作", []string{}},
		{"具体动作", []string{"power", "vnc"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &stubMenuService{}
			repo := mustMenuProfilesRepo(t, svc)
			if _, err := repo.Save(context.Background(), menuprofiles.Write{
				CustomerType:    "personal",
				MenuKeys:        []string{"dashboard"},
				ActionWhitelist: tc.in,
			}); err != nil {
				t.Fatalf("Save: %v", err)
			}
			got := svc.lastSave.ActionWhitelist
			if (got == nil) != (tc.in == nil) {
				t.Fatalf("白名单 nil 性被改变：输入 %#v，转发 %#v", tc.in, got)
			}
			if len(got) != len(tc.in) {
				t.Fatalf("白名单长度被改变：输入 %d，转发 %d", len(tc.in), len(got))
			}
		})
	}
}
