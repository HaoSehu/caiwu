package billing

import (
	"context"
	"errors"
	"testing"
)

// memRefundWorkflow 是 RefundWorkflowRepository 的内存实现。
type memRefundWorkflow struct {
	items map[uint64]*Invoice
}

func newMemRefundWorkflow(items ...*Invoice) *memRefundWorkflow {
	m := &memRefundWorkflow{items: map[uint64]*Invoice{}}
	for _, i := range items {
		c := *i
		m.items[i.ID] = &c
	}
	return m
}

func (m *memRefundWorkflow) ListByState(_ context.Context, st RequiresRefundState, limit int32) ([]Invoice, error) {
	var out []Invoice
	for id := uint64(1); id <= 100; id++ {
		if i, ok := m.items[id]; ok && i.RequiresRefundState == st {
			out = append(out, *i)
			if len(out) >= int(limit) {
				break
			}
		}
	}
	return out, nil
}

func (m *memRefundWorkflow) TransitionState(_ context.Context, id uint64, from, to RequiresRefundState, note string) (int64, error) {
	i, ok := m.items[id]
	if !ok {
		return 0, nil
	}
	// CAS：只有当前状态等于 from 才更新
	if i.RequiresRefundState != from {
		return 0, nil
	}
	i.RequiresRefundState = to
	i.RequiresRefund = true // flag 是审计痕迹，一旦涉及就置 1（永不复位）
	_ = note
	return 1, nil
}

func (m *memRefundWorkflow) CountByState(_ context.Context, st RequiresRefundState) (int64, error) {
	var n int64
	for _, i := range m.items {
		if i.RequiresRefundState == st {
			n++
		}
	}
	return n, nil
}

// flagInvoice 返回一张已打标的账单。
func flagInvoice(id uint64) *Invoice {
	return &Invoice{
		ID: id, InvoiceNo: "INV-FLAG", UserID: testUserID,
		Status: InvoicePaid, Currency: CurrencyCNY,
		AmountCents: 10000, PayableCents: 10000, PaidCents: 10000,
		RequiresRefund: true, RequiresRefundState: RefundStateFlagged,
	}
}

func newWorkflow(t *testing.T, items ...*Invoice) (*RefundWorkflow, *memRefundWorkflow) {
	t.Helper()
	repo := newMemRefundWorkflow(items...)

	// RefundService 用真实实现 + 内存替身（替身按契约推进状态）
	refundRepo := &okRefundRepo{wf: repo}
	revoker := &okRevoker{}
	rs, err := NewRefundService(refundRepo, revoker, &okAuditor{}, &okLocks{})
	if err != nil {
		t.Fatalf("NewRefundService: %v", err)
	}
	w, err := NewRefundWorkflow(repo, rs)
	if err != nil {
		t.Fatalf("NewRefundWorkflow: %v", err)
	}
	return w, repo
}

// okRefundRepo 记录退款写入，并**按契约在同一「事务」内推进状态**。
//
// 真实适配器会用 SQL 事务；这里用一个共享的 invoice 指针模拟
// 「退款单写入 + 状态推进」的原子性。
type okRefundRepo struct {
	inserted []RefundRecord
	total    int64
	// wf 是 workflow 的仓储，用于把状态改动写回去（模拟同一事务）
	wf *memRefundWorkflow
}

func (o *okRefundRepo) SumRefundedForInvoice(context.Context, uint64) (int64, error) {
	return o.total, nil
}

func (o *okRefundRepo) InsertRefund(_ context.Context, r *RefundRecord) (uint64, error) {
	// 按契约：状态推进与退款单写入必须同生共死
	if r.ClearRequiresRefundState && o.wf != nil {
		if inv, ok := o.wf.items[r.InvoiceID]; ok {
			if r.StateFrom != "" && inv.RequiresRefundState != r.StateFrom {
				// CAS 失败 → 整笔回滚
				return 0, errors.New("状态已变，退款不能单方面成立")
			}
			inv.RequiresRefundState = RefundStateResolved
			inv.RequiresRefund = true
		}
	}
	if r.MarkInvoiceRefunded && o.wf != nil {
		if inv, ok := o.wf.items[r.InvoiceID]; ok {
			inv.Status = InvoiceRefunded
			inv.RefundCents += r.AmountCents
		}
	}
	o.inserted = append(o.inserted, *r)
	o.total += r.AmountCents
	return uint64(len(o.inserted)), nil
}

// okLocks 的账单锁直接执行（测试单线程，无需真锁）。
type okLocks struct{ calls int }

func (l *okLocks) WithInvoiceLock(ctx context.Context, _ uint64, fn func(context.Context) error) error {
	l.calls++
	return fn(ctx)
}

// okAuditor 的审计写入恒成功。
type okAuditor struct{}

func (okAuditor) Record(context.Context, string, string, uint64, string) error { return nil }

// okRevoker 的权益回收恒成功。
type okRevoker struct{ calls int }

func (o *okRevoker) RevokeForInvoice(context.Context, uint64, string) error {
	o.calls++
	return nil
}

// TestListAwaitingFiltersByState **按 state 筛，不按 flag**。
func TestListAwaitingFiltersByState(t *testing.T) {
	flagged := flagInvoice(1)
	cleared := flagInvoice(2)
	cleared.RequiresRefundState = RefundStateCleared

	w, _ := newWorkflow(t, flagged, cleared)

	list, err := w.ListAwaiting(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("应只返回 1 条，实际 %d（说明按 flag 筛了）", len(list))
	}
	if list[0].ID != 1 {
		t.Errorf("应返回 ID=1，实际 %d", list[0].ID)
	}
}

// TestClaimCAS **认领必须 CAS**：两人同时认领只有一个成功。
func TestClaimCAS(t *testing.T) {
	w, _ := newWorkflow(t, flagInvoice(1))
	ctx := context.Background()

	if err := w.Claim(ctx, 1, 100); err != nil {
		t.Fatalf("首次认领应成功: %v", err)
	}
	// 第二次认领：状态已是 in_progress，CAS 失败
	if err := w.Claim(ctx, 1, 200); err == nil {
		t.Fatal("重复认领必须失败（防止两人同时处理）")
	}
}

// TestClaimRequiresOperator 认领必须记录操作人。
func TestClaimRequiresOperator(t *testing.T) {
	w, _ := newWorkflow(t, flagInvoice(1))
	if err := w.Claim(context.Background(), 1, 0); err == nil {
		t.Fatal("缺操作人应报错")
	}
}

// TestOffsetRequiresNote 手工冲抵必须写依据。
func TestOffsetRequiresNote(t *testing.T) {
	w, _ := newWorkflow(t, flagInvoice(1))
	ctx := context.Background()

	if err := w.Claim(ctx, 1, 100); err != nil {
		t.Fatal(err)
	}
	if err := w.Offset(ctx, 1, 100, ""); err == nil {
		t.Fatal("缺依据应报错")
	}
	if err := w.Offset(ctx, 1, 100, "订单已取消，改开红字"); err != nil {
		t.Fatalf("有依据应成功: %v", err)
	}
}

// TestOffsetRequiresClaim 未认领不得直接冲抵。
func TestOffsetRequiresClaim(t *testing.T) {
	w, _ := newWorkflow(t, flagInvoice(1)) // 状态是 flagged，不是 in_progress
	if err := w.Offset(context.Background(), 1, 100, "依据"); err == nil {
		t.Fatal("未认领不应能冲抵")
	}
}

// TestClearFromFlagged 误打标可直接清除。
func TestClearFromFlagged(t *testing.T) {
	w, repo := newWorkflow(t, flagInvoice(1))
	if err := w.Clear(context.Background(), 1, 100, "误打标"); err != nil {
		t.Fatalf("从 flagged 清除应成功: %v", err)
	}
	if repo.items[1].RequiresRefundState != RefundStateCleared {
		t.Errorf("state = %q，期望 cleared", repo.items[1].RequiresRefundState)
	}
	// **flag 必须保持 true**（审计痕迹）
	if !repo.items[1].RequiresRefund {
		t.Error("flag 是审计痕迹，清除状态不应抹掉它")
	}
}

// TestClearFromInProgress 认领后发现不需退，也能清除。
func TestClearFromInProgress(t *testing.T) {
	w, repo := newWorkflow(t, flagInvoice(1))
	ctx := context.Background()
	if err := w.Claim(ctx, 1, 100); err != nil {
		t.Fatal(err)
	}
	if err := w.Clear(ctx, 1, 100, "核实后不需退款"); err != nil {
		t.Fatalf("从 in_progress 清除应成功: %v", err)
	}
	if repo.items[1].RequiresRefundState != RefundStateCleared {
		t.Errorf("state = %q", repo.items[1].RequiresRefundState)
	}
}

// TestClearRequiresNote 清除必须写理由。
func TestClearRequiresNote(t *testing.T) {
	w, _ := newWorkflow(t, flagInvoice(1))
	if err := w.Clear(context.Background(), 1, 100, ""); err == nil {
		t.Fatal("缺理由应报错")
	}
}

// TestRefundAdvancesToResolved 退款成功后状态应为 resolved。
func TestRefundAdvancesToResolved(t *testing.T) {
	w, repo := newWorkflow(t, flagInvoice(1))
	ctx := context.Background()

	if err := w.Claim(ctx, 1, 100); err != nil {
		t.Fatal(err)
	}
	if err := w.Refund(ctx, &RefundInput{
		InvoiceID: 1, OperatorID: 100,
		IdempotencyKey:  "refund-wf-key-000001",
		Reason:          "上游永久不可用",
		RefundableCents: 10000,
	}); err != nil {
		t.Fatalf("退款应成功: %v", err)
	}
	if repo.items[1].RequiresRefundState != RefundStateResolved {
		t.Errorf("state = %q，期望 resolved", repo.items[1].RequiresRefundState)
	}
}

// TestRefundRequiresOperator 退款必须记录操作人。
func TestRefundRequiresOperator(t *testing.T) {
	w, _ := newWorkflow(t, flagInvoice(1))
	err := w.Refund(context.Background(), &RefundInput{
		InvoiceID: 1, OperatorID: 0, IdempotencyKey: "k",
	})
	if err == nil {
		t.Fatal("缺操作人应报错")
	}
}

// TestOpenCount 待处理计数。
func TestOpenCount(t *testing.T) {
	w, _ := newWorkflow(t, flagInvoice(1), flagInvoice(2))
	n, err := w.OpenCount(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("待处理数 = %d，期望 2", n)
	}
}

// TestNewRefundWorkflowRejectsNil 依赖不得为 nil。
func TestNewRefundWorkflowRejectsNil(t *testing.T) {
	repo := newMemRefundWorkflow()
	rs, rsErr := NewRefundService(&okRefundRepo{}, &okRevoker{}, &okAuditor{}, &okLocks{})
	if rsErr != nil {
		t.Fatal(rsErr)
	}

	if _, err := NewRefundWorkflow(nil, rs); err == nil {
		t.Error("nil repo 应报错")
	}
	if _, err := NewRefundWorkflow(repo, nil); err == nil {
		t.Error("nil refund service 应报错（否则无法闭环）")
	}
}

// TestRefundWorkflowStateMachine 完整状态流转。
func TestRefundWorkflowStateMachine(t *testing.T) {
	w, repo := newWorkflow(t, flagInvoice(1))
	ctx := context.Background()

	steps := []struct {
		name string
		fn   func() error
		want RequiresRefundState
	}{
		{"认领", func() error { return w.Claim(ctx, 1, 100) }, RefundStateInProgress},
		{"退款", func() error {
			return w.Refund(ctx, &RefundInput{
				InvoiceID: 1, OperatorID: 100, IdempotencyKey: "sm-key-0000000001",
				Reason: "测试", RefundableCents: 5000,
			})
		}, RefundStateResolved},
	}
	for _, s := range steps {
		if err := s.fn(); err != nil {
			t.Fatalf("%s 失败: %v", s.name, err)
		}
		if got := repo.items[1].RequiresRefundState; got != s.want {
			t.Fatalf("%s 后状态 = %q，期望 %q", s.name, got, s.want)
		}
	}
	// 终态后不可再认领
	if err := w.Claim(ctx, 1, 200); err == nil {
		t.Error("已 resolved 不应能再认领")
	}
}

// 确保 errors 被使用
var _ = errors.New
