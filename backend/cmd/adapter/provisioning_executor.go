package adapter

// 开通执行器的跨域实现：
//   - ProvisioningServiceStateRepo：catalog_services 的租约与状态推进；
//   - ProvisioningBindingResolver：catalog 商品启用上游绑定解析；
//   - UnconfiguredUpstreamExecutor：未接入插件客户端时的显式 fail-closed 桩。
//
// 全部放在 cmd/adapter：provisioning 域不 import catalog/plugin，billing 也
// 不 import provisioning；跨域只在装配层发生。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/provisioning"
)

// ProvisioningServiceStateRepo 实现 provisioning.ServiceStateRepository。
type ProvisioningServiceStateRepo struct {
	db *sql.DB
}

var _ provisioning.ServiceStateRepository = (*ProvisioningServiceStateRepo)(nil)

// NewProvisioningServiceStateRepo 构造；nil DB 直接拒绝。
func NewProvisioningServiceStateRepo(db *sql.DB) (*ProvisioningServiceStateRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &ProvisioningServiceStateRepo{db: db}, nil
}

// GetForProvision 读服务状态；不存在返回 (nil, nil)。
func (r *ProvisioningServiceStateRepo) GetForProvision(ctx context.Context, serviceID uint64) (*provisioning.ServiceState, error) {
	var (
		state     string
		cycle     sql.NullString
		expiresAt sql.NullTime
		out       provisioning.ServiceState
	)
	err := r.db.QueryRowContext(ctx, `
SELECT id, user_id, product_id,
       CASE status
         WHEN 0 THEN 'provisioning'
         WHEN 1 THEN 'active'
         WHEN 2 THEN 'suspended'
         WHEN 3 THEN 'terminated'
         WHEN 4 THEN 'failed'
         ELSE 'unknown'
       END AS state,
       billing_cycle, expires_at
FROM catalog_services
WHERE id = ?`, serviceID).Scan(&out.ID, &out.UserID, &out.ProductID, &state, &cycle, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取服务 %d 失败: %w", serviceID, err)
	}
	out.Status = state
	if cycle.Valid {
		out.BillingCycle = cycle.String
	}
	if expiresAt.Valid {
		t := expiresAt.Time
		out.ExpiresAt = &t
	}
	return &out, nil
}

// AcquireLease 以 CAS 抢占开通租约；只允许 provisioning/failed 状态。
func (r *ProvisioningServiceStateRepo) AcquireLease(ctx context.Context, serviceID uint64, token string, until time.Time) (bool, error) {
	res, err := r.db.ExecContext(ctx, `
UPDATE catalog_services
SET provision_lease_token = ?,
    provision_lease_until = ?,
    updated_at = UTC_TIMESTAMP(3)
WHERE id = ?
  AND status IN (0, 4)
  AND (provision_lease_until IS NULL OR provision_lease_until < UTC_TIMESTAMP(3))`,
		token, until, serviceID)
	if err != nil {
		return false, fmt.Errorf("adapter: 抢占服务 %d 租约失败: %w", serviceID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("adapter: 读取服务 %d 租约更新行数失败: %w", serviceID, err)
	}
	return affected == 1, nil
}

// ReleaseLease 释放自己持有的租约；token 不匹配不报错。
func (r *ProvisioningServiceStateRepo) ReleaseLease(ctx context.Context, serviceID uint64, token string) error {
	_, err := r.db.ExecContext(ctx, `
UPDATE catalog_services
SET provision_lease_token = NULL,
    provision_lease_until = NULL,
    updated_at = UTC_TIMESTAMP(3)
WHERE id = ? AND provision_lease_token = ?`, serviceID, token)
	if err != nil {
		return fmt.Errorf("adapter: 释放服务 %d 租约失败: %w", serviceID, err)
	}
	return nil
}

// MarkProvisioned 推进 status=active 并写 expires_at。
func (r *ProvisioningServiceStateRepo) MarkProvisioned(ctx context.Context, serviceID uint64, expiresAt *time.Time) error {
	res, err := r.db.ExecContext(ctx, `
UPDATE catalog_services
SET status = 1,
    expires_at = ?,
    suspended_reason = NULL,
    provision_lease_token = NULL,
    provision_lease_until = NULL,
    updated_at = UTC_TIMESTAMP(3)
WHERE id = ? AND status IN (0, 4)`, expiresAt, serviceID)
	if err != nil {
		return fmt.Errorf("adapter: 推进服务 %d 为 active 失败: %w", serviceID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("adapter: 读取服务 %d 状态更新行数失败: %w", serviceID, err)
	}
	if affected == 0 {
		return fmt.Errorf("adapter: 服务 %d 已不在 provisioning/failed 状态，拒绝覆盖", serviceID)
	}
	return nil
}

// MarkFailed 推进 status=failed 并记录原因（列宽 200，按 rune 截断）。
func (r *ProvisioningServiceStateRepo) MarkFailed(ctx context.Context, serviceID uint64, reason string) error {
	if utf8.RuneCountInString(reason) > 200 {
		runes := []rune(reason)
		reason = string(runes[:200])
	}
	_, err := r.db.ExecContext(ctx, `
UPDATE catalog_services
SET status = 4,
    suspended_reason = ?,
    provision_lease_token = NULL,
    provision_lease_until = NULL,
    updated_at = UTC_TIMESTAMP(3)
WHERE id = ? AND status IN (0, 4)`, reason, serviceID)
	if err != nil {
		return fmt.Errorf("adapter: 推进服务 %d 为 failed 失败: %w", serviceID, err)
	}
	return nil
}

// IncrementAttempts 递增开通尝试计数并返回新值。
func (r *ProvisioningServiceStateRepo) IncrementAttempts(ctx context.Context, serviceID uint64) (uint32, error) {
	if _, err := r.db.ExecContext(ctx, `
UPDATE catalog_services
SET provision_attempts = provision_attempts + 1,
    updated_at = UTC_TIMESTAMP(3)
WHERE id = ?`, serviceID); err != nil {
		return 0, fmt.Errorf("adapter: 递增服务 %d 开通尝试次数失败: %w", serviceID, err)
	}
	var attempts uint32
	if err := r.db.QueryRowContext(ctx,
		`SELECT provision_attempts FROM catalog_services WHERE id = ?`, serviceID).Scan(&attempts); err != nil {
		return 0, fmt.Errorf("adapter: 读取服务 %d 开通尝试次数失败: %w", serviceID, err)
	}
	return attempts, nil
}

// ── 绑定解析 ───────────────────────────────────────────────────────────

// ProvisioningBindingResolver 实现 provisioning.BindingResolver。
type ProvisioningBindingResolver struct {
	db *sql.DB
}

var _ provisioning.BindingResolver = (*ProvisioningBindingResolver)(nil)

// NewProvisioningBindingResolver 构造。
func NewProvisioningBindingResolver(db *sql.DB) (*ProvisioningBindingResolver, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &ProvisioningBindingResolver{db: db}, nil
}

// Resolve 解析商品启用的上游绑定。
//
// 零启用绑定：商品 auto_setup=0 → 人工型；否则按「未配置上游」失败。
// 多启用绑定：拒绝（歧义不能随便挑一个）。
func (r *ProvisioningBindingResolver) Resolve(ctx context.Context, productID uint64) (*provisioning.ResolvedBinding, error) {
	rows, err := r.db.QueryContext(ctx, `
SELECT id, plugin_id, provider_key, upstream_product_id, auto_setup
FROM catalog_product_upstream_bindings
WHERE product_id = ? AND status = 1
ORDER BY id ASC`, productID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询商品 %d 的上游绑定失败: %w", productID, err)
	}
	defer func() { _ = rows.Close() }()

	var found []provisioning.ResolvedBinding
	for rows.Next() {
		var (
			id, pluginID                   uint64
			providerKey, upstreamProductID string
			autoSetup                      bool
		)
		if err := rows.Scan(&id, &pluginID, &providerKey, &upstreamProductID, &autoSetup); err != nil {
			return nil, fmt.Errorf("adapter: 扫描商品 %d 的上游绑定失败: %w", productID, err)
		}
		if strings.TrimSpace(providerKey) == "" || strings.TrimSpace(upstreamProductID) == "" {
			return nil, fmt.Errorf("%w：商品 %d 的绑定 %d 缺 provider_key / upstream_product_id",
				provisioning.ErrBindingMissing, productID, id)
		}
		found = append(found, provisioning.ResolvedBinding{
			BindingID:         id,
			PluginID:          pluginID,
			ProviderKey:       providerKey,
			UpstreamProductID: upstreamProductID,
			AutoSetup:         autoSetup,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历商品 %d 的上游绑定失败: %w", productID, err)
	}

	switch len(found) {
	case 0:
		var autoSetup bool
		err := r.db.QueryRowContext(ctx,
			`SELECT auto_setup FROM catalog_products WHERE id = ? AND deleted_at IS NULL`, productID).Scan(&autoSetup)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w：商品 %d 不存在或已删除", provisioning.ErrBindingMissing, productID)
		}
		if err != nil {
			return nil, fmt.Errorf("adapter: 读取商品 %d 开通方式失败: %w", productID, err)
		}
		if !autoSetup {
			return nil, provisioning.ErrManualProvision
		}
		return nil, fmt.Errorf("%w：商品 %d 为自动开通但未配置启用绑定", provisioning.ErrBindingMissing, productID)
	case 1:
		return &found[0], nil
	default:
		return nil, fmt.Errorf("%w：商品 %d 存在 %d 个启用绑定，无法确定开通目标",
			provisioning.ErrBindingMissing, productID, len(found))
	}
}

// ── 上游执行器 ─────────────────────────────────────────────────────────

// UnconfiguredUpstreamExecutor 是未接入插件客户端时的显式桩。
//
// **永远返回 ErrUpstreamUnavailable**：不做本地「假装开通成功」，否则服务会
// 被标为 active 却在上游不存在，用户付了钱拿到一个空实例。
type UnconfiguredUpstreamExecutor struct{}

var _ provisioning.UpstreamExecutor = UnconfiguredUpstreamExecutor{}

// Provision 恒失败。
func (UnconfiguredUpstreamExecutor) Provision(_ context.Context, _ provisioning.UpstreamProvisionRequest) (*provisioning.UpstreamProvisionResult, error) {
	return nil, provisioning.ErrUpstreamUnavailable
}
