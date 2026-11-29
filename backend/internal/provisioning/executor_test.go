package provisioning

// 执行器不变量：
//   - 成功：active + expires_at + success 证据 + 两份快照；
//   - 人工型：recorded 证据，不调上游，状态保持 provisioning；
//   - 上游失败：failed 证据（error_message 必填）+ failed 状态；
//   - 租约被占：ErrLeaseBusy，不调上游；
//   - 已 active：幂等返回，不调上游、不重复写证据。

import (
	"context"
	"errors"
	"testing"
	"time"
)

type execFakeStates struct {
	svc          *ServiceState
	leaseOK      bool
	leaseCalls   int
	releaseCalls int
	markActive   int
	markFailed   string
	attempts     uint32
}

func (f *execFakeStates) GetForProvision(_ context.Context, _ uint64) (*ServiceState, error) {
	return f.svc, nil
}
func (f *execFakeStates) AcquireLease(_ context.Context, _ uint64, _ string, _ time.Time) (bool, error) {
	f.leaseCalls++
	return f.leaseOK, nil
}
func (f *execFakeStates) ReleaseLease(_ context.Context, _ uint64, _ string) error {
	f.releaseCalls++
	return nil
}
func (f *execFakeStates) MarkProvisioned(_ context.Context, _ uint64, expiresAt *time.Time) error {
	f.markActive++
	f.svc.Status = "active"
	f.svc.ExpiresAt = expiresAt
	return nil
}
func (f *execFakeStates) MarkFailed(_ context.Context, _ uint64, reason string) error {
	f.markFailed = reason
	f.svc.Status = "failed"
	return nil
}
func (f *execFakeStates) IncrementAttempts(_ context.Context, _ uint64) (uint32, error) {
	f.attempts++
	return f.attempts, nil
}

type execFakeAttempts struct {
	items []*ProvisionAttempt
}

func (f *execFakeAttempts) InsertAttempt(_ context.Context, a *ProvisionAttempt) (uint64, error) {
	if err := a.Validate(); err != nil {
		return 0, err
	}
	f.items = append(f.items, a)
	return uint64(len(f.items)), nil
}

type execFakeSnapshots struct {
	conn, runtime int
}

func (f *execFakeSnapshots) UpsertConnectionSnapshot(_ context.Context, _ *ConnectionSnapshot) error {
	f.conn++
	return nil
}
func (f *execFakeSnapshots) UpsertRuntimeSnapshot(_ context.Context, _ *RuntimeSnapshot) error {
	f.runtime++
	return nil
}

type execFakeBindings struct {
	binding *ResolvedBinding
	err     error
}

func (f *execFakeBindings) Resolve(_ context.Context, _ uint64) (*ResolvedBinding, error) {
	return f.binding, f.err
}

type execFakeUpstream struct {
	calls int
	res   *UpstreamProvisionResult
	err   error
}

func (f *execFakeUpstream) Provision(_ context.Context, _ UpstreamProvisionRequest) (*UpstreamProvisionResult, error) {
	f.calls++
	return f.res, f.err
}

type execFixture struct {
	exec      *Executor
	states    *execFakeStates
	attempts  *execFakeAttempts
	snapshots *execFakeSnapshots
	bindings  *execFakeBindings
	upstream  *execFakeUpstream
}

func newExecFixture(t *testing.T) *execFixture {
	t.Helper()
	states := &execFakeStates{
		svc:     &ServiceState{ID: 11, UserID: 508, ProductID: 7, Status: "provisioning", BillingCycle: "monthly"},
		leaseOK: true,
	}
	attempts := &execFakeAttempts{}
	snapshots := &execFakeSnapshots{}
	bindings := &execFakeBindings{binding: &ResolvedBinding{
		BindingID: 3, PluginID: 9, ProviderKey: "test", UpstreamProductID: "UP-7", AutoSetup: true,
	}}
	upstream := &execFakeUpstream{res: &UpstreamProvisionResult{
		UpstreamServiceID: "up-11",
		Hostname:          "s11.example.com",
		IPAddress:         "203.0.113.11",
		Port:              22,
		RuntimeJSON:       []byte(`{"status":"running"}`),
		StatusKey:         "running",
		ResponseMeta:      []byte(`{"upstream_service_id":"up-11"}`),
	}}
	exec, err := NewExecutor(states, attempts, snapshots, bindings, upstream)
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}
	exec.now = func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) }
	return &execFixture{exec: exec, states: states, attempts: attempts, snapshots: snapshots, bindings: bindings, upstream: upstream}
}

func TestExecutorProvisionsAndWritesSnapshots(t *testing.T) {
	f := newExecFixture(t)

	result, err := f.exec.Execute(context.Background(), 11)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Outcome != OutcomeProvisioned {
		t.Fatalf("outcome = %s，期望 provisioned", result.Outcome)
	}
	if f.states.markActive != 1 || f.states.svc.Status != "active" {
		t.Fatalf("服务应推进 active（calls=%d status=%s）", f.states.markActive, f.states.svc.Status)
	}
	if f.states.svc.ExpiresAt == nil || !f.states.svc.ExpiresAt.After(f.exec.now()) {
		t.Fatalf("monthly 应写未来到期时间，实际 %v", f.states.svc.ExpiresAt)
	}
	if len(f.attempts.items) != 1 || f.attempts.items[0].Status != AttemptSuccess {
		t.Fatalf("应写一条 success 证据，实际 %+v", f.attempts.items)
	}
	if f.snapshots.conn != 1 || f.snapshots.runtime != 1 {
		t.Fatalf("应写连接/运行态快照各一次（conn=%d runtime=%d）", f.snapshots.conn, f.snapshots.runtime)
	}
	if f.states.releaseCalls != 1 {
		t.Fatalf("租约应释放一次，实际 %d", f.states.releaseCalls)
	}
}

func TestExecutorManualProvisionRecordsAndSkipsUpstream(t *testing.T) {
	f := newExecFixture(t)
	f.bindings.err = ErrManualProvision

	result, err := f.exec.Execute(context.Background(), 11)
	if err != nil {
		t.Fatalf("人工型不应报错: %v", err)
	}
	if result.Outcome != OutcomeManual {
		t.Fatalf("outcome = %s，期望 manual", result.Outcome)
	}
	if f.upstream.calls != 0 {
		t.Fatalf("人工型不得调上游，实际 %d 次", f.upstream.calls)
	}
	if len(f.attempts.items) != 1 || f.attempts.items[0].Status != AttemptRecorded {
		t.Fatalf("人工型应写 recorded 证据，实际 %+v", f.attempts.items)
	}
	if f.states.svc.Status != "provisioning" {
		t.Fatalf("人工型应保持 provisioning，实际 %s", f.states.svc.Status)
	}
}

func TestExecutorUpstreamFailureWritesFailedEvidence(t *testing.T) {
	f := newExecFixture(t)
	f.upstream.err = errors.New("upstream timeout")

	_, err := f.exec.Execute(context.Background(), 11)
	if err == nil {
		t.Fatal("上游失败必须返回错误")
	}
	if len(f.attempts.items) != 1 || f.attempts.items[0].Status != AttemptFailed {
		t.Fatalf("应写一条 failed 证据，实际 %+v", f.attempts.items)
	}
	if f.attempts.items[0].ErrorMessage == nil || *f.attempts.items[0].ErrorMessage == "" {
		t.Fatal("failed 证据必须带 error_message")
	}
	if f.states.markFailed == "" {
		t.Fatal("服务应推进 failed 并记录原因")
	}
	if f.snapshots.conn != 0 {
		t.Fatal("失败时不得写快照")
	}
}

func TestExecutorLeaseBusySkipsUpstream(t *testing.T) {
	f := newExecFixture(t)
	f.states.leaseOK = false

	if _, err := f.exec.Execute(context.Background(), 11); !errors.Is(err, ErrLeaseBusy) {
		t.Fatalf("应返回 ErrLeaseBusy，实际 %v", err)
	}
	if f.upstream.calls != 0 || len(f.attempts.items) != 0 {
		t.Fatal("租约被占时不得调上游或写证据")
	}
}

func TestExecutorAlreadyActiveIsIdempotent(t *testing.T) {
	f := newExecFixture(t)
	f.states.svc.Status = "active"

	result, err := f.exec.Execute(context.Background(), 11)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Outcome != OutcomeAlreadyActive {
		t.Fatalf("outcome = %s", result.Outcome)
	}
	if f.states.leaseCalls != 0 || f.upstream.calls != 0 || len(f.attempts.items) != 0 {
		t.Fatal("已 active 不得抢租约、调上游或写证据")
	}
}

func TestExpiresAtFrom(t *testing.T) {
	now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	if got := expiresAtFrom(now, "monthly"); got == nil || !got.Equal(now.AddDate(0, 1, 0)) {
		t.Fatalf("monthly 计算错误：%v", got)
	}
	if got := expiresAtFrom(now, "quarterly"); got == nil || !got.Equal(now.AddDate(0, 3, 0)) {
		t.Fatalf("quarterly 计算错误：%v", got)
	}
	if got := expiresAtFrom(now, "onetime"); got != nil {
		t.Fatalf("onetime 不应有到期时间：%v", got)
	}
	if got := expiresAtFrom(now, "unknown"); got != nil {
		t.Fatalf("未知周期不得猜测：%v", got)
	}
}
