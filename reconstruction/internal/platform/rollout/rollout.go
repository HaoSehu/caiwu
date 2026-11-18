// Package rollout 提供灰度开关。
//
// 设计依据：docs/ENGINEERING.md §2「统一灰度：按用户/租户/百分比，哈希稳定」。
//
// 核心要求是**命中规则稳定**：
//   - 同一用户对同一开关，无论请求多少次、落在哪个实例，结果必须一致
//     （否则用户会看到「刷新一下又变回旧版」）。
//   - 因此必须用**哈希**分流，不能用随机数或自增计数器。
//
// 典型用法：
//
//	if rollout.Enabled("new-checkout", rollout.Subject(userID)) {
//	    // 新逻辑
//	}
package rollout

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
)

// Subject 是被分流的对象。
//
// 必须带 Kind：不同类型的主体（用户 / 租户 / 设备）即使 ID 相同，
// 也应被视为不同对象，否则「用户 1」和「租户 1」会被分到同一侧。
type Subject struct {
	Kind string
	ID   string
}

// Subject 构造器。
func User(id string) Subject   { return Subject{Kind: "user", ID: id} }
func Tenant(id string) Subject { return Subject{Kind: "tenant", ID: id} }

// 拒绝原因（供诊断，不对外暴露）。
var (
	ErrNoSuchFlag   = errors.New("rollout: 开关不存在")
	ErrInvalidPct   = errors.New("rollout: 百分比必须在 0..100 之间")
	ErrEmptySubject = errors.New("rollout: 主体 ID 不能为空")
)

// Flag 是一个灰度开关的定义。
type Flag struct {
	// Name 是开关名，参与哈希，保证不同开关的分流互不相关。
	Name string
	// Percent 是放量百分比 [0,100]。0 = 全关，100 = 全开。
	Percent int
	// AllowList 是强制放行的主体（不受 Percent 影响）。
	AllowList []Subject
	// DenyList 是强制拒绝的主体（优先级最高，用于紧急关闭单个用户）。
	DenyList []Subject
}

// Registry 是开关注册表。
//
// 无内部可变状态（配置在启动期构建），可并发读。
type Registry struct {
	flags map[string]Flag
}

// New 构造注册表。name 重复或 Percent 非法的开关会被拒绝（返回错误），
// 而不是静默修正——配置错误必须在启动期暴露。
func New(flags ...Flag) (*Registry, error) {
	r := &Registry{flags: make(map[string]Flag, len(flags))}
	for _, f := range flags {
		if f.Name == "" {
			return nil, errors.New("rollout: 开关名不能为空")
		}
		if f.Percent < 0 || f.Percent > 100 {
			return nil, ErrInvalidPct
		}
		if _, dup := r.flags[f.Name]; dup {
			return nil, errors.New("rollout: 开关重复: " + f.Name)
		}
		r.flags[f.Name] = f
	}
	return r, nil
}

// Enabled 判定主体是否命中开关。
//
// 判定顺序（**顺序即语义**）：
//  1. 白名单 → 放行（运营用来「先给某个客户开」）
//  2. 黑名单 → 拒绝（紧急关闭单个用户，必须压过一切）
//  3. Percent=0 → 拒绝；Percent=100 → 放行（边界不参与哈希）
//  4. 其余 → 哈希分流：bucket(subject, flag) < Percent
//
// 开关不存在时返回 false + ErrNoSuchFlag：**默认关闭**（fail-closed），
// 未知开关不能因为配置漏了就把新功能全量放给用户。
func (r *Registry) Enabled(name string, s Subject) (bool, error) {
	f, ok := r.flags[name]
	if !ok {
		return false, ErrNoSuchFlag
	}
	if s.ID == "" {
		return false, ErrEmptySubject
	}
	if contains(f.DenyList, s) {
		return false, nil
	}
	if contains(f.AllowList, s) {
		return true, nil
	}
	if f.Percent <= 0 {
		return false, nil
	}
	if f.Percent >= 100 {
		return true, nil
	}
	return bucket(name, s) < f.Percent, nil
}

// MustEnabled 是 Enabled 的便捷形式：开关不存在或主体非法时按「关闭」处理。
//
// 用于调用点不想处理 error 的场景，但仍保持 fail-closed。
func (r *Registry) MustEnabled(name string, s Subject) bool {
	ok, err := r.Enabled(name, s)
	return err == nil && ok
}

// contains 报告 list 是否含 s（Kind 与 ID 都必须匹配）。
func contains(list []Subject, s Subject) bool {
	for _, x := range list {
		if x.Kind == s.Kind && x.ID == s.ID {
			return true
		}
	}
	return false
}

// bucket 把 (flag, subject) 稳定映射到 [0,100)。
//
// 用 sha256 而非 `hash/fnv`：需要跨语言/跨进程稳定，且 sha256 的分布更均匀。
// 取前 8 字节转 uint64 后模 100。
//
// **同一输入恒得同一结果**，这是灰度的正确性前提（见包注释）。
func bucket(flag string, s Subject) int {
	h := sha256.New()
	// 用不可见分隔符避免「a"+"bc」与「ab"+"c」撞成同一串
	h.Write([]byte(flag))
	h.Write([]byte{0})
	h.Write([]byte(s.Kind))
	h.Write([]byte{0})
	h.Write([]byte(s.ID))
	sum := h.Sum(nil)
	v := binary.BigEndian.Uint64(sum[:8])
	// 先在 uint64 域取模得到 [0,100)，再转 uint8（无符号、范围更窄），
	// 最后转 int。这样两步转换都不会溢出，gosec 也不会误报。
	n := uint8(v % 100) //nolint:gosec // G115 误报：v%100 严格小于 100，转 uint8 不可能溢出
	return int(n)
}

// BucketOf 暴露分桶结果，供运营核对「某用户落在哪个桶」。
func BucketOf(flag string, s Subject) int { return bucket(flag, s) }
