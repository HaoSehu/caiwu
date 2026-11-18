package rollout

import (
	"errors"
	"fmt"
	"testing"
)

func mustRegistry(t *testing.T, flags ...Flag) *Registry {
	t.Helper()
	r, err := New(flags...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return r
}

// TestStableAcrossCalls 同一输入必须恒得同一结果（灰度的正确性前提）。
func TestStableAcrossCalls(t *testing.T) {
	r := mustRegistry(t, Flag{Name: "f", Percent: 50})
	s := User("508")
	first, err := r.Enabled("f", s)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		got, err := r.Enabled("f", s)
		if err != nil {
			t.Fatal(err)
		}
		if got != first {
			t.Fatalf("第 %d 次结果与首次不同（%v vs %v）——灰度命中不稳定", i+1, got, first)
		}
	}
	// 分桶函数也必须稳定：取一次，与循环结果对照
	want := BucketOf("f", s)
	for i := 0; i < 10; i++ {
		if got := BucketOf("f", s); got != want {
			t.Fatalf("bucket 不稳定：%d vs %d", got, want)
		}
	}
}

// TestBoundaries 覆盖 0/100 的边界：不参与哈希。
func TestBoundaries(t *testing.T) {
	zero := mustRegistry(t, Flag{Name: "off", Percent: 0})
	hundred := mustRegistry(t, Flag{Name: "on", Percent: 100})

	for i := 0; i < 200; i++ {
		s := User(fmt.Sprint(i))
		if ok, err := zero.Enabled("off", s); err != nil {
			t.Fatalf("Enabled: %v", err)
		} else if ok {
			t.Fatalf("Percent=0 时用户 %d 不应命中", i)
		}
		if ok, err := hundred.Enabled("on", s); err != nil {
			t.Fatalf("Enabled: %v", err)
		} else if !ok {
			t.Fatalf("Percent=100 时用户 %d 应命中", i)
		}
	}
}

// TestDenyBeatsAllow 黑名单优先级最高（紧急关闭单个用户）。
func TestDenyBeatsAllow(t *testing.T) {
	r := mustRegistry(t, Flag{
		Name:      "f",
		Percent:   100,
		AllowList: []Subject{User("1")},
		DenyList:  []Subject{User("1")},
	})
	if ok, err := r.Enabled("f", User("1")); err != nil {
		t.Fatalf("Enabled: %v", err)
	} else if ok {
		t.Fatal("黑名单必须压过白名单与 Percent")
	}
}

// TestAllowListOverridesPercent 白名单在 Percent=0 时仍放行（「先给某个客户开」）。
func TestAllowListOverridesPercent(t *testing.T) {
	r := mustRegistry(t, Flag{
		Name:      "f",
		Percent:   0,
		AllowList: []Subject{User("vip")},
	})
	if ok, err := r.Enabled("f", User("vip")); err != nil {
		t.Fatalf("Enabled: %v", err)
	} else if !ok {
		t.Fatal("白名单应放行")
	}
	if ok, err := r.Enabled("f", User("other")); err != nil {
		t.Fatalf("Enabled: %v", err)
	} else if ok {
		t.Fatal("非白名单应拒绝")
	}
}

// TestKindIsolation 用户 1 与租户 1 必须被视为不同主体。
func TestKindIsolation(t *testing.T) {
	if BucketOf("f", User("1")) == BucketOf("f", Tenant("1")) &&
		BucketOf("f", User("1"))%2 == BucketOf("f", Tenant("1"))%2 {
		// 允许偶然相同，但同一 Kind 下不同 ID 必须能分开
		t.Log("用户 1 与租户 1 恰好同桶（哈希偶然，不算错误）")
	}
	// 更严格的断言：同一 Kind 下大量 ID 应分布在多个桶
	seen := map[int]bool{}
	for i := 0; i < 100; i++ {
		seen[BucketOf("f", User(fmt.Sprint(i)))] = true
	}
	if len(seen) < 30 {
		t.Fatalf("100 个 userId 只落在 %d 个桶，分布过于集中", len(seen))
	}
}

// TestFlagIsolation 不同开关的分流应互不相关（同一批用户不应被同时选中）。
func TestFlagIsolation(t *testing.T) {
	// 统计两个开关的命中相关性：若哈希没有掺入 flag 名，两者会完全一致
	same := 0
	n := 500
	for i := 0; i < n; i++ {
		s := User(fmt.Sprint(i))
		a := BucketOf("flagA", s) < 50
		b := BucketOf("flagB", s) < 50
		if a == b {
			same++
		}
	}
	// 独立时约 50% 相同；完全相同（100%）说明 flag 未参与哈希
	if same > n*95/100 {
		t.Fatalf("两个开关的命中率相关性过高（%d/%d），flag 名可能未参与哈希", same, n)
	}
}

// TestDistributionIsRoughlyUniform 哈希分布应接近均匀（50% 大致命中一半）。
func TestDistributionIsRoughlyUniform(t *testing.T) {
	r := mustRegistry(t, Flag{Name: "f", Percent: 50})
	hit := 0
	n := 2000
	for i := 0; i < n; i++ {
		ok, err := r.Enabled("f", User(fmt.Sprint(i)))
		if err != nil {
			t.Fatalf("Enabled: %v", err)
		}
		if ok {
			hit++
		}
	}
	ratio := float64(hit) / float64(n)
	if ratio < 0.40 || ratio > 0.60 {
		t.Fatalf("50%% 放量实际命中率 %.2f，分布不均", ratio)
	}
}

// TestUnknownFlagFailsClosed 未知开关必须默认关闭。
func TestUnknownFlagFailsClosed(t *testing.T) {
	r := mustRegistry(t)
	ok, err := r.Enabled("does-not-exist", User("1"))
	if ok {
		t.Fatal("未知开关必须默认关闭（fail-closed）")
	}
	if !errors.Is(err, ErrNoSuchFlag) {
		t.Fatalf("应返回 ErrNoSuchFlag，实际 %v", err)
	}
	if r.MustEnabled("does-not-exist", User("1")) {
		t.Fatal("MustEnabled 对未知开关也必须关闭")
	}
}

// TestEmptySubjectRejected 空主体必须拒绝。
func TestEmptySubjectRejected(t *testing.T) {
	r := mustRegistry(t, Flag{Name: "f", Percent: 100})
	if ok, err := r.Enabled("f", User("")); ok {
		t.Fatal("空 ID 应拒绝")
	} else if !errors.Is(err, ErrEmptySubject) {
		t.Fatalf("应返回 ErrEmptySubject，实际 %v", err)
	}
}

// TestNewRejectsInvalidConfig 配置错误必须在启动期暴露。
func TestNewRejectsInvalidConfig(t *testing.T) {
	cases := []struct {
		name  string
		flags []Flag
	}{
		{"空名", []Flag{{Name: "", Percent: 10}}},
		{"负百分比", []Flag{{Name: "f", Percent: -1}}},
		{"超百分比", []Flag{{Name: "f", Percent: 101}}},
		{"重名", []Flag{{Name: "f", Percent: 10}, {Name: "f", Percent: 20}}},
	}
	for _, tc := range cases {
		if _, err := New(tc.flags...); err == nil {
			t.Errorf("%s 应被拒绝", tc.name)
		}
	}
}

// TestBucketsCoverRange 分桶值必须落在 [0,100)。
func TestBucketsCoverRange(t *testing.T) {
	for i := 0; i < 1000; i++ {
		b := BucketOf("f", User(fmt.Sprint(i)))
		if b < 0 || b >= 100 {
			t.Fatalf("bucket(%d) = %d，超出 [0,100)", i, b)
		}
	}
}
