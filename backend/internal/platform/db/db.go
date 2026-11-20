// Package db 提供 MySQL 连接池与健康检查。
//
// 设计依据：
//   - docs/ENGINEERING.md §2「数据访问：sqlc + go-sql-driver/mysql，禁 ORM」
//   - docs/API-DESIGN.md §2.5「/readyz 就绪探针：DB + Redis 可连通才 200」
//
// 职责边界：只做「连接池生命周期 + 健康检查」。查询由 sqlc 生成的代码执行，
// 本包不提供任何查询方法（避免成为「手写 SQL 的第二入口」）。
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	_ "github.com/go-sql-driver/mysql" // 注册 mysql 驱动

	"caiwu/reconstruction/internal/platform/config"
)

// Open 建立连接池并做一次连通性验证。
//
// 必须验证：`sql.Open` 是惰性的，不会真正连接。若不 ping，
// 配置错误的进程会「启动成功」然后在第一个请求上失败。
func Open(ctx context.Context, cfg *config.DBConfig) (*sql.DB, error) {
	dsn := buildDSN(cfg)
	pool, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, fmt.Errorf("db: 打开连接池失败: %w", err)
	}

	pool.SetMaxOpenConns(cfg.MaxOpenConns)
	pool.SetMaxIdleConns(cfg.MaxIdleConns)
	// 连接寿命取配置：运维文档承诺 DB_CONN_MAX_LIFETIME 可调（如 MySQL
	// wait_timeout 或中间件空闲回收比默认 5min 更短时），写死会让配置静默失效。
	pool.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	pool.SetConnMaxIdleTime(5 * time.Minute)

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.PingContext(pingCtx); err != nil {
		// 不泄漏池；关闭失败不掩盖主错误，用 errors.Join 保留两者
		if cerr := pool.Close(); cerr != nil {
			return nil, fmt.Errorf("db: 连接失败: %w", errors.Join(err, cerr))
		}
		return nil, fmt.Errorf("db: 连接失败: %w", err)
	}
	return pool, nil
}

// buildDSN 拼接 MySQL DSN。
//
// **必须显式设置**（不依赖驱动默认值）：
//   - `parseTime=true`：把 DATETIME 解析为 time.Time，否则拿到 []byte
//   - `loc=UTC` + `time_zone`：全系统 UTC 存储（SCHEMA-DESIGN.md 原则 3）
//   - `charset=utf8mb4`：与 schema 一致，避免 emoji 写入失败
//   - `interpolateParams=false`：走预处理语句，防注入
func buildDSN(c *config.DBConfig) string {
	return fmt.Sprintf(
		"%s:%s@tcp(%s:%d)/%s?parseTime=true&loc=UTC&time_zone=%s&charset=utf8mb4&collation=utf8mb4_unicode_ci&interpolateParams=false&multiStatements=false",
		c.User, c.Password, c.Host, c.Port, c.Name, "'%2B00:00'",
	)
}

// Check 是就绪检查：DB 可连通返回 nil。
func Check(ctx context.Context, pool *sql.DB, timeout time.Duration) error {
	if pool == nil {
		return errors.New("db: 连接池为 nil")
	}
	c, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return pool.PingContext(c)
}
