package billing

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// memFulfillment 是 FulfillmentRepository 的内存实现。
//
// 刻意**按 state 筛**而不是按 flag 筛——这正是生产 SQL 必须遵守的契约，
// 假实现与生产实现在这一点上保持一致，测试才有意义。
type memFulfillment struct {
	items      map[uint64]*Invoice
	pendingSet map[uint64]bool
	notes      map[uint64]string
	opErr      error
	listErr    error
	lastLimit  int32
}

func newMemFulfillment(items ...*Invoice) *memFulfillment {
	m := &memFulfillment{
		items:      map[uint64]*Invoice{},
		pendingSet: map[uint64]bool{},
		notes:      map[uint64]string{},
	}
	for _, i := range items {
		c := *i
		m.items[i.ID] = &c
	}
	return m
}

func (m *memFulfillment) touch(invoiceID uint64) error {
	if m.opErr != nil {
		return m.opErr
	}
	if _, ok := m.items[invoiceID]; !ok {
		return ErrInvoiceNotFound
	}
	return nil
}

func (m *memFulfillment) MarkPending(_ context.Context, invoiceID uint64) error {
	if err := m.touch(invoiceID); err != nil {
		return err
	}
	m.pendingSet[invoiceID] = true
	m.items[invoiceID].FulfillmentPending = true
	return nil
}

func (m *memFulfillment) ClearPending(_ context.Context, invoiceID uint64) error {
	if err := m.touch(invoiceID); err != nil {
		return err
	}
	m.pendingSet[invoiceID] = false
	m.items[invoiceID].FulfillmentPending = false
	return nil
}

func (m *memFulfillment) FlagRequiresRefund(_ context.Context, invoiceID uint64, note string) error {
	if err := m.touch(invoiceID); err != nil {
		return err
	}
	inv := m.items[invoiceID]
	// flag 只置不清：即便重复打标也保持 true。
	inv.RequiresRefund = true
	inv.RequiresRefundState = RefundStateFlagged
	m.notes[invoiceID] = note
	return nil
}

func (m *memFulfillment) ClearRequiresRefund(_ context.Context, invoiceID uint64, note string) error {
	if err := m.touch(invoiceID); err != nil {
		return err
	}
	inv := m.items[invoiceID]
	// 关键：只改 state，flag 保持不动。
	inv.RequiresRefundState = RefundStateCleared
	m.notes[invoiceID] = note
	return nil
}

func (m *memFulfillment) ListRequiringRefund(_ context.Context, limit int32) ([]Invoice, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	m.lastLimit = limit
	var out []Invoice
	for id := uint64(1); id <= 100; id++ {
		inv, ok := m.items[id]
		if !ok || inv.RequiresRefundState != RefundStateFlagged {
			continue
		}
		out = append(out, *inv)
		if len(out) >= int(limit) {
			break
		}
	}
	return out, nil
}

func newFulfillmentSvc(t *testing.T, items ...*Invoice) (*FulfillmentService, *memFulfillment) {
	t.Helper()
	repo := newMemFulfillment(items...)
	s, err := NewFulfillmentService(repo)
	if err != nil {
		t.Fatalf("NewFulfillmentService: %v", err)
	}
	return s, repo
}

// TestNewFulfillmentServiceRejectsNil 构造时拒绝 nil 仓储。
func TestNewFulfillmentServiceRejectsNil(t *testing.T) {
	s, err := NewFulfillmentService(nil)
	if err == nil {
		t.Fatalf("期望报错，实际返回服务 %+v", s)
	}
	if s != nil {
		t.Errorf("构造失败时应返回 nil 服务，实际 %+v", s)
	}
}

// TestFlagForRefundRejectsBadInput 拒绝路径：ID=0、原因为空/纯空白。
func TestFlagForRefundRejectsBadInput(t *testing.T) {
	s, repo := newFulfillmentSvc(t, testInvoice(1))
	cases := []struct {
		name      string
		invoiceID uint64
		reason    string
	}{
		{"ID 为 0", 0, "上游开通失败"},
		{"原因为空", 1, ""},
		{"原因纯空白", 1, "   \t\n "},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := s.FlagForRefund(context.Background(), c.invoiceID, c.reason); err == nil {
				t.Fatal("期望报错，实际通过")
			}
		})
	}
	// 拒绝路径不得产生任何写入。
	if repo.items[1].RequiresRefund {
		t.Error("校验失败时不应改动 flag")
	}
	if repo.items[1].RequiresRefundState != RefundStateNone {
		t.Errorf("校验失败时 state 被改为 %q", repo.items[1].RequiresRefundState)
	}
}

// TestFlagForRefundSetsFlagAndState 打标后 flag=1 且 state='flagged'。
func TestFlagForRefundSetsFlagAndState(t *testing.T) {
	s, repo := newFulfillmentSvc(t, testInvoice(1))
	if ferr := s.FlagForRefund(context.Background(), 1, "上游开通失败"); ferr != nil {
		t.Fatalf("FlagForRefund: %v", ferr)
	}
	got := repo.items[1]
	if !got.RequiresRefund {
		t.Error("flag 应为 true")
	}
	if got.RequiresRefundState != RefundStateFlagged {
		t.Errorf("state = %q，期望 %q", got.RequiresRefundState, RefundStateFlagged)
	}
	if got.RequiresRefundState.BlocksRenewal() != true {
		t.Error("flagged 必须阻断自动续费")
	}
	if repo.notes[1] != "上游开通失败" {
		t.Errorf("原因未记录，得到 %q", repo.notes[1])
	}
}

// TestFlagForRefundIsIdempotent 重复打标不报错，flag 保持 1。
func TestFlagForRefundIsIdempotent(t *testing.T) {
	s, repo := newFulfillmentSvc(t, testInvoice(1))
	for i := 0; i < 3; i++ {
		if err := s.FlagForRefund(context.Background(), 1, "重试打标"); err != nil {
			t.Fatalf("第 %d 次 FlagForRefund: %v", i+1, err)
		}
	}
	if !repo.items[1].RequiresRefund {
		t.Error("重复打标后 flag 不应被清")
	}
	if repo.items[1].RequiresRefundState != RefundStateFlagged {
		t.Errorf("state = %q，期望 flagged", repo.items[1].RequiresRefundState)
	}
}

// TestFlagForRefundWrapsRepoError 仓储错误必须带上下文返回。
func TestFlagForRefundWrapsRepoError(t *testing.T) {
	s, repo := newFulfillmentSvc(t, testInvoice(1))
	repo.opErr = errors.New("db down")
	err := s.FlagForRefund(context.Background(), 1, "上游失败")
	if err == nil {
		t.Fatal("期望报错")
	}
	if !errors.Is(err, repo.opErr) {
		t.Errorf("应保留底层错误，得到 %v", err)
	}
	if !strings.Contains(err.Error(), "打退款标记失败") {
		t.Errorf("错误缺少操作上下文: %v", err)
	}
}

// TestClearRefundFlagKeepsFlag 退款成功清除：state='cleared'，flag 仍为 1。
//
// 这是 C-BIL-031d 的核心断言：flag 是审计痕迹，清状态不等于抹掉历史。
func TestClearRefundFlagKeepsFlag(t *testing.T) {
	s, repo := newFulfillmentSvc(t, testInvoice(1))
	if ferr := s.FlagForRefund(context.Background(), 1, "上游失败"); ferr != nil {
		t.Fatalf("FlagForRefund: %v", ferr)
	}
	if err := s.ClearRefundFlag(context.Background(), 1, "退款单 RF20261117001"); err != nil {
		t.Fatalf("ClearRefundFlag: %v", err)
	}
	got := repo.items[1]
	if !got.RequiresRefund {
		t.Error("flag 必须保持 true（审计痕迹）")
	}
	if got.RequiresRefundState != RefundStateCleared {
		t.Errorf("state = %q，期望 cleared", got.RequiresRefundState)
	}
	if got.RequiresRefundState.BlocksRenewal() {
		t.Error("cleared 不得再阻断续费，否则用户续费被永久阻断")
	}
	if repo.notes[1] != "退款单 RF20261117001" {
		t.Errorf("清除说明未记录，得到 %q", repo.notes[1])
	}
}

// TestClearRefundFlagRejectsBadInput 拒绝路径：ID=0、说明为空/纯空白。
func TestClearRefundFlagRejectsBadInput(t *testing.T) {
	s, _ := newFulfillmentSvc(t, testInvoice(1))
	cases := []struct {
		name      string
		invoiceID uint64
		note      string
	}{
		{"ID 为 0", 0, "退款单 R1"},
		{"说明为空", 1, ""},
		{"说明纯空白", 1, " \t "},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := s.ClearRefundFlag(context.Background(), c.invoiceID, c.note); err == nil {
				t.Fatal("期望报错，实际通过")
			}
		})
	}
}

// TestClearRefundFlagWrapsRepoError 仓储错误必须带上下文返回。
func TestClearRefundFlagWrapsRepoError(t *testing.T) {
	s, repo := newFulfillmentSvc(t, testInvoice(1))
	repo.opErr = errors.New("db down")
	err := s.ClearRefundFlag(context.Background(), 1, "退款单 R1")
	if err == nil {
		t.Fatal("期望报错")
	}
	if !errors.Is(err, repo.opErr) {
		t.Errorf("应保留底层错误，得到 %v", err)
	}
	if !strings.Contains(err.Error(), "清除退款标记失败") {
		t.Errorf("错误缺少操作上下文: %v", err)
	}
}

// TestListAwaitingRefundFiltersByState 只列 flagged；已 cleared 的（flag 仍为 1）不得出现。
func TestListAwaitingRefundFiltersByState(t *testing.T) {
	pending := testInvoice(1)
	done := testInvoice(2)
	done.RequiresRefund = true
	done.RequiresRefundState = RefundStateCleared

	s, _ := newFulfillmentSvc(t, pending, testInvoice(3), done)
	list, err := s.ListAwaitingRefund(context.Background(), 10)
	if err != nil {
		t.Fatalf("ListAwaitingRefund: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("初始应无待退款账单，实际 %d 条", len(list))
	}

	if ferr := s.FlagForRefund(context.Background(), 1, "上游失败"); ferr != nil {
		t.Fatalf("FlagForRefund: %v", ferr)
	}

	list, err = s.ListAwaitingRefund(context.Background(), 10)
	if err != nil {
		t.Fatalf("ListAwaitingRefund: %v", err)
	}
	if len(list) != 1 || list[0].ID != 1 {
		t.Fatalf("期望只返回账单 1，实际 %+v", list)
	}
	for _, inv := range list {
		if inv.ID == 2 {
			// 这张 flag=1 但 state=cleared：按 flag 筛会错误地把已退款账单再列出来。
			t.Error("已清除的账单（flag=1, state=cleared）不应出现在待退款队列")
		}
	}
}

// TestListAwaitingRefundNormalizesLimit limit 非法时归一到默认 50。
func TestListAwaitingRefundNormalizesLimit(t *testing.T) {
	cases := []int32{0, -5, MaxPageSize + 1, 10000}
	for _, in := range cases {
		s, repo := newFulfillmentSvc(t, testInvoice(1))
		if _, err := s.ListAwaitingRefund(context.Background(), in); err != nil {
			t.Fatalf("limit=%d: %v", in, err)
		}
		if repo.lastLimit != defaultAwaitingRefundLimit {
			t.Errorf("limit=%d 未归一，仓储收到 %d", in, repo.lastLimit)
		}
	}

	s, repo := newFulfillmentSvc(t, testInvoice(1))
	if _, err := s.ListAwaitingRefund(context.Background(), 7); err != nil {
		t.Fatalf("limit=7: %v", err)
	}
	if repo.lastLimit != 7 {
		t.Errorf("合法 limit 被改动，仓储收到 %d", repo.lastLimit)
	}
}

// TestListAwaitingRefundReturnsEmptySlice 仓储返回 nil 时归一为空切片。
func TestListAwaitingRefundReturnsEmptySlice(t *testing.T) {
	s, _ := newFulfillmentSvc(t, testInvoice(1))
	list, err := s.ListAwaitingRefund(context.Background(), 10)
	if err != nil {
		t.Fatalf("ListAwaitingRefund: %v", err)
	}
	if list == nil {
		t.Error("应返回空切片而非 nil（避免 JSON null）")
	}
}

// TestListAwaitingRefundWrapsRepoError 仓储错误必须带上下文返回。
func TestListAwaitingRefundWrapsRepoError(t *testing.T) {
	s, repo := newFulfillmentSvc(t, testInvoice(1))
	repo.listErr = errors.New("db down")
	_, err := s.ListAwaitingRefund(context.Background(), 10)
	if err == nil {
		t.Fatal("期望报错")
	}
	if !errors.Is(err, repo.listErr) {
		t.Errorf("应保留底层错误，得到 %v", err)
	}
	if !strings.Contains(err.Error(), "查询待退款账单失败") {
		t.Errorf("错误缺少操作上下文: %v", err)
	}
}

// TestFulfillmentPendingRoundTrip 履约标记可置可清，且与退款标记互不影响。
func TestFulfillmentPendingRoundTrip(t *testing.T) {
	s, repo := newFulfillmentSvc(t, testInvoice(1))
	if err := s.MarkFulfillmentPending(context.Background(), 1); err != nil {
		t.Fatalf("MarkFulfillmentPending: %v", err)
	}
	if !repo.items[1].FulfillmentPending {
		t.Error("应标记为履约待完成")
	}
	if repo.items[1].RequiresRefund {
		t.Error("履约待完成不得顺带打退款标记")
	}

	if err := s.ClearFulfillmentPending(context.Background(), 1); err != nil {
		t.Fatalf("ClearFulfillmentPending: %v", err)
	}
	if repo.items[1].FulfillmentPending {
		t.Error("履约标记应被清除")
	}
}

// TestFulfillmentPendingRejectsZeroID 拒绝路径：ID=0。
func TestFulfillmentPendingRejectsZeroID(t *testing.T) {
	s, _ := newFulfillmentSvc(t, testInvoice(1))
	if err := s.MarkFulfillmentPending(context.Background(), 0); err == nil {
		t.Error("MarkFulfillmentPending(0) 应报错")
	}
	if err := s.ClearFulfillmentPending(context.Background(), 0); err == nil {
		t.Error("ClearFulfillmentPending(0) 应报错")
	}
}

// TestFulfillmentPendingWrapsRepoError 履约两个写操作的错误必须带上下文。
func TestFulfillmentPendingWrapsRepoError(t *testing.T) {
	s, repo := newFulfillmentSvc(t, testInvoice(1))
	repo.opErr = errors.New("db down")

	err := s.MarkFulfillmentPending(context.Background(), 1)
	if err == nil || !errors.Is(err, repo.opErr) || !strings.Contains(err.Error(), "标记履约待完成失败") {
		t.Errorf("MarkFulfillmentPending 错误不符合预期: %v", err)
	}

	err = s.ClearFulfillmentPending(context.Background(), 1)
	if err == nil || !errors.Is(err, repo.opErr) || !strings.Contains(err.Error(), "清除履约待完成标记失败") {
		t.Errorf("ClearFulfillmentPending 错误不符合预期: %v", err)
	}
}
