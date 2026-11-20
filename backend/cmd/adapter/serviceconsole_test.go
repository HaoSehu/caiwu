package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/serviceconsole"
)

// TestServiceconsoleRepoImplementsInterface 接口满足性由编译期断言保证
// （`var _ serviceconsole.MenuProfileRepository = (*ServiceconsoleMenuRepo)(nil)`）。
//
// **这里不重复断言**：`(*T)(nil)` 赋给接口后**不等于 nil**（typed-nil），
// 用 `repo == nil` 检查永远为 false，是个假测试。
// 真正有意义的是「构造出的实例非 nil 且可赋给接口」。
func TestServiceconsoleRepoImplementsInterface(t *testing.T) {
	// 构造失败路径：nil DB 必须拒绝
	if _, err := NewServiceconsoleMenuRepo(nil); err == nil {
		t.Fatal("nil DB 应报错")
	}
	// 类型满足性由编译期断言保证，此处不再用 typed-nil 做无意义比较
	var _ serviceconsole.MenuProfileRepository = (*ServiceconsoleMenuRepo)(nil)
}

// TestNewServiceconsoleMenuRepoRejectsNil nil DB 必须拒绝而不是留到首次请求 panic。
func TestNewServiceconsoleMenuRepoRejectsNil(t *testing.T) {
	if _, err := NewServiceconsoleMenuRepo(nil); err == nil {
		t.Fatal("nil DB 应报错")
	}
}

// TestServiceconsoleMenuRepoZeroValueRejects 零值适配器调用必须返回错误而非 panic。
//
// panic 在 HTTP handler 里会变成 500，把装配错误伪装成服务端 bug。
func TestServiceconsoleMenuRepoZeroValueRejects(t *testing.T) {
	r := &ServiceconsoleMenuRepo{}
	if _, err := r.ListAll(context.Background()); err == nil {
		t.Fatal("零值适配器的 ListAll 应报错")
	}
	if _, err := r.GetByCustomerType(context.Background(), "personal"); err == nil {
		t.Fatal("零值适配器的 GetByCustomerType 应报错")
	}
	if _, err := r.Save(context.Background(), serviceconsole.MenuProfileWrite{
		CustomerType: serviceconsole.CustomerPersonal,
		MenuKeys:     []string{"dashboard"},
	}); err == nil {
		t.Fatal("零值适配器的 Save 应报错")
	}
}

// TestServiceconsoleSaveRejectsNilMenuKeys menu_keys_json 是 NOT NULL 列，
// json.Marshal(nil) 会得到 `null` 字面量并被库 CHECK 拒绝；必须在适配器边界拦下。
func TestServiceconsoleSaveRejectsNilMenuKeys(t *testing.T) {
	r := &ServiceconsoleMenuRepo{}
	_, err := r.Save(context.Background(), serviceconsole.MenuProfileWrite{
		CustomerType: serviceconsole.CustomerPersonal,
		MenuKeys:     nil,
	})
	if !errors.Is(err, errServiceconsoleMenuKeysNil) {
		t.Fatalf("nil 菜单键应返回 errServiceconsoleMenuKeysNil，实得 %v", err)
	}
}

// TestEncodeMenuKeys 菜单键序列化为 JSON 数组，顺序不变。
func TestEncodeMenuKeys(t *testing.T) {
	raw, err := encodeMenuKeys([]string{"services", "help"})
	if err != nil {
		t.Fatalf("encodeMenuKeys 返回错误: %v", err)
	}
	if string(raw) != `["services","help"]` {
		t.Fatalf("序列化结果不符：%s", raw)
	}
	if _, err := encodeMenuKeys(nil); !errors.Is(err, errServiceconsoleMenuKeysNil) {
		t.Fatalf("nil 应返回哨兵错误，实得 %v", err)
	}
}

// TestEncodeActionWhitelistNilVsEmpty 白名单的 nil 与空切片语义必须区分：
// nil → SQL NULL（不额外限制），[] → 明确禁止全部动作。
func TestEncodeActionWhitelistNilVsEmpty(t *testing.T) {
	nilRaw, err := encodeActionWhitelist(nil)
	if err != nil {
		t.Fatalf("nil 白名单不应报错: %v", err)
	}
	if nilRaw != nil {
		t.Fatalf("nil 白名单必须编码为 SQL NULL（nil），实得 %q", nilRaw)
	}

	emptyRaw, err := encodeActionWhitelist([]string{})
	if err != nil {
		t.Fatalf("空白名单不应报错: %v", err)
	}
	if emptyRaw == nil {
		t.Fatal("空白名单必须编码为 []，不能被归一成 NULL")
	}
	if string(emptyRaw) != `[]` {
		t.Fatalf("空白名单应序列化为 []，实得 %s", emptyRaw)
	}

	keysRaw, err := encodeActionWhitelist([]string{"power", "vnc"})
	if err != nil {
		t.Fatalf("白名单序列化失败: %v", err)
	}
	if string(keysRaw) != `["power","vnc"]` {
		t.Fatalf("白名单序列化结果不符：%s", keysRaw)
	}
}

// TestToServiceconsoleMenuRow 只搬运字段：JSON 原样、NULL 保持 nil、时间不动。
func TestToServiceconsoleMenuRow(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	updated := created.Add(time.Hour)
	row := &dbgen.ServiceconsoleCustomerMenuProfile{
		ID:                  7,
		CustomerType:        "enterprise",
		MenuKeysJson:        json.RawMessage(`["dashboard","help"]`),
		ActionWhitelistJson: nil,
		Version:             3,
		CreatedAt:           created,
		UpdatedAt:           updated,
	}
	got := toServiceconsoleMenuRow(row)

	if got.ID != 7 || got.CustomerType != "enterprise" || got.Version != 3 {
		t.Fatalf("字段搬运错误：%+v", got)
	}
	if string(got.MenuKeysJSON) != `["dashboard","help"]` {
		t.Fatalf("菜单 JSON 必须原样搬运，实得 %s", got.MenuKeysJSON)
	}
	if got.ActionWhitelistJSON != nil {
		t.Fatalf("SQL NULL 的白名单必须保持 nil，实得 %q", got.ActionWhitelistJSON)
	}
	if !got.CreatedAt.Equal(created) || !got.UpdatedAt.Equal(updated) {
		t.Fatal("时间列不应做任何换算")
	}
}

// TestToServiceconsoleMenuRowCopiesJSON 转换出的 JSON 必须是独立副本：
// 共享底层数组时，域层原地修改会污染驱动缓冲区（连接复用时尤其危险）。
func TestToServiceconsoleMenuRowCopiesJSON(t *testing.T) {
	src := json.RawMessage(`["a"]`)
	row := &dbgen.ServiceconsoleCustomerMenuProfile{MenuKeysJson: src}
	got := toServiceconsoleMenuRow(row)
	got.MenuKeysJSON[1] = 'b'
	if string(src) != `["a"]` {
		t.Fatalf("修改转换结果污染了源字节：%s", src)
	}
}

// TestServiceconsoleRowParsesByDomain 搬运后的行必须能被域层解析：
// 证明适配器没有在转换中破坏 JSON 形状或版本号。
func TestServiceconsoleRowParsesByDomain(t *testing.T) {
	row := toServiceconsoleMenuRow(&dbgen.ServiceconsoleCustomerMenuProfile{
		ID:                  1,
		CustomerType:        "personal",
		MenuKeysJson:        json.RawMessage(`["dashboard","help"]`),
		ActionWhitelistJson: rawPtr(`[]`),
		Version:             2,
	})
	profile, err := serviceconsole.ParseMenuProfileRow(&row)
	if err != nil {
		t.Fatalf("域层应能解析适配器产出的行: %v", err)
	}
	if profile.CustomerType != serviceconsole.CustomerPersonal {
		t.Fatalf("客户类型不符：%q", profile.CustomerType)
	}
	if profile.ActionWhitelist == nil || len(profile.ActionWhitelist) != 0 {
		t.Fatalf("空数组白名单应解析为非 nil 空切片，实得 %#v", profile.ActionWhitelist)
	}
}

// TestServiceconsoleRowPreservesCorruptJSON 坏 JSON 必须原样交给域层报错，
// 适配器不得静默降级或「修复」——那会让域层「坏数据必须暴露」的契约失效。
func TestServiceconsoleRowPreservesCorruptJSON(t *testing.T) {
	row := toServiceconsoleMenuRow(&dbgen.ServiceconsoleCustomerMenuProfile{
		ID:           1,
		CustomerType: "personal",
		MenuKeysJson: json.RawMessage(`{"not":"an array"}`),
		Version:      2,
	})
	if string(row.MenuKeysJSON) != `{"not":"an array"}` {
		t.Fatalf("坏 JSON 必须原样搬运，实得 %s", row.MenuKeysJSON)
	}
	if _, err := serviceconsole.ParseMenuProfileRow(&row); err == nil {
		t.Fatal("坏 JSON 应被域层判为错误，而不是降级成默认菜单")
	}
}

// TestServiceconsoleQueriesRejectsNilTxQueries 作用域里的 Queries 为 nil 时必须
// 报错而不是 nil 解引用 panic。
func TestServiceconsoleQueriesRejectsNilTxQueries(t *testing.T) {
	r := &ServiceconsoleMenuRepo{}
	ctx := withTxScope(context.Background(), &txScope{})
	if _, err := r.queries(ctx); err == nil {
		t.Fatal("作用域内 Queries 为 nil 时应报错")
	}
	_, err := r.Save(ctx, serviceconsole.MenuProfileWrite{
		CustomerType: serviceconsole.CustomerPersonal,
		MenuKeys:     []string{"dashboard"},
	})
	if err == nil {
		t.Fatal("作用域内 Queries 为 nil 时 Save 应报错")
	}
}
