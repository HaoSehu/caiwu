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
	"net/url"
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
	Crypto   CryptoConfig
	Proxy    ProxyConfig
	OTel     OTelConfig
	Site     SiteConfig
	Media    MediaConfig
	Payment  PaymentConfig
}

// PaymentConfig 是第三方支付网关配置（支付宝 / 微信）。
//
// # 为什么缺失时不 require
//
// 未配置时装配层构造 `UnconfiguredCallbackVerifier`：回调一律 5xx（fail-closed），
// 但余额支付、账单查询等其余能力照常工作。把支付密钥变成 API 进程的必填项，
// 会让不接第三方支付的部署也无法启动。
//
// # 生产环境拒绝「误配」
//
// 只配了 app_id、没配公钥这类**半配置**比完全不配更危险：启动能过，回调却
// 永远验签失败，现场表现为「网关一直重试」。因此 prod 下任一渠道出现任何字段
// 就必须配齐验签所需字段，否则启动失败（见 paymentConfigProblems）。
type PaymentConfig struct {
	// AlipayAppID 是支付宝开放平台应用 ID。
	AlipayAppID string `env:"PAYMENT_ALIPAY_APP_ID"`
	// AlipayPrivateKey 是应用私钥（PEM 或裸 base64），用于下单签名（W1-5）。
	AlipayPrivateKey string `env:"PAYMENT_ALIPAY_PRIVATE_KEY"`
	// AlipayPublicKey 是支付宝公钥（PEM 或裸 base64），用于回调验签。
	AlipayPublicKey string `env:"PAYMENT_ALIPAY_PUBLIC_KEY"`

	// WechatMchID 是微信支付商户号。
	WechatMchID string `env:"PAYMENT_WECHAT_MCH_ID"`
	// WechatAPIv3Key 是 APIv3 密钥（32 字节），用于 AES-256-GCM 解密回调 resource。
	WechatAPIv3Key string `env:"PAYMENT_WECHAT_API_V3_KEY"`
	// WechatSerialNo 是商户 API 证书序列号（下单签名用）。
	WechatSerialNo string `env:"PAYMENT_WECHAT_SERIAL_NO"`
	// WechatPrivateKey 是商户 API 私钥（PEM 或裸 base64），用于下单签名（W1-5）。
	WechatPrivateKey string `env:"PAYMENT_WECHAT_PRIVATE_KEY"`
	// WechatPlatformCert 是微信支付平台证书（PEM），用于回调验签。
	WechatPlatformCert string `env:"PAYMENT_WECHAT_PLATFORM_CERT"`

	// CallbackBaseURL 是对外可访问的回调根地址（如 `https://api.example.com`），
	// 拼接为 `<base>/api/v1/client/webhooks/payments/{gateway}` 后交给网关。
	CallbackBaseURL string `env:"PAYMENT_CALLBACK_BASE_URL"`
}

// AlipayVerifierConfigured 报告支付宝验签所需的最小配置是否齐备。
func (p PaymentConfig) AlipayVerifierConfigured() bool {
	return strings.TrimSpace(p.AlipayPublicKey) != ""
}

// WechatVerifierConfigured 报告微信验签与解密所需的最小配置是否齐备。
func (p PaymentConfig) WechatVerifierConfigured() bool {
	return strings.TrimSpace(p.WechatAPIv3Key) != "" &&
		strings.TrimSpace(p.WechatPlatformCert) != ""
}

// AlipayAny 报告是否出现了任何支付宝配置（用于识别半配置）。
func (p PaymentConfig) AlipayAny() bool {
	return p.AlipayAppID != "" || p.AlipayPrivateKey != "" || p.AlipayPublicKey != ""
}

// WechatAny 报告是否出现了任何微信配置（用于识别半配置）。
func (p PaymentConfig) WechatAny() bool {
	return p.WechatMchID != "" || p.WechatAPIv3Key != "" || p.WechatSerialNo != "" ||
		p.WechatPrivateKey != "" || p.WechatPlatformCert != ""
}

// SiteConfig 是「对外的站点地址」配置。
//
// # 为什么需要它
//
// 推荐概览的 `invite_url` 必须是**可直接点击的绝对 URL**（openapi 声明
// `format: uri`）。后端无从推断站点根地址：请求的 Host 头可被伪造
// （Host 注入会把邀请链接指向攻击者域名），反代部署下真实域名也不在
// `RemoteAddr` 里。因此必须由配置显式给出。
//
// 旧系统对应 `PublicUrl::website()`（`app.frontend_url`），同样要求
// 「无路径、无账号信息的 HTTP(S) 根地址」。
//
// # 为什么不是必填
//
// 未配置时本域**降级**为 `invite_url` 输出空串（前端隐藏「复制邀请链接」），
// 而不是编造一个域名或从 Host 头推断——后者是开放重定向/钓鱼链接的入口。
// 需要邀请链接的部署在 env 里显式配置即可。
type SiteConfig struct {
	// FrontendURL 会员端站点根地址（如 `https://www.example.com`）。
	//
	// 语义约束（LoadFor 启动期校验）：必须是 http/https 的**根地址**——
	// 不带路径、查询串、片段或 userinfo。带路径的地址拼 `/register?ref=`
	// 会得到 `https://x.com/app/register?ref=` 这类能通过但指向错误页面的链接。
	FrontendURL string `env:"FRONTEND_URL"`
}

// MediaConfig 是媒体文件的本地存储配置。
//
// # 为什么需要它
//
// 两个上传端点（工单图片、管理端媒体）需要知道「把文件写到哪」和
// 「对外 URL 前缀是什么」。这两者不能从请求推断：反代部署下真实域名不在
// `RemoteAddr` 里，Host 头可被伪造（会把 URL 指向攻击者域名）。
//
// # 单实例限制
//
// 本地盘实现只适合单实例部署：多实例时用户可能被路由到没有该文件的实例。
// 多实例应把 `MediaRoot` 指向共享挂载，或改用 S3 兼容实现（接口相同）。
type MediaConfig struct {
	// Root 是落盘根目录（相对路径按进程工作目录解析）。
	Root string `env:"MEDIA_ROOT"`
	// RelayURL 是 VNC relay 的公网 WebSocket 地址（ws:// 或 wss://）。
	//
	// 空 = 未部署 relay，`GET /client/vnc_tickets/{ticket}` 不挂载。
	// 若非空但不是 ws(s):// 地址，构造失败并记 WARN——拼错的地址会让
	// 前端「连上了但一直转圈」，故障现场离配置项很远。
	RelayURL string `env:"VNC_RELAY_URL"`
	// WebhookSecret 是实名回调的 HMAC 共享密钥。
	//
	// 空 = 未接入验签，`POST /client/webhooks/verification` 以 501 拒绝
	// （而不是 404：服务商需要能区分「路径错」与「能力没做」）。
	WebhookSecret string `env:"WEBHOOK_HMAC_SECRET"`
	// WebhookSignatureHeader 是承载签名的请求头名（默认 `X-Signature`）。
	WebhookSignatureHeader string `env:"WEBHOOK_SIGNATURE_HEADER"`
	// WebhookSignatureEncoding 是签名编码：hex（默认）或 base64。
	WebhookSignatureEncoding string `env:"WEBHOOK_SIGNATURE_ENCODING"`
	// WebhookTimestampHeader 是可选的签名时间戳头名；为空表示服务商不提供。
	WebhookTimestampHeader string `env:"WEBHOOK_TIMESTAMP_HEADER"`
	// SmsGatewayURL 是短信上游网关的发送端点。
	//
	// 空 = 未配置，`POST /client/sms/test_sends` 返回 501「能力未接入」。
	SmsGatewayURL string `env:"SMS_GATEWAY_URL"`
	// SmsGatewayToken 是网关鉴权令牌（可选）。
	SmsGatewayToken string `env:"SMS_GATEWAY_TOKEN"`
	// BaseURL 是 `url` 列的前缀，如 `https://example.com/uploads`。
	//
	// 为空时降级：上传仍成功，但 `url` 是站内绝对路径（`/uploads/...`），
	// 由前端按当前站点拼接。这比编造一个域名安全。
	BaseURL string `env:"MEDIA_BASE_URL"`

	// ── SMTP（邮件验证码 / 通知）──
	//
	// SMTPHost 为空 = 邮件渠道未接入：`POST /client/auth/codes/email`
	// 与 email 用途的验证码链路以「未接入」拒绝，短信渠道不受影响。
	SMTPHost string `env:"SMTP_HOST"`
	// SMTPPort 是端口（587 = STARTTLS，465 = 隐式 TLS，25 = 明文）。
	SMTPPort int `env:"SMTP_PORT"`
	// SMTPUser / SMTPPassword 是 PLAIN 认证凭据（为空则不做认证）。
	SMTPUser     string `env:"SMTP_USER"`
	SMTPPassword string `env:"SMTP_PASSWORD"`
	// SMTPFrom 是发件人地址（`发件人名 <addr@example.com>` 或裸地址）。
	SMTPFrom string `env:"SMTP_FROM"`
	// SMTPTLS 决定是否启用 TLS：starttls（默认，587）/ implicit（465）/ none。
	//
	// 默认 starttls. 用 none 会把凭据与验证码明文发到网络上，
	// 因此 prod 下为 none 时启动会告警。
	SMTPTLS string `env:"SMTP_TLS"`
}

// CryptoConfig 是历史数据的解密配置。
//
// # 为什么 Go 侧需要 Laravel 的 APP_KEY
//
// `identity_api_keys.secret_ciphertext` 是旧 Laravel `Crypt::encryptString`
// 的产物（AES-256-CBC + HMAC）。开放 API 要验签就必须先解密，
// 所以 Go 进程需要同一把 APP_KEY。
//
// # 与「密钥只从环境变量读取」的关系
//
// 这里不做任何「找不到就用默认值」的兜底：没配就是没配，
// 开放 API 路由在装配期直接不挂载（而不是运行期才发现解不开）。
type CryptoConfig struct {
	// AppKey 是 Laravel 的 APP_KEY，形如 `base64:xxxx`（也接受无前缀的纯 base64）。
	AppKey string `env:"APP_KEY"`
	// PreviousKeys 是密钥轮换前的旧 APP_KEY（逗号分隔）。
	// 轮换后库里的旧密文仍需能解开，否则老密钥会「突然全部失效」。
	PreviousKeys []string `env:"APP_PREVIOUS_KEYS"`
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

	// APP_ENV 对**鉴权角色**必须显式声明，其余角色可缺省为 local。
	//
	// # 为什么 API 角色不能默认 local
	//
	// 默认 local 会让「生产部署漏写一行 APP_ENV」静默降级：
	//   - prod 强校验（JWT_SECRET ≥32、REDIS_ADDR 必须是 host:port）全部跳过；
	//   - `newRevoker` 以 `Env == prod` 判定是否必须接 Redis，于是吊销列表
	//     退回进程内实现 —— 多实例下「禁用用户 / 改密码即下线」整体失效，
	//     且**没有任何报错**，只有一行 WARN。
	//
	// 这是典型的「少写一个环境变量就静默削弱安全能力」，唯一可靠的处理是
	// 让 API 角色启动失败。local 开发者只需在 .env 里写 APP_ENV=local。
	//
	// # 为什么不要求所有角色
	//
	// scheduler / vnc-relay / worker 不参与 JWT 鉴权，env 分支对它们没有
	// 安全语义。对它们强制声明只会让部署多一处无意义的必填项。
	cfgEnv := get("APP_ENV", "local")

	cfg := &Config{
		Env:      cfgEnv,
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
		Crypto: CryptoConfig{
			// **不 require**：只有开放 API 需要它。没配时该组路由不挂载，
			// 其余端点照常工作——把 APP_KEY 变成 api 进程的必填项会让
			// 不涉及开放 API 的部署（如纯管理端）也要持有旧 Laravel 的密钥。
			AppKey:       get("APP_KEY", ""),
			PreviousKeys: splitCSV(get("APP_PREVIOUS_KEYS", "")),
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
		Media: MediaConfig{
			// 默认写到进程工作目录下的 storage/media：开箱可用，
			// 且不会因为漏配而让上传端点整组不可用。
			Root:                     get("MEDIA_ROOT", "storage/media"),
			BaseURL:                  get("MEDIA_BASE_URL", ""),
			RelayURL:                 get("VNC_RELAY_URL", ""),
			WebhookSecret:            get("WEBHOOK_HMAC_SECRET", ""),
			WebhookSignatureHeader:   get("WEBHOOK_SIGNATURE_HEADER", "X-Signature"),
			WebhookSignatureEncoding: get("WEBHOOK_SIGNATURE_ENCODING", "hex"),
			WebhookTimestampHeader:   get("WEBHOOK_TIMESTAMP_HEADER", ""),
			SmsGatewayURL:            get("SMS_GATEWAY_URL", ""),
			SmsGatewayToken:          get("SMS_GATEWAY_TOKEN", ""),
			SMTPHost:                 get("SMTP_HOST", ""),
			SMTPPort:                 getInt("SMTP_PORT", 587),
			SMTPUser:                 get("SMTP_USER", ""),
			SMTPPassword:             get("SMTP_PASSWORD", ""),
			SMTPFrom:                 get("SMTP_FROM", ""),
			SMTPTLS:                  get("SMTP_TLS", "starttls"),
		},
		Site: SiteConfig{
			// 不 require：未配置时推荐概览的 invite_url 输出空串（见 SiteConfig）。
			FrontendURL: get("FRONTEND_URL", ""),
		},
		Payment: PaymentConfig{
			AlipayAppID:        get("PAYMENT_ALIPAY_APP_ID", ""),
			AlipayPrivateKey:   get("PAYMENT_ALIPAY_PRIVATE_KEY", ""),
			AlipayPublicKey:    get("PAYMENT_ALIPAY_PUBLIC_KEY", ""),
			WechatMchID:        get("PAYMENT_WECHAT_MCH_ID", ""),
			WechatAPIv3Key:     get("PAYMENT_WECHAT_API_V3_KEY", ""),
			WechatSerialNo:     get("PAYMENT_WECHAT_SERIAL_NO", ""),
			WechatPrivateKey:   get("PAYMENT_WECHAT_PRIVATE_KEY", ""),
			WechatPlatformCert: get("PAYMENT_WECHAT_PLATFORM_CERT", ""),
			CallbackBaseURL:    get("PAYMENT_CALLBACK_BASE_URL", ""),
		},
	}

	// 语义校验（不只是「非空」）
	switch cfg.Env {
	case "local", "staging", envProd:
	default:
		problems = append(problems, fmt.Sprintf("APP_ENV 必须是 local/staging/prod，当前 %q", cfg.Env))
	}
	// API 角色的 APP_ENV 必须**显式**给出（见上方 cfgEnv 的注释）。
	// 用 problems 累积而不是提前 return：这样它与其它必填项一起报出，
	// 运维一次就能看到全部缺口，而不是修一个再重启发现下一个。
	if role.needsJWT() && strings.TrimSpace(get("APP_ENV", "")) == "" {
		problems = append(problems, "API 角色必须显式设置 APP_ENV（local/staging/prod）；"+
			"缺省为 local 会让生产漏配时静默跳过 JWT 强度与 Redis 强制校验，"+
			"导致吊销列表退回进程内、禁用账号在其它实例不生效")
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
	// SMTP_TLS 的取值必须合法；prod 下不允许 none（凭据与验证码会明文上网）。
	switch strings.ToLower(strings.TrimSpace(cfg.Media.SMTPTLS)) {
	case "starttls", "implicit", "none":
	default:
		problems = append(problems, fmt.Sprintf(
			"SMTP_TLS 必须是 starttls/implicit/none，当前 %q", cfg.Media.SMTPTLS))
	}
	if cfg.Env == envProd && strings.TrimSpace(cfg.Media.SMTPHost) != "" &&
		strings.ToLower(strings.TrimSpace(cfg.Media.SMTPTLS)) == "none" {
		problems = append(problems, "prod 环境 SMTP_TLS 不能为 none（邮箱验证码与 SMTP 凭据会明文传输）")
	}

	// FRONTEND_URL 必须是 http(s) 根地址（见 SiteConfig 的语义约束）。
	// 校验而不是放过：带路径/查询串/账号信息的地址会拼出错误或可被
	// 劫持的邀请链接，而这类问题只在用户点开链接时才暴露。
	if p := validateFrontendURL(cfg.Site.FrontendURL); p != "" {
		problems = append(problems, p)
	}

	// 支付网关配置：prod 拒绝半配置；APIv3 密钥长度与回调地址在所有环境校验。
	problems = append(problems, paymentConfigProblems(cfg.Env, cfg.Payment)...)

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

// validateFrontendURL 校验站点根地址的语义约束。
//
// 空串合法（未配置 → 邀请链接降级为空串）。非空时必须满足：
//
//	① 可解析且 scheme 是 http / https（禁 file: / javascript: 之类）
//	② 有 host（`https:///path` 之类会被解析成空 host）
//	③ 无 userinfo（`https://user:pass@host` 会把凭据写进每个邀请链接）
//	④ 无路径 / 查询串 / 片段（拼 `/register?ref=` 后必须仍是正确页面）
//
// 返回空串表示通过，否则返回可直接进 problems 的中文错误。
func validateFrontendURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Sprintf("FRONTEND_URL 无法解析: %q", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Sprintf("FRONTEND_URL 的 scheme 必须是 http/https，当前 %q", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Sprintf("FRONTEND_URL 缺少主机名: %q", raw)
	}
	if u.User != nil {
		return "FRONTEND_URL 不得包含账号信息（user:pass@）"
	}
	// Path 为 "" 或 "/" 都算根地址；其它值（含末尾多余段）一律拒绝。
	if u.Path != "" && u.Path != "/" {
		return fmt.Sprintf("FRONTEND_URL 必须是根地址，不得带路径: %q", u.Path)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "FRONTEND_URL 不得带查询串或片段"
	}
	return ""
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

// paymentConfigProblems 校验支付网关配置。
//
// 规则：
//   - APIv3 密钥一旦出现就必须是 32 字节（AES-256-GCM 的硬约束）；
//   - 回调根地址一旦出现就必须是 http(s) 根地址；
//   - prod 下不允许「半配置」：任一渠道出现任何字段，就必须配齐该渠道的
//     验签必需字段。半配置的现场表现是「网关一直重试、日志里全是验签失败」，
//     比起完全不配（回调 5xx 且有明确 reason）更难排查。
func paymentConfigProblems(env string, p PaymentConfig) []string {
	const envProd = "prod"
	var problems []string

	if k := strings.TrimSpace(p.WechatAPIv3Key); k != "" && len(k) != 32 {
		problems = append(problems, fmt.Sprintf(
			"PAYMENT_WECHAT_API_V3_KEY 必须是 32 字节（AES-256-GCM 密钥），当前 %d 字节", len(k)))
	}
	if raw := strings.TrimSpace(p.CallbackBaseURL); raw != "" {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			problems = append(problems, fmt.Sprintf(
				"PAYMENT_CALLBACK_BASE_URL 必须是 http(s) 根地址，当前 %q", raw))
		} else if u.Path != "" && u.Path != "/" {
			problems = append(problems, fmt.Sprintf(
				"PAYMENT_CALLBACK_BASE_URL 不得带路径（回调路径由服务端拼接），当前 %q", u.Path))
		}
	}
	if env != envProd {
		return problems
	}

	if p.AlipayAny() {
		var missing []string
		if strings.TrimSpace(p.AlipayAppID) == "" {
			missing = append(missing, "PAYMENT_ALIPAY_APP_ID")
		}
		if strings.TrimSpace(p.AlipayPublicKey) == "" {
			missing = append(missing, "PAYMENT_ALIPAY_PUBLIC_KEY")
		}
		// 私钥是**下单签名**的必要材料。缺它时进程能启动、回调也能验签，
		// 但每一笔下单都会在签名处失败——上线后才发现的典型形态。
		// 因此「出现了支付宝配置」就把私钥一并纳入必填，与验签口径合并。
		if strings.TrimSpace(p.AlipayPrivateKey) == "" {
			missing = append(missing, "PAYMENT_ALIPAY_PRIVATE_KEY")
		}
		if len(missing) > 0 {
			problems = append(problems, "prod 环境支付宝支付半配置，缺 "+strings.Join(missing, ", "))
		}
	}
	if p.WechatAny() {
		var missing []string
		if strings.TrimSpace(p.WechatMchID) == "" {
			missing = append(missing, "PAYMENT_WECHAT_MCH_ID")
		}
		if strings.TrimSpace(p.WechatAPIv3Key) == "" {
			missing = append(missing, "PAYMENT_WECHAT_API_V3_KEY")
		}
		if strings.TrimSpace(p.WechatPlatformCert) == "" {
			missing = append(missing, "PAYMENT_WECHAT_PLATFORM_CERT")
		}
		if len(missing) > 0 {
			problems = append(problems, "prod 环境微信支付半配置，缺 "+strings.Join(missing, ", "))
		}
	}
	return problems
}
