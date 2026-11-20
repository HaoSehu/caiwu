package adapter

// billing 适配器的装配自测。
//
// 目的不是覆盖 SQL 语义（那需要真实数据库与迁移），而是钉死三件**装配期**事实：
//
//  1. 三个仓储适配器与锁/事务执行器满足 billing 域的全部消费方接口
//     （编译期断言已在生产文件中，这里再逐条验证「真的能被构造出来」）；
//  2. billing 的四个服务（订单/账单/余额支付/退款闭环）以及 HTTP handler
//     能仅由这些适配器 + 能力替身构造成功——这正是本批次「让 billing 能接线」
//     的验收条件；
//  3. 锁的互斥语义与错误面（进程内实现按 ctx 取消、Redis 实现拒绝 nil）。
//
// 用 `sql.Open` 拿一个**惰性**连接池：它不会拨号，构造适配器足够，
// 也不会让测试依赖本机 MySQL。

import (
	"context"
	"database/sql"
	"errors"
	"github.com/go-chi/chi/v5"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	// 注册 mysql 驱动：sql.Open 只按名字解析，不拨号。
	_ "github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/platform/authz"
)

// lazyDB 返回一个永不拨号的 *sql.DB（构造适配器用）。
func lazyDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("mysql", "user:pass@tcp(127.0.0.1:1)/caiwu_test")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// ── 能力替身（测试专用，不参与生产装配） ──

type billingTestAuditor struct{ calls int32 }

func (a *billingTestAuditor) Record(context.Context, string, string, uint64, string) error {
	atomic.AddInt32(&a.calls, 1)
	return nil
}

type billingTestBalance struct{}

// Deduct 的账单 ID 参数与生产契约一致（新增参数后，装配期替身若不同步
// 会在编译期暴露，而不是等到 NewInvoicePaymentService 时才发现）。
func (billingTestBalance) Deduct(context.Context, uint64, uint64, int64, string) (string, error) {
	return "ref-1", nil
}

func (billingTestBalance) Restore(context.Context, uint64, int64, string) error { return nil }

type billingTestGateway struct{}

func (billingTestGateway) Precreate(context.Context, *billing.Payment) (string, error) {
	return "https://pay.example.com/x", nil
}

func (billingTestGateway) Query(context.Context, *billing.Payment) (*billing.PaymentQueryResult, error) {
	return &billing.PaymentQueryResult{Status: billing.PaymentPending}, nil
}

type billingTestRevoker struct{}

func (billingTestRevoker) RevokeForInvoice(context.Context, uint64, string) error { return nil }

type billingTestProvisioner struct{}

func (billingTestProvisioner) Provision(context.Context, uint64, uint64, uint64) (uint64, error) {
	return 1, nil
}

// TestBillingAdaptersRejectNilDB 三个仓储 + 事务执行器 + Redis 锁都必须拒绝 nil。
func TestBillingAdaptersRejectNilDB(t *testing.T) {
	if _, err := NewBillingOrderRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造订单适配器")
	}
	if _, err := NewBillingInvoiceRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造账单适配器")
	}
	if _, err := NewBillingPaymentRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造支付适配器")
	}
	if _, err := NewBillingTxRunner(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造事务执行器")
	}
	if _, err := NewRedisBillingLock(nil); err == nil {
		t.Fatal("nil Redis 应拒绝构造分布式账单锁（不能静默回退到进程内实现）")
	}
}

// TestBillingHandlerConstructible 是本批次的核心验收：只用适配器 + 能力替身
// 就能把 billing 的四个服务与 HTTP handler 装出来。
//
// 任何一处构造器仍要求具体实现类型，这里就会编译失败（而不是运行时才发现
// cmd/ 无法接线）。
func TestBillingHandlerConstructible(t *testing.T) {
	db := lazyDB(t)

	orders, err := NewBillingOrderRepo(db)
	if err != nil {
		t.Fatalf("NewBillingOrderRepo: %v", err)
	}
	invoices, err := NewBillingInvoiceRepo(db)
	if err != nil {
		t.Fatalf("NewBillingInvoiceRepo: %v", err)
	}
	payments, err := NewBillingPaymentRepo(db)
	if err != nil {
		t.Fatalf("NewBillingPaymentRepo: %v", err)
	}
	tx, err := NewBillingTxRunner(db)
	if err != nil {
		t.Fatalf("NewBillingTxRunner: %v", err)
	}
	locks := NewMemoryBillingLock()
	auditor := &billingTestAuditor{}

	orderSvc, err := billing.NewOrderService(orders)
	if err != nil {
		t.Fatalf("NewOrderService: %v", err)
	}
	invoiceSvc, err := billing.NewInvoiceService(invoices)
	if err != nil {
		t.Fatalf("NewInvoiceService: %v", err)
	}
	// 余额支付：InvoiceRepository（只读）+ InvoiceUpdater（MarkPaid）+ TxRunner。
	// 事务是必须的：BalanceBridge.Deduct 需要 ctx 上有 txScope（BE-PAY-1）。
	paySvc, err := billing.NewInvoicePaymentService(
		invoices, billingTestBalance{}, invoices, locks, auditor, tx)
	if err != nil {
		t.Fatalf("NewInvoicePaymentService: %v", err)
	}
	// 网关支付服务：证明 PaymentRepository 与 InvoiceRepository 同时可用。
	if _, perr := billing.NewPaymentService(payments, invoices, locks, auditor, billingTestGateway{}); perr != nil {
		t.Fatalf("NewPaymentService: %v", perr)
	}
	refundSvc, err := billing.NewRefundService(&billingTestRefundRepo{}, billingTestRevoker{}, auditor, locks)
	if err != nil {
		t.Fatalf("NewRefundService: %v", err)
	}
	// 运营闭环：Refunder 接口而非具体 *RefundService（正是本批修改点）。
	if _, werr := billing.NewRefundWorkflow(&billingTestRefundWorkflowRepo{}, refundSvc); werr != nil {
		t.Fatalf("NewRefundWorkflow: %v", werr)
	}
	// 履约编排：FulfillmentMarker 接口而非具体 *FulfillmentService。
	fulfill, err := billing.NewFulfillmentService(&billingTestFulfillmentRepo{})
	if err != nil {
		t.Fatalf("NewFulfillmentService: %v", err)
	}
	if _, aerr := billing.NewActivateService(billingTestProvisioner{}, fulfill, orders, invoices, tx); aerr != nil {
		t.Fatalf("NewActivateService: %v", aerr)
	}
	// 下单：OrderWriter + InvoiceWriter + TxRunner 同事务。
	if _, oerr := billing.NewPlaceOrderService(orders, invoices, tx, nil); oerr != nil {
		t.Fatalf("NewPlaceOrderService: %v", oerr)
	}

	// HTTP handler 需要四个服务 + Claims 访问器。用真实的 authz.Claims
	// 访问器类型验证 Deps 的签名能被装配层直接满足。
	handler, err := billing.NewHandler(billing.Deps{
		Orders:     orderSvc,
		Invoices:   invoiceSvc,
		Payments:   paySvc,
		Refunds:    mustWorkflow(t, &billingTestRefundWorkflowRepo{}, refundSvc),
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) { return nil, false },
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	if handler == nil {
		t.Fatal("NewHandler 返回 nil handler")
	}
	// 两个 Mount 都必须能执行（chi 对重复路由会 panic，这里也顺带验证）。
	router := chi.NewRouter()
	handler.MountClient(router)
	handler.MountAdmin(router)
}

// mustWorkflow 构造退款闭环（测试辅助）。
func mustWorkflow(t *testing.T, repo billing.RefundWorkflowRepository, refunder billing.Refunder) *billing.RefundWorkflow {
	t.Helper()
	w, err := billing.NewRefundWorkflow(repo, refunder)
	if err != nil {
		t.Fatalf("NewRefundWorkflow: %v", err)
	}
	return w
}

// ── MemoryBillingLock ──

// TestMemoryBillingLockSerializes 同一账单的并发临界区必须串行。
func TestMemoryBillingLockSerializes(t *testing.T) {
	lk := NewMemoryBillingLock()
	var inside, maxInside int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := lk.WithInvoiceLock(context.Background(), 7, func(context.Context) error {
				n := atomic.AddInt32(&inside, 1)
				for {
					cur := atomic.LoadInt32(&maxInside)
					if n <= cur || atomic.CompareAndSwapInt32(&maxInside, cur, n) {
						break
					}
				}
				time.Sleep(time.Millisecond)
				atomic.AddInt32(&inside, -1)
				return nil
			})
			if err != nil {
				t.Errorf("WithInvoiceLock: %v", err)
			}
		}()
	}
	wg.Wait()
	if maxInside > 1 {
		t.Fatalf("同一账单的临界区被并发进入（max=%d），锁没有串行化", maxInside)
	}
}

// TestMemoryBillingLockDifferentInvoicesRunConcurrently 不同账单可以并行——
// 锁粒度必须是账单级，全局锁会把无关请求串死。
func TestMemoryBillingLockDifferentInvoicesRunConcurrently(t *testing.T) {
	lk := NewMemoryBillingLock()
	release := make(chan struct{})
	entered := make(chan struct{})
	held := make(chan error, 1)
	go func() {
		// 占锁 goroutine 的错误交给测试主体判断，不在这里丢弃。
		held <- lk.WithInvoiceLock(context.Background(), 1, func(context.Context) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := lk.WithInvoiceLock(ctx, 2, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("不同账单之间不应互相阻塞: %v", err)
	}
	close(release)
	if err := <-held; err != nil {
		t.Fatalf("占锁 goroutine 出错: %v", err)
	}
}

// TestMemoryBillingLockHonorsContextCancel 等锁必须能被 ctx 取消。
func TestMemoryBillingLockHonorsContextCancel(t *testing.T) {
	lk := NewMemoryBillingLock()
	release := make(chan struct{})
	entered := make(chan struct{})
	held := make(chan error, 1)
	go func() {
		held <- lk.WithInvoiceLock(context.Background(), 1, func(context.Context) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	err := lk.WithInvoiceLock(ctx, 1, func(context.Context) error { return nil })
	if !errors.Is(err, ErrBillingLockBusy) {
		t.Fatalf("等锁超时应返回 ErrBillingLockBusy，实际 %v", err)
	}
	close(release)
	if herr := <-held; herr != nil {
		t.Fatalf("占锁 goroutine 出错: %v", herr)
	}
}

// TestBillingLockRejectsNilCallback 回调为 nil 必须是显式错误而非 panic。
func TestBillingLockRejectsNilCallback(t *testing.T) {
	if err := NewMemoryBillingLock().WithInvoiceLock(context.Background(), 1, nil); err == nil {
		t.Fatal("nil 回调应被拒绝")
	}
}

// ── 状态映射 ──

// TestBillingPaymentStatusMapping 域状态与库内枚举必须双向一致。
//
// 重点：域的 `failed` 在库里不存在（旧库 4 = cancelled），映射必须是
// failed → cancelled → failed，而不是把它当成未知值报错或静默保留。
func TestBillingPaymentStatusMapping(t *testing.T) {
	cases := []struct {
		in   billing.PaymentStatus
		db   string
		back billing.PaymentStatus
	}{
		{billing.PaymentPending, "pending", billing.PaymentPending},
		{billing.PaymentSucceeded, "succeeded", billing.PaymentSucceeded},
		{billing.PaymentFailed, "cancelled", billing.PaymentFailed},
		{billing.PaymentRefunded, "refunded", billing.PaymentRefunded},
	}
	for _, c := range cases {
		got, err := billingPaymentStatusToDB(c.in)
		if err != nil {
			t.Fatalf("%s 落库映射失败: %v", c.in, err)
		}
		if got != c.db {
			t.Errorf("%s 应映射为 %q，实际 %q", c.in, c.db, got)
		}
		back, err := billingPaymentStatusFromDB(c.db)
		if err != nil {
			t.Fatalf("%q 读取映射失败: %v", c.db, err)
		}
		if back != c.back {
			t.Errorf("%q 应映射回 %s，实际 %s", c.db, c.back, back)
		}
	}
	if _, err := billingPaymentStatusFromDB("unknown"); err == nil {
		t.Fatal("未知库内状态必须报错，不能静默映射成零值")
	}
	if _, err := billingPaymentStatusToDB(billing.PaymentStatus("bogus")); err == nil {
		t.Fatal("未知域状态必须报错")
	}
}

// ── 仓储契约替身 ──

type billingTestRefundRepo struct{}

func (*billingTestRefundRepo) SumRefundedForInvoice(context.Context, uint64) (int64, error) {
	return 0, nil
}

func (*billingTestRefundRepo) InsertRefund(context.Context, *billing.RefundRecord) (uint64, error) {
	return 1, nil
}

type billingTestRefundWorkflowRepo struct{}

func (*billingTestRefundWorkflowRepo) ListByState(context.Context, billing.RequiresRefundState, int32) ([]billing.Invoice, error) {
	return nil, nil
}

func (*billingTestRefundWorkflowRepo) TransitionState(context.Context, uint64, billing.RequiresRefundState, billing.RequiresRefundState, string) (int64, error) {
	return 1, nil
}

func (*billingTestRefundWorkflowRepo) CountByState(context.Context, billing.RequiresRefundState) (int64, error) {
	return 0, nil
}

type billingTestFulfillmentRepo struct{}

func (*billingTestFulfillmentRepo) MarkPending(context.Context, uint64) error  { return nil }
func (*billingTestFulfillmentRepo) ClearPending(context.Context, uint64) error { return nil }
func (*billingTestFulfillmentRepo) FlagRequiresRefund(context.Context, uint64, string) error {
	return nil
}

func (*billingTestFulfillmentRepo) ClearRequiresRefund(context.Context, uint64, string) error {
	return nil
}

func (*billingTestFulfillmentRepo) ListRequiringRefund(context.Context, int32) ([]billing.Invoice, error) {
	return nil, nil
}

// ── 退款处理依据（requires_refund_note）必须落库 ──

// TestTransitionStateSQLWritesNote 钉死「处理依据不得丢弃」。
//
// 审计条目 CONTRACT-NOTE-1 / BE-REFUND-NOTE-DROPPED：`TransitionState` 的
// `note` 以前被 `_ = note` 丢弃，且注释谎称「库里没有该列」——而迁移 000010
// 的 `requires_refund_note` 一直存在。运营事后无法还原「为什么这张单被冲抵」。
//
// 这是 SQL 形状测试（不需要数据库，见 ADR-011）：真实执行语义仍需集成测试。
func TestTransitionStateSQLWritesNote(t *testing.T) {
	if !strings.Contains(transitionStateSQL, "requires_refund_note") {
		t.Fatal("TransitionState 必须写 requires_refund_note（处理依据是唯一的事后解释）")
	}
	if !strings.Contains(transitionStateSQL, "NULLIF(?, '')") {
		t.Fatal("note 为空时必须保留库内原值，不得把上一步的依据清空")
	}
	if !strings.Contains(transitionStateSQL, "WHERE id = ? AND requires_refund_state = ?") {
		t.Fatal("状态推进必须以 id + 前置状态做 CAS")
	}
	// 参数顺序：state、note、id、from。
	if n := strings.Count(transitionStateSQL, "?"); n != 4 {
		t.Fatalf("占位符应为 4 个（state/note/id/from），实际 %d", n)
	}
}

// TestResolveRefundStateSQLWritesReason 退款成功时把原因写进同一列。
func TestResolveRefundStateSQLWritesReason(t *testing.T) {
	if !strings.Contains(resolveRefundStateSQL, "requires_refund_note") {
		t.Fatal("退款成功必须记录退款原因（审计需要「为什么退款」）")
	}
	if !strings.Contains(resolveRefundStateSQL, "requires_refund_state = 'resolved'") {
		t.Fatal("退款成功应推进到 resolved（cleared 表示「不需退款就解除」，两者不可混用）")
	}
	if n := strings.Count(resolveRefundStateSQL, "?"); n != 3 {
		t.Fatalf("占位符应为 3 个（note/id/from），实际 %d", n)
	}
}
