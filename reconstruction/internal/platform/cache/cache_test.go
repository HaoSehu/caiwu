package cache

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"caiwu/reconstruction/internal/platform/config"
)

// TestOpenRejectsUnreachable 不可达地址必须让 Open 失败（不能假启动）。
func TestOpenRejectsUnreachable(t *testing.T) {
	cfg := config.RedisConfig{Addr: "127.0.0.1:1", DB: 0}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if _, err := Open(ctx, &cfg); err == nil {
		t.Fatal("不可达地址必须让 Open 失败")
	}
}

// TestCheckRejectsNilClient nil 客户端不得被当成健康。
func TestCheckRejectsNilClient(t *testing.T) {
	if err := Check(context.Background(), nil, time.Second); err == nil {
		t.Fatal("nil 客户端应报错（否则 /readyz 在依赖缺失时报 200）")
	}
}

// TestNewRevokerAdapterRejectsNil nil 客户端必须报错。
func TestNewRevokerAdapterRejectsNil(t *testing.T) {
	if _, err := NewRevokerAdapter(nil); err == nil {
		t.Fatal("nil 客户端应报错")
	}
}

// TestNewRevokerAdapterAcceptsClient 合法客户端应可构造。
//
// 注意：这里不建立连接（`redis.NewClient` 是惰性的）。
// **真实 Redis 的行为**（`SET … EXAT` 的过去时刻语义、Lua 的原子性、
// 水位损坏时的错误返回）**必须用 testcontainers 验证**，
// 属 `ASSUMPTIONS.md` A-11 的 L-7，登记在 `P2-SKELETON` 的集成测试批次。
func TestNewRevokerAdapterAcceptsClient(t *testing.T) {
	c := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	defer func() { _ = c.Close() }()

	a, err := NewRevokerAdapter(c)
	if err != nil {
		t.Fatalf("NewRevokerAdapter: %v", err)
	}
	if a == nil {
		t.Fatal("适配器不应为 nil")
	}
}

// TestCheckPropagatesPingError 连不通时必须返回错误（/readyz 据此 503）。
func TestCheckPropagatesPingError(t *testing.T) {
	c := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: time.Second})
	defer func() { _ = c.Close() }()

	if err := Check(context.Background(), c, 500*time.Millisecond); err == nil {
		t.Fatal("连不通时应返回错误（否则 /readyz 会误报就绪）")
	}
}

// TestNormalizeMGet 覆盖 MGET 结果转换的三个分支：
// key 不存在（nil）/ 值为字符串 / 值为非字符串（被外部写坏）。
func TestNormalizeMGet(t *testing.T) {
	res := []any{
		nil,          // 不存在
		"1763267400", // 正常水位值
		int64(42),    // 非字符串（外部写坏）
		"1",          // 单令牌条目
	}
	values, found := normalizeMGet(res)

	if len(values) != 4 || len(found) != 4 {
		t.Fatalf("长度不符: values=%d found=%d", len(values), len(found))
	}
	if found[0] {
		t.Error("nil 应视为不存在")
	}
	if !found[1] || values[1] != "1763267400" {
		t.Errorf("字符串应视为存在且可读: found=%v value=%q", found[1], values[1])
	}
	if !found[2] || values[2] != "" {
		t.Errorf("非字符串应视为存在但值不可用: found=%v value=%q", found[2], values[2])
	}
	if !found[3] || values[3] != "1" {
		t.Errorf("条目值异常: found=%v value=%q", found[3], values[3])
	}
}

// TestNormalizeMGetEmpty 空输入不应 panic。
func TestNormalizeMGetEmpty(t *testing.T) {
	v, f := normalizeMGet(nil)
	if len(v) != 0 || len(f) != 0 {
		t.Fatalf("空输入应返回空切片: %d/%d", len(v), len(f))
	}
}

// TestSetNXAtRejectsZeroExpiry 零值时刻必须报错（不能静默写成永不过期）。
func TestSetNXAtRejectsZeroExpiry(t *testing.T) {
	c := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	defer func() { _ = c.Close() }()
	a, err := NewRevokerAdapter(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetNXAt(context.Background(), "k", "v", time.Time{}); err == nil {
		t.Fatal("零值过期时刻应报错")
	}
}

// TestSetNXAtDoesNotJudgeExpiryLocally 锁定红队 F-1：
// 适配层**不得**用本机时钟判断「已过期即跳过」。
//
// 那种写法正是 R-1 的原始形态：时钟快的实例会把「其实还没过期」的时刻
// 误判成过去，静默不写，吊销失效。判断是否过期只能由存储侧做。
//
// 验证方式：用一个不可达的 Redis + 极短超时，传一个「本机看来已过去」的时刻。
// 若实现里还有本地短路，会**立即**返回（无 error）；
// 若正确地下发命令，则因连接失败而**返回 error**——这正是我们要的。
func TestSetNXAtDoesNotJudgeExpiryLocally(t *testing.T) {
	c := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 200 * time.Millisecond})
	defer func() { _ = c.Close() }()
	a, err := NewRevokerAdapter(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()

	_, serr := a.SetNXAt(ctx, "k", "v", time.Now().Add(-time.Hour))
	if serr == nil {
		t.Fatal("必须下发到 Redis（以存储侧判断过期）；本地短路会让时钟偏移时静默漏写")
	}
}

// TestMGetPropagatesError 客户端不可达时必须返回 error，不得返回空结果冒充「都不存在」。
//
// 这是 §4.2 要求的「生产实现直测」：`MGet` 之前 0% 覆盖，
// 而它的错误语义直接决定 authz 的 fail-closed 是否成立
// （返回 (nil,nil,nil) 会被当成「未吊销」而放行）。
func TestMGetPropagatesError(t *testing.T) {
	c := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 300 * time.Millisecond})
	defer func() { _ = c.Close() }()
	a, err := NewRevokerAdapter(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	_, _, gerr := a.MGet(ctx, []string{"k1", "k2"})
	if gerr == nil {
		t.Fatal("Redis 不可达时必须返回 error（否则会被当成「未吊销」放行）")
	}
}

// TestSetMaxIntAtPropagatesError 同上：存储故障不得被吞掉。
func TestSetMaxIntAtPropagatesError(t *testing.T) {
	c := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 300 * time.Millisecond})
	defer func() { _ = c.Close() }()
	a, err := NewRevokerAdapter(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	if _, serr := a.SetMaxIntAt(ctx, "k", 1, time.Now().Add(time.Hour), time.Hour); serr == nil {
		t.Fatal("Redis 不可达时必须返回 error")
	}
}

// TestSetMaxIntAtScriptShape Lua 脚本必须同时保护值与 TTL（红队 A-1）。
//
// 不需要真实 Redis：直接对脚本文本做断言，确保「TTL 取 max」与「存储侧时钟下限」
// 两条保护都在脚本里——把脚本改回旧版本会让本测试变红。
func TestSetMaxIntAtScriptShape(t *testing.T) {
	src := setMaxIntScriptSrc
	// ① 对已有 TTL 取 max
	if !strings.Contains(src, "EXPIRETIME") {
		t.Error("脚本必须读取已有 TTL（EXPIRETIME）以便取 max")
	}
	// ② 用存储侧时钟做下限
	if !strings.Contains(src, "redis.call('TIME')") {
		t.Error("脚本必须用 redis TIME 取存储侧时钟（防调用方时钟落后）")
	}
	// ③ 值取 max
	if !strings.Contains(src, "if old > want then set = old end") {
		t.Error("脚本必须对水位值取 max（只能升）")
	}
}
