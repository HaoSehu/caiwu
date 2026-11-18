package serviceconsole

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// memMenuRepo 是菜单模板仓储的内存替身。
//
// 刻意不复刻 SQL：只按接口契约返回数据，用来验证用例层的默认回落、
// 重复检测、错误包装与保存前的校验；原子 upsert 的语义由适配器单测覆盖。
type memMenuRepo struct {
	rows map[string]*MenuProfileRow
	// listAllErr / getErr / saveErr 模拟仓储故障
	listAllErr error
	getErr     error
	saveErr    error
	// saveNil 模拟适配器违约返回 (nil, nil)
	saveNil bool
	// saved 记录最近一次写入，供断言归一化结果
	saved *MenuProfileWrite
	// nextID 模拟自增主键
	nextID uint64
}

func newMemMenuRepo(rows ...*MenuProfileRow) *memMenuRepo {
	m := &memMenuRepo{rows: map[string]*MenuProfileRow{}, nextID: 100}
	for _, r := range rows {
		m.rows[r.CustomerType] = r
	}
	return m
}

func (m *memMenuRepo) ListAll(context.Context) ([]MenuProfileRow, error) {
	if m.listAllErr != nil {
		return nil, m.listAllErr
	}
	out := make([]MenuProfileRow, 0, len(m.rows))
	for _, r := range m.rows {
		out = append(out, *r)
	}
	return out, nil
}

func (m *memMenuRepo) GetByCustomerType(_ context.Context, customerType string) (*MenuProfileRow, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	r, ok := m.rows[customerType]
	if !ok {
		return nil, nil
	}
	c := *r
	return &c, nil
}

func (m *memMenuRepo) Save(_ context.Context, in MenuProfileWrite) (*MenuProfileRow, error) {
	if m.saveErr != nil {
		return nil, m.saveErr
	}
	if m.saveNil {
		return nil, nil
	}
	copied := in
	copied.MenuKeys = CloneStrings(in.MenuKeys)
	copied.ActionWhitelist = CloneStrings(in.ActionWhitelist)
	m.saved = &copied

	menuJSON, err := json.Marshal(in.MenuKeys)
	if err != nil {
		return nil, err
	}
	row, exists := m.rows[string(in.CustomerType)]
	if !exists {
		m.nextID++
		row = &MenuProfileRow{ID: m.nextID, CustomerType: string(in.CustomerType), CreatedAt: time.Unix(0, 0)}
		m.rows[string(in.CustomerType)] = row
	}
	row.MenuKeysJSON = menuJSON
	// nil 白名单落 SQL NULL（保持 nil）；非 nil 空切片落 `[]`
	if in.ActionWhitelist == nil {
		row.ActionWhitelistJSON = nil
	} else {
		wl, merr := json.Marshal(in.ActionWhitelist)
		if merr != nil {
			return nil, merr
		}
		row.ActionWhitelistJSON = wl
	}
	row.Version++ // 模拟「每次保存自增」
	row.UpdatedAt = time.Unix(1000, 0)
	c := *row
	return &c, nil
}

func newTestMenuService(t *testing.T, rows ...*MenuProfileRow) (*MenuService, *memMenuRepo) {
	t.Helper()
	repo := newMemMenuRepo(rows...)
	svc, err := NewMenuService(repo)
	if err != nil {
		t.Fatalf("构造服务失败: %v", err)
	}
	return svc, repo
}

// ── 构造器 ──

// TestNewMenuServiceRejectsNil nil 仓储必须拒绝构造（fail-closed）。
func TestNewMenuServiceRejectsNil(t *testing.T) {
	_, err := NewMenuService(nil)
	e := mustCode(t, err, errs.CodePLTInternal)
	if !strings.Contains(e.Detail, "不能为 nil") {
		t.Errorf("detail 应说明依赖缺失，实际 %q", e.Detail)
	}
}

// nilRepoMenuService 用嵌入构造一个「零值服务」的近似：字段为 nil。
func TestMenuServiceZeroValueFailsClosed(t *testing.T) {
	var svc MenuService
	if _, err := svc.List(context.Background()); err == nil {
		t.Fatal("零值服务 List 应报错")
	}
	if _, err := svc.Get(context.Background(), CustomerPersonal); err == nil {
		t.Fatal("零值服务 Get 应报错")
	}
	if _, err := svc.Resolve(context.Background(), CustomerPersonal); err == nil {
		t.Fatal("零值服务 Resolve 应报错")
	}
	if _, err := svc.Save(context.Background(), MenuProfileWrite{CustomerType: CustomerPersonal}); err == nil {
		t.Fatal("零值服务 Save 应报错")
	}
	if _, _, err := svc.ResolveActions(context.Background(), CustomerPersonal, nil); err == nil {
		t.Fatal("零值服务 ResolveActions 应报错")
	}
}

// ── List ──

// TestListSortedAndParsed 列表按客户类型升序且字段完整。
func TestListSortedAndParsed(t *testing.T) {
	svc, _ := newTestMenuService(t,
		newRow("personal", `["dashboard"]`, `["power"]`),
		newRow("channel", `["services"]`, ""),
		newRow("enterprise", `["orders"]`, `[]`),
	)
	got, err := svc.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []CustomerType{CustomerChannel, CustomerEnterprise, CustomerPersonal}
	if len(got) != 3 {
		t.Fatalf("应有 3 条，实际 %d", len(got))
	}
	for i, ct := range want {
		if got[i].CustomerType != ct {
			t.Errorf("第 %d 条应为 %s，实际 %s", i, ct, got[i].CustomerType)
		}
	}
	if got[1].ActionWhitelist == nil || len(got[1].ActionWhitelist) != 0 {
		t.Errorf("空数组白名单应保留为非 nil 空切片，实际 %#v", got[1].ActionWhitelist)
	}
}

// TestListEmpty 无数据返回空切片（非 nil），调用方无需特判。
func TestListEmpty(t *testing.T) {
	svc, _ := newTestMenuService(t)
	got, err := svc.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("应返回空切片，实际 %#v", got)
	}
}

// TestListRepoError 仓储故障必须包装（保留 cause 链供日志）。
func TestListRepoError(t *testing.T) {
	svc, repo := newTestMenuService(t)
	boom := errors.New("db down")
	repo.listAllErr = boom
	_, err := svc.List(context.Background())
	if !errors.Is(err, boom) {
		t.Fatalf("应保留 cause，实际 %v", err)
	}
}

// TestListRejectsDuplicateCustomerType 同类型两行必须报错，不得随意挑一行。
func TestListRejectsDuplicateCustomerType(t *testing.T) {
	// memMenuRepo 用 map 存行，天然去重；这里绕过它直接给 ListAll 造重复。
	svc, err := NewMenuService(&dupListRepo{})
	if err != nil {
		t.Fatal(err)
	}
	_, lerr := svc.List(context.Background())
	e := mustCode(t, lerr, errs.CodePLTInternal)
	if !strings.Contains(e.Detail, "多份菜单模板") {
		t.Errorf("detail 应说明重复，实际 %q", e.Detail)
	}
	if !errors.Is(lerr, ErrMenuProfileDuplicate) {
		t.Errorf("应包装 ErrMenuProfileDuplicate，实际 %v", lerr)
	}
}

// dupListRepo 返回同一客户类型的两行。
type dupListRepo struct{}

func (dupListRepo) ListAll(context.Context) ([]MenuProfileRow, error) {
	return []MenuProfileRow{
		{ID: 1, CustomerType: "personal", MenuKeysJSON: json.RawMessage(`["a"]`), Version: 1},
		{ID: 2, CustomerType: "personal", MenuKeysJSON: json.RawMessage(`["b"]`), Version: 1},
	}, nil
}

func (dupListRepo) GetByCustomerType(context.Context, string) (*MenuProfileRow, error) {
	return nil, nil
}

func (dupListRepo) Save(context.Context, MenuProfileWrite) (*MenuProfileRow, error) {
	return nil, nil
}

// TestListPropagatesCorruptRow 列表里任何一行坏数据都必须整体报错。
//
// 不能「跳过坏行继续列」：管理端看到少了一行会以为它被删了，
// 而真实原因是数据损坏。
func TestListPropagatesCorruptRow(t *testing.T) {
	svc, _ := newTestMenuService(t, newRow("personal", `{"bad":1}`, ""))
	if _, err := svc.List(context.Background()); err == nil {
		t.Fatal("坏行应让列表报错")
	}
}

// ── Get ──

// TestGetRejectsInvalidCustomerType 非法客户类型在触库前就被拒（422）。
func TestGetRejectsInvalidCustomerType(t *testing.T) {
	svc, repo := newTestMenuService(t)
	_, err := svc.Get(context.Background(), "vip")
	e := mustCode(t, err, errs.CodePLTValidationFailed)
	if !strings.Contains(e.Detail, "personal") {
		t.Errorf("detail 应列出合法取值，实际 %q", e.Detail)
	}
	if repo.saved != nil {
		t.Error("非法类型不得触发任何写入")
	}
}

// TestGetNotFoundIsRegistryNotFound 未配置返回 SVC_REGISTRY_NOT_FOUND + 哨兵。
func TestGetNotFoundIsRegistryNotFound(t *testing.T) {
	svc, _ := newTestMenuService(t)
	_, err := svc.Get(context.Background(), CustomerEnterprise)
	e := mustCode(t, err, errs.CodeSVCRegistryNotFound)
	if !strings.Contains(e.Detail, "enterprise") {
		t.Errorf("detail 应指出客户类型，实际 %q", e.Detail)
	}
	if !errors.Is(err, ErrMenuProfileNotFound) {
		t.Errorf("应包装 ErrMenuProfileNotFound，实际 %v", err)
	}
}

// TestGetOK 有模板时返回库里的真实配置（不回落默认菜单）。
func TestGetOK(t *testing.T) {
	svc, _ := newTestMenuService(t, newRow("channel", `["services","orders"]`, `["power"]`))
	got, err := svc.Get(context.Background(), CustomerChannel)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.MenuKeys) != 2 || got.MenuKeys[0] != "services" {
		t.Fatalf("菜单键不符: %#v", got.MenuKeys)
	}
	if !got.AllowsAction(ActionPower) || got.AllowsAction(ActionVNC) {
		t.Errorf("白名单求值不符: %#v", got.ActionWhitelist)
	}
}

// TestGetRepoError 仓储故障包装但不伪装成「没配置」。
func TestGetRepoError(t *testing.T) {
	svc, repo := newTestMenuService(t)
	boom := errors.New("timeout")
	repo.getErr = boom
	_, err := svc.Get(context.Background(), CustomerPersonal)
	if !errors.Is(err, boom) {
		t.Fatalf("应保留 cause，实际 %v", err)
	}
	if errors.Is(err, ErrMenuProfileNotFound) {
		t.Error("仓储故障不得伪装成「未配置」，否则调用方会静默回落默认菜单")
	}
}

// TestGetCorruptRowIsInternalError 有行但 JSON 损坏：报内部错误，不回落默认。
func TestGetCorruptRowIsInternalError(t *testing.T) {
	svc, _ := newTestMenuService(t, newRow("personal", `"oops"`, ""))
	_, err := svc.Get(context.Background(), CustomerPersonal)
	e := mustCode(t, err, errs.CodePLTInternal)
	if !strings.Contains(e.Detail, "menu_keys_json") {
		t.Errorf("detail 应指出坏字段，实际 %q", e.Detail)
	}
}

// ── Resolve ──

// TestResolveUnknownCustomerTypeFallsBackToDefault 未登记分群拿到默认菜单。
//
// 菜单不是授权：customer_type 尚未回填的老用户也必须能看到侧栏。
func TestResolveUnknownCustomerTypeFallsBackToDefault(t *testing.T) {
	for _, ct := range []CustomerType{"", "vip", "Personal"} {
		svc, _ := newTestMenuService(t)
		got, err := svc.Resolve(context.Background(), ct)
		if err != nil {
			t.Fatalf("ct=%q 不应报错: %v", ct, err)
		}
		if !got.IsDefault {
			t.Errorf("ct=%q 应标记 IsDefault", ct)
		}
		if len(got.MenuKeys) != len(DefaultMenuKeys()) {
			t.Errorf("ct=%q 应拿到默认菜单，实际 %#v", ct, got.MenuKeys)
		}
		if got.CustomerType != ct {
			t.Errorf("应回显入参类型，实际 %q", got.CustomerType)
		}
		if got.ActionWhitelist != nil {
			t.Errorf("默认导航不应有白名单，实际 %#v", got.ActionWhitelist)
		}
	}
}

// TestResolveNoRowFallsBackToDefault 已登记但未配置 → 默认菜单。
func TestResolveNoRowFallsBackToDefault(t *testing.T) {
	svc, _ := newTestMenuService(t)
	got, err := svc.Resolve(context.Background(), CustomerPersonal)
	if err != nil {
		t.Fatal(err)
	}
	if !got.IsDefault || got.Version != 0 {
		t.Fatalf("应回落默认且版本为 0，实际 %+v", got)
	}
	if !got.AllowsAction(ActionPower) {
		t.Error("默认导航等于「不额外限制」，应放行已登记动作")
	}
	// 返回的是副本：调用方拿去 append 不得污染后续请求
	got.MenuKeys = append(got.MenuKeys, "extra")
	again, aerr := svc.Resolve(context.Background(), CustomerPersonal)
	if aerr != nil {
		t.Fatalf("第二次 Resolve 失败: %v", aerr)
	}
	if len(again.MenuKeys) == len(got.MenuKeys) {
		t.Error("默认菜单被跨请求共享")
	}
}

// TestResolveHasRow 有配置时下发配置本身，且不标记 IsDefault。
func TestResolveHasRow(t *testing.T) {
	svc, _ := newTestMenuService(t, newRow("enterprise", `["dashboard","invoices"]`, `[]`))
	got, err := svc.Resolve(context.Background(), CustomerEnterprise)
	if err != nil {
		t.Fatal(err)
	}
	if got.IsDefault {
		t.Error("有配置不应标记 IsDefault")
	}
	if len(got.MenuKeys) != 2 || got.MenuKeys[1] != "invoices" {
		t.Fatalf("菜单键不符: %#v", got.MenuKeys)
	}
	if got.Version != 3 {
		t.Errorf("版本应透传，实际 %d", got.Version)
	}
	if got.AllowsAction(ActionPower) {
		t.Error("空数组白名单必须拒绝全部动作")
	}
}

// TestResolveCorruptRowIsError 坏 JSON 不得降级成默认菜单。
func TestResolveCorruptRowIsError(t *testing.T) {
	svc, _ := newTestMenuService(t, newRow("personal", `null`, ""))
	_, err := svc.Resolve(context.Background(), CustomerPersonal)
	e := mustCode(t, err, errs.CodePLTInternal)
	if !strings.Contains(e.Detail, "menu_keys_json") {
		t.Errorf("detail 应指出字段，实际 %q", e.Detail)
	}
}

// TestResolveRepoError 仓储故障原样暴露（调用方应重试，不得回落默认）。
func TestResolveRepoError(t *testing.T) {
	svc, repo := newTestMenuService(t)
	boom := errors.New("redis down")
	repo.getErr = boom
	_, err := svc.Resolve(context.Background(), CustomerPersonal)
	if !errors.Is(err, boom) {
		t.Fatalf("应保留 cause，实际 %v", err)
	}
}

// ── ResolveActions ──

// TestResolveActionsNarrows 白名单与基础判定取交集。
func TestResolveActionsNarrows(t *testing.T) {
	svc, _ := newTestMenuService(t,
		newRow("personal", `["services"]`, `["power","vnc"]`))
	menu, actions, err := svc.ResolveActions(context.Background(), CustomerPersonal, map[ActionKey]bool{
		ActionPower:     true,
		ActionVNC:       false,
		ActionReinstall: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if menu == nil || len(menu.MenuKeys) != 1 {
		t.Fatalf("菜单未返回: %+v", menu)
	}
	if !actions[ActionPower] {
		t.Error("白名单内且基础允许 → 应允许")
	}
	if actions[ActionVNC] {
		t.Error("基础否决不得被白名单放开")
	}
	if actions[ActionReinstall] {
		t.Error("白名单外的动作应被收紧")
	}
}

// TestResolveActionsDefaultWhitelist 未配置分群不额外限制。
func TestResolveActionsDefaultWhitelist(t *testing.T) {
	svc, _ := newTestMenuService(t)
	_, actions, err := svc.ResolveActions(context.Background(), CustomerChannel,
		map[ActionKey]bool{ActionPower: true, ActionVNC: true})
	if err != nil {
		t.Fatal(err)
	}
	if !actions[ActionPower] || !actions[ActionVNC] {
		t.Errorf("未配置分群不应收紧动作，实际 %#v", actions)
	}
}

// ── Save ──

// TestSaveRejectsInvalidBeforeRepo 非法输入在触库前被 422 拒绝。
func TestSaveRejectsInvalidBeforeRepo(t *testing.T) {
	cases := []struct {
		name string
		in   MenuProfileWrite
		want string
	}{
		{"空类型", MenuProfileWrite{MenuKeys: []string{"dashboard"}}, "客户类型非法"},
		{"空菜单", MenuProfileWrite{CustomerType: CustomerPersonal}, "菜单键不能为空"},
		{"大写键", MenuProfileWrite{CustomerType: CustomerPersonal, MenuKeys: []string{"Dashboard"}}, "非法字符"},
		{"重复键", MenuProfileWrite{CustomerType: CustomerPersonal, MenuKeys: []string{"a", "a"}}, "重复"},
		{"未登记动作", MenuProfileWrite{
			CustomerType: CustomerPersonal, MenuKeys: []string{"a"}, ActionWhitelist: []string{"reboot"},
		}, "未登记的动作键"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, repo := newTestMenuService(t)
			_, err := svc.Save(context.Background(), tc.in)
			e := mustCode(t, err, errs.CodePLTValidationFailed)
			if !strings.Contains(e.Detail, tc.want) {
				t.Errorf("detail 应含 %q，实际 %q", tc.want, e.Detail)
			}
			if repo.saved != nil {
				t.Error("非法输入不得写入仓储")
			}
		})
	}
}

// TestSaveNormalizesAndPassesCopies 保存前的载荷是独立副本，调用方后续修改无影响。
func TestSaveNormalizesAndPassesCopies(t *testing.T) {
	svc, repo := newTestMenuService(t)
	keys := []string{"dashboard", "services"}
	in := MenuProfileWrite{CustomerType: CustomerEnterprise, MenuKeys: keys}
	got, err := svc.Save(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if repo.saved == nil {
		t.Fatal("未触达仓储")
	}
	// 修改调用方切片不得影响已写入的内容
	keys[0] = "tampered"
	if repo.saved.MenuKeys[0] != "dashboard" {
		t.Error("Save 未克隆入参切片")
	}
	if got.CustomerType != CustomerEnterprise || got.Version != 1 {
		t.Fatalf("返回行不符: %+v", got)
	}
	if !got.AllowsAction(ActionPower) {
		t.Error("未指定白名单 → 不额外限制")
	}
}

// TestSaveEmptyWhitelistDistinct 显式空白名单与 nil 必须落成不同形态。
func TestSaveEmptyWhitelistDistinct(t *testing.T) {
	svc, repo := newTestMenuService(t)
	_, err := svc.Save(context.Background(), MenuProfileWrite{
		CustomerType: CustomerPersonal, MenuKeys: []string{"dashboard"}, ActionWhitelist: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if repo.saved.ActionWhitelist == nil {
		t.Error("显式空白名单不得被归一成 nil")
	}

	svc2, repo2 := newTestMenuService(t)
	if _, err := svc2.Save(context.Background(), MenuProfileWrite{
		CustomerType: CustomerPersonal, MenuKeys: []string{"dashboard"},
	}); err != nil {
		t.Fatal(err)
	}
	if repo2.saved.ActionWhitelist != nil {
		t.Error("nil 白名单必须保持 nil（= 不额外限制）")
	}
}

// TestSaveRepoError 仓储故障包装保留 cause。
func TestSaveRepoError(t *testing.T) {
	svc, repo := newTestMenuService(t)
	boom := errors.New("deadlock")
	repo.saveErr = boom
	_, err := svc.Save(context.Background(), MenuProfileWrite{
		CustomerType: CustomerPersonal, MenuKeys: []string{"dashboard"},
	})
	if !errors.Is(err, boom) {
		t.Fatalf("应保留 cause，实际 %v", err)
	}
}

// TestSaveNilRowIsInternalError 适配器违约返回空行 → 内部错误。
func TestSaveNilRowIsInternalError(t *testing.T) {
	svc, repo := newTestMenuService(t)
	repo.saveNil = true
	_, err := svc.Save(context.Background(), MenuProfileWrite{
		CustomerType: CustomerPersonal, MenuKeys: []string{"dashboard"},
	})
	e := mustCode(t, err, errs.CodePLTInternal)
	if !strings.Contains(e.Detail, "空行") {
		t.Errorf("detail 应说明适配器违约，实际 %q", e.Detail)
	}
}

// TestSaveVersionIncreases 两次保存版本递增（缓存键随之变化）。
func TestSaveVersionIncreases(t *testing.T) {
	svc, _ := newTestMenuService(t)
	first, err := svc.Save(context.Background(), MenuProfileWrite{
		CustomerType: CustomerPersonal, MenuKeys: []string{"dashboard"},
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.Save(context.Background(), MenuProfileWrite{
		CustomerType: CustomerPersonal, MenuKeys: []string{"dashboard", "services"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.Version <= first.Version {
		t.Fatalf("版本未递增：%d → %d", first.Version, second.Version)
	}
	// 保存后读取到的是最新配置
	resolved, err := svc.Resolve(context.Background(), CustomerPersonal)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.IsDefault || len(resolved.MenuKeys) != 2 {
		t.Fatalf("读取未反映最新保存: %+v", resolved)
	}
	if resolved.Version != second.Version {
		t.Errorf("版本应一致：%d vs %d", resolved.Version, second.Version)
	}
}

// TestSaveRejectsOversizeMenu 上限在保存前生效。
func TestSaveRejectsOversizeWhitelist(t *testing.T) {
	oversize := make([]string, maxActionKeys+1)
	for i := range oversize {
		oversize[i] = string(ActionPower) + strconv.Itoa(i)
	}
	svc, repo := newTestMenuService(t)
	_, err := svc.Save(context.Background(), MenuProfileWrite{
		CustomerType: CustomerPersonal, MenuKeys: []string{"dashboard"}, ActionWhitelist: oversize,
	})
	e := mustCode(t, err, errs.CodePLTValidationFailed)
	if !strings.Contains(e.Detail, "白名单超过上限") {
		t.Errorf("detail 应说明超限，实际 %q", e.Detail)
	}
	if repo.saved != nil {
		t.Error("超限白名单不得写入")
	}
}
