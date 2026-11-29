package provisioning

// 运行态同步不变量：
//   - 单条失败不阻断整批，失败不写快照（不覆盖 synced_at）；
//   - 上游读取器未配置时整批失败，仍返回报告而不是 error；
//   - 快照归属字段强制覆盖为本次目标服务（防 reader 写错服务）。

import (
	"context"
	"errors"
	"testing"
	"time"
)

type syncFakeTargets struct {
	items []SyncTarget
	err   error
}

func (f *syncFakeTargets) ListRuntimeSyncTargets(_ context.Context, _ int32) ([]SyncTarget, error) {
	return f.items, f.err
}

type syncFakeReader struct {
	snaps map[uint64]*RuntimeSnapshot
	errs  map[uint64]error
}

func (f *syncFakeReader) ReadRuntimeSnapshot(_ context.Context, t SyncTarget) (*RuntimeSnapshot, error) {
	if err := f.errs[t.ServiceID]; err != nil {
		return nil, err
	}
	return f.snaps[t.ServiceID], nil
}

type syncFakeSnapshots struct {
	got []*RuntimeSnapshot
}

func (f *syncFakeSnapshots) UpsertRuntimeSnapshot(_ context.Context, s *RuntimeSnapshot) error {
	f.got = append(f.got, s)
	return nil
}

func (f *syncFakeSnapshots) UpsertConnectionSnapshot(_ context.Context, _ *ConnectionSnapshot) error {
	return nil
}

func TestSnapshotSyncMixedBatchContinuesOnFailure(t *testing.T) {
	targets := &syncFakeTargets{items: []SyncTarget{
		{ServiceID: 1, BindingID: 11, PluginID: 21, ProviderKey: "p"},
		{ServiceID: 2, BindingID: 12, PluginID: 22, ProviderKey: "p"},
	}}
	reader := &syncFakeReader{
		snaps: map[uint64]*RuntimeSnapshot{
			// 故意返回错误归属：同步必须覆盖为 target.ServiceID。
			1: {ServiceID: 999, MetricsJSON: []byte(`{"cpu":1}`)},
		},
		errs: map[uint64]error{2: errors.New("upstream 502")},
	}
	snapshots := &syncFakeSnapshots{}
	sync, err := NewSnapshotSync(targets, reader, snapshots)
	if err != nil {
		t.Fatalf("NewSnapshotSync: %v", err)
	}
	sync.now = func() time.Time { return time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC) }

	report, err := sync.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if report.Scanned != 2 || report.Synced != 1 || report.Failed != 1 {
		t.Fatalf("报告 = %+v，期望 scanned=2 synced=1 failed=1", report)
	}
	if len(snapshots.got) != 1 {
		t.Fatalf("失败服务不得写快照，实际写入 %d 条", len(snapshots.got))
	}
	if snapshots.got[0].ServiceID != 1 {
		t.Fatalf("快照归属必须覆盖为 target.ServiceID，实际 %d", snapshots.got[0].ServiceID)
	}
	if snapshots.got[0].SyncedAt == nil {
		t.Fatal("成功快照必须写 synced_at")
	}
}

func TestSnapshotSyncUnconfiguredReaderReportsWithoutWriting(t *testing.T) {
	targets := &syncFakeTargets{items: []SyncTarget{{ServiceID: 1}, {ServiceID: 2}}}
	reader := &syncFakeReader{errs: map[uint64]error{
		1: ErrRuntimeSnapshotUnavailable,
		2: ErrRuntimeSnapshotUnavailable,
	}}
	snapshots := &syncFakeSnapshots{}
	sync, err := NewSnapshotSync(targets, reader, snapshots)
	if err != nil {
		t.Fatalf("NewSnapshotSync: %v", err)
	}

	report, err := sync.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("未配置读取器不应让整批报错: %v", err)
	}
	if report.Failed != 2 || report.Synced != 0 || len(snapshots.got) != 0 {
		t.Fatalf("未配置时应全部失败且不写快照，实际 %+v / 写入 %d", report, len(snapshots.got))
	}
}

func TestSnapshotSyncListErrorFailsBatch(t *testing.T) {
	targets := &syncFakeTargets{err: errors.New("db down")}
	sync, err := NewSnapshotSync(targets, &syncFakeReader{}, &syncFakeSnapshots{})
	if err != nil {
		t.Fatalf("NewSnapshotSync: %v", err)
	}
	if _, err := sync.RunOnce(context.Background()); err == nil {
		t.Fatal("列出目标失败应返回错误")
	}
}

func TestNewSnapshotSyncFailsClosed(t *testing.T) {
	if _, err := NewSnapshotSync(nil, nil, nil); err == nil {
		t.Fatal("nil 依赖必须构造失败")
	}
}
