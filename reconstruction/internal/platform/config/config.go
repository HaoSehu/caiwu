// Package config 加载并校验运行配置。
//
// 设计依据：《重构任务文档》第二节「环境变量 + 结构化 config 包（env 标签 + 启动校验，缺项即失败退出）」
//
// 硬规则：
//   - 只从环境变量读取，不读配置文件（同一镜像跨环境复用；P2 要求）
//   - 缺必填项 → 启动时 **失败退出**，不允许运行在降级配置上
//   - 密钥类字段不得进日志（由 String() 脱敏保证）
package config

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config 是全部运行配置。
type Config struct {
	Env      string `env:"APP_ENV"`   // local / staging / prod
	LogLevel string `env:"LOG_LEVEL"` // debug / info / warn / error
	HTTP     HTTPConfig
	DB       DBConfig
	Redis    RedisConfig
	JWT      JWTConfig
	OTel     OTelConfig
}

// HTTPConfig 是 HTTP 服务配置。
type HTTPConfig struct {
	Addr            string        `env:"HTTP_ADDR"`
	ReadTimeout     time.Duration `env:"HTTP_READ_TIMEOUT"`
	WriteTimeout    time.Duration `env:"HTTP_WRITE_TIMEOUT"`
	ShutdownTimeout time.Duration `env:"HTTP_SHUTDOWN_TIMEOUT"`
}

// DBConfig 是 MySQL 配置。
type DBConfig struct {
	Host            string        `env:"DB_HOST"`
	Port            int           `env:"DB_PORT"`
	User            string        `env:"DB_USER"`
	Password        string        `env:"DB_PASSWORD"`
	Name            string        `env:"DB_NAME"`
	MaxOpenConns    int           `env:"DB_MAX_OPEN_CONNS"`
	MaxIdleConns    int           `env:"DB_MAX_IDLE_CONNS"`
	ConnMaxLifetime time.Duration `env:"DB_CONN_MAX_LIFETIME"`
}

// DSN 返回 go-sql-driver/mysql 的连接串。
//
// 注意：parseTime=true 与 loc=UTC 是硬要求——
// 业务用 UTC 存储、按时区渲染，若 parseTime=false 则时间会变成字节串。
func (c *DBConfig) DSN() string {
	return fmt.Sprintf(
		"%s:%s@tcp(%s:%d)/%s?charset=utf8mb4&parseTime=true&loc=UTC&multiStatements=false",
		c.User, c.Password, c.Host, c.Port, c.Name,
	)
}

// RedisConfig 是 Redis 配置（Asynq 与缓存共用）。
type RedisConfig struct {
	Addr     string `env:"REDIS_ADDR"`
	Password string `env:"REDIS_PASSWORD"`
	DB       int    `env:"REDIS_DB"`
}

// JWTConfig 是鉴权配置。
type JWTConfig struct {
	Secret     string        `env:"JWT_SECRET"`
	Issuer     string        `env:"JWT_ISSUER"`
	AccessTTL  time.Duration `env:"JWT_ACCESS_TTL"`
	RefreshTTL time.Duration `env:"JWT_REFRESH_TTL"`
}

// OTelConfig 是可观测配置。
type OTelConfig struct {
	Endpoint    string  `env:"OTEL_EXPORTER_OTLP_ENDPOINT"`
	ServiceName string  `env:"OTEL_SERVICE_NAME"`
	SampleRatio float64 `env:"OTEL_SAMPLE_RATIO"`
}

// Load 从环境变量加载配置并校验。
//
// 返回的错误会列出**所有**缺失/非法项，而不是只报第一个——
// 部署时一次改完比反复重启试错快。
func Load() (*Config, error) {
	var problems []string

	get := func(key, def string) string {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
		return def
	}
	require := func(key string) string {
		v := strings.TrimSpace(os.Getenv(key))
		if v == "" {
			problems = append(problems, key+" 未设置")
		}
		return v
	}
	getInt := func(key string, def int) int {
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			return def
		}
		n, err := strconv.Atoi(raw)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s 不是整数: %q", key, raw))
			return def
		}
		return n
	}
	getDur := func(key string, def time.Duration) time.Duration {
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			return def
		}
		d, err := time.ParseDuration(raw)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s 不是合法时长（如 15s/5m）: %q", key, raw))
			return def
		}
		return d
	}
	getFloat := func(key string, def float64) float64 {
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			return def
		}
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s 不是小数: %q", key, raw))
			return def
		}
		return f
	}

	const envProd = "prod"

	cfg := &Config{
		Env:      get("APP_ENV", "local"),
		LogLevel: get("LOG_LEVEL", "info"),
		HTTP: HTTPConfig{
			Addr:            get("HTTP_ADDR", ":8080"),
			ReadTimeout:     getDur("HTTP_READ_TIMEOUT", 15*time.Second),
			WriteTimeout:    getDur("HTTP_WRITE_TIMEOUT", 30*time.Second),
			ShutdownTimeout: getDur("HTTP_SHUTDOWN_TIMEOUT", 20*time.Second),
		},
		DB: DBConfig{
			Host:            require("DB_HOST"),
			Port:            getInt("DB_PORT", 3306),
			User:            require("DB_USER"),
			Password:        require("DB_PASSWORD"),
			Name:            require("DB_NAME"),
			MaxOpenConns:    getInt("DB_MAX_OPEN_CONNS", 25),
			MaxIdleConns:    getInt("DB_MAX_IDLE_CONNS", 25),
			ConnMaxLifetime: getDur("DB_CONN_MAX_LIFETIME", 5*time.Minute),
		},
		Redis: RedisConfig{
			Addr:     require("REDIS_ADDR"),
			Password: get("REDIS_PASSWORD", ""), // 允许空（本地无密码）
			DB:       getInt("REDIS_DB", 0),
		},
		JWT: JWTConfig{
			Secret:     require("JWT_SECRET"),
			Issuer:     get("JWT_ISSUER", "caiwu"),
			AccessTTL:  getDur("JWT_ACCESS_TTL", 15*time.Minute),
			RefreshTTL: getDur("JWT_REFRESH_TTL", 7*24*time.Hour),
		},
		OTel: OTelConfig{
			Endpoint:    get("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
			ServiceName: get("OTEL_SERVICE_NAME", "caiwu-api"),
			SampleRatio: getFloat("OTEL_SAMPLE_RATIO", 0.1),
		},
	}

	// 语义校验（不只是「非空」）
	switch cfg.Env {
	case "local", "staging", envProd:
	default:
		problems = append(problems, fmt.Sprintf("APP_ENV 必须是 local/staging/prod，当前 %q", cfg.Env))
	}
	switch cfg.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		problems = append(problems, fmt.Sprintf("LOG_LEVEL 必须是 debug/info/warn/error，当前 %q", cfg.LogLevel))
	}
	// 密钥强度：prod 下 JWT_SECRET 至少 32 字节
	if cfg.Env == envProd && len(cfg.JWT.Secret) < 32 {
		problems = append(problems, "prod 环境 JWT_SECRET 长度必须 ≥32 字节")
	}
	// prod 的吊销列表依赖 Redis（多实例必须共享 jti 吊销状态），
	// 地址不可解析时必须在**配置阶段**失败：等到鉴权装配才发现，
	// 运维看到的是「authz 装配失败」，容易误判成代码漏了 Revoker。
	if cfg.Env == envProd {
		if host, port, err := net.SplitHostPort(cfg.Redis.Addr); err != nil || host == "" {
			problems = append(problems, fmt.Sprintf("prod 环境 REDIS_ADDR 必须是 host:port，当前 %q", cfg.Redis.Addr))
		} else if n, perr := strconv.Atoi(port); perr != nil || n <= 0 || n > 65535 {
			problems = append(problems, fmt.Sprintf("prod 环境 REDIS_ADDR 端口非法: %q", cfg.Redis.Addr))
		}
	}
	if cfg.JWT.AccessTTL >= cfg.JWT.RefreshTTL {
		problems = append(problems, "JWT_ACCESS_TTL 必须小于 JWT_REFRESH_TTL")
	}
	if cfg.DB.MaxOpenConns < cfg.DB.MaxIdleConns {
		problems = append(problems, "DB_MAX_OPEN_CONNS 不得小于 DB_MAX_IDLE_CONNS")
	}
	if cfg.OTel.SampleRatio < 0 || cfg.OTel.SampleRatio > 1 {
		problems = append(problems, fmt.Sprintf("OTEL_SAMPLE_RATIO 必须在 0..1，当前 %v", cfg.OTel.SampleRatio))
	}

	if len(problems) > 0 {
		return nil, fmt.Errorf("配置校验失败（%d 项）：\n  - %s",
			len(problems), strings.Join(problems, "\n  - "))
	}
	return cfg, nil
}

// String 实现脱敏输出。**任何密钥字段都不得裸露**。
//
// 用于启动日志：slog.Info("config loaded", "config", cfg)。
func (c *Config) String() string {
	return fmt.Sprintf(
		"Config{env:%s log:%s http:%s db:%s@%s:%d/%s redis:%s jwt.access:%s jwt.refresh:%s otel:%s}",
		c.Env, c.LogLevel, c.HTTP.Addr,
		c.DB.User, c.DB.Host, c.DB.Port, c.DB.Name,
		c.Redis.Addr,
		c.JWT.AccessTTL, c.JWT.RefreshTTL,
		orNone(c.OTel.Endpoint),
	)
}

func orNone(s string) string {
	if s == "" {
		return "(disabled)"
	}
	return s
}
