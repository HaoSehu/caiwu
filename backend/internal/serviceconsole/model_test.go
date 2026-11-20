package serviceconsole

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
)

// 本文件只测**模型层**：枚举、JSON 严格解析、白名单叠加。
// 用例层（仓储交互、默认菜单回落）在 menu_test.go。

// mustCode 断言错误链里带指定业务码，返回该错误便于继续断言 detail。
func mustCode(t *testing.T, err error, want errs.Code) *errs.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("期望错误 %s，实际 nil", want)
	}
	e := errs.As(err)
	if e == nil {
		t.Fatalf("期望业务错误 %s，实际非业务错误：%v", want, err)
	}
	if e.Code != want {
		t.Fatalf("期望错误码 %s，实际 %s（%v）", want, e.Code, err)
	}
	return e
}

// ── 枚举 ──

// TestCustomerTypeValid 只接受三个已登记分群。
func TestCustomerTypeValid(t *testing.T) {
	for _, ct := range []CustomerType{CustomerPersonal, CustomerEnterprise, CustomerChannel} {
		if !ct.Valid() {
			t.Errorf("%q 应合法", ct)
		}
	}
	// 大小写、空白、空串都必须拒绝：它们会各自建出一行永远查不到的模板
	for _, ct := range []CustomerType{"", "Personal", "PERSONAL", "personal ", "vip", "个人"} {
		if ct.Valid() {
			t.Errorf("%q 不应合法", ct)
		}
	}
}

// TestActionKeyValid 未登记动作键一律无效（fail-closed）。
func TestActionKeyValid(t *testing.T) {
	for _, a := range []ActionKey{
		ActionRefresh, ActionModuleStatus, ActionPowerStatus, ActionPower,
		ActionPasswordReset, ActionReinstall, ActionTrafficPackage, ActionVNC,
	} {
		if !a.Valid() {
			t.Errorf("%q 应合法", a)
		}
	}
	for _, a := range []ActionKey{"", "POWER", "power ", "reboot", "删除"} {
		if a.Valid() {
			t.Errorf("%q 不应合法", a)
		}
	}
}

// TestDefaultMenuKeysShape 默认菜单必须非空、无重复、键名合法、包含 help。
//
// help 是曾经的线上事故：默认列表缺它会让「帮助中心」对全部客户消失。
func TestDefaultMenuKeysShape(t *testing.T) {
	keys := DefaultMenuKeys()
	if len(keys) == 0 {
		t.Fatal("默认菜单不能为空")
	}
	seen := map[string]struct{}{}
	for _, k := range keys {
		if _, dup := seen[k]; dup {
			t.Errorf("默认菜单重复键 %q", k)
		}
		seen[k] = struct{}{}
		if err := validateMenuKey(0, k); err != nil {
			t.Errorf("默认菜单键 %q 不合法: %v", k, err)
		}
	}
	if _, ok := seen["help"]; !ok {
		t.Error("默认菜单必须包含 help（缺它会让帮助中心整体消失）")
	}
	// 每次返回新切片：调用方原地修改不得污染下一次调用
	first := DefaultMenuKeys()
	first[0] = "tampered"
	if DefaultMenuKeys()[0] == "tampered" {
		t.Error("DefaultMenuKeys 返回了共享切片")
	}
}

// ── Validate（写路径） ──

// TestValidateRejectsBadMenuKeys 菜单键的各类非法形态必须被拒绝。
func TestValidateRejectsBadMenuKeys(t *testing.T) {
	base := func(keys ...string) *MenuProfile {
		return &MenuProfile{CustomerType: CustomerPersonal, MenuKeys: keys, Version: 1}
	}
	cases := []struct {
		name string
		in   *MenuProfile
		want string
	}{
		{"nil 模板", nil, "不能为空"},
		{"空客户类型", &MenuProfile{MenuKeys: []string{"a"}, Version: 1}, "客户类型非法"},
		{"未登记客户类型", &MenuProfile{CustomerType: "vip", MenuKeys: []string{"a"}, Version: 1}, "客户类型非法"},
		{"空菜单", base(), "菜单键不能为空"},
		{"空键", base("dashboard", ""), "第 1 项为空"},
		{"大写键", base("Dashboard"), "非法字符"},
		{"空格键", base("my menu"), "非法字符"},
		{"中文键", base("控制台"), "非法字符"},
		{"点号键", base("api.keys"), "非法字符"},
		{"重复键", base("dashboard", "dashboard"), "重复"},
		{"版本为 0", &MenuProfile{CustomerType: CustomerPersonal, MenuKeys: []string{"a"}}, "模板版本非法"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.in.Validate()
			e := mustCode(t, err, errs.CodePLTValidationFailed)
			if !strings.Contains(e.Detail, tc.want) {
				t.Errorf("detail 应含 %q，实际 %q", tc.want, e.Detail)
			}
		})
	}
}

// TestValidateRejectsOversizeMenu 菜单键与单键长度都有上限。
func TestValidateRejectsOversizeMenu(t *testing.T) {
	tooMany := make([]string, maxMenuKeys+1)
	for i := range tooMany {
		tooMany[i] = "k" + strings.Repeat("x", i%5) + string(rune('a'+i%26)) + strconv.Itoa(i)
	}
	err := (&MenuProfile{CustomerType: CustomerPersonal, MenuKeys: tooMany, Version: 1}).Validate()
	e := mustCode(t, err, errs.CodePLTValidationFailed)
	if !strings.Contains(e.Detail, "超过上限") {
		t.Errorf("应报超过上限，实际 %q", e.Detail)
	}

	long := strings.Repeat("a", maxMenuKeyLen+1)
	err = (&MenuProfile{CustomerType: CustomerPersonal, MenuKeys: []string{long}, Version: 1}).Validate()
	e = mustCode(t, err, errs.CodePLTValidationFailed)
	if !strings.Contains(e.Detail, "过长") {
		t.Errorf("应报过长，实际 %q", e.Detail)
	}
}

// ── 写路径规模上限 ──

// TestValidateActionWhitelist 白名单的三态与各类非法项。
func TestValidateActionWhitelist(t *testing.T) {
	newProfile := func(wl []string) *MenuProfile {
		return &MenuProfile{
			CustomerType: CustomerEnterprise, MenuKeys: []string{"dashboard"},
			ActionWhitelist: wl, Version: 1,
		}
	}

	// nil = 不额外限制，空切片 = 明确不允许任何动作；两者都必须通过
	if err := newProfile(nil).Validate(); err != nil {
		t.Fatalf("nil 白名单应通过: %v", err)
	}
	if err := newProfile([]string{}).Validate(); err != nil {
		t.Fatalf("空白名单应通过: %v", err)
	}
	if err := newProfile([]string{string(ActionPower), string(ActionVNC)}).Validate(); err != nil {
		t.Fatalf("合法白名单应通过: %v", err)
	}

	cases := []struct {
		name string
		wl   []string
		want string
	}{
		{"空项", []string{""}, "第 0 项为空"},
		{"未登记动作", []string{"reboot"}, "未登记的动作键"},
		{"动作键大小写不符", []string{"POWER"}, "未登记的动作键"},
		{"重复项", []string{"power", "power"}, "重复"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := mustCode(t, newProfile(tc.wl).Validate(), errs.CodePLTValidationFailed)
			if !strings.Contains(e.Detail, tc.want) {
				t.Errorf("detail 应含 %q，实际 %q", tc.want, e.Detail)
			}
		})
	}

	// 上限先于逐项校验：数量已超限时没必要再报「第 N 项未登记」。
	oversize := make([]string, maxActionKeys+1)
	for i := range oversize {
		oversize[i] = "未知动作" + strconv.Itoa(i)
	}
	e := mustCode(t, newProfile(oversize).Validate(), errs.CodePLTValidationFailed)
	if !strings.Contains(e.Detail, "超过上限") {
		t.Errorf("应报超过上限，实际 %q", e.Detail)
	}
}

// ── JSON 解析（读路径） ──

// TestParseMenuKeysStrict 坏 JSON 必须报错，绝不静默降级成空菜单。
func TestParseMenuKeysStrict(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"空字节", ``, "不是 JSON 数组"},
		{"JSON null", `null`, "不是 JSON 数组"},
		{"对象", `{"a":1}`, "不是 JSON 数组"},
		{"标量字符串", `"dashboard"`, "不是 JSON 数组"},
		{"数字", `123`, "不是 JSON 数组"},
		{"含 null 元素", `["dashboard",null]`, "为空字符串"},
		{"含空串元素", `["dashboard",""]`, "为空字符串"},
		{"含纯空白元素", `["dashboard","  "]`, "为空字符串"},
		{"含数字元素", `["dashboard",1]`, "含非字符串元素"},
		{"含对象元素", `[{"key":"a"}]`, "含非字符串元素"},
		{"截断", `["dashboard"`, "含非字符串元素"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseJSONStringArray("menu_keys_json", json.RawMessage(tc.raw))
			e := mustCode(t, err, errs.CodePLTInternal)
			if !strings.Contains(e.Detail, tc.want) {
				t.Errorf("detail 应含 %q，实际 %q", tc.want, e.Detail)
			}
		})
	}
}

// TestParseMenuKeysOK 合法数组解析为去空白后的副本。
func TestParseMenuKeysOK(t *testing.T) {
	got, err := parseJSONStringArray("menu_keys_json", json.RawMessage(` ["dashboard", " services "] `))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"dashboard", "services"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("解析结果 = %#v，期望 %#v", got, want)
	}
}

// TestParseActionWhitelistTriState NULL / null / 空字节 都是「不额外限制」，
// 空数组是「明确不允许任何动作」。
func TestParseActionWhitelistTriState(t *testing.T) {
	for _, raw := range []string{"", "null", "  ", "  null  "} {
		got, err := ParseActionWhitelistJSON(json.RawMessage(raw))
		if err != nil {
			t.Fatalf("raw=%q 应通过: %v", raw, err)
		}
		if got != nil {
			t.Errorf("raw=%q 应返回 nil（不额外限制），实际 %#v", raw, got)
		}
	}

	got, err := ParseActionWhitelistJSON(json.RawMessage(`[]`))
	if err != nil {
		t.Fatalf("空数组应通过: %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Errorf("空数组应返回非 nil 空切片，实际 %#v", got)
	}

	got, err = ParseActionWhitelistJSON(json.RawMessage(`["power"]`))
	if err != nil || len(got) != 1 || got[0] != "power" {
		t.Fatalf("解析结果 = %#v, err=%v", got, err)
	}

	// 非数组 = 坏数据
	if _, err := ParseActionWhitelistJSON(json.RawMessage(`{"power":true}`)); err == nil {
		t.Fatal("对象形态的白名单应报错")
	}
}

// newRow 构造一行持久化视图，menu 为原始 JSON 文本。
func newRow(customerType, menu, whitelist string) *MenuProfileRow {
	row := &MenuProfileRow{
		ID:           1,
		CustomerType: customerType,
		MenuKeysJSON: json.RawMessage(menu),
		Version:      3,
	}
	if whitelist != "" {
		row.ActionWhitelistJSON = json.RawMessage(whitelist)
	}
	return row
}

// TestParseMenuProfileRowRejectsNil 适配器返回空行属于实现缺陷。
func TestParseMenuProfileRowRejectsNil(t *testing.T) {
	_, err := ParseMenuProfileRow(nil)
	e := mustCode(t, err, errs.CodePLTInternal)
	if !strings.Contains(e.Detail, "适配器缺陷") {
		t.Errorf("detail 应说明适配器违约，实际 %q", e.Detail)
	}
}

// TestParseMenuProfileRowRejectsCorrupt 库里各类坏数据都必须变成可定位的内部错误。
func TestParseMenuProfileRowRejectsCorrupt(t *testing.T) {
	cases := []struct {
		name string
		row  *MenuProfileRow
		want string
	}{
		{"坏菜单 JSON", newRow("personal", `{"oops":1}`, ""), "menu_keys_json"},
		{"空菜单", newRow("personal", `[]`, ""), "菜单键不能为空"},
		{"未知客户类型", newRow("vip", `["dashboard"]`, ""), "客户类型非法"},
		{"空客户类型", newRow("", `["dashboard"]`, ""), "客户类型非法"},
		{"版本为 0", func() *MenuProfileRow {
			r := newRow("personal", `["dashboard"]`, "")
			r.Version = 0
			return r
		}(), "模板版本非法"},
		{"坏白名单 JSON", newRow("personal", `["dashboard"]`, `"power"`), "action_whitelist_json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseMenuProfileRow(tc.row)
			e := mustCode(t, err, errs.CodePLTInternal)
			if !strings.Contains(e.Detail, tc.want) {
				t.Errorf("detail 应含 %q，实际 %q", tc.want, e.Detail)
			}
			// 客户类型前缀让排障能直接定位到行
			if !strings.Contains(e.Detail, tc.row.CustomerType) && tc.row.CustomerType != "" {
				t.Errorf("detail 应含客户类型 %q，实际 %q", tc.row.CustomerType, e.Detail)
			}
		})
	}
}

// TestParseMenuProfileRowLenientOnStyle 读路径容忍「风格不佳但结构合法」的配置。
//
// 重复键、含空白、长度超限都不会让侧栏白屏，把它们的行判成 500 会让该分群
// 全体用户拿不到导航。写路径的 Validate 会拒绝这些形态（见上面的测试）。
func TestParseMenuProfileRowLenientOnStyle(t *testing.T) {
	row := newRow("enterprise", `["dashboard","dashboard"]`, `["legacy-action"]`)
	profile, err := ParseMenuProfileRow(row)
	if err != nil {
		t.Fatalf("读路径不应拒绝风格问题: %v", err)
	}
	if len(profile.MenuKeys) != 2 {
		t.Errorf("重复键应原样保留，实际 %#v", profile.MenuKeys)
	}
	// 已下线的动作键读出来无害：它永远匹配不到已登记动作
	if profile.AllowsAction(ActionPower) {
		t.Error("只含 legacy-action 的白名单不应放行 power")
	}
}

// TestParseMenuProfileRowOK 正常行解析出完整字段。
func TestParseMenuProfileRowOK(t *testing.T) {
	row := newRow("channel", `["dashboard","services"]`, "")
	row.ID = 42
	profile, err := ParseMenuProfileRow(row)
	if err != nil {
		t.Fatal(err)
	}
	if profile.ID != 42 || profile.CustomerType != CustomerChannel || profile.Version != 3 {
		t.Fatalf("字段丢失: %+v", profile)
	}
	if profile.ActionWhitelist != nil {
		t.Errorf("NULL 白名单应为 nil，实际 %#v", profile.ActionWhitelist)
	}
	if !profile.AllowsAction(ActionPower) {
		t.Error("nil 白名单应放行已登记动作")
	}
}

// ── 白名单叠加 ──

// TestAllowsActionFailClosed 未登记动作、nil 接收者都不可用。
func TestAllowsActionFailClosed(t *testing.T) {
	var nilProfile *MenuProfile
	if nilProfile.AllowsAction(ActionPower) {
		t.Error("nil 模板不应放行任何动作")
	}
	p := &MenuProfile{CustomerType: CustomerPersonal, MenuKeys: []string{"a"}, Version: 1}
	if p.AllowsAction("reboot") {
		t.Error("未登记动作不应放行")
	}
	if !p.AllowsAction(ActionPower) {
		t.Error("nil 白名单应放行已登记动作")
	}
	p.ActionWhitelist = []string{}
	if p.AllowsAction(ActionPower) {
		t.Error("空白名单应拒绝全部动作")
	}
	p.ActionWhitelist = []string{string(ActionVNC)}
	if p.AllowsAction(ActionPower) {
		t.Error("白名单外的动作应拒绝")
	}
	if !p.AllowsAction(ActionVNC) {
		t.Error("白名单内的动作应放行")
	}
}

// TestResolvedMenuAllowsAction 求值结果的白名单语义与模板一致。
func TestResolvedMenuAllowsAction(t *testing.T) {
	var nilResolved *ResolvedMenu
	if nilResolved.AllowsAction(ActionPower) {
		t.Error("nil 求值结果不应放行")
	}
	r := &ResolvedMenu{CustomerType: CustomerPersonal, MenuKeys: []string{"a"}}
	if r.AllowsAction("reboot") {
		t.Error("未登记动作不应放行")
	}
	if !r.AllowsAction(ActionPower) {
		t.Error("nil 白名单应放行")
	}
	r.ActionWhitelist = []string{string(ActionReinstall)}
	if r.AllowsAction(ActionPower) {
		t.Error("白名单外应拒绝")
	}
	if !r.AllowsAction(ActionReinstall) {
		t.Error("白名单内应放行")
	}
}

// TestFilterActionsOnlyNarrows 白名单只能收紧，且不修改入参。
func TestFilterActionsOnlyNarrows(t *testing.T) {
	base := map[ActionKey]bool{
		ActionPower:   true,
		ActionVNC:     false, // 能力/状态已否决
		ActionRefresh: true,
		"reboot":      true, // 非法键：上游误传也必须被否决
	}
	r := &ResolvedMenu{
		CustomerType:    CustomerEnterprise,
		ActionWhitelist: []string{string(ActionVNC), string(ActionRefresh)},
	}
	got := r.FilterActions(base)
	if !got[ActionRefresh] {
		t.Error("白名单内且基础允许 → 应允许")
	}
	if got[ActionPower] {
		t.Error("白名单外的 power 应被收紧")
	}
	if got[ActionVNC] {
		t.Error("基础已否决的 vnc 不得被白名单放开")
	}
	if got["reboot"] {
		t.Error("未登记动作不得被白名单放开")
	}
	// 入参未被修改（调用方可能缓存 base 供多个客户类型复用）
	if !base[ActionPower] || !base["reboot"] {
		t.Error("FilterActions 修改了入参")
	}
}

// TestFilterActionsNilWhitelist 白名单为 nil 时不额外限制，但未登记动作仍拒绝。
func TestFilterActionsNilWhitelist(t *testing.T) {
	r := &ResolvedMenu{CustomerType: CustomerPersonal}
	got := r.FilterActions(map[ActionKey]bool{ActionPower: true, "reboot": true, ActionVNC: false})
	if !got[ActionPower] {
		t.Error("nil 白名单不应收紧 power")
	}
	if got["reboot"] {
		t.Error("未登记动作必须拒绝")
	}
	if got[ActionVNC] {
		t.Error("基础否决必须保留")
	}
}

// TestCloneStrings nil 与空切片的区别必须保留，且互不影响。
func TestCloneStrings(t *testing.T) {
	if CloneStrings(nil) != nil {
		t.Error("nil 应克隆为 nil")
	}
	if got := CloneStrings([]string{}); got == nil || len(got) != 0 {
		t.Errorf("空切片应克隆为非 nil 空切片，实际 %#v", got)
	}
	src := []string{"a", "b"}
	got := CloneStrings(src)
	got[0] = "changed"
	if src[0] != "a" {
		t.Error("克隆与源共享底层数组")
	}
}

// TestAbbreviateRaw 错误文案里的原始 JSON 必须截断。
func TestAbbreviateRaw(t *testing.T) {
	if got := abbreviateRaw(nil); got != "<空>" {
		t.Errorf("空输入 = %q", got)
	}
	long := strings.Repeat("x", maxDetailRawLen+10)
	got := abbreviateRaw([]byte(long))
	if len(got) > maxDetailRawLen+3 { // +3 是省略号与可能的空白
		t.Errorf("未截断：len=%d", len(got))
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("截断后应带省略号：%q", got)
	}
	if got := abbreviateRaw([]byte(` ["a"] `)); got != `["a"]` {
		t.Errorf("短输入应去空白原样返回，实际 %q", got)
	}
}

// TestErrorsAreDistinct 两个哨兵必须可区分（调用方据此分支）。
func TestErrorsAreDistinct(t *testing.T) {
	if errors.Is(ErrMenuProfileNotFound, ErrMenuProfileDuplicate) {
		t.Fatal("哨兵不得互相匹配")
	}
}
