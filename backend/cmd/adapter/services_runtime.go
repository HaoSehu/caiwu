package adapter

// services 域的运行态桥接：把 provisioning 域的三张快照表适配成
// `services.RuntimeReader`（运行态 / 连接信息 / 指标）。
//
// # 与 catalog_runtime_bridge.go 的区别
//
// 那个桥接服务 catalog 的「电源状态 + 操作日志」（只取 status_key/text/synced_at），
// 本文件服务 services 域的三个端点，需要**更多列**（metrics_json、connection_json、
// ip/port/username 等）。两者都从 provisioning 取数，但**裁剪规则不同**：
//
//	| 用途 | 取哪些列 | 为什么 |
//	| --- | --- | --- |
//	| 电源状态 | status_key / status_text / synced_at | 前端只画一个徽标 |
//	| 指标 | metrics_json | 需要时序点 |
//	| 连接信息 | ip/hostname/port + connection_json 白名单键 + has_secret | 需要端点与凭据存在性 |
//
// 合并成一个方法会让「电源状态读到 metrics_json」这种无谓的数据搬运发生，
// 也让两者的脱敏边界纠缠在一起（连接信息是**唯一**接触凭据存在性的路径）。
//
// # 绝对红线
//
// `secret_encrypted` 是 cw1 信封密文。本文件**只把它换算成布尔**：
// 非 NULL 即 `HasPassword=true`。密文长度、前缀、是否能解开都不出本文件，
// 更不进返回值、日志或错误信息。
//
// `connection_json` 是业务明细（旧数据曾混入凭据旁路，见迁移注释），
// 因此**白名单取键**而不是整块透传：只读 public_ip / private_ip /
// internal_ip / ip / ssh_port / port / username 七个键。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/services"
)

// ServicesRuntimeRepo 实现 services.RuntimeReader。
type ServicesRuntimeRepo struct {
	repo *ProvisioningRepo
}

// NewServicesRuntimeRepo 构造。
//
// 复用 `ProvisioningRepo`：它已经做了 txScope 与可空列转换，
// 再造一份快照读取会让两套口径并存。
func NewServicesRuntimeRepo(repo *ProvisioningRepo) (*ServicesRuntimeRepo, error) {
	if repo == nil {
		return nil, errors.New("adapter: ProvisioningRepo 不能为 nil（services 运行态桥接装配缺失）")
	}
	return &ServicesRuntimeRepo{repo: repo}, nil
}

var _ services.RuntimeReader = (*ServicesRuntimeRepo)(nil)

// ReadRuntime 读运行态（status_key / status_text / metrics_json / synced_at）。
//
// 无快照返回 `(nil, nil)`：新开通服务在首次同步前就是如此，调用方渲染成 unknown。
func (r *ServicesRuntimeRepo) ReadRuntime(ctx context.Context, serviceID uint64) (*services.RuntimeInfo, error) {
	snap, err := r.repo.GetRuntimeSnapshot(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if snap == nil {
		return nil, nil
	}
	return &services.RuntimeInfo{
		StatusKey:   snap.StatusKey,
		StatusText:  snap.StatusText,
		MetricsJSON: snap.MetricsJSON,
		SyncedAt:    snap.SyncedAt,
	}, nil
}

// ReadConnection 读连接信息（白名单投影，密文只换算成布尔）。
//
// `connection_type` 固定 `default`：唯一键是 `(service_id, connection_type)`，
// 现有写入路径固定写 'default'（迁移注释），多连接扩展位尚未使用。
func (r *ServicesRuntimeRepo) ReadConnection(ctx context.Context, serviceID uint64) (*services.ConnectionInfo, error) {
	snap, err := r.repo.GetConnectionSnapshot(ctx, serviceID, connectionTypeDefault)
	if err != nil {
		// 「从未同步过」在 ProvisioningRepo 里被包装成 sql.ErrNoRows：
		// 按无快照处理（返回 nil, nil），而不是 500。
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if snap == nil {
		return nil, nil
	}

	info := &services.ConnectionInfo{
		// `has_password` **只看密文是否存在**，不看能否解密：
		// 解密在本域没有设施，而「有密文」与「能登录」是两件事——
		// 后者由用户实际尝试得知。谎称 false 会让用户以为该去重置密码。
		HasPassword: len(snap.SecretEncrypted) > 0,
	}

	// hostname 是「连接主机名」，不是「自定义主机名」：契约里 public_ip / private_ip
	// 才是 ip 字段，hostname 只能作为 IP 缺失时的兜底展示。这里**不**把它当 public_ip
	// ——那会让「没有公网 IP 的机器」看起来有一个。
	if snap.IPAddress != nil {
		ip := strings.TrimSpace(*snap.IPAddress)
		if ip != "" {
			info.PublicIP = &ip
		}
	}
	if snap.Port != nil && *snap.Port > 0 && *snap.Port <= 65535 {
		port := *snap.Port
		info.SSHPort = &port
	}

	// 从 connection_json 按白名单补：private_ip / username / ssh_port。
	// **private_ip 与 public_ip 都可能在 JSON 里**（旧数据把主机 IP 写进
	// connection_json.internal_ip），因此两边都读，JSON 优先（它更新）。
	applyConnectionJSON(info, snap.ConnectionJSON)
	return info, nil
}

// connectionTypeDefault 是现有写入路径固定的连接类型。
const connectionTypeDefault = "default"

// applyConnectionJSON 从 connection_json 按白名单补字段。
//
// 白名单而非整块解码到 struct 再全量赋值：旧数据里可能有多余键
// （含凭据旁路，见迁移注释），白名单是唯一能保证「多出来的键不会意外
// 被搬到响应里」的写法。
func applyConnectionJSON(info *services.ConnectionInfo, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var probe struct {
		PublicIP   *string `json:"public_ip"`
		PrivateIP  *string `json:"private_ip"`
		InternalIP *string `json:"internal_ip"`
		IP         *string `json:"ip"`
		SSHPort    *int64  `json:"ssh_port"`
		Port       *int64  `json:"port"`
		Username   *string `json:"username"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		// 坏 JSON 按「没有额外信息」处理：连接信息页仍能用快照列渲染，
		// 比整页 500 好。这条降级与 metrics 的处理刻意不同（那里报 500）——
		// 指标整页都来自 JSON，连接信息还有快照列兜底。
		return
	}

	if ip := firstNonBlank(probe.PublicIP, probe.IP); ip != nil {
		info.PublicIP = ip
	}
	if ip := firstNonBlank(probe.PrivateIP, probe.InternalIP); ip != nil {
		info.PrivateIP = ip
	}
	if info.SSHPort == nil {
		if p := firstValidPort(probe.SSHPort, probe.Port); p != nil {
			// 端口列是 INT UNSIGNED，快照列已给出 uint32；JSON 里是 int64，
			// 超范围的值按「未知」处理而不是回绕。
			if *p > 0 && *p <= 65535 {
				v := uint32(*p)
				info.SSHPort = &v
			}
		}
	}
	if info.Username == nil {
		if u := firstNonBlank(probe.Username); u != nil {
			info.Username = u
		}
	}
}

// firstNonBlank 返回第一个非空白的值（去空白后）。
func firstNonBlank(values ...*string) *string {
	for _, v := range values {
		if v == nil {
			continue
		}
		trimmed := strings.TrimSpace(*v)
		if trimmed != "" {
			out := trimmed
			return &out
		}
	}
	return nil
}

// firstValidPort 返回第一个正数端口。
func firstValidPort(values ...*int64) *int64 {
	for _, v := range values {
		if v == nil {
			continue
		}
		if *v > 0 {
			out := *v
			return &out
		}
	}
	return nil
}

// ── 商品定价读取 ───────────────────────────────────────────────────────

// ServicesPricingRepo 实现 services.ProductPricingReader（读 catalog_products）。
//
// 与 `CatalogPricerRepo`（实现 billing.ProductPricer）的区别：
// 那个只回答「某商品某周期的单价 + 单次购买快照」，本适配器要**全部周期**
// 的单价（续费报价要一次列出多周期选项）。两者都读同一张表，但返回形状不同，
// 强行合并会让续费报价只能多次调用 Price。
type ServicesPricingRepo struct {
	q *dbgen.Queries
}

// NewServicesPricingRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewServicesPricingRepo(db *sql.DB) (*ServicesPricingRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &ServicesPricingRepo{q: dbgen.New(db)}, nil
}

var _ services.ProductPricingReader = (*ServicesPricingRepo)(nil)

// ReadPricing 读商品全部周期的单价与下单快照。
//
// 商品不存在时返回 `(nil, nil)`：域层据此报「服务关联的商品不存在」——
// 那是数据异常（服务引用了一个已删商品），不是可重试的 500。
func (r *ServicesPricingRepo) ReadPricing(ctx context.Context, productID uint64) (*services.ProductPricing, error) {
	if r == nil || r.q == nil {
		return nil, errors.New("adapter: services 定价仓储未初始化（请用 NewServicesPricingRepo 构造）")
	}
	row, err := r.q.GetProductByID(ctx, productID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("adapter: 查询商品 %d 的定价失败: %w", productID, err)
	}
	pricing, err := parsePricingCents(row.Pricing)
	if err != nil {
		return nil, fmt.Errorf("adapter: 商品 %d 的定价配置无法解析: %w", productID, err)
	}
	snapshot, err := buildRenewalProductSnapshot(&row, pricing)
	if err != nil {
		return nil, err
	}
	return &services.ProductPricing{
		ProductID:    row.ID,
		Name:         row.Name,
		ProductType:  row.ProductType,
		PricingCents: pricing,
		Snapshot:     snapshot,
	}, nil
}

// buildRenewalProductSnapshot 构造续费下单时冻结的商品快照。
//
// 与 `buildProductSnapshot`（新购快照）刻意分开：续费不涉及
// 数量/单周期单价，而是「多周期价目表」。复用同一个函数会产生一份
// 字段语义随调用方变化的快照，事后对账时无法判断 `unit_price_cents`
// 指的是「本次续费周期单价」还是「月付单价」。
//
// 金额一律整数分；`captured_at` 用 UTC 便于跨时区对账。
func buildRenewalProductSnapshot(row *dbgen.GetProductByIDRow, pricing map[string]int64) ([]byte, error) {
	payload := map[string]any{
		"product_id":       row.ID,
		"name":             row.Name,
		"product_type":     row.ProductType,
		"console_template": row.ConsoleTemplate,
		"pricing_cents":    pricing,
		"purpose":          "renewal",
		"captured_at":      time.Now().UTC().Format(time.RFC3339),
	}
	if row.CustomDisplayName.Valid && row.CustomDisplayName.String != "" {
		payload["custom_display_name"] = row.CustomDisplayName.String
	}
	buf, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("adapter: 序列化商品 %d 的续费快照失败: %w", row.ID, err)
	}
	return buf, nil
}
