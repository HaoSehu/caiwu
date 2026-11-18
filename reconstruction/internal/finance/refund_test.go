package finance

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// memRefunds 是 RefundRepository 的内存实现。
type memRefunds struct {
	mu      sync.Mutex
	refunds []Refund
	allocs  []RefundAllocation
	nextID  uint64
	allocID uint64
	insErr  error
}

func newMemRefunds() *memRefunds { return &memRefunds{nextID: 1, allocID: 1} }

func (m *memRefunds) Insert(_ context.Context, r *Refund) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.insErr != nil {
		return 0, m.insErr
	}
	id := m.nextID
	m.nextID++
	c := *r
	c.ID = id
	m.refunds = append(m.refunds, c)
	return id, nil
}

func (m *memRefunds) InsertAllocation(_ context.Context, a *RefundAllocation) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := m.allocID
	m.allocID++
	c := *a
	c.ID = id
	m.allocs = append(m.allocs, c)
	return id, nil
}

// SumRefundedForInvoice 统计某账单已完成的退款累计（分）。
func (m *memRefunds) SumRefundedForInvoice(_ context.Context, invoiceID uint64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var sum int64
	for i := range m.refunds {
		r := m.refunds[i]
		if r.InvoiceID != nil && *r.InvoiceID == invoiceID && r.Status == RefundCompleted {
			sum += r.AmountCents
		}
	}
	return sum, nil
}

func (m *memRefunds) SumAllocated(_ context.Context, refundID uint64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var sum int64
	for _, a := range m.allocs {
		if a.RefundID == refundID {
			sum += a.AmountCents
		}
	}
	return sum, nil
}

// fakeRevoker 记录权益回收调用。
type fakeRevoker struct {
	calls   []uint64
	failFor map[uint64]bool
}

func newFakeRevoker() *fakeRevoker {
	return &fakeRevoker{failFor: map[uint64]bool{}}
}

func (f *fakeRevoker) RevokeForInvoice(_ context.Context, invoiceID uint64, _ string) error {
	f.calls = append(f.calls, invoiceID)
	if f.failFor[invoiceID] {
		return errors.New("entitlement service unavailable")
	}
	return nil
}

func newRefundSvc(t *testing.T) (*RefundService, *memRefunds, *fakeRevoker) {
	t.Helper()
	repo := newMemRefunds()
	rev := newFakeRevoker()
	s, err := NewRefundService(repo, rev, func() time.Time {
		return time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatalf("NewRefundService: %v", err)
	}
	return s, repo, rev
}

func invID(id uint64) *uint64 { return &id }

func testRefundReq() RefundRequest {
	return RefundRequest{
		IdempotencyKey:  "refund-test-key-0001",
		UserID:          508,
		InvoiceID:       invID(3150),
		AmountCents:     1000,
		RefundableCents: 10000, // 账单可退上限（足够大，不干扰原有用例）
		Reason:          "用户申请退款",
		Allocations: []RefundAllocationInput{
			{ConsumptionID: 1, AmountCents: 600},
			{ConsumptionID: 2, AmountCents: 400},
		},
	}
}

// TestCreateRefund 正常退款。
func TestCreateRefund(t *testing.T) {
	s, repo, rev := newRefundSvc(t)
	r, err := s.Create(context.Background(), testRefundReqPtr())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if r.ID == 0 {
		t.Error("应返回 ID")
	}
	if !strings.HasPrefix(r.RefundNo, "RF") {
		t.Errorf("单号格式不符: %q", r.RefundNo)
	}
	if len(repo.refunds) != 1 || len(repo.allocs) != 2 {
		t.Fatalf("退款 1 条、分摊 2 条，实际 %d/%d", len(repo.refunds), len(repo.allocs))
	}
	// 权益必须已回收
	if len(rev.calls) != 1 || rev.calls[0] != 3150 {
		t.Fatalf("应回收账单 3150 的权益，实际 %v", rev.calls)
	}
}

// TestCreateRefundRequiresAllocationSumMatch 分摊合计必须等于退款额。
//
// 否则「这笔退款的钱从哪来」无法说明——财务红线。
func TestCreateRefundRequiresAllocationSumMatch(t *testing.T) {
	s, _, _ := newRefundSvc(t)
	req := testRefundReq()
	req.Allocations[0].AmountCents = 500 // 合计 900 != 1000

	_, err := s.Create(context.Background(), &req)
	if err == nil {
		t.Fatal("分摊不匹配应拒绝")
	}
	if !strings.Contains(err.Error(), "不等于退款额") {
		t.Errorf("错误应说明不匹配: %v", err)
	}
}

// TestCreateRefundAllowsEmptyAllocationsWithInvoice 空分摊 + 有账单必须通过。
//
// 网关支付的账单没有 `finance_consumptions` 行（消费映射只在余额扣款时产生），
// 分摊为空是「没有余额来源」的合法表述，不是资金来源不足。
// 历史实现要求「合计 == 退款额」，会让这类退款永远 422（FIN-REFUND-2）。
func TestCreateRefundAllowsEmptyAllocationsWithInvoice(t *testing.T) {
	s, repo, _ := newRefundSvc(t)
	req := testRefundReq()
	req.Allocations = nil

	r, err := s.Create(context.Background(), &req)
	if err != nil {
		t.Fatalf("空分摊应合法（网关支付无消费记录）: %v", err)
	}
	if r.ID == 0 {
		t.Error("应返回退款单 ID")
	}
	if len(repo.allocs) != 0 {
		t.Errorf("不应伪造分摊，实际写入 %d 条", len(repo.allocs))
	}
}

// TestCreateRefundRejectsInvalidAmount 金额必须为正。
func TestCreateRefundRejectsInvalidAmount(t *testing.T) {
	s, _, _ := newRefundSvc(t)
	for _, amt := range []int64{0, -1} {
		req := testRefundReq()
		req.AmountCents = amt
		req.Allocations = nil
		if _, err := s.Create(context.Background(), &req); err == nil {
			t.Errorf("金额 %d 应被拒", amt)
		}
	}
}

// TestRefundRequiresEntitlementRevocation **核心防套利**（红队 N-3）。
//
// 若权益回收失败，整笔退款必须拒绝——否则会出现「买包 → 退款 → 包还在」。
func TestRefundRequiresEntitlementRevocation(t *testing.T) {
	s, repo, rev := newRefundSvc(t)
	rev.failFor[3150] = true

	_, err := s.Create(context.Background(), testRefundReqPtr())
	if err == nil {
		t.Fatal("权益回收失败时退款必须被拒（否则可套利）")
	}
	if !strings.Contains(err.Error(), "防套利") {
		t.Errorf("错误应说明防套利: %v", err)
	}
	// 关键：退款单不得落库
	if len(repo.refunds) != 0 {
		t.Fatal("权益未回收时不得写入退款单")
	}
}

// TestRefundWithoutInvoiceSkipsRevocation 无账单的退款（如手工调账）不触发权益回收。
func TestRefundWithoutInvoiceSkipsRevocation(t *testing.T) {
	s, _, rev := newRefundSvc(t)
	req := testRefundReq()
	req.InvoiceID = nil

	if _, err := s.Create(context.Background(), &req); err != nil {
		t.Fatalf("无账单退款应通过: %v", err)
	}
	if len(rev.calls) != 0 {
		t.Errorf("无账单不应调用权益回收，实际 %v", rev.calls)
	}
}

// TestNewRefundServiceRejectsNilRevoker nil 权益回收必须报错（fail-closed）。
func TestNewRefundServiceRejectsNilRevoker(t *testing.T) {
	repo := newMemRefunds()
	if _, err := NewRefundService(repo, nil, nil); err == nil {
		t.Fatal("nil revoker 应报错（否则退款可被套利）")
	}
	if _, err := NewRefundService(nil, newFakeRevoker(), nil); err == nil {
		t.Fatal("nil repo 应报错")
	}
}

// TestVerifyAllocationComplete 校验分摊完整性。
func TestVerifyAllocationComplete(t *testing.T) {
	s, repo, _ := newRefundSvc(t)
	ctx := context.Background()
	r, err := s.Create(ctx, testRefundReqPtr())
	if err != nil {
		t.Fatal(err)
	}

	if verr := s.VerifyAllocationComplete(ctx, r); verr != nil {
		t.Fatalf("分摊完整应通过: %v", verr)
	}

	// 人为删除一条分摊 → 应失败
	repo.mu.Lock()
	repo.allocs = repo.allocs[:1]
	repo.mu.Unlock()
	if verr := s.VerifyAllocationComplete(ctx, r); verr == nil {
		t.Fatal("分摊不完整应失败")
	}
}

// TestRefundNoUniqueness 退款单号不重复。
func TestRefundNoUniqueness(t *testing.T) {
	s, repo, _ := newRefundSvc(t)
	ctx := context.Background()
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		req := testRefundReq()
		req.InvoiceID = nil // 避免权益回收干扰
		if _, err := s.Create(ctx, &req); err != nil {
			t.Fatal(err)
		}
		no := repo.refunds[len(repo.refunds)-1].RefundNo
		if seen[no] {
			t.Fatalf("单号重复: %s", no)
		}
		seen[no] = true
	}
}

// TestRefundPropagatesInsertError 写入失败必须传播。
func TestRefundPropagatesInsertError(t *testing.T) {
	s, repo, _ := newRefundSvc(t)
	repo.insErr = errs.New(errs.CodePLTInternal, "db down")
	if _, err := s.Create(context.Background(), testRefundReqPtr()); err == nil {
		t.Fatal("写入失败应传播")
	}
}

// TestRefundStatusValid 状态校验。
func TestRefundStatusValid(t *testing.T) {
	for _, st := range []RefundStatus{RefundCompleted, RefundProcessing, RefundFailed} {
		if !st.Valid() {
			t.Errorf("%q 应合法", st)
		}
	}
	for _, st := range []RefundStatus{"", "done", "COMPLETED"} {
		if st.Valid() {
			t.Errorf("%q 不应合法", st)
		}
	}
}

// TestRefundRejectsLongReason reason 超长必须拒绝。
func TestRefundRejectsLongReason(t *testing.T) {
	s, _, _ := newRefundSvc(t)
	req := testRefundReq()
	req.Reason = strings.Repeat("x", 501)
	if _, err := s.Create(context.Background(), &req); err == nil {
		t.Fatal("超长 reason 应被拒")
	}
}

// TestRefundAllocationOverflowRejected **HIGH-2 回归**（review-fin-1 refund.go:150）。
//
// 攻击形态：多条 MaxInt64 级分摊相加回绕，回绕值恰好等于退款额 → 通过校验。
// 修复后：单条分摊不得超过退款额，且累加有溢出检查。
func TestRefundAllocationOverflowRejected(t *testing.T) {
	s, _, _ := newRefundSvc(t)
	req := testRefundReq()
	req.AmountCents = 100
	req.InvoiceID = nil
	req.Allocations = []RefundAllocationInput{
		{ConsumptionID: 1, AmountCents: math.MaxInt64},
		{ConsumptionID: 2, AmountCents: math.MaxInt64},
		{ConsumptionID: 3, AmountCents: 102}, // 回绕后可能等于 100
	}

	_, err := s.Create(context.Background(), &req)
	if err == nil {
		t.Fatal("溢出型分摊必须被拒绝")
	}
	if !strings.Contains(err.Error(), "超过退款额") && !strings.Contains(err.Error(), "溢出") {
		t.Errorf("应指出分摊超限或溢出: %v", err)
	}
}

// TestRefundAllocationExceedingRefundRejected 单条分摊不得超过退款额。
func TestRefundAllocationExceedingRefundRejected(t *testing.T) {
	s, _, _ := newRefundSvc(t)
	req := testRefundReq()
	req.AmountCents = 100
	req.InvoiceID = nil
	req.Allocations = []RefundAllocationInput{{ConsumptionID: 1, AmountCents: 101}}

	if _, err := s.Create(context.Background(), &req); err == nil {
		t.Fatal("单条分摊超过退款额应被拒")
	}
}

// TestRefundAmountUpperBound 退款额超上限必须拒绝。
func TestRefundAmountUpperBound(t *testing.T) {
	s, _, _ := newRefundSvc(t)
	req := testRefundReq()
	req.AmountCents = (int64(1) << 53) + 1
	req.InvoiceID = nil
	if _, err := s.Create(context.Background(), &req); err == nil {
		t.Fatal("超上限退款额应被拒")
	}
}

// testRefundReqPtr 返回指针形式（Create 的签名）。
func testRefundReqPtr() *RefundRequest {
	r := testRefundReq()
	return &r
}

// TestRefundDuplicateIdempotencyKeyRejected **HIGH 回归**（复审发现）。
//
// 仓储在 (user_id, idempotency_key) 冲突时必须返回错误，
// 不得静默返回既有记录——否则 Create 会把重复退款当成功，调用方再入账一次。
func TestRefundDuplicateIdempotencyKeyRejected(t *testing.T) {
	repo := &idemGuardRefunds{memRefunds: newMemRefunds()}
	rev := newFakeRevoker()
	s, err := NewRefundService(repo, rev, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	req := testRefundReq()
	req.InvoiceID = nil
	if _, cerr := s.Create(ctx, &req); cerr != nil {
		t.Fatal(cerr)
	}
	// 同一幂等键再来一次
	req2 := req
	if _, cerr := s.Create(ctx, &req2); cerr == nil {
		t.Fatal("同一 Idempotency-Key 的第二次退款必须失败（否则重复退款）")
	}
}

// idemGuardRefunds 对 (user_id, idempotency_key) 做唯一约束。
type idemGuardRefunds struct{ *memRefunds }

func (g *idemGuardRefunds) Insert(ctx context.Context, r *Refund) (uint64, error) {
	g.memRefunds.mu.Lock()
	for i := range g.memRefunds.refunds {
		if g.memRefunds.refunds[i].UserID == r.UserID &&
			g.memRefunds.refunds[i].IdempotencyKey == r.IdempotencyKey {
			g.memRefunds.mu.Unlock()
			return 0, errors.New("duplicate idempotency key")
		}
	}
	g.memRefunds.mu.Unlock()
	return g.memRefunds.Insert(ctx, r)
}

// TestCumulativeRefundCap **HIGH 回归**（复审发现）。
//
// 幂等键只能防「同 key 重复提交」，防不住「换一个 key 再退一次」。
// 必须用「已退累计 + 本次 <= 可退上限」兜住。
func TestCumulativeRefundCap(t *testing.T) {
	s, _, _ := newRefundSvc(t)
	ctx := context.Background()

	// 账单可退上限 1000 分；先退 600
	req1 := testRefundReq()
	req1.InvoiceID = invID(777)
	req1.AmountCents = 600
	req1.RefundableCents = 1000
	req1.IdempotencyKey = "refund-key-first-000001"
	req1.Allocations = []RefundAllocationInput{{ConsumptionID: 1, AmountCents: 600}}
	if _, err := s.Create(ctx, &req1); err != nil {
		t.Fatalf("首笔退款应成功: %v", err)
	}

	// 换一个幂等键再退 600：累计 1200 > 1000，必须被拒
	req2 := testRefundReq()
	req2.InvoiceID = invID(777)
	req2.AmountCents = 600
	req2.RefundableCents = 1000
	req2.IdempotencyKey = "refund-key-second-000002" // 不同 key
	req2.Allocations = []RefundAllocationInput{{ConsumptionID: 2, AmountCents: 600}}
	_, err := s.Create(ctx, &req2)
	if err == nil {
		t.Fatal("换幂等键重复退款必须被拒（否则可无限退款）")
	}
	if !strings.Contains(err.Error(), "超过可退上限") {
		t.Errorf("错误应说明超上限: %v", err)
	}

	// 退剩余 400 应成功（正好用满）
	req3 := testRefundReq()
	req3.InvoiceID = invID(777)
	req3.AmountCents = 400
	req3.RefundableCents = 1000
	req3.IdempotencyKey = "refund-key-third-0000003"
	req3.Allocations = []RefundAllocationInput{{ConsumptionID: 3, AmountCents: 400}}
	if _, err := s.Create(ctx, &req3); err != nil {
		t.Fatalf("用满上限应成功: %v", err)
	}
}

// TestRefundRequiresRefundableCents 有账单时必须提供可退上限（fail-closed）。
func TestRefundRequiresRefundableCents(t *testing.T) {
	s, _, _ := newRefundSvc(t)
	req := testRefundReq()
	req.RefundableCents = 0 // 未提供
	if _, err := s.Create(context.Background(), &req); err == nil {
		t.Fatal("有 InvoiceID 但未提供 RefundableCents 必须被拒")
	}
}
