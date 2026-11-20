package notification

import (
	"context"
	"errors"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// fakeRepo 是内存投递仓储，用来驱动服务的拒绝路径与顺序断言。
//
// 刻意把「失败注入」与「行为开关」分开写：只有真正被服务调用的方法才有
// 替身，避免替身比生产实现还复杂。
type fakeRepo struct {
	deliveries map[uint64]*Delivery
	attempts   []*AttemptLog
	nextID     uint64

	// createErr 让入队失败；existingWithoutRow 模拟适配器返回 created=false
	// 却不给既有行（实现缺陷）。
	createErr          error
	existingWithoutRow bool
	// claimErr / claimRow 控制领取结果。
	claimErr error
	claimRow *Delivery
	// saveErr / loadErr / closeErr 注入对应失败。
	loadErr  error
	saveErr  error
	closeErr error
	// expired 是 ListExpiredLeases 的返回。
	expired []*Delivery
	// saves 记录每次保存时的租约，用于断言栅栏。
	saveLeases []string
	loadCalls  int
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{deliveries: make(map[uint64]*Delivery), nextID: 1}
}

func (f *fakeRepo) CreateIfAbsent(_ context.Context, d *Delivery) (bool, *Delivery, error) {
	if f.createErr != nil {
		return false, nil, f.createErr
	}
	if f.existingWithoutRow {
		return false, nil, nil
	}
	for _, existing := range f.deliveries {
		if existing.RecipientID == d.RecipientID && existing.Channel == d.Channel {
			return false, existing, nil
		}
		if existing.RequestKey == d.RequestKey {
			return false, existing, nil
		}
	}
	d.ID = f.nextID
	f.nextID++
	clone := *d
	f.deliveries[clone.ID] = &clone
	return true, nil, nil
}

func (f *fakeRepo) Load(_ context.Context, id uint64) (*Delivery, error) {
	f.loadCalls++
	if f.loadErr != nil {
		return nil, f.loadErr
	}
	d, ok := f.deliveries[id]
	if !ok {
		return nil, ErrDeliveryNotFound
	}
	// 返回副本：真实适配器每次从库里读一行，服务层对它的修改不应直接
	// 透传回「库」——否则 Save 的租约栅栏在替身里恒为通过，测不出问题。
	clone := *d
	if d.LeaseUntil != nil {
		until := *d.LeaseUntil
		clone.LeaseUntil = &until
	}
	return &clone, nil
}

func (f *fakeRepo) ClaimDue(_ context.Context, leaseKey string, now time.Time, ttl time.Duration) (*Delivery, error) {
	if f.claimErr != nil {
		return nil, f.claimErr
	}
	if f.claimRow == nil {
		return nil, ErrNoDueDelivery
	}
	row := f.claimRow
	row.LeaseKey = leaseKey
	until := now.Add(ttl)
	row.LeaseUntil = &until
	row.Status = DeliveryProcessing
	row.Attempts++
	f.deliveries[row.ID] = row
	return row, nil
}

func (f *fakeRepo) Save(_ context.Context, d *Delivery, leaseKey string) error {
	f.saveLeases = append(f.saveLeases, leaseKey)
	if f.saveErr != nil {
		return f.saveErr
	}
	stored, ok := f.deliveries[d.ID]
	if !ok {
		return ErrDeliveryNotFound
	}
	if stored.LeaseKey != leaseKey {
		return ErrLeaseLost
	}
	clone := *d
	f.deliveries[d.ID] = &clone
	return nil
}

func (f *fakeRepo) CloseAttempt(_ context.Context, l *AttemptLog) error {
	if f.closeErr != nil {
		return f.closeErr
	}
	f.attempts = append(f.attempts, l)
	return nil
}

func (f *fakeRepo) ListExpiredLeases(_ context.Context, _ time.Time, _ uint32) ([]*Delivery, error) {
	return f.expired, nil
}

var fixedClock = ClockFunc(func() time.Time { return baseTime })

func newDeliveryService(t *testing.T, repo *fakeRepo) *DeliveryService {
	t.Helper()
	s, err := NewDeliveryService(repo, fixedClock, DefaultRetryPolicy())
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}
	return s
}

// ── 构造器 fail-closed ──

func TestNewDeliveryServiceRejections(t *testing.T) {
	repo := newFakeRepo()
	if _, err := NewDeliveryService(nil, fixedClock, DefaultRetryPolicy()); err == nil {
		t.Error("nil 仓储应被拒绝")
	}
	if _, err := NewDeliveryService(repo, nil, DefaultRetryPolicy()); err == nil {
		t.Error("nil 时钟应被拒绝")
	}
	if _, err := NewDeliveryService(repo, fixedClock, RetryPolicy{}); err == nil {
		t.Error("非法重试策略应被拒绝")
	}
	if _, err := NewDeliveryService(repo, fixedClock,
		RetryPolicy{MaxAttempts: 2, Base: time.Hour, Max: time.Minute}); err == nil {
		t.Error("max < base 应被拒绝")
	}
}

// ── 入队 ──

func validEnqueueInput() EnqueueInput {
	return EnqueueInput{
		RecipientID:      5,
		RequestKey:       validUUID,
		Channel:          ChannelEmail,
		ChannelName:      "主邮件",
		PayloadEncrypted: "cipher",
	}
}

func TestEnqueueCreatesPending(t *testing.T) {
	repo := newFakeRepo()
	s := newDeliveryService(t, repo)
	res, err := s.Enqueue(context.Background(), validEnqueueInput())
	if err != nil {
		t.Fatalf("入队失败：%v", err)
	}
	if !res.Created {
		t.Error("首次入队应 created=true")
	}
	if res.Delivery.Status != DeliveryPending {
		t.Errorf("状态 = %s，期望 pending", res.Delivery.Status)
	}
	// 首次投递必须立即到期
	if !res.Delivery.NextAttemptAt.Equal(baseTime) || !res.Delivery.QueueAfter.Equal(baseTime) {
		t.Error("首次入队应立即可投递")
	}
	if res.Delivery.ID == 0 {
		t.Error("入队后应有主键")
	}
}

func TestEnqueueIdempotent(t *testing.T) {
	repo := newFakeRepo()
	s := newDeliveryService(t, repo)
	first, err := s.Enqueue(context.Background(), validEnqueueInput())
	if err != nil {
		t.Fatalf("首次入队失败：%v", err)
	}
	// 同一接收人 + 渠道重复触发（业务事件重复消费）
	again, err := s.Enqueue(context.Background(), validEnqueueInput())
	if err != nil {
		t.Fatalf("重复入队不应报错：%v", err)
	}
	if again.Created {
		t.Error("重复入队应 created=false")
	}
	if again.Delivery.ID != first.Delivery.ID {
		t.Error("重复入队必须返回同一行")
	}
}

func TestEnqueueDoesNotReviveTerminal(t *testing.T) {
	repo := newFakeRepo()
	s := newDeliveryService(t, repo)
	res, err := s.Enqueue(context.Background(), validEnqueueInput())
	if err != nil {
		t.Fatalf("入队失败：%v", err)
	}
	// 已送达的行被重复触发时，不得被重置回 pending（否则会重发）
	stored := repo.deliveries[res.Delivery.ID]
	stored.Status = DeliveryDelivered
	stored.Attempts = 1

	again, err := s.Enqueue(context.Background(), validEnqueueInput())
	if err != nil {
		t.Fatalf("重复触发不应报错：%v", err)
	}
	if again.Delivery.Status != DeliveryDelivered {
		t.Fatalf("幂等命中不得复活终态，实际 %s", again.Delivery.Status)
	}
}

func TestEnqueueRejections(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*EnqueueInput)
	}{
		{"接收对象为 0", func(in *EnqueueInput) { in.RecipientID = 0 }},
		{"请求键非法", func(in *EnqueueInput) { in.RequestKey = "nope" }},
		{"渠道非法", func(in *EnqueueInput) { in.Channel = "push" }},
		{"通道名超长", func(in *EnqueueInput) { in.ChannelName = string(make([]byte, maxChannelNameLen+1)) }},
		{"载荷为空", func(in *EnqueueInput) { in.PayloadEncrypted = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newDeliveryService(t, newFakeRepo())
			in := validEnqueueInput()
			tc.mutate(&in)
			if _, err := s.Enqueue(context.Background(), in); err == nil {
				t.Fatal("应拒绝")
			}
		})
	}
}

func TestEnqueueRepositoryError(t *testing.T) {
	repo := newFakeRepo()
	repo.createErr = errors.New("db down")
	s := newDeliveryService(t, repo)
	if _, err := s.Enqueue(context.Background(), validEnqueueInput()); err == nil {
		t.Fatal("仓储错误应上抛")
	}
}

func TestEnqueueExistingWithoutRow(t *testing.T) {
	repo := newFakeRepo()
	repo.existingWithoutRow = true
	s := newDeliveryService(t, repo)
	_, err := s.Enqueue(context.Background(), validEnqueueInput())
	assertCode(t, err, errs.CodeNTFDeliveryFailed)
}

func TestServiceZeroValueRejected(t *testing.T) {
	if _, err := (&DeliveryService{}).Enqueue(context.Background(), validEnqueueInput()); err == nil {
		t.Error("零值服务应被拒绝")
	}
	if _, err := (&DeliveryService{}).Claim(context.Background(), "w", time.Minute); err == nil {
		t.Error("零值服务应被拒绝")
	}
	if _, err := (&DeliveryService{}).Complete(context.Background(), 1, "w", Outcome{}); err == nil {
		t.Error("零值服务应被拒绝")
	}
	if _, err := (&DeliveryService{}).RecoverExpired(context.Background(), 1); err == nil {
		t.Error("零值服务应被拒绝")
	}
}

// ── 领取 ──

func TestClaimNoDue(t *testing.T) {
	s := newDeliveryService(t, newFakeRepo())
	_, err := s.Claim(context.Background(), "worker-1", time.Minute)
	if !errors.Is(err, ErrNoDueDelivery) {
		t.Fatalf("空队列应返回 ErrNoDueDelivery，实际 %v", err)
	}
}

func TestClaimInconsistentRow(t *testing.T) {
	repo := newFakeRepo()
	// brokenLeaseRepo 返回状态为 processing 但没有租约的行，模拟适配器违约。
	f := &brokenLeaseRepo{fakeRepo: repo}
	s, err := NewDeliveryService(f, fixedClock, DefaultRetryPolicy())
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}
	_, err = s.Claim(context.Background(), "worker-1", time.Minute)
	assertCode(t, err, errs.CodeNTFDeliveryFailed)
}

// brokenLeaseRepo 返回状态为 processing 但没有租约的行，模拟适配器违约。
type brokenLeaseRepo struct{ *fakeRepo }

func (b *brokenLeaseRepo) ClaimDue(context.Context, string, time.Time, time.Duration) (*Delivery, error) {
	d := pendingDelivery()
	d.Status = DeliveryProcessing
	return d, nil
}

func TestServiceClaimRejections(t *testing.T) {
	s := newDeliveryService(t, newFakeRepo())
	if _, err := s.Claim(context.Background(), "", time.Minute); err == nil {
		t.Error("空租约应被拒绝")
	}
	if _, err := s.Claim(context.Background(), "worker-1", 0); err == nil {
		t.Error("零租约时长应被拒绝")
	}
}

func TestClaimRepositoryError(t *testing.T) {
	repo := newFakeRepo()
	repo.claimErr = errors.New("lock timeout")
	s := newDeliveryService(t, repo)
	if _, err := s.Claim(context.Background(), "worker-1", time.Minute); err == nil {
		t.Fatal("仓储错误应上抛")
	}
}

func TestClaimSuccess(t *testing.T) {
	repo := newFakeRepo()
	d := pendingDelivery()
	repo.deliveries[d.ID] = d
	repo.claimRow = d
	s := newDeliveryService(t, repo)
	got, err := s.Claim(context.Background(), "worker-1", time.Minute)
	if err != nil {
		t.Fatalf("领取失败：%v", err)
	}
	if got.Status != DeliveryProcessing || got.LeaseKey != "worker-1" {
		t.Fatalf("领取后状态错误：%+v", got)
	}
}

// ── 结果落定 ──

func storedProcessing(repo *fakeRepo) *Delivery {
	d := processingDelivery()
	repo.deliveries[d.ID] = d
	return d
}

func TestCompleteSuccess(t *testing.T) {
	repo := newFakeRepo()
	d := storedProcessing(repo)
	s := newDeliveryService(t, repo)
	res, err := s.Complete(context.Background(), d.ID, "worker-1", Outcome{
		Status:     AttemptSuccess,
		Final:      DeliveryDelivered,
		DurationMS: 15,
	})
	if err != nil {
		t.Fatalf("成功落定失败：%v", err)
	}
	if res.Retry || res.Delivery.Status != DeliveryDelivered {
		t.Fatalf("结果错误：retry=%v status=%s", res.Retry, res.Delivery.Status)
	}
	if len(repo.attempts) != 1 || repo.attempts[0].Status != AttemptSuccess {
		t.Fatalf("应写入一条成功尝试，实际 %+v", repo.attempts)
	}
}

func TestCompleteLeaseFencing(t *testing.T) {
	repo := newFakeRepo()
	d := storedProcessing(repo)
	s := newDeliveryService(t, repo)
	// 旧 worker 醒来上报：租约已被别人持有
	_, err := s.Complete(context.Background(), d.ID, "worker-OLD", Outcome{
		Status: AttemptSuccess,
		Final:  DeliveryDelivered,
	})
	if !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("迟到结果应被拒为 ErrLeaseLost，实际 %v", err)
	}
	if repo.deliveries[d.ID].Status != DeliveryProcessing {
		t.Error("被拒的结果不得改动任务状态")
	}
	if len(repo.attempts) != 0 {
		t.Error("被拒的结果不得写尝试日志")
	}
}

func TestCompleteRetryableFailure(t *testing.T) {
	repo := newFakeRepo()
	d := storedProcessing(repo)
	s := newDeliveryService(t, repo)
	res, err := s.Complete(context.Background(), d.ID, "worker-1", Outcome{
		Status:    AttemptFailed,
		ErrorCode: "smtp_timeout",
		Retryable: true,
	})
	if err != nil {
		t.Fatalf("可重试失败落定失败：%v", err)
	}
	if !res.Retry {
		t.Error("应标记为可重试")
	}
	if res.Delivery.Status != DeliveryPending {
		t.Fatalf("状态 = %s，期望 pending", res.Delivery.Status)
	}
	if len(repo.attempts) != 1 || repo.attempts[0].Status != AttemptFailed {
		t.Error("应写入失败尝试日志")
	}
}

func TestCompleteNonRetryableFailure(t *testing.T) {
	repo := newFakeRepo()
	d := storedProcessing(repo)
	s := newDeliveryService(t, repo)
	res, err := s.Complete(context.Background(), d.ID, "worker-1", Outcome{
		Status:    AttemptFailed,
		ErrorCode: "invalid_address",
		Retryable: false,
	})
	if err != nil {
		t.Fatalf("不可重试失败落定失败：%v", err)
	}
	if res.Retry || res.Delivery.Status != DeliveryFailed {
		t.Fatalf("应为 failed 终态：retry=%v status=%s", res.Retry, res.Delivery.Status)
	}
}

func TestCompleteUnknown(t *testing.T) {
	repo := newFakeRepo()
	d := storedProcessing(repo)
	s := newDeliveryService(t, repo)
	res, err := s.Complete(context.Background(), d.ID, "worker-1", Outcome{
		Status:    AttemptUnknown,
		ErrorCode: "gateway_timeout",
	})
	if err != nil {
		t.Fatalf("unknown 落定失败：%v", err)
	}
	if res.Retry {
		t.Error("unknown 不得自动重试")
	}
	if res.Delivery.Status != DeliveryUnknown {
		t.Fatalf("状态 = %s，期望 unknown", res.Delivery.Status)
	}
	if len(repo.attempts) != 1 || repo.attempts[0].Status != AttemptUnknown {
		t.Error("应写入 unknown 尝试日志")
	}
}

func TestCompleteRejections(t *testing.T) {
	cases := []struct {
		name    string
		id      uint64
		lease   string
		outcome Outcome
		code    errs.Code
	}{
		{"ID 为 0", 0, "worker-1", Outcome{Status: AttemptSuccess, Final: DeliveryDelivered}, errs.CodePLTValidationFailed},
		{"租约为空", 7, "", Outcome{Status: AttemptSuccess, Final: DeliveryDelivered}, errs.CodePLTValidationFailed},
		{"非法尝试结果", 7, "worker-1", Outcome{Status: AttemptStatus("done")}, errs.CodePLTValidationFailed},
		{"success 用 failed 终态", 7, "worker-1", Outcome{Status: AttemptSuccess, Final: DeliveryFailed}, errs.CodePLTValidationFailed},
		{"failed 无错误码", 7, "worker-1", Outcome{Status: AttemptFailed, Retryable: true}, errs.CodePLTValidationFailed},
		{"unknown 无错误码", 7, "worker-1", Outcome{Status: AttemptUnknown}, errs.CodePLTValidationFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeRepo()
			// **必须有可读的 processing 任务**：旧写法 `_ = storedProcessing(repo)`
			// 把返回值丢掉，于是「ID 为 0 / 租约为空」两个用例在参数校验处就返回，
			// 与「任务是否被改动」完全无关——断言空转（审计 TEST-FAKE-1）。
			//
			// 预置之后，凡是**通过**参数校验的用例都会真的读到这一行；
			// 拒绝必须发生在写库之前，下面的 `attempts`/`deliveries` 断言才有意义。
			d := storedProcessing(repo)
			s := newDeliveryService(t, repo)
			_, err := s.Complete(context.Background(), tc.id, tc.lease, tc.outcome)
			assertCode(t, err, tc.code)
			// 核心安全性质：任何被拒绝的完成都不得推进任务状态或留下尝试日志，
			// 否则会出现「失败但已投递」「成功但无审计」这类不可解释的洞。
			if repo.deliveries[d.ID].Status != DeliveryProcessing {
				t.Fatalf("被拒绝的完成不得改动任务状态，实际 %s", repo.deliveries[d.ID].Status)
			}
			if len(repo.attempts) != 0 {
				t.Fatalf("被拒绝的完成不得写尝试日志，实际 %d 条", len(repo.attempts))
			}
		})
	}
}

func TestCompleteNotFound(t *testing.T) {
	s := newDeliveryService(t, newFakeRepo())
	_, err := s.Complete(context.Background(), 404, "worker-1", Outcome{
		Status: AttemptSuccess, Final: DeliveryDelivered,
	})
	assertCode(t, err, errs.CodePLTNotFound)
}

func TestCompleteSuccessWithErrorCodeRejectedBeforeSave(t *testing.T) {
	repo := newFakeRepo()
	d := storedProcessing(repo)
	s := newDeliveryService(t, repo)
	_, err := s.Complete(context.Background(), d.ID, "worker-1", Outcome{
		Status:    AttemptSuccess,
		Final:     DeliveryDelivered,
		ErrorCode: "should_not_be_here",
	})
	assertCode(t, err, errs.CodePLTValidationFailed)
	// 关键：任务不得被写成 delivered——否则会留下「成功但无审计」的洞。
	if repo.deliveries[d.ID].Status != DeliveryProcessing {
		t.Errorf("非法结果不得改动任务，实际状态 %s", repo.deliveries[d.ID].Status)
	}
	if len(repo.attempts) != 0 {
		t.Error("非法结果不得写尝试日志")
	}
}

func TestCompleteLoadError(t *testing.T) {
	repo := newFakeRepo()
	repo.loadErr = errors.New("db down")
	s := newDeliveryService(t, repo)
	if _, err := s.Complete(context.Background(), 7, "worker-1", Outcome{
		Status: AttemptSuccess, Final: DeliveryDelivered,
	}); err == nil {
		t.Fatal("读取失败应上抛")
	}
}

func TestCompleteSaveLeaseLost(t *testing.T) {
	repo := newFakeRepo()
	d := storedProcessing(repo)
	// Save 时租约已被抢走
	repo.saveErr = ErrLeaseLost
	s := newDeliveryService(t, repo)
	_, err := s.Complete(context.Background(), d.ID, "worker-1", Outcome{
		Status: AttemptSuccess, Final: DeliveryDelivered,
	})
	if !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("保存时租约丢失应返回 ErrLeaseLost，实际 %v", err)
	}
	if len(repo.attempts) != 0 {
		t.Error("保存失败不得写尝试日志")
	}
}

func TestCompleteSaveError(t *testing.T) {
	repo := newFakeRepo()
	d := storedProcessing(repo)
	repo.saveErr = errors.New("disk full")
	s := newDeliveryService(t, repo)
	if _, err := s.Complete(context.Background(), d.ID, "worker-1", Outcome{
		Status: AttemptSuccess, Final: DeliveryDelivered,
	}); err == nil {
		t.Fatal("保存失败应上抛")
	}
}

func TestCompleteCloseAttemptError(t *testing.T) {
	repo := newFakeRepo()
	d := storedProcessing(repo)
	repo.closeErr = errors.New("audit down")
	s := newDeliveryService(t, repo)
	if _, err := s.Complete(context.Background(), d.ID, "worker-1", Outcome{
		Status: AttemptSuccess, Final: DeliveryDelivered,
	}); err == nil {
		t.Fatal("关闭尝试失败应上抛（审计缺口）")
	}
	// 任务状态必须已经落地：发送事实优先于审计
	if repo.deliveries[d.ID].Status != DeliveryDelivered {
		t.Error("尝试日志失败不应回滚任务状态")
	}
}

// ── 过期回收 ──

// cloneDelivery 返回深拷贝，用于让替身模拟「库里的行」与「交给服务的行」
// 是两份内存对象（真实适配器每次读取都会得到新结构）。
func cloneDelivery(d *Delivery) *Delivery {
	clone := *d
	if d.LeaseUntil != nil {
		until := *d.LeaseUntil
		clone.LeaseUntil = &until
	}
	return &clone
}

func TestRecoverExpired(t *testing.T) {
	repo := newFakeRepo()
	expired := processingDelivery()
	// 让租约已过期
	past := baseTime.Add(-time.Minute)
	expired.LeaseUntil = &past
	repo.deliveries[expired.ID] = cloneDelivery(expired)
	repo.expired = []*Delivery{cloneDelivery(expired)}
	s := newDeliveryService(t, repo)
	n, err := s.RecoverExpired(context.Background(), 10)
	if err != nil {
		t.Fatalf("回收失败：%v", err)
	}
	if n != 1 {
		t.Fatalf("回收数 = %d，期望 1", n)
	}
	if repo.deliveries[expired.ID].Status != DeliveryPending {
		t.Errorf("回收后应回到 pending，实际 %s", repo.deliveries[expired.ID].Status)
	}
	if len(repo.attempts) != 1 || repo.attempts[0].ErrorCode != LeaseExpiredCode {
		t.Error("回收应关闭一次失败尝试并记 worker_lease_expired")
	}
}

func TestRecoverExpiredSkipsBadRows(t *testing.T) {
	repo := newFakeRepo()
	good := processingDelivery()
	past := baseTime.Add(-time.Minute)
	good.LeaseUntil = &past
	repo.deliveries[good.ID] = cloneDelivery(good)

	bad := processingDelivery()
	bad.ID = 99
	bad.Attempts = 0 // 形状非法：processing 但没尝试过
	repo.expired = []*Delivery{bad, nil, cloneDelivery(good)}

	s := newDeliveryService(t, repo)
	n, err := s.RecoverExpired(context.Background(), 10)
	if err != nil {
		t.Fatalf("回收失败：%v", err)
	}
	if n != 1 {
		t.Fatalf("坏行不应阻断整批：回收数 = %d，期望 1", n)
	}
}

func TestRecoverExpiredSaveConflictSkipped(t *testing.T) {
	repo := newFakeRepo()
	expired := processingDelivery()
	past := baseTime.Add(-time.Minute)
	expired.LeaseUntil = &past
	repo.deliveries[expired.ID] = cloneDelivery(expired)
	repo.expired = []*Delivery{cloneDelivery(expired)}
	repo.saveErr = ErrLeaseLost
	s := newDeliveryService(t, repo)
	n, err := s.RecoverExpired(context.Background(), 10)
	if err != nil {
		t.Fatalf("回收失败：%v", err)
	}
	if n != 0 {
		t.Errorf("回收竞态不应计数，实际 %d", n)
	}
}

func TestRecoverExpiredRejections(t *testing.T) {
	s := newDeliveryService(t, newFakeRepo())
	if _, err := s.RecoverExpired(context.Background(), 0); err == nil {
		t.Error("批量上限为 0 应被拒绝")
	}
}

func TestRecoverExpiredListError(t *testing.T) {
	repo := &listErrRepo{}
	s, err := NewDeliveryService(repo, fixedClock, DefaultRetryPolicy())
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}
	if _, err := s.RecoverExpired(context.Background(), 5); err == nil {
		t.Fatal("扫描失败应上抛")
	}
}

// listErrRepo 只让 ListExpiredLeases 失败。
type listErrRepo struct{}

func (l *listErrRepo) CreateIfAbsent(context.Context, *Delivery) (bool, *Delivery, error) {
	return true, nil, nil
}
func (l *listErrRepo) Load(context.Context, uint64) (*Delivery, error) {
	return nil, ErrDeliveryNotFound
}
func (l *listErrRepo) ClaimDue(context.Context, string, time.Time, time.Duration) (*Delivery, error) {
	return nil, ErrNoDueDelivery
}
func (l *listErrRepo) Save(context.Context, *Delivery, string) error { return nil }
func (l *listErrRepo) CloseAttempt(context.Context, *AttemptLog) error {
	return nil
}
func (l *listErrRepo) ListExpiredLeases(context.Context, time.Time, uint32) ([]*Delivery, error) {
	return nil, errors.New("scan failed")
}
