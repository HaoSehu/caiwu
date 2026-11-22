package adapter

// 开放 API 鉴权适配器测试。
//
// 重点：
//   - 密钥不存在返回 (nil, nil)，不是 error
//   - scopes 列的两种历史格式都能解析
//   - allowed_ips 的换行/逗号/分号分隔都接受
//   - 限流按密钥隔离，且 perMinute 换算正确

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/platform/ratelimit"
)

// TestDecodeScopesJSONArray 标准 JSON 数组。
func TestDecodeScopesJSONArray(t *testing.T) {
	got, err := decodeScopes(json.RawMessage(`["service:read","network:write"]`))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(got) != 2 || got[0] != "service:read" || got[1] != "network:write" {
		t.Fatalf("结果不符: %v", got)
	}
}

// TestDecodeScopesCommaString 历史字符串格式。
//
// 旧实现可能把 scopes 存成逗号分隔字符串。不兼容会让这些密钥
// 在鉴权时被误判成「无 scope」，表现为所有端点 403。
func TestDecodeScopesCommaString(t *testing.T) {
	got, err := decodeScopes(json.RawMessage(`"service:read, network:write"`))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(got) != 2 || got[0] != "service:read" || got[1] != "network:write" {
		t.Fatalf("结果不符: %v", got)
	}
}

// TestDecodeScopesEmpty 空值与 null 都返回空切片。
func TestDecodeScopesEmpty(t *testing.T) {
	for _, raw := range []string{"", "null", "[]", `""`} {
		got, err := decodeScopes(json.RawMessage(raw))
		if err != nil {
			t.Fatalf("%q 解析失败: %v", raw, err)
		}
		if len(got) != 0 {
			t.Fatalf("%q 应返回空切片，实际 %v", raw, got)
		}
	}
}

// TestDecodeScopesCorrupt 损坏的列必须返回 error。
//
// 返回空切片会让「列损坏」伪装成「密钥没有权限」，
// 运维会去查权限配置而不是查数据损坏。
func TestDecodeScopesCorrupt(t *testing.T) {
	if _, err := decodeScopes(json.RawMessage(`{"not":"an array"}`)); err == nil {
		t.Fatal("对象形态应报错")
	}
}

// TestSplitIPList 支持逗号 / 换行 / 分号 / 空格分隔。
func TestSplitIPList(t *testing.T) {
	cases := []struct {
		raw  string
		null bool
		want []string
	}{
		{"", true, nil},
		{"", false, nil},
		{"203.0.113.1", false, []string{"203.0.113.1"}},
		{"203.0.113.1,203.0.113.2", false, []string{"203.0.113.1", "203.0.113.2"}},
		{"203.0.113.1\n203.0.113.2", false, []string{"203.0.113.1", "203.0.113.2"}},
		{"203.0.113.1;203.0.113.2", false, []string{"203.0.113.1", "203.0.113.2"}},
		{"  203.0.113.1  \n\n 203.0.113.2 ", false, []string{"203.0.113.1", "203.0.113.2"}},
		{"10.0.0.0/8\x0d\x0a203.0.113.1", false, []string{"10.0.0.0/8", "203.0.113.1"}},
	}
	for _, c := range cases {
		got := splitIPList(sql.NullString{String: c.raw, Valid: !c.null})
		if len(got) != len(c.want) {
			t.Fatalf("%q 期望 %v，实际 %v", c.raw, c.want, got)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("%q 第 %d 项不符: 期望 %q 实际 %q", c.raw, i, c.want[i], got[i])
			}
		}
	}
}

// TestNewOpenAPIKeyRepoRejectsNil nil DB 必须拒绝构造。
func TestNewOpenAPIKeyRepoRejectsNil(t *testing.T) {
	if _, err := NewOpenAPIKeyRepo(nil); err == nil {
		t.Fatal("nil DB 必须构造失败")
	}
}

// TestNewOpenAPINonceStoreRejectsNil nil Redis 必须拒绝构造。
//
// 允许 nil 等于静默关闭重放保护。
func TestNewOpenAPINonceStoreRejectsNil(t *testing.T) {
	if _, err := NewOpenAPINonceStore(nil); err == nil {
		t.Fatal("nil Redis 必须构造失败")
	}
}

// TestOpenAPIRateLimiterIsolatesKeys 不同密钥的配额互相独立。
func TestOpenAPIRateLimiterIsolatesKeys(t *testing.T) {
	clock := func() time.Time { return time.Unix(1700000000, 0) }
	rl, err := NewOpenAPIRateLimiter(ratelimit.NewMemoryChecker(ratelimit.NewLimiter(clock)))
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	ctx := context.Background()

	// 密钥 1 用满 2 次配额
	for i := 0; i < 2; i++ {
		if allowed, _, _ := rl.Allow(ctx, 1, 2); !allowed {
			t.Fatalf("密钥 1 第 %d 次应放行", i+1)
		}
	}
	if allowed, _, _ := rl.Allow(ctx, 1, 2); allowed {
		t.Fatal("密钥 1 超额后应拒绝")
	}

	// 密钥 2 不受影响
	if allowed, _, _ := rl.Allow(ctx, 2, 2); !allowed {
		t.Fatal("密钥 2 不应受密钥 1 影响")
	}
}

// TestOpenAPIRateLimiterRetryAfter 拒绝时给出正的重试等待。
func TestOpenAPIRateLimiterRetryAfter(t *testing.T) {
	clock := func() time.Time { return time.Unix(1700000000, 0) }
	rl, _ := NewOpenAPIRateLimiter(ratelimit.NewMemoryChecker(ratelimit.NewLimiter(clock)))
	ctx := context.Background()

	// 耗尽配额
	for i := 0; i < 60; i++ {
		rl.Allow(ctx, 1, 60)
	}
	allowed, retryAfter, err := rl.Allow(ctx, 1, 60)
	if err != nil {
		t.Fatalf("不应返回错误: %v", err)
	}
	if allowed {
		t.Fatal("应拒绝")
	}
	if retryAfter <= 0 {
		t.Fatalf("RetryAfter 必须为正，实际 %v", retryAfter)
	}
}

// TestOpenAPIRateLimiterInvalidConfig 配置为 0 时拒绝（fail-closed）。
func TestOpenAPIRateLimiterInvalidConfig(t *testing.T) {
	rl, _ := NewOpenAPIRateLimiter(ratelimit.NewMemoryChecker(ratelimit.NewLimiter(nil)))
	allowed, retryAfter, err := rl.Allow(context.Background(), 1, 0)
	if err != nil {
		t.Fatalf("不应返回错误: %v", err)
	}
	if allowed {
		t.Fatal("perMinute=0 必须拒绝（不能当作「不限」）")
	}
	if retryAfter <= 0 {
		t.Fatal("应给出重试等待")
	}
}

// TestOpenAPIRateLimiterRefills 令牌随时间补充。
func TestOpenAPIRateLimiterRefills(t *testing.T) {
	now := time.Unix(1700000000, 0)
	clock := func() time.Time { return now }
	rl, _ := NewOpenAPIRateLimiter(ratelimit.NewMemoryChecker(ratelimit.NewLimiter(clock)))
	ctx := context.Background()

	// 配额 60/分钟 = 每秒补 1 个。耗尽后等 2 秒应恢复 2 个。
	for i := 0; i < 60; i++ {
		rl.Allow(ctx, 7, 60)
	}
	if allowed, _, _ := rl.Allow(ctx, 7, 60); allowed {
		t.Fatal("耗尽后应立即拒绝")
	}

	now = now.Add(2 * time.Second)
	if allowed, _, _ := rl.Allow(ctx, 7, 60); !allowed {
		t.Fatal("2 秒后应补充令牌")
	}
}

// TestOpenAPIRateLimiterClamps 读取侧必须把 perMinute 钳到 600（红队 M-1）。
//
// # 为什么必须有读取侧钳制
//
// `rate_limit_per_minute` 是 SMALLINT UNSIGNED（上限 65535）。旧系统的
// 写入侧钳到 600，但**不能靠上游写入路径的正确性保证本侧安全**：
// DBA 手工修正、迁移回填、绕过旧写入路径的工具都会直接生效。
// 一旦该列是 65535，令牌桶 Burst=65535，单密钥可瞬时打爆服务，
// 叠加「限流是进程内」后放大幅度 = 65535 × 实例数。
func TestOpenAPIRateLimiterClamps(t *testing.T) {
	clock := func() time.Time { return time.Unix(1700000000, 0) }
	rl, err := NewOpenAPIRateLimiter(ratelimit.NewMemoryChecker(ratelimit.NewLimiter(clock)))
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	ctx := context.Background()

	// 请求 65535/分钟：必须被钳到 600，因此第 601 次就该拒绝。
	allowed := 0
	for i := 0; i < 700; i++ {
		ok, _, _ := rl.Allow(ctx, 1, 65535)
		if ok {
			allowed++
		}
	}
	if allowed > maxPerMinute {
		t.Fatalf("钳制失效：允许了 %d 次，上限应为 %d", allowed, maxPerMinute)
	}
	if allowed != maxPerMinute {
		t.Fatalf("应恰好允许 %d 次（钳制后容量），实际 %d", maxPerMinute, allowed)
	}
}

// TestOpenAPIRateLimiterNoClampBelowMax 低于上限的值不被修改。
func TestOpenAPIRateLimiterNoClampBelowMax(t *testing.T) {
	clock := func() time.Time { return time.Unix(1700000000, 0) }
	rl, _ := NewOpenAPIRateLimiter(ratelimit.NewMemoryChecker(ratelimit.NewLimiter(clock)))
	ctx := context.Background()

	// 配置 30/分钟：应恰好允许 30 次，不应被钳到 600。
	allowed := 0
	for i := 0; i < 100; i++ {
		ok, _, _ := rl.Allow(ctx, 2, 30)
		if ok {
			allowed++
		}
	}
	if allowed != 30 {
		t.Fatalf("配置 30/分钟应允许 30 次，实际 %d", allowed)
	}
}

// ── sqlmock：密钥查询与用量更新 ─────────────────────────────────────
//
// 这两条此前零覆盖（第 1 道审查指出，违反 `.claude/rules/repository.md:34`
// 「每个仓储方法至少一条 sqlmock 单测」）。它们承载的是鉴权链最前端与
// 最末端：查询错了会误拒合法请求，用量写错了会让运维误判密钥闲置。

// TestOpenAPIKeyRepoLookupNotFound 查不到返回 (nil, nil)，不是 error。
//
// 用 error 区分两者会让调用方把 401 写成 500。
func TestOpenAPIKeyRepoLookupNotFound(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(`SELECT`).WithArgs("AKID_NOT_EXIST").
		WillReturnRows(sqlmock.NewRows([]string{"id"}))

	repo, err := NewOpenAPIKeyRepo(db)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	key, err := repo.LookupByAPIID(context.Background(), "AKID_NOT_EXIST")
	if err != nil {
		t.Fatalf("查不到不应返回 error: %v", err)
	}
	if key != nil {
		t.Fatalf("查不到应返回 nil，实际 %+v", key)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestOpenAPIKeyRepoLookupProjectsFields 字段投影正确（含 user_active 的 int→bool）。
func TestOpenAPIKeyRepoLookupProjectsFields(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	expires := time.Now().Add(time.Hour)
	cols := []string{
		"id", "user_id", "secret_ciphertext", "scopes", "allowed_ips",
		"rate_limit_per_minute", "expires_at", "disabled_at", "user_active",
	}
	mock.ExpectQuery(`SELECT`).WithArgs("AKID1").
		WillReturnRows(sqlmock.NewRows(cols).
			AddRow(77, 508, "cipher", []byte(`["service:read","network:write"]`),
				"10.0.0.1,10.0.0.2", 120, expires, nil, 1))

	repo, _ := NewOpenAPIKeyRepo(db)
	key, err := repo.LookupByAPIID(context.Background(), "AKID1")
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if key.ID != 77 || key.UserID != 508 {
		t.Errorf("ID/UserID 不符: %+v", key)
	}
	if !key.UserActive {
		t.Error("user_active=1 应映射成 true")
	}
	if key.RateLimitPerMinute != 120 {
		t.Errorf("限流值不符: %d", key.RateLimitPerMinute)
	}
	if len(key.Scopes) != 2 || key.Scopes[0] != "service:read" {
		t.Errorf("scopes 不符: %v", key.Scopes)
	}
	if len(key.AllowedIPs) != 2 {
		t.Errorf("allowed_ips 应拆成 2 项: %v", key.AllowedIPs)
	}
	if key.DisabledAt != nil {
		t.Errorf("disabled_at 为 NULL 应为 nil")
	}
}

// TestOpenAPIKeyRepoLookupUserInactive user_active=0 映射成 false。
func TestOpenAPIKeyRepoLookupUserInactive(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()

	cols := []string{
		"id", "user_id", "secret_ciphertext", "scopes", "allowed_ips",
		"rate_limit_per_minute", "expires_at", "disabled_at", "user_active",
	}
	mock.ExpectQuery(`SELECT`).WithArgs("AKID1").
		WillReturnRows(sqlmock.NewRows(cols).
			AddRow(1, 2, "c", []byte(`[]`), nil, 60, nil, nil, 0))

	repo, _ := NewOpenAPIKeyRepo(db)
	key, err := repo.LookupByAPIID(context.Background(), "AKID1")
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if key.UserActive {
		t.Fatal("user_active=0 应映射成 false")
	}
}

// TestOpenAPIKeyRepoLookupDBError DB 故障必须返回 error（不是 nil, nil）。
//
// 返回 (nil, nil) 会被当成「密钥不存在」，于是数据库故障表现为 401——
// 集成商会去查自己的签名，而实际是服务端挂了。
func TestOpenAPIKeyRepoLookupDBError(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()

	mock.ExpectQuery(`SELECT`).WithArgs("AKID1").
		WillReturnError(errors.New("db down"))

	repo, _ := NewOpenAPIKeyRepo(db)
	key, err := repo.LookupByAPIID(context.Background(), "AKID1")
	if err == nil {
		t.Fatalf("DB 故障必须返回 error，实际 key=%+v", key)
	}
}

// TestOpenAPIKeyRepoTouchUsage 用量更新写对列、顺序为 (ip, id)。
func TestOpenAPIKeyRepoTouchUsage(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()

	mock.ExpectExec(`UPDATE identity_api_keys`).
		WithArgs(sql.NullString{String: "203.0.113.7", Valid: true}, uint64(77)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	repo, _ := NewOpenAPIKeyRepo(db)
	if err := repo.TouchUsage(context.Background(), 77, "203.0.113.7"); err != nil {
		t.Fatalf("更新失败: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("参数顺序不符: %v", err)
	}
}

// TestOpenAPIKeyRepoTouchUsageEmptyIP 空 IP 写 NULL 而不是空串。
//
// 写空串会让 `last_used_ip` 出现「有值但不是 IP」的脏数据，
// 而 NULL 的语义是明确的「没记录到」。
func TestOpenAPIKeyRepoTouchUsageEmptyIP(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()

	mock.ExpectExec(`UPDATE identity_api_keys`).
		WithArgs(sql.NullString{Valid: false}, uint64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	repo, _ := NewOpenAPIKeyRepo(db)
	if err := repo.TouchUsage(context.Background(), 1, ""); err != nil {
		t.Fatalf("更新失败: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
