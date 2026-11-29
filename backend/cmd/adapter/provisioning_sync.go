package adapter

// 运行态快照同步的跨域实现：
//   - ProvisioningRuntimeSyncRepo：列出已开通且绑定上游的服务；
//   - UnconfiguredRuntimeSnapshotReader：上游运行态读取器未接入时的显式 fail-closed 桩。
//
// 读取器在 W1-5 接入插件客户端后替换；桩返回带语义的错误，绝不返回空快照，
// 否则会把「没有数据」写成「同步成功但全空」，掩盖上游未接。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/provisioning"
)

// ProvisioningRuntimeSyncRepo 实现 provisioning.SyncTargetLister。
type ProvisioningRuntimeSyncRepo struct {
	db *sql.DB
}

var _ provisioning.SyncTargetLister = (*ProvisioningRuntimeSyncRepo)(nil)

// NewProvisioningRuntimeSyncRepo 构造。
func NewProvisioningRuntimeSyncRepo(db *sql.DB) (*ProvisioningRuntimeSyncRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &ProvisioningRuntimeSyncRepo{db: db}, nil
}

// ListRuntimeSyncTargets 列出 status=active 且有上游服务 ID 的服务。
func (r *ProvisioningRuntimeSyncRepo) ListRuntimeSyncTargets(ctx context.Context, limit int32) ([]provisioning.SyncTarget, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := r.db.QueryContext(ctx, `
SELECT s.id, s.product_id, b.plugin_id, b.id, b.upstream_service_id, b.provider_key
FROM catalog_services s
JOIN catalog_service_upstream_bindings b ON b.service_id = s.id
WHERE s.status = 1 AND b.upstream_service_id <> ''
ORDER BY s.id ASC
LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("adapter: 列出待同步服务失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]provisioning.SyncTarget, 0, limit)
	for rows.Next() {
		var t provisioning.SyncTarget
		if err := rows.Scan(&t.ServiceID, &t.ProductID, &t.PluginID, &t.BindingID, &t.UpstreamServiceID, &t.ProviderKey); err != nil {
			return nil, fmt.Errorf("adapter: 扫描待同步服务失败: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历待同步服务失败: %w", err)
	}
	return out, nil
}

// UnconfiguredRuntimeSnapshotReader 是未接入插件客户端时的显式桩。
type UnconfiguredRuntimeSnapshotReader struct{}

var _ provisioning.RuntimeSnapshotReader = UnconfiguredRuntimeSnapshotReader{}

// ReadRuntimeSnapshot 恒返回 ErrRuntimeSnapshotUnavailable。
func (UnconfiguredRuntimeSnapshotReader) ReadRuntimeSnapshot(_ context.Context, _ provisioning.SyncTarget) (*provisioning.RuntimeSnapshot, error) {
	return nil, provisioning.ErrRuntimeSnapshotUnavailable
}
