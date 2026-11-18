package catalog

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// ── 内存替身 ──

// memReleases 是 ReleaseRepository 的内存实现。
//
// `items` 模式按 productID 正常过滤；`listRows`/`currentRows` 模式则
// **原样返回**预置行，用于构造「适配器返回了不该返回的行」（跨商品、
// 非当前）的场景，验证服务层自己的二次过滤确实生效。
type memReleases struct {
	items       []Release
	listErr     error
	currentErr  error
	listRows    []Release
	currentRows []Release
}

func (m *memReleases) ListByProduct(_ context.Context, productID uint64) ([]Release, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	if m.listRows != nil {
		return m.listRows, nil
	}
	var out []Release
	for _, r := range m.items {
		if r.ProductID == productID {
			out = append(out, r)
		}
	}
	return out, nil
}

func (m *memReleases) GetCurrent(_ context.Context, _ uint64) ([]Release, error) {
	if m.currentErr != nil {
		return nil, m.currentErr
	}
	if m.currentRows != nil {
		return m.currentRows, nil
	}
	var out []Release
	for _, r := range m.items {
		if r.IsCurrent {
			out = append(out, r)
		}
	}
	return out, nil
}

func testRelease(id, productID uint64, version string, current bool) Release {
	at := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	r := Release{
		ID:        id,
		ProductID: productID,
		Version:   version,
		IsCurrent: current,
		Reason:    "初始版本",
	}
	if current {
		r.PublishedAt = &at
	}
	return r
}

func newTestReleaseService(t *testing.T, repo ReleaseRepository) *ReleaseService {
	t.Helper()
	svc, err := NewReleaseService(repo)
	if err != nil {
		t.Fatalf("构造服务失败: %v", err)
	}
	return svc
}

// ── 构造器 ──

// TestNewReleaseServiceRejectsNil nil 仓储必须拒绝构造（fail-closed）。
func TestNewReleaseServiceRejectsNil(t *testing.T) {
	if _, err := NewReleaseService(nil); err == nil {
		t.Fatal("nil 仓储应报错")
	}
}

// ── ListByProduct ──

// TestReleaseListByProductEmpty 从未发布过的商品返回空切片而不是 nil。
//
// 空切片与 nil 在 JSON 里是 `[]` 与 `null` 两种形状，后者会让前端
// 直接 .map/.length 崩掉；「没发布过」是正常初始状态，不是异常。
func TestReleaseListByProductEmpty(t *testing.T) {
	svc := newTestReleaseService(t, &memReleases{items: []Release{}})
	got, err := svc.ListByProduct(context.Background(), 7)
	if err != nil {
		t.Fatalf("空历史不应报错: %v", err)
	}
	if got == nil {
		t.Fatal("空列表必须是 []，不能是 nil")
	}
	if len(got) != 0 {
		t.Fatalf("期望 0 条，实际 %d", len(got))
	}
}

// TestReleaseListByProductReturnsAll 历史含草稿与已替代版本。
func TestReleaseListByProductReturnsAll(t *testing.T) {
	items := []Release{
		testRelease(11, 7, "1.2.0", true),
		testRelease(10, 7, "1.1.0", false),
		testRelease(12, 7, "1.3.0", false),
	}
	svc := newTestReleaseService(t, &memReleases{items: items})
	got, err := svc.ListByProduct(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("期望 3 条（含草稿/已替代），实际 %d", len(got))
	}
}

// TestReleaseListByProductRejectsCrossProduct 适配器串行返回别的商品的行必须报错。
//
// 静默过滤会让商品 A 的页面显示商品 B 的发布包；运营据此回滚
// 就会把 B 的配置切到 A 上，事后完全无法解释。
func TestReleaseListByProductRejectsCrossProduct(t *testing.T) {
	repo := &memReleases{listRows: []Release{
		testRelease(1, 7, "1.0.0", true),
		testRelease(2, 8, "1.0.0", true), // 属于商品 8
	}}
	svc := newTestReleaseService(t, repo)
	_, err := svc.ListByProduct(context.Background(), 7)
	requireBizError(t, err, 500, "跨商品的行属于数据错位")
	if !strings.Contains(err.Error(), "8") {
		t.Errorf("错误信息应指出错位行的商品/发布包 ID，实际 %v", err)
	}
}

// TestReleaseListByProductRejectsZeroID ID 为 0 必须拒绝（422）。
func TestReleaseListByProductRejectsZeroID(t *testing.T) {
	svc := newTestReleaseService(t, &memReleases{})
	_, err := svc.ListByProduct(context.Background(), 0)
	requireBizError(t, err, 422, "商品 ID 为 0")
}

// TestReleaseListByProductWrapsRepoError 仓储错误必须保留原因。
func TestReleaseListByProductWrapsRepoError(t *testing.T) {
	boom := errors.New("db 连接断开")
	svc := newTestReleaseService(t, &memReleases{listErr: boom})
	_, err := svc.ListByProduct(context.Background(), 7)
	if !errors.Is(err, boom) {
		t.Fatalf("应保留底层原因，实际 %v", err)
	}
}

// ── GetCurrent ──

// TestReleaseGetCurrentNotFound 没有当前版本返回哨兵。
func TestReleaseGetCurrentNotFound(t *testing.T) {
	items := []Release{testRelease(1, 7, "1.0.0", false)}
	svc := newTestReleaseService(t, &memReleases{items: items})
	_, err := svc.GetCurrent(context.Background(), 7)
	if !errors.Is(err, ErrReleaseNotFound) {
		t.Fatalf("应为 ErrReleaseNotFound，实际 %v", err)
	}
}

// TestReleaseGetCurrentSingle 恰好一个当前版本时正常返回。
func TestReleaseGetCurrentSingle(t *testing.T) {
	items := []Release{
		testRelease(2, 7, "1.1.0", true),
		testRelease(1, 7, "1.0.0", false),
	}
	svc := newTestReleaseService(t, &memReleases{items: items})
	got, err := svc.GetCurrent(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != 2 || got.Version != "1.1.0" {
		t.Fatalf("取错版本: %+v", got)
	}
	if got.PublishedAt == nil {
		t.Error("当前版本应有生效时间")
	}
}

// TestReleaseGetCurrentMultipleIsError 多个当前版本必须报错，不得随机挑一个。
//
// 这是本服务最核心的不变量（C-CAT-007）：发布事务必须在同一事务内把旧版本
// 改为 superseded。出现两个 published 说明事务只做了一半或有人绕过发布中心。
// 无论挑「最新」还是「id 最小」，都在替脏数据做决定，且无法事后自证。
func TestReleaseGetCurrentMultipleIsError(t *testing.T) {
	items := []Release{
		testRelease(2, 7, "1.1.0", true),
		testRelease(3, 7, "1.2.0", true),
	}
	svc := newTestReleaseService(t, &memReleases{items: items})
	got, err := svc.GetCurrent(context.Background(), 7)
	if err == nil {
		t.Fatalf("多个当前版本必须报错，实际返回 %+v", got)
	}
	if got != nil {
		t.Fatalf("报错时不得同时返回某个版本，实际 %+v", got)
	}
	requireBizError(t, err, 500, "多个当前版本属于数据异常，不是客户端可修复的 409")
	if !errors.Is(err, ErrReleaseCurrentAmbiguous) {
		t.Errorf("应可用 errors.Is 识别歧义哨兵，实际 %v", err)
	}
	// 错误信息必须列出全部冲突 ID，运维才能直接定位并修复。
	for _, id := range []string{"2", "3"} {
		if !strings.Contains(err.Error(), id) {
			t.Errorf("错误信息应包含冲突发布包 ID %s，实际 %v", id, err)
		}
	}
}

// TestReleaseGetCurrentIgnoresNonCurrentRows 适配器误返回非当前行时不得采信。
//
// 宁可报「没有当前版本」让发布流程重新走一遍，也不能拿一份草稿/已替代
// 版本去服务线上读路径——那等于把未审批的配置直接上线。
func TestReleaseGetCurrentIgnoresNonCurrentRows(t *testing.T) {
	repo := &memReleases{currentRows: []Release{
		testRelease(9, 7, "9.9.9", false),
	}}
	svc := newTestReleaseService(t, repo)
	_, err := svc.GetCurrent(context.Background(), 7)
	if !errors.Is(err, ErrReleaseNotFound) {
		t.Fatalf("非当前行应被过滤，期望 ErrReleaseNotFound，实际 %v", err)
	}
}

// TestReleaseGetCurrentRejectsCrossProduct 当前版本查询返回别的商品的行必须报错。
func TestReleaseGetCurrentRejectsCrossProduct(t *testing.T) {
	repo := &memReleases{currentRows: []Release{
		testRelease(5, 8, "1.0.0", true),
	}}
	svc := newTestReleaseService(t, repo)
	_, err := svc.GetCurrent(context.Background(), 7)
	requireBizError(t, err, 500, "当前版本属于别的商品")
}

// TestReleaseGetCurrentRejectsZeroID ID 为 0 必须拒绝（422）。
func TestReleaseGetCurrentRejectsZeroID(t *testing.T) {
	svc := newTestReleaseService(t, &memReleases{})
	_, err := svc.GetCurrent(context.Background(), 0)
	requireBizError(t, err, 422, "商品 ID 为 0")
}

// TestReleaseGetCurrentWrapsRepoError 仓储错误必须保留原因。
func TestReleaseGetCurrentWrapsRepoError(t *testing.T) {
	boom := errors.New("db 超时")
	svc := newTestReleaseService(t, &memReleases{currentErr: boom})
	_, err := svc.GetCurrent(context.Background(), 7)
	if !errors.Is(err, boom) {
		t.Fatalf("应保留底层原因，实际 %v", err)
	}
}

// ── 版本比较 ──

// TestCompareVersions 语义化版本比较逐段按数值，不按字符串序。
func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
		why  string
	}{
		{"1.10.0", "1.9.0", 1, "字符串序会误判 1.10 < 1.9，数值比较必须认为 1.10 更新"},
		{"1.9.0", "1.10.0", -1, "反向同理"},
		{"1.2.0", "1.2.0", 0, "完全相同"},
		{"1.2", "1.2.0", 0, "缺失段按 0 补齐"},
		{"2", "2.0.1", -1, "补齐后 2.0.0 < 2.0.1"},
		{"10", "9.99.99", 1, "首段数值大者更新，位数多少无关"},
		{"1.0.0", "1.0.1", -1, "末段递增"},
		{"0.0.1", "0.0.0", 1, "非零段压过零段"},
		{"1.2.3.4", "1.2.3", 1, "多出的非零段更新"},
		{"  1.3.0  ", "1.2.9", 1, "首尾空白应被忽略"},
		{"18446744073709551615", "18446744073709551614", 1, "uint64 上限内正常比较"},
	}
	for _, tc := range cases {
		t.Run(tc.a+"_vs_"+tc.b, func(t *testing.T) {
			got, err := CompareVersions(tc.a, tc.b)
			if err != nil {
				t.Fatalf("合法版本号不应报错: %v（%s）", err, tc.why)
			}
			if got != tc.want {
				t.Errorf("CompareVersions(%q, %q) = %d，期望 %d：%s", tc.a, tc.b, got, tc.want, tc.why)
			}
		})
	}
}

// TestCompareVersionsRejectsInvalid 非法版本号必须报错，不得猜测意图。
//
// 猜测（如把 "v1.0" 当成 1.0、把 "1.0.0-rc1" 当成 1.0.0）会让比较器
// 在数据格式漂移时给出看似合理的错误结论，比直接失败更难发现。
func TestCompareVersionsRejectsInvalid(t *testing.T) {
	bad := []string{"", "   ", "v1.0.0", "1..2", ".1", "1.", "1.0.0-rc1",
		"1.0.0+build", "1e3", "-1", "1.2.a", "１.２", "0x10"}
	for _, v := range bad {
		t.Run(v, func(t *testing.T) {
			if _, err := CompareVersions(v, "1.0.0"); err == nil {
				t.Errorf("%q 应被拒绝", v)
			}
		})
	}
}

// TestIsNewer IsNewer 只在能证明更新时返回 true。
func TestIsNewer(t *testing.T) {
	cases := []struct {
		a, b Release
		want bool
		why  string
	}{
		{Release{Version: "1.10.0"}, Release{Version: "1.9.0"}, true, "1.10 语义上更新"},
		{Release{Version: "1.9.0"}, Release{Version: "1.10.0"}, false, "反向不更新"},
		{Release{Version: "1.2.0"}, Release{Version: "1.2.0"}, false, "相同不算更新"},
		{Release{Version: "1.3"}, Release{Version: "1.3.0"}, false, "补齐后相同"},
		{Release{Version: "bad"}, Release{Version: "1.0.0"}, false, "无法证明更新时 fail-closed"},
		{Release{Version: "1.0.0"}, Release{Version: "bad"}, false, "对方非法同样不能证明"},
	}
	for _, tc := range cases {
		t.Run(tc.a.Version+"_vs_"+tc.b.Version, func(t *testing.T) {
			if got := IsNewer(tc.a, tc.b); got != tc.want {
				t.Errorf("IsNewer(%q, %q) = %v，期望 %v：%s",
					tc.a.Version, tc.b.Version, got, tc.want, tc.why)
			}
		})
	}
}
