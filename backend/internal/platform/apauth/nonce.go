// nonce 一次性消费。
//
// # 为什么必须是原子操作
//
// 重放保护的全部意义在于「同一 nonce 只能成功一次」。若拆成
// GET → 判断 → SET，两个并发请求可以同时读到「不存在」然后都写入，
// 于是同一个 nonce 被消费两次，重放窗口重新打开。
// `SET key val NX EX ttl` 是 Redis 单命令原子操作，天然满足。
//
// # 为什么键里要带密钥 ID
//
// 不同集成商的 nonce 由各自的客户端生成，可能碰撞（尤其用了弱随机数）。
// 不带密钥 ID 的话，A 的 nonce 会占用 B 的命名空间，造成「我明明没重放却报重放」。
//
// # 为什么键里是 nonce 的哈希而不是原文
//
// nonce 是客户端可控的任意字符串。直接拼进键，一个超长 nonce 就能制造
// 大键（Redis 键没有长度上限），既是内存放大，也会在日志里泄露客户端输入。
// 哈希把长度收敛到固定 64 字符，并让日志只出现不可逆摘要。
package apauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// NonceTTL 是 nonce 的去重窗口。
//
// **必须 > 时间窗**（严格大于，不是等于）：TTL ≤ 时间窗时，nonce 在
// 「仍可作为合法签名的一部分」的时段内就过期了，同一请求就能被重放一次。
// 取 `SkewTolerance * 2` = 10 分钟，即时间窗的两倍，留出时钟差异余量。
const NonceTTL = SkewTolerance * 2

// init 断言 TTL 与时间窗的关系。
//
// 为什么用 init 而不是注释：这两个常量分居两个文件，将来有人调
// `SkewTolerance`（比如放宽到 10 分钟）时会静默把重放窗口打开——
// 而这类缺陷在生产上极难发现（重放本身不产生错误日志）。
// 编译期常量表达式让它成为**启动即失败**而非运行期隐患。
func init() {
	if NonceTTL <= SkewTolerance {
		panic(fmt.Sprintf(
			"apauth: NonceTTL(%v) 必须大于 SkewTolerance(%v)，否则 nonce 会在时间窗内过期，留下重放窗口",
			NonceTTL, SkewTolerance))
	}
}

// NonceSetNX 是单条原子「不存在才写入并设过期」的能力。
//
// 签名刻意与 Redis 的 `SET ... NX EX` 一致。用接口而不是直接用 *redis.Client，
// 是为了让 apauth 不依赖具体 Redis 库（与 authz 的做法一致），也便于单测。
type NonceSetNX interface {
	// SetNX 在 key 不存在时写入 value 并设置 TTL。
	// 返回 true 表示本次写入成功（即 nonce 首次使用）。
	SetNX(ctx context.Context, key, value string, ttl time.Duration) (bool, error)
}

// ErrNonceReplayed 表示 nonce 已被消费过。
var ErrNonceReplayed = errors.New("apauth: nonce 已被使用（疑似重放）")

// NonceGuard 负责 nonce 的一次性消费。
type NonceGuard struct {
	store NonceSetNX
}

// NewNonceGuard 构造；store 为 nil 返回错误（fail-closed）。
//
// 不允许 nil store：那等于关掉重放保护。若某环境确实没有 Redis，
// 应当在装配层显式决定「开放 API 不可用」，而不是悄悄放行。
func NewNonceGuard(store NonceSetNX) (*NonceGuard, error) {
	if store == nil {
		return nil, errors.New("apauth: nonce 存储不能为 nil（重放保护不可缺失）")
	}
	return &NonceGuard{store: store}, nil
}

// NonceKey 生成 nonce 的存储键。
//
// 形状：`caiwu:openapi:nonce:{keyID}:{sha256(nonce) hex}`
// 前缀带 `caiwu:` 便于运维按项目隔离 Redis 库；`openapi:` 与其它键空间区分。
func NonceKey(keyID uint64, nonce string) string {
	sum := sha256.Sum256([]byte(nonce))
	return fmt.Sprintf("caiwu:openapi:nonce:%d:%s", keyID, hex.EncodeToString(sum[:]))
}

// Claim 消费一个 nonce：首次使用返回 nil，重复使用返回 ErrNonceReplayed。
//
// **必须在验签通过之后调用**：见 signature.go 包注释第 1 条。
// 存储故障返回包装后的错误（不是 ErrNonceReplayed）——调用方应据此
// 拒绝请求但记 500 类日志，而不是告诉客户端「你重放了」。
func (g *NonceGuard) Claim(ctx context.Context, keyID uint64, nonce string) error {
	if g == nil || g.store == nil {
		return errors.New("apauth: nonce 守卫未初始化")
	}
	if nonce == "" {
		return errors.New("apauth: nonce 不能为空")
	}
	ok, err := g.store.SetNX(ctx, NonceKey(keyID, nonce), "1", NonceTTL)
	if err != nil {
		return fmt.Errorf("apauth: nonce 存储不可用: %w", err)
	}
	if !ok {
		return ErrNonceReplayed
	}
	return nil
}
