package db

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/config"
)

// TestBuildDSNHardening DSN 必须显式带上「防踩坑」参数。
//
// 每一条都对应一个真实事故：
//   - 缺 parseTime → DATETIME 变成 []byte，时间处理全线错乱
//   - 缺 loc/time_zone → 时区混乱（SCHEMA-DESIGN 要求全 UTC）
//   - 缺 charset=utf8mb4 → emoji 写入直接失败
//   - interpolateParams=true → 退化成客户端拼接 SQL，注入面变大
func TestBuildDSNHardening(t *testing.T) {
	cfg := config.DBConfig{
		Host: "127.0.0.1", Port: 3306,
		User: "caiwu", Password: "p@ss:word/with?specials",
		Name: "caiwu", MaxOpenConns: 10, MaxIdleConns: 5,
	}
	dsn := buildDSN(&cfg)

	mustHave := []string{
		"parseTime=true",
		"loc=UTC",
		"charset=utf8mb4",
		"collation=utf8mb4_unicode_ci",
		"interpolateParams=false",
		"multiStatements=false",
	}
	for _, want := range mustHave {
		if !strings.Contains(dsn, want) {
			t.Errorf("DSN 缺少 %q：%s", want, dsn)
		}
	}
	if !strings.Contains(dsn, "caiwu:p@ss:word/with?specials@tcp(127.0.0.1:3306)/caiwu") {
		t.Errorf("DSN 拼接异常：%s", dsn)
	}
	if !strings.Contains(dsn, "time_zone=") {
		t.Errorf("DSN 缺少 time_zone：%s", dsn)
	}
}

// TestCheckRejectsNilPool nil 池必须报错，不能当成「健康」。
func TestCheckRejectsNilPool(t *testing.T) {
	if err := Check(context.Background(), nil, time.Second); err == nil {
		t.Fatal("nil 连接池应报错")
	}
}

// TestCheckPropagatesPingError 连不通时必须返回错误（/readyz 据此返回 503）。
func TestCheckPropagatesPingError(t *testing.T) {
	// mysql 驱动在 sql.Open 时惰性连接；用一个必然连不上的地址，
	// Ping 会失败。这里用 sql.Open 直接构造而不走 Open()，
	// 避免 Open() 自己就返回错误。
	pool, err := sql.Open("mysql", "nouser:nopass@tcp(127.0.0.1:1)/nodb?parseTime=true")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = pool.Close() }()

	if err := Check(context.Background(), pool, 500*time.Millisecond); err == nil {
		t.Fatal("连不通时应返回错误（否则 /readyz 会误报就绪）")
	}
}

// TestOpenRejectsUnreachable 不可达地址必须让 Open 失败（不能「启动成功」）。
func TestOpenRejectsUnreachable(t *testing.T) {
	cfg := config.DBConfig{
		Host: "127.0.0.1", Port: 1, User: "x", Password: "y", Name: "z",
		MaxOpenConns: 2, MaxIdleConns: 1,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := Open(ctx, &cfg); err == nil {
		t.Fatal("不可达地址必须让 Open 失败（sql.Open 是惰性的，不 ping 会假启动）")
	}
}
