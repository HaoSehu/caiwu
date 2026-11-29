package provisioning

// 运行态快照同步：按周期把上游运行态刷进 `provisioning_service_runtime_snapshots`。
//
// # 与执行器的分工
//
// 执行器（executor.go）在开通成功时写**首份**快照；本同步负责后续刷新。
// 两者都通过 `UpsertRuntimeSnapshot` 覆盖写（service_id 唯一键），不产生重复行。
//
// # 失败语义
//
//   - 单条服务失败**不阻断整批**：继续处理下一条，结果计入报告；
//   - 同步失败**绝不写快照**：`synced_at` 语义是「本次同步成功的时间」，
//     写失败时刻会掩盖真实超期（见 UpsertRuntimeSnapshot 的注释）；
//   - 上游读取器未配置时整批失败，但不把服务标 failed——运行态同步失败
//     不等于开通失败，服务保持原状态，由告警驱动人工处理。
//
// # 域边界
//
// 本包不 import catalog/plugin；目标列表、上游读取、快照落库全部注入。

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrRuntimeSnapshotUnavailable 表示上游运行态读取器未配置（W1-5 上游客户端未接）。
var ErrRuntimeSnapshotUnavailable = errors.New("provisioning: 上游运行态读取器未配置")

// SyncTarget 是一条待同步服务（catalog 域投影）。
type SyncTarget struct {
	ServiceID         uint64
	ProductID         uint64
	PluginID          uint64
	BindingID         uint64
	UpstreamServiceID string
	ProviderKey       string
}

// SyncTargetLister 列出已开通且已绑定上游的服务。
type SyncTargetLister interface {
	ListRuntimeSyncTargets(ctx context.Context, limit int32) ([]SyncTarget, error)
}

// RuntimeSnapshotReader 从上游读取运行态。
//
// 返回的快照可以只带业务字段（StatusKey/ResourceJSON/MetricsJSON/SnapshotJSON）；
// 归属字段（ServiceID/BindingID/PluginID/ProviderKey/SyncedAt）由本同步强制覆盖，
// 防止实现方返回错归属把快照写到别的服务上。
type RuntimeSnapshotReader interface {
	ReadRuntimeSnapshot(ctx context.Context, target SyncTarget) (*RuntimeSnapshot, error)
}

// SyncFailure 是一条失败摘要（不含凭据）。
type SyncFailure struct {
	ServiceID uint64
	Reason    string
}

// SyncReport 是一次同步结果。
type SyncReport struct {
	Scanned int
	Synced  int
	Failed  int
	// Failures 最多保留 20 条，避免批量故障时报告无限膨胀；
	// Failed 计数始终是真实总数。
	Failures []SyncFailure
}

// SnapshotSync 执行一次批量同步。
type SnapshotSync struct {
	targets   SyncTargetLister
	reader    RuntimeSnapshotReader
	snapshots SnapshotRecorder
	now       func() time.Time
	batchSize int32
}

// NewSnapshotSync 构造；依赖全 fail-closed。
func NewSnapshotSync(targets SyncTargetLister, reader RuntimeSnapshotReader, snapshots SnapshotRecorder) (*SnapshotSync, error) {
	switch {
	case targets == nil:
		return nil, errors.New("provisioning: SyncTargetLister 不能为 nil")
	case reader == nil:
		return nil, errors.New("provisioning: RuntimeSnapshotReader 不能为 nil（未配置请用显式桩）")
	case snapshots == nil:
		return nil, errors.New("provisioning: SnapshotRecorder 不能为 nil")
	}
	return &SnapshotSync{
		targets: targets, reader: reader, snapshots: snapshots,
		now:       func() time.Time { return time.Now().UTC() },
		batchSize: 200,
	}, nil
}

// RunOnce 同步一批。
func (s *SnapshotSync) RunOnce(ctx context.Context) (*SyncReport, error) {
	targets, err := s.targets.ListRuntimeSyncTargets(ctx, s.batchSize)
	if err != nil {
		return nil, fmt.Errorf("provisioning: 列出待同步服务失败: %w", err)
	}
	report := &SyncReport{Scanned: len(targets)}
	now := s.now()
	for i := range targets {
		target := targets[i]
		snap, rerr := s.reader.ReadRuntimeSnapshot(ctx, target)
		if rerr != nil {
			report.Failed++
			if len(report.Failures) < 20 {
				report.Failures = append(report.Failures, SyncFailure{ServiceID: target.ServiceID, Reason: rerr.Error()})
			}
			continue
		}
		if snap == nil {
			report.Failed++
			if len(report.Failures) < 20 {
				report.Failures = append(report.Failures, SyncFailure{ServiceID: target.ServiceID, Reason: "上游未返回运行态（实现违约）"})
			}
			continue
		}
		// 归属字段强制覆盖：快照必须落在本次目标服务上。
		snap.ServiceID = target.ServiceID
		snap.ServiceUpstreamBindingID = uint64Ptr(target.BindingID)
		snap.PluginID = uint64Ptr(target.PluginID)
		snap.ProviderKey = stringPtr(target.ProviderKey)
		snap.SyncedAt = &now
		if uerr := s.snapshots.UpsertRuntimeSnapshot(ctx, snap); uerr != nil {
			report.Failed++
			if len(report.Failures) < 20 {
				report.Failures = append(report.Failures, SyncFailure{ServiceID: target.ServiceID, Reason: uerr.Error()})
			}
			continue
		}
		report.Synced++
	}
	return report, nil
}

func uint64Ptr(v uint64) *uint64 {
	if v == 0 {
		return nil
	}
	return &v
}

func stringPtr(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}
