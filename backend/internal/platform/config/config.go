// Package config 加载并校验运行配置。
//
// 设计依据：《重构任务文档》第二节「环境变量 + 结构化 config 包（env 标签 + 启动校验，缺项即失败退出）」
//
// 硬规则：
//   - 只从环境变量读取，不读配置文件（同一镜像跨环境复用；P2 要求）
//   - 缺必填项 → 启动时 **失败退出**，不允许运行在降级配置上
//   - 必填项**按进程角色**区分（Role）：worker 不该被迫配 DB_PASSWORD，
//     vnc-relay 不该被迫配 JWT_SECRET——那是把密钥暴露面借「统一校验」放大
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
	Proxy    ProxyConfig
	OTel     OTelConfig
}

// HTTPConfig 是 HTTP 服务配置。
type HTTPConfig struct {
	Addr string `env:"HTTP_ADDR"`
	// ReadHeaderTimeout 只覆盖「读完请求头」这一段：慢速攻击（slowloris）
	// 卡在这一步，不设上限会让 goroutine 与连接被无限期占用。
	ReadHeaderTimeout time.Duration `env:"HTTP_READ_HEADER_TIMEOUT"`
	ReadTimeout       time.Duration `env:"HTTP_READ_TIMEOUT"`
	WriteTimeout      time.Duration `env:"HTTP_WRITE_TIMEOUT"`
	// IdleTimeout 限制 keep-alive 空闲连接的存活时间：
	// 不设则沿用 ReadTimeout，长连接会长期占着 fd 与 goroutine。
	IdleTimeout     time.Duration `env:"HTTP_IDLE_TIMEOUT"`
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
//
// multiStatements=true：golang-migrate 的多语句迁移文件（一个 .up.sql 里
// 多条 DDL）需要它，否则第二条语句就报语法错误。**只给迁移用**——
// 业务连接池走 db.buildDSN（multiStatements=false），避免扩大注入面。
func (c *DBConfig) DSN() string {
	return fmt.Sprintf(
		"%s:%s@tcp(%s:%d)/%s?charset=utf8mb4&parseTime=true&loc=UTC&multiStatements=true",
		c.User, c.Password, c.Host, c.Port, c.Name,
	)
}

// ProxyConfig 是「可信反向代理」配置。
//
// 为什么需要：部署架构里 Go 只监听 127.0.0.1，前面是 nginx。此时
// `RemoteAddr` 恒为 127.0.0.1，审计里的登录 IP 全是回环地址，取证失效。
// 但若无条件采信 `X-Forwarded-For`，攻击者直接填一个假 IP 就能污染审计。
//
// 折中：**只有当连接对端在可信代理列表内**时才采信转发头，且取
// 最右侧的非可信地址（右侧是最近的代理追加的，左侧是客户端可伪造的）。
type ProxyConfig struct {
	// TrustedCIDRs 是可信代理的网段（逗号分隔，如 127.0.0.1/32,::1/128）。
	// 空 = 不信任任何代理（默认），此时只用 RemoteAddr。
	TrustedProxies []string `env:"TRUSTED_PROXIES"`
	// ClientIPHeader 是承载真实客户端 IP 的头（默认 X-Real-IP）。
	// nginx 侧必须用 `$remote_addr` 覆盖写，不能用 `$proxy_add_x_forwarded_for`。
	ClientIPHeader string `env:"CLIENT_IP_HEADER"`
}

// TrustedNets 把 TrustedProxies 解析为网段列表。
//
// Load 已逐条校验过 CIDR，这里的错误理论上不可达；仍返回 error 而不是
// 静默跳过——装配层宁可启动失败，也不要偷偷退化成「不信任任何代理」，
// 那会让审计 IP 悄悄变回 127.0.0.1 而没有任何提示。
func (p *ProxyConfig) TrustedNets() ([]*net.IPNet, error) {
	if len(p.TrustedProxies) == 0 {
		return nil, nil
	}
	nets := make([]*net.IPNet, 0, len(p.TrustedProxies))
	for _, c := range p.TrustedProxies {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			return nil, fmt.Errorf("TRUSTED_PROXIES 含非法 CIDR %q: %w", c, err)
		}
		nets = append(nets, n)
	}
	return nets, nil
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

// Load 从环境变量加载 API 进程的配置并校验。
//
// 返回的错误会列出**所有**缺失/非法项，而不是只报第一个——
// 部署时一次改完比反复重启试错快。
func Load() (*Config, error) {
	return LoadFor(RoleAPI)
}

// Role 表示进程角色。
//
// 为什么需要区分：四个常驻进程共用同一个 config 包，但**依赖不同**——
// worker 要 Redis（Asynq）不需要 MySQL，vnc-relay 两者都不需要。
// 若一律按 api 的必填集校验，worker/scheduler/vnc-relay 的 env 文件
// 就必须塞入它们永远用不到的 DB_PASSWORD / JWT_SECRET，漏写即启动失败，
// 运维只能复制 api.env，密钥的暴露面被无谓放大。
type Role string

const (
	RoleAPI       Role = "api"
	RoleWorker    Role = "worker"
	RoleScheduler Role = "scheduler"
	RoleVNCRelay  Role = "vnc-relay"
	RoleETL       Role = "etl"
)

// needsDB 报告该角色是否必须连 MySQL。
//
// 目前只有 api（业务读写）与 etl（迁移/归档/对账）需要。
// scheduler / worker 的队列处理器落地后若访问数据库，届时把这里改成 true，
// 而不是让它们整体继承 api 的必填集——那会强迫每个进程复制全部密钥。
func (r Role) needsDB() bool {
	switch r {
	case RoleAPI, RoleETL:
		return true
	case RoleWorker, RoleScheduler, RoleVNCRelay:
		return false
	default:
		// 未知角色：保守地不要求 DB（真正需要的那一天，它会在连接时报错而不是启动时
		// 报「缺 DB_HOST」）——但这种情况不应发生，注释此处便于定位。
		return false
	}
}

// needsRedis 报告该角色是否必须连 Redis。
//
// worker 走 Asynq，任何环境都必需；api 只有 prod 才必需
// （prod 的令牌吊销必须落 Redis，见下方校验）；其余角色当前不用。
func (r Role) needsRedis() bool {
	return r == RoleWorker
}

// needsJWT 报告该角色是否必须配置 JWT。
func (r Role) needsJWT() bool {
	return r == RoleAPI
}

// LoadFor 按进程角色加载配置。
func LoadFor(role Role) (*Config, error) {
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

	// 必填项按角色区分：见 Role 的注释。
	// 不该本角色用的依赖用 get（带默认空）而不是 require，避免「配了但没用」被误报。
	requireIf := func(roleNeeds bool, key string) string {
		if roleNeeds {
			return require(key)
		}
		return get(key, "")
	}

	cfg := &Config{
		Env:      get("APP_ENV", "local"),
		LogLevel: get("LOG_LEVEL", "info"),
		HTTP: HTTPConfig{
			// 默认只监听回环：部署架构是 nginx(443) → 127.0.0.1:8080。
			// 默认 0.0.0.0 会让 env 文件漏写 HTTP_ADDR 时把 /metrics、
			// /readyz 与全部 API 直接暴露到公网网卡，绕过 TLS 与限流。
			// 需要对外监听时显式写 HTTP_ADDR=0.0.0.0:8080，让暴露成为主动选择。
			Addr:              get("HTTP_ADDR", "127.0.0.1:8080"),
			ReadHeaderTimeout: getDur("HTTP_READ_HEADER_TIMEOUT", 5*time.Second),
			ReadTimeout:       getDur("HTTP_READ_TIMEOUT", 15*time.Second),
			WriteTimeout:      getDur("HTTP_WRITE_TIMEOUT", 30*time.Second),
			IdleTimeout:       getDur("HTTP_IDLE_TIMEOUT", 60*time.Second),
			ShutdownTimeout:   getDur("HTTP_SHUTDOWN_TIMEOUT", 20*time.Second),
		},
		DB: DBConfig{
			Host:            requireIf(role.needsDB(), "DB_HOST"),
			Port:            getInt("DB_PORT", 3306),
			User:            requireIf(role.needsDB(), "DB_USER"),
			Password:        requireIf(role.needsDB(), "DB_PASSWORD"),
			Name:            requireIf(role.needsDB(), "DB_NAME"),
			MaxOpenConns:    getInt("DB_MAX_OPEN_CONNS", 25),
			MaxIdleConns:    getInt("DB_MAX_IDLE_CONNS", 25),
			ConnMaxLifetime: getDur("DB_CONN_MAX_LIFETIME", 5*time.Minute),
		},
		Redis: RedisConfig{
			// worker 走 Asynq，Redis 是硬依赖；api 只在 prod 需要（吊销列表）；
			// scheduler / vnc-relay 当前不用 Redis。
			Addr:     requireIf(role.needsRedis(), "REDIS_ADDR"),
			Password: get("REDIS_PASSWORD", ""), // 允许空（本地无密码）
			DB:       getInt("REDIS_DB", 0),
		},
		JWT: JWTConfig{
			// worker/scheduler/etl 不验令牌，不要求 JWT_SECRET。
			Secret:     requireIf(role.needsJWT(), "JWT_SECRET"),
			Issuer:     get("JWT_ISSUER", "caiwu"),
			AccessTTL:  getDur("JWT_ACCESS_TTL", 15*time.Minute),
			RefreshTTL: getDur("JWT_REFRESH_TTL", 7*24*time.Hour),
		},
		Proxy: ProxyConfig{
			TrustedProxies: splitCSV(get("TRUSTED_PROXIES", "")),
			ClientIPHeader: get("CLIENT_IP_HEADER", "X-Real-IP"),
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
	if role.needsJWT() && cfg.Env == envProd && len(cfg.JWT.Secret) < 32 {
		problems = append(problems, "prod 环境 JWT_SECRET 长度必须 ≥32 字节")
	}
	// prod 的吊销列表依赖 Redis（多实例必须共享 jti 吊销状态），
	// 地址不可解析时必须在**配置阶段**失败：等到鉴权装配才发现，
	// 运维看到的是「authz 装配失败」，容易误判成代码漏了 Revoker。
	//
	// 只在 api 强校验：其他角色不用 Redis，配了也不该因格式被打回。
	if cfg.Env == envProd && role == RoleAPI {
		if host, port, err := net.SplitHostPort(cfg.Redis.Addr); err != nil || host == "" {
			problems = append(problems, fmt.Sprintf("prod 环境 REDIS_ADDR 必须是 host:port，当前 %q", cfg.Redis.Addr))
		} else if n, perr := strconv.Atoi(port); perr != nil || n <= 0 || n > 65535 {
			problems = append(problems, fmt.Sprintf("prod 环境 REDIS_ADDR 端口非法: %q", cfg.Redis.Addr))
		}
	}
	// 可信代理网段必须是合法 CIDR：写错一个字符会让「防伪造」静默失效
	// （解析失败的条目被忽略 = 不再采信任何转发头），必须在启动期报出来。
	for _, c := range cfg.Proxy.TrustedProxies {
		if _, _, err := net.ParseCIDR(c); err != nil {
			problems = append(problems, fmt.Sprintf("TRUSTED_PROXIES 含非法 CIDR: %q", c))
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
		"Config{env:%s log:%s http:%s db:%s@%s:%d/%s redis:%s jwt.access:%s jwt.refresh:%s proxy:%v otel:%s}",
		c.Env, c.LogLevel, c.HTTP.Addr,
		c.DB.User, c.DB.Host, c.DB.Port, c.DB.Name,
		orNone(c.Redis.Addr),
		c.JWT.AccessTTL, c.JWT.RefreshTTL,
		c.Proxy.TrustedProxies,
		orNone(c.OTel.Endpoint),
	)
}

func orNone(s string) string {
	if s == "" {
		return "(disabled)"
	}
	return s
}

// splitCSV 把逗号分隔的配置拆成去空白的切片（空串 → nil）。
func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}
