package adapter

import (
	"context"
	"errors"
	"time"

	"caiwu/reconstruction/internal/catalog"
	"caiwu/reconstruction/internal/provisioning"
)

// ServiceRuntimeBridge 把 provisioning 域的运行态读取桥接成 catalog 需要的
// `ServiceRuntimeReader`。
//
// # 为什么需要桥接
//
// catalog 的详情/控制台端点要展示「服务现在是否在运行」，但运行态快照归
// provisioning 域（`provisioning_service_runtime_snapshots`）。域隔离规则禁止
// catalog import provisioning，也禁止反向依赖——桥接只能放在装配层。
//
// # 为什么不直接返回上游快照
//
// `snapshot_json` 是排障用的完整上游响应，可能含附加字段甚至凭据片段
// （见迁移文件对三份 JSON 的注释）。这里**只挑** status_key / status_text /
// synced_at 三个字段，其余一律不下发。裁剪发生在这里，而不是让每个调用方
// 自己记得别透传。
type ServiceRuntimeBridge struct {
	repo *ProvisioningRepo
}

// NewServiceRuntimeBridge 构造桥接。
//
// repo **不得为 nil**：运行态是可选依赖，但「注入了空桥接」必须是装配错误——
// 否则所有服务的电源状态都会静默变成 unknown，而没人知道是接线漏了。
func NewServiceRuntimeBridge(repo *ProvisioningRepo) (*ServiceRuntimeBridge, error) {
	if repo == nil {
		return nil, errors.New("adapter: ProvisioningRepo 不能为 nil（运行态桥接装配缺失）")
	}
	return &ServiceRuntimeBridge{repo: repo}, nil
}

// 编译期断言：桥接必须满足 catalog 定义的消费方契约。
var _ catalog.ServiceRuntimeReader = (*ServiceRuntimeBridge)(nil)

// ListOperations 按服务分页列出履约尝试，并映射到契约的 status 枚举。
//
// 状态映射是**单向收敛**：证据链的 recorded（上游结果未知）在契约里只能落到
// pending——把它显示成 succeeded 会掩盖「其实没开通」，显示成 failed 又会
// 引导用户错误地重试。
func (b *ServiceRuntimeBridge) ListOperations(ctx context.Context, serviceID uint64, limit, offset int32) ([]catalog.ServiceOperation, int64, error) {
	attempts, err := b.repo.ListAttemptsByService(ctx, serviceID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	total, err := b.repo.CountAttemptsByService(ctx, serviceID)
	if err != nil {
		return nil, 0, err
	}

	out := make([]catalog.ServiceOperation, 0, len(attempts))
	for i := range attempts {
		a := &attempts[i]
		var created time.Time
		if a.CreatedAt != nil {
			created = *a.CreatedAt
		}
		out = append(out, catalog.ServiceOperation{
			ID:        a.ID,
			Action:    string(a.Action),
			Status:    mapAttemptStatus(a.Status),
			Message:   a.ErrorMessage,
			Actor:     actorOf(a),
			StartedAt: a.AttemptedAt,
			CreatedAt: created,
		})
	}
	return out, total, nil
}

// mapAttemptStatus 把证据链的三态映射到契约枚举。
func mapAttemptStatus(s provisioning.AttemptStatus) string {
	switch s {
	case provisioning.AttemptSuccess:
		return "succeeded"
	case provisioning.AttemptFailed:
		return "failed"
	default:
		// recorded 与任何历史未知值都归为 pending：上游结果未知。
		return "pending"
	}
}

// actorOf 推断触发者。
//
// 证据链本身没有 actor 列——它记录的是「系统去上游执行了一次」，
// 触发器是谁由 catalog 侧的动作上下文决定。这里只能从 action 粗分：
// 客户端自助动作（renew/upgrade/traffic_package）记为 client，其余记为 system。
// 细节以 catalog 的审计日志为准，这里只作展示用途。
func actorOf(a *provisioning.ProvisionAttempt) string {
	switch a.Action {
	case provisioning.ActionRenew, provisioning.ActionUpgrade, provisioning.ActionTrafficPackage:
		return "client"
	default:
		return "system"
	}
}
//
// 无快照时返回 (nil, nil)：catalog 侧据此渲染 unknown，而不是 404——
// 新开通服务在首次同步前本来就没有快照。
// ReadRuntime 读服务的最新运行态并裁剪成客户端可见子集。
//
// 无快照时返回 (nil, nil)：catalog 侧据此渲染 unknown，而不是 404——
// 新开通服务在首次同步前本来就没有快照。
func (b *ServiceRuntimeBridge) ReadRuntime(ctx context.Context, serviceID uint64) (*catalog.ServiceRuntime, error) {
	snap, err := b.repo.GetRuntimeSnapshot(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if snap == nil {
		return nil, nil
	}
	return &catalog.ServiceRuntime{
		StatusKey:  snap.StatusKey,
		StatusText: snap.StatusText,
		SyncedAt:   snap.SyncedAt,
	}, nil
}
