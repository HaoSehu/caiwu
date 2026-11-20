package billing

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 测试替身 ──

// memRefunds 是 RefundRepository 的内存实现。
//
// 记录调用顺序（events）用于断言「先回收权益、后落退款单」。
type memRefunds struct {
	sum       int64
	sumErr    error
	insertErr error
	// keys 模拟 (invoice_id, idempotency_key) 唯一约束。
	keys     map[string]bool
	inserted []*RefundRecord
	events   *[]string
}

func newMemRefunds(sum int64) *memRefunds {
	return &memRefunds{sum: sum, keys: map[string]bool{}}
}

func (m *memRefunds) SumRefundedForInvoice(_ context.Context, _ uint64) (int64, error) {
	if m.events != nil {
		*m.events = append(*m.events, "sum")
	}
	if m.sumErr != nil {
		return 0, m.sumErr
	}
	return m.sum, nil
}

func (m *memRefunds) InsertRefund(_ context.Context, r *RefundRecord) (uint64, error) {
	if m.events != nil {
		*m.events = append(*m.events, "insert")
	}
	if m.insertErr != nil {
		return 0, m.insertErr
	}
	k := keyFor(r.InvoiceID, r.IdempotencyKey)
	if m.keys[k] {
		return 0, errors.New("unique violation: (invoice_id, idempotency_key)")
	}
	m.keys[k] = true
	m.inserted = append(m.inserted, r)
	return uint64(len(m.inserted)), nil
}

func keyFor(invoiceID uint64, key string) string {
	return fmt.Sprintf("%d|%s", invoiceID, strings.TrimSpace(key))
}

// memRevoker 是 EntitlementRevoker 的测试替身。
type memRevoker struct {
	err    error
	calls  int
	events *[]string
}

func (r *memRevoker) RevokeForInvoice(_ context.Context, _ uint64, _ string) error {
	r.calls++
	if r.events != nil {
		*r.events = append(*r.events, "revoke")
	}
	return r.err
}

// memAuditor 是 Auditor 的测试替身。
type memAuditor struct {
	err    error
	action string
	target uint64
	detail string
	calls  int
}

func (a *memAuditor) Record(_ context.Context, action, _ string, targetID uint64, detail string) error {
	a.calls++
	a.action, a.target, a.detail = action, targetID, detail
	return a.err
}

// memLocks 是 LockManager 的测试替身：默认直通，可注入错误并统计持锁次数。
type memLocks struct {
	err   error
	calls int
}

func (l *memLocks) WithInvoiceLock(ctx context.Context, _ uint64, fn func(context.Context) error) error {
	l.calls++
	if l.err != nil {
		return l.err
	}
	return fn(ctx)
}

// validRefundReq 返回一条可被接受的最小请求。
func validRefundReq() *RefundRequest {
	return &RefundRequest{
		InvoiceID:       7,
		AmountCents:     3000,
		Reason:          "用户申请退款",
		OperatorID:      99,
		IdempotencyKey:  "ik-0001",
		RefundableCents: 10000,
	}
}

// newRefundSvc 构造服务与全部替身。
func newRefundSvc(t *testing.T, repo *memRefunds, revoker *memRevoker) (*RefundService, *memAuditor, *memLocks) {
	t.Helper()
	if repo.keys == nil {
		repo.keys = map[string]bool{}
	}
	auditor := &memAuditor{}
	locks := &memLocks{}
	s, err := NewRefundService(repo, revoker, auditor, locks)
	if err != nil {
		t.Fatalf("NewRefundService: %v", err)
	}
	return s, auditor, locks
}

// wantCode 断言错误携带指定业务错误码。
func wantCode(t *testing.T, err error, code errs.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("应返回错误 %s，实际 nil", code)
	}
	be := errs.As(err)
	if be == nil {
		t.Fatalf("应为业务错误 %s，实际非业务错误: %v", code, err)
	}
	if be.Code != code {
		t.Fatalf("错误码 = %s，期望 %s（detail: %s）", be.Code, code, be.Detail)
	}
}

// ── 构造期校验 ──

// TestNewRefundServiceRejectsNilDeps 任一依赖为 nil 都必须拒绝构造。
//
// revoker 为 nil 会让「买包→退款→包还在」的套利成立；
// locks 为 nil 会让并发退款突破累计上限。都是 fail-closed。
func TestNewRefundServiceRejectsNilDeps(t *testing.T) {
	repo := newMemRefunds(0)
	revoker := &memRevoker{}
	auditor := &memAuditor{}
	locks := &memLocks{}

	cases := []struct {
		name string
		repo RefundRepository
		rev  EntitlementRevoker
		aud  Auditor
		lk   LockManager
	}{
		{"nil repo", nil, revoker, auditor, locks},
		{"nil revoker", repo, nil, auditor, locks},
		{"nil auditor", repo, revoker, nil, locks},
		{"nil locks", repo, revoker, auditor, nil},
	}
	for _, c := range cases {
		if _, err := NewRefundService(c.repo, c.rev, c.aud, c.lk); err == nil {
			t.Errorf("%s: 应拒绝构造", c.name)
		}
	}
}

// ── 入参拒绝路径 ──

// TestCreateRejectsNilRequest nil 请求必须拒绝而不是 panic。
func TestCreateRejectsNilRequest(t *testing.T) {
	s, _, _ := newRefundSvc(t, newMemRefunds(0), &memRevoker{})
	if _, err := s.Create(context.Background(), nil); err == nil {
		t.Fatal("nil 请求应报错")
	}
}

// TestCreateRequiresIdempotencyKey **关键**：无幂等键必须拒绝。
//
// 没有它，并发提交同一账单的退款会各自通过校验并各自落库 → 重复退款。
func TestCreateRequiresIdempotencyKey(t *testing.T) {
	for _, key := range []string{"", "   ", "\t\n"} {
		req := validRefundReq()
		req.IdempotencyKey = key
		repo := newMemRefunds(0)
		s, _, _ := newRefundSvc(t, repo, &memRevoker{})

		_, err := s.Create(context.Background(), req)
		wantCode(t, err, errs.CodePLTIdempotencyKeyInvalid)
		if len(repo.inserted) != 0 {
			t.Fatalf("key=%q: 拒绝后不得落退款单", key)
		}
	}
}

// TestCreateRejectsInvalidAmounts 金额与上限的边界拒绝。
func TestCreateRejectsInvalidAmounts(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*RefundRequest)
	}{
		{"发票ID为0", func(r *RefundRequest) { r.InvoiceID = 0 }},
		{"退款额为0", func(r *RefundRequest) { r.AmountCents = 0 }},
		{"退款额为负", func(r *RefundRequest) { r.AmountCents = -1 }},
		{"可退上限为0", func(r *RefundRequest) { r.RefundableCents = 0 }},
		{"可退上限为负", func(r *RefundRequest) { r.RefundableCents = -100 }},
		{"原因超长", func(r *RefundRequest) { r.Reason = strings.Repeat("退", 501) }},
	}
	for _, c := range cases {
		req := validRefundReq()
		c.mutate(req)
		revoker := &memRevoker{}
		s, _, _ := newRefundSvc(t, newMemRefunds(0), revoker)

		_, err := s.Create(context.Background(), req)
		if err == nil {
			t.Errorf("%s: 应报错", c.name)
			continue
		}
		if revoker.calls != 0 {
			t.Errorf("%s: 入参不合法时不得触碰权益回收", c.name)
		}
	}
}

// ── 累计退款上限 ──

// TestCreateRejectsCumulativeOverLimit **关键**：换 key 再退也必须被累计上限拦住。
func TestCreateRejectsCumulativeOverLimit(t *testing.T) {
	repo := newMemRefunds(6000) // 已退 6000
	req := validRefundReq()
	req.AmountCents = 5000 // 6000 + 5000 > 10000
	req.IdempotencyKey = "ik-new"
	revoker := &memRevoker{}
	s, _, _ := newRefundSvc(t, repo, revoker)

	_, err := s.Create(context.Background(), req)
	wantCode(t, err, errs.CodeBILPaymentAmountOutOfRange)
	if len(repo.inserted) != 0 {
		t.Fatal("超限不得落退款单")
	}
	if revoker.calls != 0 {
		t.Fatal("超限时不得回收权益（回收不可逆，先校验再动手）")
	}
}

// TestCreateAllowsExactRemaining 恰好用完剩余额度应通过。
func TestCreateAllowsExactRemaining(t *testing.T) {
	repo := newMemRefunds(6000)
	req := validRefundReq()
	req.AmountCents = 4000
	revoker := &memRevoker{}
	s, _, _ := newRefundSvc(t, repo, revoker)

	rec, err := s.Create(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if rec.AmountCents != 4000 {
		t.Errorf("退款额 = %d", rec.AmountCents)
	}
	if len(repo.inserted) != 1 {
		t.Fatal("应落一笔退款单")
	}
}

// TestCreateDetectsNegativeSum 已退累计为负说明数据损坏，必须拒绝而非放行。
func TestCreateDetectsNegativeSum(t *testing.T) {
	s, _, _ := newRefundSvc(t, newMemRefunds(-1), &memRevoker{})
	_, err := s.Create(context.Background(), validRefundReq())
	wantCode(t, err, errs.CodeBILPaymentAmountOutOfRange)
}

// TestCreateRejectsAlreadyOverLimit 已退累计本身超过上限时拒绝。
func TestCreateRejectsAlreadyOverLimit(t *testing.T) {
	req := validRefundReq()
	req.RefundableCents = 5000
	s, _, _ := newRefundSvc(t, newMemRefunds(6000), &memRevoker{})
	_, err := s.Create(context.Background(), req)
	wantCode(t, err, errs.CodeBILPaymentAmountOutOfRange)
}

// TestCreateNoOverflowOnHugeValues 上限比较必须防 int64 回绕。
//
// `already + amount` 若直接相加会回绕成负数，使 `> refundable` 恒不成立。
func TestCreateNoOverflowOnHugeValues(t *testing.T) {
	req := validRefundReq()
	req.AmountCents = 100
	req.RefundableCents = math.MaxInt64
	s, _, _ := newRefundSvc(t, newMemRefunds(math.MaxInt64-10), &memRevoker{})

	_, err := s.Create(context.Background(), req)
	wantCode(t, err, errs.CodeBILPaymentAmountOutOfRange)
}

// TestCreatePropagatesSumError 读累计失败必须中止（不得当作 0 继续）。
func TestCreatePropagatesSumError(t *testing.T) {
	repo := newMemRefunds(0)
	repo.sumErr = errors.New("db down")
	revoker := &memRevoker{}
	s, _, _ := newRefundSvc(t, repo, revoker)

	_, err := s.Create(context.Background(), validRefundReq())
	if err == nil {
		t.Fatal("应报错")
	}
	if errs.As(err) != nil {
		t.Fatalf("基础设施错误不应伪装成业务错误: %v", err)
	}
	if revoker.calls != 0 || len(repo.inserted) != 0 {
		t.Fatal("读累计失败后不得继续")
	}
}

// ── 权益回收（C-BIL-031c）──

// TestCreateRevokesBeforeInsert **关键**：回收必须先于退款单落库。
//
// 顺序反了会留下「钱已退、包还在」的窗口，用户可在窗口内消耗权益。
func TestCreateRevokesBeforeInsert(t *testing.T) {
	var events []string
	repo := newMemRefunds(0)
	repo.events = &events
	revoker := &memRevoker{events: &events}
	s, _, _ := newRefundSvc(t, repo, revoker)

	if _, err := s.Create(context.Background(), validRefundReq()); err != nil {
		t.Fatal(err)
	}
	want := []string{"sum", "revoke", "insert"}
	if len(events) != len(want) {
		t.Fatalf("调用序列 = %v，期望 %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("第 %d 步 = %q，期望 %q（序列 %v）", i, events[i], want[i], events)
		}
	}
}

// TestCreateRejectsWhenRevokeFails 回收失败必须整笔拒绝，且不落退款单。
func TestCreateRejectsWhenRevokeFails(t *testing.T) {
	repo := newMemRefunds(0)
	revoker := &memRevoker{err: errors.New("资源包已消耗，无法回收")}
	s, auditor, _ := newRefundSvc(t, repo, revoker)

	_, err := s.Create(context.Background(), validRefundReq())
	wantCode(t, err, errs.CodeBILRefundRequiresEntitlement)
	if len(repo.inserted) != 0 {
		t.Fatal("回收失败后不得落退款单（否则套利窗口成立）")
	}
	if auditor.calls != 0 {
		t.Fatal("未发生退款，不应写退款审计")
	}
}

// TestCreatePreservesBusinessErrorFromRevoker 回收器返回业务错误时保留其错误码。
//
// 例如 sms 域判定「资源包已消耗」——上层需要区分「不可回收」与「回收器故障」。
func TestCreatePreservesBusinessErrorFromRevoker(t *testing.T) {
	repo := newMemRefunds(0)
	revoker := &memRevoker{err: errs.New(errs.CodeSMSQuotaInsufficient, "资源包已消耗")}
	s, _, _ := newRefundSvc(t, repo, revoker)

	_, err := s.Create(context.Background(), validRefundReq())
	wantCode(t, err, errs.CodeSMSQuotaInsufficient)
	if len(repo.inserted) != 0 {
		t.Fatal("不得落退款单")
	}
}

// ── 退款单落库与 requires_refund 清除 ──

// TestCreateMarksRequiresRefundCleared **关键**：落库时必须要求在事务内清除标记。
//
// 旧系统「flag 只置 1 不复位」导致续费被永久阻断（红队 N-7），
// 退款成功是解除该阻断的唯一确定路径。
// TestCreatePassesThroughStateFlags **状态推进标志必须透传**（审查第 2 轮修正）。
//
// 修正前：Create 硬编码 `ClearRequiresRefundState: true` 且状态写 `cleared`，
// 与 RefundWorkflow 期望的 `in_progress → resolved` 矛盾——
// 适配器无论实现哪个契约，另一个都会失败。
//
// 现在：标志由调用方决定，状态语义统一为 `resolved`（已退款），
// `cleared` 专指「没退款只是撤销标记」。
func TestCreatePassesThroughStateFlags(t *testing.T) {
	repo := newMemRefunds(0)
	s, _, _ := newRefundSvc(t, repo, &memRevoker{})

	req := validRefundReq()
	req.ClearRequiresRefundState = true
	req.StateFrom = RefundStateInProgress
	req.MarkInvoiceRefunded = true

	if _, err := s.Create(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if len(repo.inserted) != 1 {
		t.Fatal("应落一笔退款单")
	}
	got := repo.inserted[0]
	if !got.ClearRequiresRefundState {
		t.Error("ClearRequiresRefundState 应透传")
	}
	if got.StateFrom != RefundStateInProgress {
		t.Errorf("StateFrom = %q，期望 in_progress", got.StateFrom)
	}
	if !got.MarkInvoiceRefunded {
		t.Error("MarkInvoiceRefunded 应透传（否则账单 status 仍是 paid，会被重复开通）")
	}
}

// TestCreateRejectsDuplicateIdempotencyKey 同键重放必须报错，不能当成功。
func TestCreateRejectsDuplicateIdempotencyKey(t *testing.T) {
	repo := newMemRefunds(0)
	s, _, _ := newRefundSvc(t, repo, &memRevoker{})

	if _, err := s.Create(context.Background(), validRefundReq()); err != nil {
		t.Fatal(err)
	}
	// 同一 key 再来一次（此时已退累计会变成 3000，上限仍够）
	repo.sum = 3000
	_, err := s.Create(context.Background(), validRefundReq())
	if err == nil {
		t.Fatal("同幂等键重复提交必须报错，不得返回成功")
	}
	if len(repo.inserted) != 1 {
		t.Fatalf("不得写入第二笔退款单，实际 %d", len(repo.inserted))
	}
}

// TestCreatePropagatesInsertError 落库失败必须报错并保留内部原因。
func TestCreatePropagatesInsertError(t *testing.T) {
	repo := newMemRefunds(0)
	repo.insertErr = errors.New("disk full")
	s, auditor, _ := newRefundSvc(t, repo, &memRevoker{})

	_, err := s.Create(context.Background(), validRefundReq())
	if err == nil {
		t.Fatal("应报错")
	}
	if errs.As(err) == nil {
		t.Fatalf("落库失败应归一为业务错误: %v", err)
	}
	if auditor.calls != 0 {
		t.Fatal("未成功退款，不应写退款审计")
	}
}

// TestCreateWritesAudit 成功路径必须留审计痕迹（金额、已退累计）。
func TestCreateWritesAudit(t *testing.T) {
	repo := newMemRefunds(2000)
	s, auditor, _ := newRefundSvc(t, repo, &memRevoker{})

	if _, err := s.Create(context.Background(), validRefundReq()); err != nil {
		t.Fatal(err)
	}
	if auditor.calls != 1 {
		t.Fatalf("审计调用 %d 次，期望 1", auditor.calls)
	}
	if auditor.action != refundAuditAction || auditor.target != 7 {
		t.Errorf("审计目标 = %s/%d", auditor.action, auditor.target)
	}
	if !strings.Contains(auditor.detail, "already_refunded_cents=2000") {
		t.Errorf("审计详情缺少已退累计: %s", auditor.detail)
	}
	if !strings.Contains(auditor.detail, "requires_refund_state=cleared") {
		t.Errorf("审计详情缺少状态清除记录: %s", auditor.detail)
	}
}

// TestCreateReportsAuditFailure 审计失败必须如实报错（退款单已落库，需人工补录）。
func TestCreateReportsAuditFailure(t *testing.T) {
	repo := newMemRefunds(0)
	s, auditor, _ := newRefundSvc(t, repo, &memRevoker{})
	auditor.err = errors.New("audit sink down")

	rec, err := s.Create(context.Background(), validRefundReq())
	wantCode(t, err, errs.CodePLTInternal)
	if rec == nil || rec.ID == 0 {
		t.Fatal("应返回已落库的退款单，便于上层定位")
	}
}

// ── 账单锁 ──

// TestCreateRejectsWhenLockFails 取锁失败必须中止，不能绕过串行化。
func TestCreateRejectsWhenLockFails(t *testing.T) {
	repo := newMemRefunds(0)
	revoker := &memRevoker{}
	s, _, locks := newRefundSvc(t, repo, revoker)
	locks.err = errors.New("lock timeout")

	_, err := s.Create(context.Background(), validRefundReq())
	if err == nil {
		t.Fatal("取锁失败应报错")
	}
	if revoker.calls != 0 || len(repo.inserted) != 0 {
		t.Fatal("未持锁不得执行任何资金动作")
	}
}

// TestCreateUsesInvoiceLock 退款必须走账单级锁（C-BIL-008）。
func TestCreateUsesInvoiceLock(t *testing.T) {
	s, _, locks := newRefundSvc(t, newMemRefunds(0), &memRevoker{})
	if _, err := s.Create(context.Background(), validRefundReq()); err != nil {
		t.Fatal(err)
	}
	if locks.calls != 1 {
		t.Fatalf("持锁次数 = %d，期望 1", locks.calls)
	}
}

// TestCreateTrimsIdempotencyKey 幂等键前后空白必须归一，否则同键会被当成两个键。
func TestCreateTrimsIdempotencyKey(t *testing.T) {
	repo := newMemRefunds(0)
	s, _, _ := newRefundSvc(t, repo, &memRevoker{})

	req := validRefundReq()
	req.IdempotencyKey = "  ik-trim  "
	if _, err := s.Create(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got := repo.inserted[0].IdempotencyKey; got != "ik-trim" {
		t.Fatalf("幂等键 = %q，期望已 trim", got)
	}
}

// TestRefundRecordCarriesOperator 操作人必须随退款单落库（双人复核与追责依据）。
func TestRefundRecordCarriesOperator(t *testing.T) {
	repo := newMemRefunds(0)
	s, _, _ := newRefundSvc(t, repo, &memRevoker{})

	if _, err := s.Create(context.Background(), validRefundReq()); err != nil {
		t.Fatal(err)
	}
	rec := repo.inserted[0]
	if rec.OperatorID != 99 || rec.Reason != "用户申请退款" || rec.InvoiceID != 7 {
		t.Fatalf("退款单字段不完整: %+v", rec)
	}
	if rec.CreatedAt.IsZero() {
		t.Fatal("退款单必须带创建时间")
	}
}
