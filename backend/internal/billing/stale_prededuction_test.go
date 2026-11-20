package billing

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// memStale 是 StalePreDeductionRepository 的内存实现。
type memStale struct {
	items  map[uint64]*StalePreDeduction
	insErr error
	delErr error
}

func newMemStale(items ...*StalePreDeduction) *memStale {
	m := &memStale{items: map[uint64]*StalePreDeduction{}}
	for _, d := range items {
		c := *d
		m.items[d.InvoiceID] = &c
	}
	return m
}

func (m *memStale) Insert(_ context.Context, d *StalePreDeduction) error {
	if m.insErr != nil {
		return m.insErr
	}
	c := *d
	m.items[d.InvoiceID] = &c
	return nil
}

func (m *memStale) ListStale(_ context.Context, before time.Time, limit int32) ([]StalePreDeduction, error) {
	var out []StalePreDeduction
	for id := uint64(1); id <= 100; id++ {
		if d, ok := m.items[id]; ok && d.CreatedAt.Before(before) {
			out = append(out, *d)
			if len(out) >= int(limit) {
				break
			}
		}
	}
	return out, nil
}

func (m *memStale) Delete(_ context.Context, invoiceID uint64) error {
	if m.delErr != nil {
		return m.delErr
	}
	delete(m.items, invoiceID)
	return nil
}

// memBalance 记录回补调用。
type memBalance struct {
	restored []int64
	err      error
	// sawTx 记录 Restore 收到的 ctx 是否带事务作用域（回归断言用）。
	sawTx bool
}

// Deduct 只为满足 BalanceOperator；账单维度必须与生产契约同形，
// 否则该替身在签名漂移后仍会编译，掩盖真实桥接的不一致。
func (b *memBalance) Deduct(context.Context, uint64, uint64, int64, string) (string, error) {
	return "ref", nil
}

func (b *memBalance) Restore(ctx context.Context, _ uint64, cents int64, _ string) error {
	b.sawTx = txScopeFrom(ctx) != nil
	if b.err != nil {
		return b.err
	}
	b.restored = append(b.restored, cents)
	return nil
}

func newStaleSvc(t *testing.T, repo StalePreDeductionRepository, invs InvoiceRepository, bal BalanceOperator, now time.Time) *StalePreDeductionService {
	t.Helper()
	s, err := NewStalePreDeductionService(repo, invs, bal, &okLocks{}, &fakeTxRunner{commit: true},
		time.Hour, func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewStalePreDeductionService: %v", err)
	}
	return s
}

func staleItem(created time.Time) *StalePreDeduction {
	return &StalePreDeduction{
		InvoiceID: 1, UserID: testUserID, AmountCents: 500,
		DeductRef: "ref-1", CreatedAt: created,
	}
}

// TestReleaseStaleRestores 超时的预扣被回补。
func TestReleaseStaleRestores(t *testing.T) {
	now := time.Now()
	// 3 小时前预扣（超过 1 小时 ttl）
	repo := newMemStale(staleItem(now.Add(-3 * time.Hour)))
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	bal := &memBalance{}

	s := newStaleSvc(t, repo, newMemInvoices(inv), bal, now)
	res, err := s.ReleaseStale(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.Released != 1 {
		t.Fatalf("应回补 1 笔，实际 %d（details: %v）", res.Released, res.Details)
	}
	if len(bal.restored) != 1 || bal.restored[0] != 500 {
		t.Errorf("回补金额不符: %v", bal.restored)
	}
	if len(repo.items) != 0 {
		t.Error("回补成功后记录应删除")
	}
	// 回归：Restore 必须在事务内，否则真实桥接的 ApplyDeltaWithLock 必然 500，
	// 悬挂预扣永远释放不掉（与 BE-PAY-1 同源）。
	if !bal.sawTx {
		t.Fatal("Restore 收到的 ctx 无事务作用域：真实 BalanceBridge 会失败")
	}
}

// TestReleaseStaleSkipsPaidInvoice **已付款的账单不能回补**。
//
// 这是最关键的保护：用户其实付了网关部分、账单已置 paid，
// 此时回补预扣会造成「既付款又退回余额」的双重得利。
func TestReleaseStaleSkipsPaidInvoice(t *testing.T) {
	now := time.Now()
	repo := newMemStale(staleItem(now.Add(-3 * time.Hour)))
	inv := testInvoice(1)
	inv.Status = InvoicePaid // 用户其实付了
	bal := &memBalance{}

	s := newStaleSvc(t, repo, newMemInvoices(inv), bal, now)
	res, err := s.ReleaseStale(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.Released != 0 {
		t.Fatal("已付款账单不应回补")
	}
	if res.Skipped != 1 {
		t.Errorf("应记为 skipped，实际 %+v", res)
	}
	if len(bal.restored) != 0 {
		t.Error("不应调用回补")
	}
	if len(repo.items) != 1 {
		t.Error("跳过时记录应保留（供人工核对）")
	}
}

// TestReleaseStaleSkipsNonUnpaid 其它终态也不回补。
func TestReleaseStaleSkipsNonUnpaid(t *testing.T) {
	now := time.Now()
	for _, st := range []InvoiceStatus{InvoiceCancelled, InvoiceRefunded} {
		repo := newMemStale(staleItem(now.Add(-3 * time.Hour)))
		inv := testInvoice(1)
		inv.Status = st
		bal := &memBalance{}

		s := newStaleSvc(t, repo, newMemInvoices(inv), bal, now)
		res, err := s.ReleaseStale(context.Background(), 10)
		if err != nil {
			t.Fatal(err)
		}
		if res.Released != 0 || len(bal.restored) != 0 {
			t.Errorf("状态 %q 不应回补", st)
		}
	}
}

// TestReleaseStaleIgnoresFresh 未超时的预扣不动。
func TestReleaseStaleIgnoresFresh(t *testing.T) {
	now := time.Now()
	// 30 分钟前，未超过 1 小时 ttl
	repo := newMemStale(staleItem(now.Add(-30 * time.Minute)))
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	bal := &memBalance{}

	s := newStaleSvc(t, repo, newMemInvoices(inv), bal, now)
	res, err := s.ReleaseStale(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.Scanned != 0 {
		t.Errorf("未超时不应被扫到，实际 %d", res.Scanned)
	}
}

// TestReleaseStaleKeepsRecordOnRestoreFailure 回补失败保留记录待重试。
func TestReleaseStaleKeepsRecordOnRestoreFailure(t *testing.T) {
	now := time.Now()
	repo := newMemStale(staleItem(now.Add(-3 * time.Hour)))
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	bal := &memBalance{err: errors.New("余额服务不可用")}

	s := newStaleSvc(t, repo, newMemInvoices(inv), bal, now)
	res, err := s.ReleaseStale(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.Failed != 1 {
		t.Errorf("应记为 failed，实际 %+v", res)
	}
	if len(repo.items) != 1 {
		t.Error("回补失败时记录必须保留（下轮重试）")
	}
	if !strings.Contains(res.Details[0], "回补失败") {
		t.Errorf("应记录失败原因，实际 %v", res.Details)
	}
}

// TestReleaseStaleKeepsRecordOnDeleteFailure 回补成功但删记录失败也要报告。
func TestReleaseStaleKeepsRecordOnDeleteFailure(t *testing.T) {
	now := time.Now()
	repo := newMemStale(staleItem(now.Add(-3 * time.Hour)))
	repo.delErr = errors.New("删除失败")
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	bal := &memBalance{}

	s := newStaleSvc(t, repo, newMemInvoices(inv), bal, now)
	res, err := s.ReleaseStale(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	// 钱已经退了，但记录还在——下次重扫会因账单状态已变而跳过
	if res.Failed != 1 {
		t.Errorf("应记为 failed，实际 %+v", res)
	}
	if len(bal.restored) != 1 {
		t.Error("回补本身应已成功")
	}
}

// TestRecordValidation 记录悬挂预扣的入参校验。
func TestRecordValidation(t *testing.T) {
	now := time.Now()
	s := newStaleSvc(t, newMemStale(), newMemInvoices(), &memBalance{}, now)

	cases := []struct {
		name string
		mod  func(*StalePreDeduction)
	}{
		{"invoiceID 为 0", func(d *StalePreDeduction) { d.InvoiceID = 0 }},
		{"userID 为 0", func(d *StalePreDeduction) { d.UserID = 0 }},
		{"金额为 0", func(d *StalePreDeduction) { d.AmountCents = 0 }},
		{"缺凭证", func(d *StalePreDeduction) { d.DeductRef = "" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := staleItem(now)
			c.mod(d)
			if err := s.Record(context.Background(), d); err == nil {
				t.Error("应报错")
			}
		})
	}
}

// TestNewStaleServiceRejectsNil 依赖不得为 nil。
func TestNewStaleServiceRejectsNil(t *testing.T) {
	repo := newMemStale()
	invs := newMemInvoices()
	bal := &memBalance{}

	locks := &okLocks{}
	tx := &fakeTxRunner{commit: true}
	if _, err := NewStalePreDeductionService(nil, invs, bal, locks, tx, 0, nil); err == nil {
		t.Error("nil repo 应报错")
	}
	if _, err := NewStalePreDeductionService(repo, nil, bal, locks, tx, 0, nil); err == nil {
		t.Error("nil invoices 应报错")
	}
	if _, err := NewStalePreDeductionService(repo, invs, nil, locks, tx, 0, nil); err == nil {
		t.Error("nil balance 应报错")
	}
	if _, err := NewStalePreDeductionService(repo, invs, bal, nil, tx, 0, nil); err == nil {
		t.Error("nil locks 应报错（否则会与支付路径竞态）")
	}
	if _, err := NewStalePreDeductionService(repo, invs, bal, locks, nil, 0, nil); err == nil {
		t.Error("nil tx 应报错（回补的 ApplyDeltaWithLock 需要活跃事务）")
	}
}
