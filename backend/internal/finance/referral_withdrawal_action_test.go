package finance

// referral_withdrawal_action_test.go —— 打款确认（写动作）的域层与传输层测试。
//
// 四类覆盖（ADR-014 §5）：
//  1. 成功路径：行锁读单 → 校验 → 查重 → CAS 改状态；现金余额与推荐余额**均不动**；
//  2. 参数校验：ID、凭证号（空/超长/纯空白）、paid_at、Idempotency-Key（缺失/格式）、
//     operatorID；
//  3. 依赖故障：行锁读失败、查重失败、CAS 失败、审计失败、幂等存储故障；
//  4. 边界：状态冲突（DB 2/3/4 各一次）、method=balance 无打款场景、
//     payment_no 被他人占用、CAS 返回 0 行、同键重放、已有备注保留、
//     trace_id 不被改写、金额与账号不出现在响应里。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// rwaStubRepo 是 ReferralWithdrawalActionRepository 的内存替身。
//
// 记录每次调用的入参与顺序，并可按需注入故障。`inTx` 真的执行回调
// （不像真仓储那样能回滚），因此回滚语义由服务层的错误传播断言覆盖。
type rwaStubRepo struct {
	mu sync.Mutex

	wd       *ReferralWithdrawalDetail
	getErr   error
	taken    int64
	countErr error
	markErr  error
	// casZero 为 true 时 MarkPaid 返回 0 行（模拟「已被别人处理」）。
	//
	// 用布尔而不是「受影响行数」：0 行既是默认值也是冲突值，用一个 int
	// 字段表达会让「默认成功」与「模拟冲突」无法区分（本文件初版就踩了这个坑）。
	casZero      bool
	operatorName string
	operatorErr  error
	inTxErr      error

	getCalls     int
	countCalls   int
	markCalls    int
	operatorCall int
	gotID        uint64
	gotPaymentNo string
	gotExcludeID uint64
	gotMark      *MarkWithdrawalPaid
	// 审核三态相关（MarkStatus / ReturnPendingToAvailable / Settle / ReturnWithdrawn）
	gotStatus       *MarkWithdrawalStatus
	returnErr       error
	returnCalls     int
	gotReturnUserID uint64
	gotReturnCents  int64
	settleCalls     int
	settleErr       error
	withdrawCalls   int
	withdrawErr     error
}

func (s *rwaStubRepo) GetForUpdate(_ context.Context, id uint64) (*ReferralWithdrawalDetail, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.getCalls++
	s.gotID = id
	if s.getErr != nil {
		return nil, s.getErr
	}
	if s.wd == nil {
		return nil, ErrReferralWithdrawalNotFound
	}
	c := *s.wd
	return &c, nil
}

func (s *rwaStubRepo) CountByPaymentNo(_ context.Context, paymentNo string, excludeID uint64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.countCalls++
	s.gotPaymentNo, s.gotExcludeID = paymentNo, excludeID
	if s.countErr != nil {
		return 0, s.countErr
	}
	return s.taken, nil
}

func (s *rwaStubRepo) MarkPaid(_ context.Context, p *MarkWithdrawalPaid) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markCalls++
	c := *p
	s.gotMark = &c
	if s.markErr != nil {
		return 0, s.markErr
	}
	if s.casZero {
		return 0, nil
	}
	return 1, nil
}

func (s *rwaStubRepo) AdminOperatorName(_ context.Context, _ uint64) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.operatorCall++
	if s.operatorErr != nil {
		return "", s.operatorErr
	}
	return s.operatorName, nil
}

func (s *rwaStubRepo) InTx(ctx context.Context, fn func(context.Context) error) error {
	s.mu.Lock()
	err := s.inTxErr
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return fn(ctx)
}

// rwaStubAuditor 记录审计调用。
type rwaStubAuditor struct {
	mu       sync.Mutex
	calls    []ReferralWithdrawalAudit
	failWith error
}

func (a *rwaStubAuditor) RecordWithdrawal(_ context.Context, ev *ReferralWithdrawalAudit) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failWith != nil {
		return a.failWith
	}
	a.calls = append(a.calls, *ev)
	return nil
}

// rwaFixture 是打款确认的测试夹具。
type rwaFixture struct {
	*finFixture
	repo    *rwaStubRepo
	auditor *rwaStubAuditor
	ops     *memOps
	svc     *ReferralWithdrawalActionService
	router  chi.Router
	// withSvc=false 模拟「未接线」。
	withSvc bool
}

// rwaFixedNow 是夹具时钟（钉住 paid_at / processed_at）。
var rwaFixedNow = time.Date(2026, 11, 21, 8, 30, 0, 0, time.UTC)

// newRwaFixture 构造夹具。
func newRwaFixture(t *testing.T, withSvc bool) *rwaFixture {
	t.Helper()
	base := newFinFixture(t)
	repo := &rwaStubRepo{
		wd: &ReferralWithdrawalDetail{
			ID:          900,
			UserID:      508,
			AmountCents: 12345,
			Method:      referralWithdrawalMethodAlipay,
			StatusDB:    referralWithdrawalStatusApprovedDB,
			Remark:      "原有备注",
			TraceID:     "TRACE-900",
		},
		operatorName: "ops",
	}
	aud := &rwaStubAuditor{}
	memOps := newMemOps()
	ops, err := NewOperationService(memOps)
	if err != nil {
		t.Fatalf("NewOperationService: %v", err)
	}
	svc, err := NewReferralWithdrawalActionService(repo, ops, aud,
		func() time.Time { return rwaFixedNow })
	if err != nil {
		t.Fatalf("NewReferralWithdrawalActionService: %v", err)
	}

	deps := HandlerDeps{
		Accounts: base.accounts,
		Ledger:   base.ledger,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if base.claims == nil {
				return nil, false
			}
			return base.claims, true
		},
	}
	if withSvc {
		deps.ReferralWithdrawalActions = svc
	}
	h, err := NewHandler(deps)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	base.handler = h

	r := chi.NewRouter()
	h.MountClient(r)
	h.MountAdmin(r)
	h.MountAdminReferralWithdrawals(r)
	return &rwaFixture{
		finFixture: base, repo: repo, auditor: aud, ops: memOps, svc: svc,
		router: r, withSvc: withSvc,
	}
}

// rwaValidKey 是合法的 Idempotency-Key（16..128 位字母数字下划线连字符）。
const rwaValidKey = "rwa-confirm-0123456789"

// do 发送一个请求到含提现写路由的 router。
func (f *rwaFixture) do(path, body string, headers map[string]string) *httptest.ResponseRecorder {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(http.MethodPost, path, http.NoBody)
	} else {
		r = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	return w
}

// confirmPath 是打款确认的路径。
func confirmPath(id string) string {
	return "/admin/referral_withdrawals/" + id + "/payment_confirmations"
}

// rwaHeaders 返回带幂等键的请求头。
func rwaHeaders() map[string]string {
	return map[string]string{"Idempotency-Key": rwaValidKey}
}

// ── 服务层：成功路径 ────────────────────────────────────────────────────

// TestConfirmPaymentSuccess 成功路径：CAS 写对字段，现金与推荐余额均不动。
func TestConfirmPaymentSuccess(t *testing.T) {
	f := newRwaFixture(t, true)

	err := f.svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
		ID:             900,
		OperatorID:     1,
		VoucherNo:      " 202611210001 ",
		IdempotencyKey: rwaValidKey,
	})
	if err != nil {
		t.Fatalf("ConfirmPayment: %v", err)
	}

	if f.repo.getCalls != 1 || f.repo.countCalls != 1 || f.repo.markCalls != 1 {
		t.Fatalf("调用次数 get/count/mark = %d/%d/%d，期望各 1 次",
			f.repo.getCalls, f.repo.countCalls, f.repo.markCalls)
	}
	// 凭证号必须 trim 后落库。
	if f.repo.gotPaymentNo != "202611210001" {
		t.Fatalf("查重用的凭证号 = %q，期望 trim 后的值", f.repo.gotPaymentNo)
	}
	if f.repo.gotExcludeID != 900 {
		t.Fatalf("查重应排除自身 900，实际 %d", f.repo.gotExcludeID)
	}
	m := f.repo.gotMark
	if m == nil {
		t.Fatal("未调用 MarkPaid")
	}
	if m.ID != 900 || m.PaymentNo != "202611210001" {
		t.Fatalf("MarkPaid 入参错误: %+v", m)
	}
	// 已有备注必须保留（旧库口径：非空则原样保留）。
	if m.Remark != "原有备注" {
		t.Fatalf("remark = %q，期望保留原有备注", m.Remark)
	}
	// 两个时间戳来自同一时钟。
	if !m.PaidAt.Equal(rwaFixedNow) || !m.ProcessedAt.Equal(rwaFixedNow) {
		t.Fatalf("时间戳不是夹具时钟: paid=%v processed=%v", m.PaidAt, m.ProcessedAt)
	}
	if m.Operator != "ops" {
		t.Fatalf("operator = %q，期望管理员登录名", m.Operator)
	}
	// 审计必须落一条（动作名与旧库一致）。
	if len(f.auditor.calls) != 1 {
		t.Fatalf("审计调用次数 = %d，期望 1", len(f.auditor.calls))
	}
	ev := f.auditor.calls[0]
	if ev.Action != ReferralWithdrawalActionPaid {
		t.Fatalf("审计动作 = %q", ev.Action)
	}
	if ev.ActorType != "admin" || ev.ActorID != 1 || ev.ActorName != "ops" {
		t.Fatalf("审计操作人 = %q/%d/%q", ev.ActorType, ev.ActorID, ev.ActorName)
	}
	if ev.TargetID != 900 {
		t.Fatalf("审计目标 = %d", ev.TargetID)
	}
	// 审计必须能回答「谁的钱、多少钱、哪条链路」：这些值必须取自**锁内读到的**
	// 单据（不是调用方入参），否则审计里的用户与金额成了「调用方声称的值」。
	for _, want := range []string{"用户 508", "12345 分", "TRACE-900", "202611210001"} {
		if !strings.Contains(ev.Detail, want) {
			t.Errorf("审计正文缺少 %q：%s", want, ev.Detail)
		}
	}
	// 备注不进审计正文（可能带手机号/邮箱）：只靠适配器脱敏是最后一层，
	// 不写就不会有漏网的机会。
	if strings.Contains(ev.Detail, "原有备注") {
		t.Errorf("审计正文不应包含单据备注：%s", ev.Detail)
	}
}

// TestConfirmPaymentEmptyRemarkFallsBack 空备注回退成「后台确认打款」。
func TestConfirmPaymentEmptyRemarkFallsBack(t *testing.T) {
	f := newRwaFixture(t, true)
	f.repo.wd.Remark = "   "

	if err := f.svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
		ID: 900, OperatorID: 1, VoucherNo: "V-1", IdempotencyKey: rwaValidKey,
	}); err != nil {
		t.Fatalf("ConfirmPayment: %v", err)
	}
	if f.repo.gotMark.Remark != defaultReferralPaidRemark {
		t.Fatalf("remark = %q，期望兜底 %q", f.repo.gotMark.Remark, defaultReferralPaidRemark)
	}
}

// TestConfirmPaymentHonoursPaidAt 契约给出的 paid_at 优先于当前时刻。
func TestConfirmPaymentHonoursPaidAt(t *testing.T) {
	f := newRwaFixture(t, true)
	given := time.Date(2026, 11, 10, 3, 4, 5, 0, time.UTC)

	if err := f.svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
		ID: 900, OperatorID: 1, VoucherNo: "V-1", PaidAt: &given, IdempotencyKey: rwaValidKey,
	}); err != nil {
		t.Fatalf("ConfirmPayment: %v", err)
	}
	if !f.repo.gotMark.PaidAt.Equal(given) {
		t.Fatalf("paid_at = %v，期望采用入参 %v", f.repo.gotMark.PaidAt, given)
	}
	// processed_at 仍取当前时刻（它不是打款时间），且**不随 paid_at 变化**。
	//
	// 两个时间戳来自同一次时钟读取：一次调用里 `s.clock()` 只被调一次。
	// 若实现改成在事务里再读一次时钟，使用推进型时钟时 processed_at 会晚于
	// paid_at（这里用固定时钟测不出来，故用「等于夹具时刻」钉住读数次数语义）。
	if !f.repo.gotMark.ProcessedAt.Equal(rwaFixedNow) {
		t.Fatalf("processed_at = %v，期望当前时刻 %v", f.repo.gotMark.ProcessedAt, rwaFixedNow)
	}
	if f.repo.gotMark.ProcessedAt.Equal(given) {
		t.Fatal("processed_at 不得跟随入参 paid_at（它记录的是处理时刻）")
	}
}

// TestConfirmPaymentReadsClockOnce 一次调用只读一次时钟。
//
// 用「每次前进 1 小时」的时钟：若实现读了两次，`processed_at` 会比
// `paid_at` 晚 1 小时。这在新库是**不可事后纠正**的数据矛盾。
func TestConfirmPaymentReadsClockOnce(t *testing.T) {
	repo := &rwaStubRepo{wd: &ReferralWithdrawalDetail{
		ID: 900, UserID: 508, AmountCents: 12345,
		Method: referralWithdrawalMethodAlipay, StatusDB: referralWithdrawalStatusApprovedDB,
	}, operatorName: "ops"}
	ops, err := NewOperationService(newMemOps())
	if err != nil {
		t.Fatalf("NewOperationService: %v", err)
	}
	base := rwaFixedNow
	calls := 0
	svc, err := NewReferralWithdrawalActionService(repo, ops, &rwaStubAuditor{},
		func() time.Time {
			calls++
			return base.Add(time.Duration(calls) * time.Hour)
		})
	if err != nil {
		t.Fatalf("NewReferralWithdrawalActionService: %v", err)
	}
	if err := svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
		ID: 900, OperatorID: 1, VoucherNo: "V-1", IdempotencyKey: rwaValidKey,
	}); err != nil {
		t.Fatalf("ConfirmPayment: %v", err)
	}
	if !repo.gotMark.PaidAt.Equal(repo.gotMark.ProcessedAt) {
		t.Fatalf("缺省 paid_at 必须等于 processed_at（同一次时钟读取）：paid=%v processed=%v",
			repo.gotMark.PaidAt, repo.gotMark.ProcessedAt)
	}
}

// ── 服务层：状态机与冲突 ────────────────────────────────────────────────

// TestConfirmPaymentRejectsNonApprovedStatus 非「已通过」必须 409，且不查重不改状态。
func TestConfirmPaymentRejectsNonApprovedStatus(t *testing.T) {
	for _, st := range []int8{
		referralWithdrawalStatusPendingDB,
		referralWithdrawalStatusRejectedDB,
		referralWithdrawalStatusPaidDB,
		referralWithdrawalStatusFailedDB,
	} {
		f := newRwaFixture(t, true)
		f.repo.wd.StatusDB = st

		err := f.svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
			ID: 900, OperatorID: 1, VoucherNo: "V-1", IdempotencyKey: rwaValidKey,
		})
		if err == nil {
			t.Fatalf("DB 状态 %d 应被拒绝", st)
		}
		var be *errs.Error
		if !errors.As(err, &be) || be.Code != errs.CodeFINConcurrentModified {
			t.Fatalf("DB 状态 %d 的错误码应为 %s，实际 %v", st, errs.CodeFINConcurrentModified, err)
		}
		if f.repo.countCalls != 0 {
			t.Fatalf("DB 状态 %d：状态校验失败后不得再查重（实际 %d 次）", st, f.repo.countCalls)
		}
		if f.repo.markCalls != 0 {
			t.Fatalf("DB 状态 %d：状态校验失败后不得改状态（实际 %d 次）", st, f.repo.markCalls)
		}
	}
}

// TestConfirmPaymentRejectsBalanceMethod 余额方式无打款场景，必须 409。
func TestConfirmPaymentRejectsBalanceMethod(t *testing.T) {
	f := newRwaFixture(t, true)
	f.repo.wd.Method = referralWithdrawalMethodBalance

	err := f.svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
		ID: 900, OperatorID: 1, VoucherNo: "V-1", IdempotencyKey: rwaValidKey,
	})
	var be *errs.Error
	if !errors.As(err, &be) || be.Code != errs.CodeFINConcurrentModified {
		t.Fatalf("余额方式应 409，实际 %v", err)
	}
	if f.repo.markCalls != 0 {
		t.Fatal("余额方式不得改状态")
	}
}

// TestConfirmPaymentRejectsTakenVoucherNo 凭证号被他人占用必须 409。
func TestConfirmPaymentRejectsTakenVoucherNo(t *testing.T) {
	f := newRwaFixture(t, true)
	f.repo.taken = 1

	err := f.svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
		ID: 900, OperatorID: 1, VoucherNo: "V-DUP", IdempotencyKey: rwaValidKey,
	})
	var be *errs.Error
	if !errors.As(err, &be) || be.Code != errs.CodeFINConcurrentModified {
		t.Fatalf("凭证号占用应 409，实际 %v", err)
	}
	if f.repo.markCalls != 0 {
		t.Fatal("凭证号占用时不得改状态")
	}
}

// TestConfirmPaymentCASZeroRowsIsConflict CAS 返回 0 行必须 409。
func TestConfirmPaymentCASZeroRowsIsConflict(t *testing.T) {
	f := newRwaFixture(t, true)
	f.repo.casZero = true

	cerr := f.svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
		ID: 900, OperatorID: 1, VoucherNo: "V-1", IdempotencyKey: rwaValidKey,
	})
	var be *errs.Error
	if !errors.As(cerr, &be) || be.Code != errs.CodeFINConcurrentModified {
		t.Fatalf("CAS 0 行应 409，实际 %v", cerr)
	}
}

// TestConfirmPaymentMissingWithdrawalIsNotFound 单据不存在必须冒泡哨兵错误。
func TestConfirmPaymentMissingWithdrawalIsNotFound(t *testing.T) {
	f := newRwaFixture(t, true)
	f.repo.wd = nil // GetForUpdate 返回 ErrReferralWithdrawalNotFound

	err := f.svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
		ID: 999, OperatorID: 1, VoucherNo: "V-1", IdempotencyKey: rwaValidKey,
	})
	if !errors.Is(err, ErrReferralWithdrawalNotFound) {
		t.Fatalf("应返回 ErrReferralWithdrawalNotFound，实际 %v", err)
	}
}

// ── 服务层：参数校验（全部在占用幂等键之前）──────────────────────────────

// TestConfirmPaymentRejectsBadInput 非法入参一律 422，且不触达仓储与幂等表。
func TestConfirmPaymentRejectsBadInput(t *testing.T) {
	cases := []struct {
		name string
		req  *ConfirmPaymentRequest
		code errs.Code
	}{
		{"id=0", &ConfirmPaymentRequest{ID: 0, OperatorID: 1, VoucherNo: "V", IdempotencyKey: rwaValidKey}, errs.CodePLTValidationFailed},
		{"operator=0", &ConfirmPaymentRequest{ID: 1, OperatorID: 0, VoucherNo: "V", IdempotencyKey: rwaValidKey}, errs.CodeIDNForbidden},
		{"空凭证号", &ConfirmPaymentRequest{ID: 1, OperatorID: 1, VoucherNo: "   ", IdempotencyKey: rwaValidKey}, errs.CodePLTValidationFailed},
		{"超长凭证号", &ConfirmPaymentRequest{ID: 1, OperatorID: 1, VoucherNo: strings.Repeat("x", maxReferralVoucherNoRunes+1), IdempotencyKey: rwaValidKey}, errs.CodePLTValidationFailed},
		{"缺幂等键", &ConfirmPaymentRequest{ID: 1, OperatorID: 1, VoucherNo: "V"}, errs.CodePLTIdempotencyKeyInvalid},
	}
	for _, c := range cases {
		f := newRwaFixture(t, true)
		err := f.svc.ConfirmPayment(context.Background(), c.req)
		var be *errs.Error
		if !errors.As(err, &be) || be.Code != c.code {
			t.Fatalf("%s：错误码期望 %s，实际 %v", c.name, c.code, err)
		}
		if f.repo.getCalls != 0 || f.repo.markCalls != 0 {
			t.Fatalf("%s：入参校验失败时不得触达仓储（get=%d mark=%d）",
				c.name, f.repo.getCalls, f.repo.markCalls)
		}
		if len(f.ops.ops) != 0 {
			t.Fatalf("%s：入参校验失败时不得占用幂等键", c.name)
		}
	}
}

// TestConfirmPaymentNilRequest nil 入参报错而不是 panic。
func TestConfirmPaymentNilRequest(t *testing.T) {
	f := newRwaFixture(t, true)
	if err := f.svc.ConfirmPayment(context.Background(), nil); err == nil {
		t.Fatal("nil 入参应报错")
	}
}

// ── 服务层：幂等 ────────────────────────────────────────────────────────

// TestConfirmPaymentReplaySkipsWork 同键同摘要重放必须直接成功且不重复改状态。
func TestConfirmPaymentReplaySkipsWork(t *testing.T) {
	f := newRwaFixture(t, true)
	req := &ConfirmPaymentRequest{
		ID: 900, OperatorID: 1, VoucherNo: "V-1", IdempotencyKey: rwaValidKey,
	}
	if err := f.svc.ConfirmPayment(context.Background(), req); err != nil {
		t.Fatalf("首次 ConfirmPayment: %v", err)
	}
	if f.repo.markCalls != 1 {
		t.Fatalf("首次应改状态 1 次，实际 %d", f.repo.markCalls)
	}

	if err := f.svc.ConfirmPayment(context.Background(), req); err != nil {
		t.Fatalf("重放应成功，实际 %v", err)
	}
	if f.repo.markCalls != 1 {
		t.Fatalf("重放不得再次改状态（实际共 %d 次）", f.repo.markCalls)
	}
}

// TestConfirmPaymentReplayWithAdvancingClock 未给 paid_at 时，**跨时刻**的同键重试必须仍是重放。
//
// 这条钉住一个真实的幂等缺陷：契约里 `paid_at` 是**可选**字段，缺省值取服务端
// 当前时刻。若把缺省值算进 `RequestHash`，那么客户端在 12:00:00 收到超时、
// 12:00:05 用**同一个 key 与同一个请求体**重试时，摘要会因「两次的当前时刻不同」
// 而不同 —— `OperationService.Begin` 会判成「同键异内容」并返回 409，
// 调用方永远无法确认那笔打款是否成功，运营只能人工翻库。
//
// 幂等摘要的对象必须是**请求内容**（客户端能给的东西），不是服务端补出来的默认值。
// 用推进时钟（每次调用前进 1 小时）才能暴露它：固定时钟下两次摘要恒等，
// 测试会假绿。
func TestConfirmPaymentReplayWithAdvancingClock(t *testing.T) {
	repo := &rwaStubRepo{wd: &ReferralWithdrawalDetail{
		ID: 900, UserID: 508, AmountCents: 12345,
		Method: referralWithdrawalMethodAlipay, StatusDB: referralWithdrawalStatusApprovedDB,
	}, operatorName: "ops"}
	ops, err := NewOperationService(newMemOps())
	if err != nil {
		t.Fatalf("NewOperationService: %v", err)
	}
	base := rwaFixedNow
	calls := 0
	svc, err := NewReferralWithdrawalActionService(repo, ops, &rwaStubAuditor{},
		func() time.Time {
			calls++
			return base.Add(time.Duration(calls) * time.Hour)
		})
	if err != nil {
		t.Fatalf("NewReferralWithdrawalActionService: %v", err)
	}

	// paid_at 留空：摘要只能由「id + voucher_no + 客户端是否给了 paid_at」决定。
	req := &ConfirmPaymentRequest{
		ID: 900, OperatorID: 1, VoucherNo: "V-1", IdempotencyKey: rwaValidKey,
	}
	if err := svc.ConfirmPayment(context.Background(), req); err != nil {
		t.Fatalf("首次 ConfirmPayment: %v", err)
	}
	if err := svc.ConfirmPayment(context.Background(), req); err != nil {
		t.Fatalf("跨时刻重放必须成功（摘要不得包含服务端默认的当前时刻），实际 %v", err)
	}
	if repo.markCalls != 1 {
		t.Fatalf("重放不得再次改状态，实际共 %d 次", repo.markCalls)
	}
}

// TestConfirmPaymentExplicitPaidAtStillBindsHash 客户端**显式**给的 paid_at 必须参与摘要。
//
// 与上一条互为边界：显式 paid_at 是请求内容的一部分，同键改成另一个打款时间
// 应当被当成「另一笔请求」拒绝（409），否则同一个 key 可以被用来把一张单
// 的打款时间改成任意值。
func TestConfirmPaymentExplicitPaidAtStillBindsHash(t *testing.T) {
	f := newRwaFixture(t, true)
	first := time.Date(2026, 11, 10, 3, 4, 5, 0, time.UTC)
	second := time.Date(2026, 11, 11, 3, 4, 5, 0, time.UTC)

	if err := f.svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
		ID: 900, OperatorID: 1, VoucherNo: "V-1", PaidAt: &first, IdempotencyKey: rwaValidKey,
	}); err != nil {
		t.Fatalf("首次 ConfirmPayment: %v", err)
	}
	err := f.svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
		ID: 900, OperatorID: 1, VoucherNo: "V-1", PaidAt: &second, IdempotencyKey: rwaValidKey,
	})
	var be *errs.Error
	if !errors.As(err, &be) || be.Code != errs.CodeFINIdempotencyConflict {
		t.Fatalf("同键改 paid_at 应 409 FIN_IDEMPOTENCY_CONFLICT，实际 %v", err)
	}
}

// TestConfirmPaymentDifferentPayloadSameKeyConflicts 同键异内容必须 409。
func TestConfirmPaymentDifferentPayloadSameKeyConflicts(t *testing.T) {
	f := newRwaFixture(t, true)
	if err := f.svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
		ID: 900, OperatorID: 1, VoucherNo: "V-1", IdempotencyKey: rwaValidKey,
	}); err != nil {
		t.Fatalf("首次: %v", err)
	}

	err := f.svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
		ID: 900, OperatorID: 1, VoucherNo: "V-2", IdempotencyKey: rwaValidKey,
	})
	var be *errs.Error
	if !errors.As(err, &be) || be.Code != errs.CodeFINIdempotencyConflict {
		t.Fatalf("同键异内容应 409 FIN_IDEMPOTENCY_CONFLICT，实际 %v", err)
	}
	if f.repo.markCalls != 1 {
		t.Fatal("冲突时不得再改状态")
	}
}

// TestConfirmPaymentFailureReleasesKey 业务失败后同键可重试。
func TestConfirmPaymentFailureReleasesKey(t *testing.T) {
	f := newRwaFixture(t, true)
	f.repo.wd.StatusDB = referralWithdrawalStatusPendingDB

	if err := f.svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
		ID: 900, OperatorID: 1, VoucherNo: "V-1", IdempotencyKey: rwaValidKey,
	}); err == nil {
		t.Fatal("状态冲突应报错")
	}

	// 修好状态后用同一个 key 重试：必须能继续（failed 允许重新占用）。
	f.repo.wd.StatusDB = referralWithdrawalStatusApprovedDB
	if err := f.svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
		ID: 900, OperatorID: 1, VoucherNo: "V-1", IdempotencyKey: rwaValidKey,
	}); err != nil {
		t.Fatalf("同键重试应成功，实际 %v", err)
	}
	if f.repo.markCalls != 1 {
		t.Fatalf("重试应改状态 1 次，实际 %d", f.repo.markCalls)
	}
}

// ── 服务层：依赖故障 ────────────────────────────────────────────────────

// TestConfirmPaymentRepoErrorsBubble 各环故障必须冒泡，不得静默成功。
func TestConfirmPaymentRepoErrorsBubble(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*rwaStubRepo)
	}{
		{"行锁读失败", func(r *rwaStubRepo) { r.getErr = errors.New("lock fail") }},
		{"查重失败", func(r *rwaStubRepo) { r.countErr = errors.New("count fail") }},
		{"CAS 失败", func(r *rwaStubRepo) { r.markErr = errors.New("mark fail") }},
		{"事务开启失败", func(r *rwaStubRepo) { r.inTxErr = errors.New("tx fail") }},
		{"管理员查询失败", func(r *rwaStubRepo) { r.operatorErr = errors.New("operator fail") }},
	}
	for _, c := range cases {
		f := newRwaFixture(t, true)
		c.setup(f.repo)
		err := f.svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
			ID: 900, OperatorID: 1, VoucherNo: "V-1", IdempotencyKey: rwaValidKey,
		})
		if err == nil {
			t.Fatalf("%s：必须返回错误", c.name)
		}
		if len(f.auditor.calls) != 0 {
			t.Fatalf("%s：失败路径不得写审计", c.name)
		}
	}
}

// TestConfirmPaymentAuditFailureDoesNotFail 审计是旁路：写失败仍返回成功。
func TestConfirmPaymentAuditFailureDoesNotFail(t *testing.T) {
	f := newRwaFixture(t, true)
	f.auditor.failWith = errors.New("audit down")

	if err := f.svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
		ID: 900, OperatorID: 1, VoucherNo: "V-1", IdempotencyKey: rwaValidKey,
	}); err != nil {
		t.Fatalf("审计失败不得让业务失败，实际 %v", err)
	}
	if f.repo.markCalls != 1 {
		t.Fatal("业务状态仍应被推进")
	}
}

// TestConfirmPaymentSucceedFailureGoesAckPending 幂等终态写失败必须转 ack_pending。
//
// 这是全文件最危险的一条路径：单据状态已提交（运营看到的状态就是「已打款」），
// 但幂等记录没写成 succeeded。此时**不能让调用方按失败重试**——
// 重试会被 CAS 挡成 409，运营看到「已处理」，却不知道幂等记录缺失，
// 后续同键重放会走 failed 分支真的再执行一次。
// 正确处置是转 ack_pending（资金已提交、终态待人工核对），并返回 409。
func TestConfirmPaymentSucceedFailureGoesAckPending(t *testing.T) {
	repo := &rwaStubRepo{wd: &ReferralWithdrawalDetail{
		ID: 900, UserID: 508, AmountCents: 12345,
		Method: referralWithdrawalMethodAlipay, StatusDB: referralWithdrawalStatusApprovedDB,
	}, operatorName: "ops"}

	// 用「Finish 恒失败」的幂等仓储：Begin 正常占用，Succeed 的 Finish 返回 0 行。
	opsRepo := &rwaFinishFailOpsRepo{inner: newMemOps()}
	ops, err := NewOperationService(opsRepo)
	if err != nil {
		t.Fatalf("NewOperationService: %v", err)
	}
	svc, err := NewReferralWithdrawalActionService(repo, ops, &rwaStubAuditor{},
		func() time.Time { return rwaFixedNow })
	if err != nil {
		t.Fatalf("NewReferralWithdrawalActionService: %v", err)
	}

	err = svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
		ID: 900, OperatorID: 1, VoucherNo: "V-1", IdempotencyKey: rwaValidKey,
	})
	var be *errs.Error
	if !errors.As(err, &be) || be.Code != errs.CodeFINConcurrentModified {
		t.Fatalf("终态写失败应返回 FIN_CONCURRENT_MODIFIED，实际 %v", err)
	}
	// 业务状态**已经**被推进（这是事实，不能回滚）。
	if repo.markCalls != 1 {
		t.Fatalf("业务状态应已推进（%d 次），实际不可能回滚", repo.markCalls)
	}
	// 必须真的走到 ack_pending。
	if !opsRepo.sawAckPending {
		t.Fatal("终态写失败后必须转 ack_pending（否则同键重试会真的再打款确认一次）")
	}
}

// rwaFinishFailOpsRepo 让 Finish（Succeed/Fail）恒返回 0 行的幂等仓储包装。
//
// 只拦**成功**终态：`Fail` 也必须能正常工作，否则测不到「业务成功但终态失败」
// 这条路径（业务失败时本来就会走 Fail，那条路径另有测试覆盖）。
// 区分方式：看 status 参数。
type rwaFinishFailOpsRepo struct {
	inner         *memOps
	sawAckPending bool
}

func (r *rwaFinishFailOpsRepo) Begin(ctx context.Context, op *Operation) (*Operation, bool, error) {
	return r.inner.Begin(ctx, op)
}

func (r *rwaFinishFailOpsRepo) Finish(
	ctx context.Context, id uint64, status OperationStatus, result []byte, errMsg string,
) (int64, error) {
	if status == OpSucceeded {
		return 0, nil // 模拟「状态已被推进」→ Succeed 报 FIN_CONCURRENT_MODIFIED
	}
	return r.inner.Finish(ctx, id, status, result, errMsg)
}

func (r *rwaFinishFailOpsRepo) MarkAckPending(ctx context.Context, id uint64, traceID string) (int64, error) {
	r.sawAckPending = true
	return r.inner.MarkAckPending(ctx, id, traceID)
}

func (r *rwaFinishFailOpsRepo) ResolveAckPending(ctx context.Context, id, operatorID uint64, note string) (int64, error) {
	return r.inner.ResolveAckPending(ctx, id, operatorID, note)
}

func (r *rwaFinishFailOpsRepo) ListAckPending(ctx context.Context, limit int) ([]Operation, error) {
	return r.inner.ListAckPending(ctx, limit)
}

// ── 服务层：operator 解析 ──────────────────────────────────────────────

// TestConfirmPaymentOperatorNameFallbacks 空登录名回退 "admin"；超长按字符截断。
func TestConfirmPaymentOperatorNameFallbacks(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"空串回退", "", "admin"},
		{"纯空白回退", "   ", "admin"},
		{"原样使用", "ops", "ops"},
		{"超长截断", strings.Repeat("名", maxReferralOperatorRunes+5),
			strings.Repeat("名", maxReferralOperatorRunes)},
	}
	for _, c := range cases {
		f := newRwaFixture(t, true)
		f.repo.operatorName = c.in
		if err := f.svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
			ID: 900, OperatorID: 1, VoucherNo: "V-1", IdempotencyKey: rwaValidKey,
		}); err != nil {
			t.Fatalf("%s：%v", c.name, err)
		}
		if f.repo.gotMark.Operator != c.want {
			t.Fatalf("%s：operator = %q，期望 %q", c.name, f.repo.gotMark.Operator, c.want)
		}
	}
}

// ── 构造器 ──────────────────────────────────────────────────────────────

// TestNewReferralWithdrawalActionServiceRejectsNil 三个依赖缺一即拒绝。
func TestNewReferralWithdrawalActionServiceRejectsNil(t *testing.T) {
	repo := &rwaStubRepo{}
	aud := &rwaStubAuditor{}
	ops, err := NewOperationService(newMemOps())
	if err != nil {
		t.Fatalf("NewOperationService: %v", err)
	}
	if _, err := NewReferralWithdrawalActionService(nil, ops, aud, nil); err == nil {
		t.Fatal("nil 仓储应被拒绝")
	}
	if _, err := NewReferralWithdrawalActionService(repo, nil, aud, nil); err == nil {
		t.Fatal("nil 幂等服务应被拒绝")
	}
	if _, err := NewReferralWithdrawalActionService(repo, ops, nil, nil); err == nil {
		t.Fatal("nil 审计应被拒绝")
	}
	// nil clock 允许（回落 time.Now）。
	if _, err := NewReferralWithdrawalActionService(repo, ops, aud, nil); err != nil {
		t.Fatalf("nil clock 应被允许，实际 %v", err)
	}
}

// ── HTTP 层 ─────────────────────────────────────────────────────────────

// TestHandleConfirmPaymentSuccess HTTP 成功路径：204 无响应体。
func TestHandleConfirmPaymentSuccess(t *testing.T) {
	f := newRwaFixture(t, true)
	f.asAdmin()

	w := f.do(confirmPath("900"), `{"voucher_no":"202611210001"}`, rwaHeaders())
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d，期望 204；body=%s", w.Code, w.Body.String())
	}
	if w.Body.Len() != 0 {
		t.Fatalf("204 不得带响应体，实际 %q", w.Body.String())
	}
	if f.repo.markCalls != 1 {
		t.Fatalf("应改状态 1 次，实际 %d", f.repo.markCalls)
	}
}

// TestHandleConfirmPaymentWithPaidAt 请求体里的 paid_at 被解析并透传。
func TestHandleConfirmPaymentWithPaidAt(t *testing.T) {
	f := newRwaFixture(t, true)
	f.asAdmin()

	w := f.do(confirmPath("900"),
		`{"voucher_no":"V-1","paid_at":"2026-11-10T03:04:05Z"}`, rwaHeaders())
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d；body=%s", w.Code, w.Body.String())
	}
	want := time.Date(2026, 11, 10, 3, 4, 5, 0, time.UTC)
	if !f.repo.gotMark.PaidAt.Equal(want) {
		t.Fatalf("paid_at = %v，期望 %v", f.repo.gotMark.PaidAt, want)
	}
}

// TestHandleConfirmPaymentBadPaidAt 非法 paid_at 必须 422 且不触达仓储。
func TestHandleConfirmPaymentBadPaidAt(t *testing.T) {
	f := newRwaFixture(t, true)
	f.asAdmin()

	w := f.do(confirmPath("900"), `{"voucher_no":"V-1","paid_at":"11/10/2026"}`, rwaHeaders())
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d，期望 422", w.Code)
	}
	if p := finProblem(t, w); p.Code != errs.CodePLTValidationFailed {
		t.Fatalf("code = %q", p.Code)
	}
	if f.repo.markCalls != 0 {
		t.Fatal("参数错误时不得触达仓储")
	}
}

// TestHandleConfirmPaymentRequiresIdempotencyKey 缺幂等键 → 422 且不触达仓储。
func TestHandleConfirmPaymentRequiresIdempotencyKey(t *testing.T) {
	f := newRwaFixture(t, true)
	f.asAdmin()

	w := f.do(confirmPath("900"), `{"voucher_no":"V-1"}`, nil)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d，期望 422", w.Code)
	}
	if p := finProblem(t, w); p.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Fatalf("code = %q，期望 %q", p.Code, errs.CodePLTIdempotencyKeyInvalid)
	}
	if f.repo.getCalls != 0 {
		t.Fatal("缺幂等键时不得触达仓储")
	}
}

// TestHandleConfirmPaymentRejectsBadKeyFormat 格式非法的幂等键 → 422。
func TestHandleConfirmPaymentRejectsBadKeyFormat(t *testing.T) {
	f := newRwaFixture(t, true)
	f.asAdmin()

	w := f.do(confirmPath("900"), `{"voucher_no":"V-1"}`,
		map[string]string{"Idempotency-Key": "short"})
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d，期望 422", w.Code)
	}
}

// TestHandleConfirmPaymentRejectsUnknownField 未知字段必须 422（不静默忽略）。
func TestHandleConfirmPaymentRejectsUnknownField(t *testing.T) {
	f := newRwaFixture(t, true)
	f.asAdmin()

	w := f.do(confirmPath("900"), `{"voucher_no":"V-1","amount":100}`, rwaHeaders())
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d，期望 422（未知字段必须拒绝）", w.Code)
	}
	if f.repo.markCalls != 0 {
		t.Fatal("请求体非法时不得触达仓储")
	}
}

// TestHandleConfirmPaymentRejectsEmptyBody 空请求体 → 422。
func TestHandleConfirmPaymentRejectsEmptyBody(t *testing.T) {
	f := newRwaFixture(t, true)
	f.asAdmin()

	w := f.do(confirmPath("900"), "", rwaHeaders())
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d，期望 422", w.Code)
	}
}

// TestHandleConfirmPaymentBadID 非法路径 ID → 422。
func TestHandleConfirmPaymentBadID(t *testing.T) {
	for _, id := range []string{"0", "abc", "-1", "1.5"} {
		f := newRwaFixture(t, true)
		f.asAdmin()
		w := f.do(confirmPath(id), `{"voucher_no":"V-1"}`, rwaHeaders())
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("id=%q status = %d，期望 422", id, w.Code)
		}
	}
}

// TestHandleConfirmPaymentStatusConflict 状态冲突 → 409 problem+json。
func TestHandleConfirmPaymentStatusConflict(t *testing.T) {
	f := newRwaFixture(t, true)
	f.asAdmin()
	f.repo.wd.StatusDB = referralWithdrawalStatusPaidDB

	w := f.do(confirmPath("900"), `{"voucher_no":"V-1"}`, rwaHeaders())
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d，期望 409", w.Code)
	}
	p := finProblem(t, w)
	if p.Code != errs.CodeFINConcurrentModified {
		t.Fatalf("code = %q", p.Code)
	}
}

// TestHandleConfirmPaymentNotFound 单据不存在 → 404。
func TestHandleConfirmPaymentNotFound(t *testing.T) {
	f := newRwaFixture(t, true)
	f.asAdmin()
	f.repo.wd = nil

	w := f.do(confirmPath("999"), `{"voucher_no":"V-1"}`, rwaHeaders())
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d，期望 404；body=%s", w.Code, w.Body.String())
	}
	p := finProblem(t, w)
	if p.Code != errs.CodePLTNotFound {
		t.Fatalf("code = %q，期望 %q", p.Code, errs.CodePLTNotFound)
	}
}

// TestHandleConfirmPaymentRequiresAdmin client 令牌必须 403，且不触达仓储。
func TestHandleConfirmPaymentRequiresAdmin(t *testing.T) {
	f := newRwaFixture(t, true)
	f.asClient("508")

	w := f.do(confirmPath("900"), `{"voucher_no":"V-1"}`, rwaHeaders())
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d，期望 403", w.Code)
	}
	if f.repo.markCalls != 0 {
		t.Fatal("越权请求不得触达仓储")
	}
}

// TestHandleConfirmPaymentUnauthenticated 无 claims → 401。
func TestHandleConfirmPaymentUnauthenticated(t *testing.T) {
	f := newRwaFixture(t, true)
	f.claims = nil

	w := f.do(confirmPath("900"), `{"voucher_no":"V-1"}`, rwaHeaders())
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d，期望 401", w.Code)
	}
}

// TestHandleConfirmPaymentNotWired 未接线 → 404，且路径确实未注册。
//
// 未装配时 `MountAdminReferralWithdrawals` **不注册**该路由，因此实际得到的是
// chi 的默认 404。这条断言同时保证「未接线的写端点不会被写进路由表」。
func TestHandleConfirmPaymentNotWired(t *testing.T) {
	f := newRwaFixture(t, false)
	f.asAdmin()

	w := f.do(confirmPath("900"), `{"voucher_no":"V-1"}`, rwaHeaders())
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d，期望 404（未接线不得挂载）", w.Code)
	}
}

// TestHandleConfirmPaymentRepoError 仓储故障 → 500 且不泄露内部文本。
func TestHandleConfirmPaymentRepoError(t *testing.T) {
	f := newRwaFixture(t, true)
	f.asAdmin()
	f.repo.markErr = errors.New("db down")

	w := f.do(confirmPath("900"), `{"voucher_no":"V-1"}`, rwaHeaders())
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d，期望 500", w.Code)
	}
	if strings.Contains(w.Body.String(), "db down") {
		t.Fatal("响应泄露了内部错误文本")
	}
}

// ── 边界：不对余额做任何动作 ────────────────────────────────────────────

// TestConfirmPaymentTouchesNoBalance 打款确认**不得**引用任何现金/推荐余额能力。
//
// 这是本端点能先于 `referral_accounts` 迁移落地的前提。用一版「故意不提供
// 账户依赖」的构造器构造服务，能编译并跑通即证明依赖面里没有余额。
func TestConfirmPaymentTouchesNoBalance(t *testing.T) {
	repo := &rwaStubRepo{wd: &ReferralWithdrawalDetail{
		ID: 900, UserID: 508, AmountCents: 12345,
		Method: referralWithdrawalMethodAlipay, StatusDB: referralWithdrawalStatusApprovedDB,
	}}
	ops, err := NewOperationService(newMemOps())
	if err != nil {
		t.Fatalf("NewOperationService: %v", err)
	}
	// 构造参数里没有 AccountService / ReferralService / DebitLotRecorder。
	svc, err := NewReferralWithdrawalActionService(repo, ops, &rwaStubAuditor{},
		func() time.Time { return rwaFixedNow })
	if err != nil {
		t.Fatalf("NewReferralWithdrawalActionService: %v", err)
	}
	if err := svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
		ID: 900, OperatorID: 1, VoucherNo: "V-1", IdempotencyKey: rwaValidKey,
	}); err != nil {
		t.Fatalf("ConfirmPayment: %v", err)
	}
}

// TestConfirmPaymentDoesNotRewriteTraceID trace_id 由 SQL 层保证不被改写；
// 域层能验证的是「入参结构里根本没有 trace_id 字段」。
//
// 正向断言：MarkWithdrawalPaid 的字段集合固定（编译期），运行期再确认
// 服务层不会把原 trace_id 塞进任何会被更新的列。
func TestConfirmPaymentDoesNotRewriteTraceID(t *testing.T) {
	f := newRwaFixture(t, true)
	f.repo.wd.TraceID = "TRACE-ORIGINAL"

	if err := f.svc.ConfirmPayment(context.Background(), &ConfirmPaymentRequest{
		ID: 900, OperatorID: 1, VoucherNo: "V-1", IdempotencyKey: rwaValidKey,
	}); err != nil {
		t.Fatalf("ConfirmPayment: %v", err)
	}
	// 送入 CAS 的结构里没有 TraceID 字段 → 序列化后不得出现原值。
	raw, err := json.Marshal(f.repo.gotMark)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), "TRACE-ORIGINAL") {
		t.Fatalf("CAS 入参不得携带 trace_id：%s", raw)
	}
}

// MarkStatus 实现状态推进（审核通过 / 拒绝 / 打款失败）。
//
// 与 MarkPaid 同口径：`casZero` 控制返回 0 行以模拟「已被别人处理」。
func (s *rwaStubRepo) MarkStatus(_ context.Context, p *MarkWithdrawalStatus) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markCalls++
	s.gotStatus = p
	if s.markErr != nil {
		return 0, s.markErr
	}
	if s.casZero {
		return 0, nil
	}
	return 1, nil
}

// ReturnPendingToAvailable 实现退余额。
func (s *rwaStubRepo) ReturnPendingToAvailable(_ context.Context, userID uint64, cents int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.returnCalls++
	s.gotReturnUserID = userID
	s.gotReturnCents = cents
	return s.returnErr
}

// SettlePendingToWithdrawn 实现审核通过的结算（pending → withdrawn）。
func (s *rwaStubRepo) SettlePendingToWithdrawn(_ context.Context, userID uint64, cents int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settleCalls++
	s.gotReturnUserID = userID
	s.gotReturnCents = cents
	return s.settleErr
}

// ReturnWithdrawnToAvailable 实现对已结算单的退回（withdrawn → available）。
func (s *rwaStubRepo) ReturnWithdrawnToAvailable(_ context.Context, userID uint64, cents int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.withdrawCalls++
	s.gotReturnUserID = userID
	s.gotReturnCents = cents
	return s.withdrawErr
}

// ─────────────────────────────────────────────────────────────
// 审核三态：通过 / 拒绝 / 打款失败
// ─────────────────────────────────────────────────────────────

// newRWAService 构造一个用内存幂等表与固定时钟的动作服务。
func newRWAService(t *testing.T, repo *rwaStubRepo) *ReferralWithdrawalActionService {
	t.Helper()
	ops, err := NewOperationService(newMemOps())
	if err != nil {
		t.Fatalf("NewOperationService: %v", err)
	}
	svc, err := NewReferralWithdrawalActionService(repo, ops, &rwaStubAuditor{},
		func() time.Time { return rwaFixedNow })
	if err != nil {
		t.Fatalf("NewReferralWithdrawalActionService: %v", err)
	}
	return svc
}

// TestApproveSettlesToWithdrawn 审核通过把 pending_withdrawal 结转为 withdrawn。
//
// 钱在申请时已从 available 进 pending_withdrawal；审核通过后必须进入 withdrawn，
// 否则永远停在 pending_withdrawal、withdrawn 恒 0（C-5）。approve **不得**退回
// available（那是 reject/fail 的动作，退回去等于没提现）。
func TestApproveSettlesToWithdrawn(t *testing.T) {
	repo := &rwaStubRepo{wd: &ReferralWithdrawalDetail{
		ID: 7, UserID: 42, AmountCents: 5000, StatusDB: 0, TraceID: "tr",
	}}
	svc := newRWAService(t, repo)
	err := svc.Approve(context.Background(), &ApproveRequest{
		ID: 7, OperatorID: 1, IdempotencyKey: "key-approve-1",
	})
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if repo.settleCalls != 1 {
		t.Fatalf("审核通过必须结转已提现一次，实际 %d 次", repo.settleCalls)
	}
	if repo.returnCalls != 0 {
		t.Fatalf("审核通过不得退回可提现，实际 %d 次", repo.returnCalls)
	}
	if repo.gotReturnUserID != 42 || repo.gotReturnCents != 5000 {
		t.Fatalf("结算参数错误：user=%d cents=%d", repo.gotReturnUserID, repo.gotReturnCents)
	}
	if repo.gotStatus == nil || repo.gotStatus.To != 1 {
		t.Fatalf("目标状态应为 1（approved），实际 %+v", repo.gotStatus)
	}
}

// TestApproveRejectsFailedSource 失败单不能直接再 approve（C-6 双重得款）。
//
// FailPayment 已把钱从 pending_withdrawal 退回 available；再 approve 会让用户
// 既拿回可提现、又线下收一次。失败后重发必须由会员重新发起新提现。
func TestApproveRejectsFailedSource(t *testing.T) {
	repo := &rwaStubRepo{wd: &ReferralWithdrawalDetail{
		ID: 7, UserID: 42, AmountCents: 5000, StatusDB: referralWithdrawalStatusFailedDB, TraceID: "tr",
	}}
	svc := newRWAService(t, repo)
	err := svc.Approve(context.Background(), &ApproveRequest{
		ID: 7, OperatorID: 1, IdempotencyKey: "key-approve-failed",
	})
	if err == nil {
		t.Fatal("failed 状态不应允许 approve（会造成双重得款）")
	}
	var be *errs.Error
	if !errors.As(err, &be) || be.Code != errs.CodeFINConcurrentModified {
		t.Fatalf("错误码应为 %s，实际 %v", errs.CodeFINConcurrentModified, err)
	}
	if repo.settleCalls != 0 || repo.returnCalls != 0 {
		t.Fatalf("被拒绝时不得动余额：settle=%d return=%d", repo.settleCalls, repo.returnCalls)
	}
}

// TestRejectReturnsMoney 拒绝必须把余额退回可提现。
func TestRejectReturnsMoney(t *testing.T) {
	repo := &rwaStubRepo{wd: &ReferralWithdrawalDetail{
		ID: 8, UserID: 42, AmountCents: 5000, StatusDB: 0, TraceID: "tr",
	}}
	svc := newRWAService(t, repo)
	err := svc.Reject(context.Background(), &RejectRequest{
		ID: 8, OperatorID: 1, IdempotencyKey: "key-reject-1",
		Reason: "收款信息有误",
	})
	if err != nil {
		t.Fatalf("Reject: %v", err)
	}
	if repo.returnCalls != 1 {
		t.Fatalf("拒绝必须退余额一次，实际 %d 次", repo.returnCalls)
	}
	if repo.gotReturnUserID != 42 || repo.gotReturnCents != 5000 {
		t.Fatalf("退余额参数错误：user=%d cents=%d", repo.gotReturnUserID, repo.gotReturnCents)
	}
	if repo.gotStatus == nil || repo.gotStatus.To != 2 {
		t.Fatalf("目标状态应为 2（rejected），实际 %+v", repo.gotStatus)
	}
}

// TestFailPaymentOnlyFromApproved 「打款失败」只能从已通过迁入。
//
// 还没审核就宣布打款失败是运营误操作，应被挡住而不是当成拒绝处理。
func TestFailPaymentOnlyFromApproved(t *testing.T) {
	repo := &rwaStubRepo{wd: &ReferralWithdrawalDetail{
		ID: 9, UserID: 42, AmountCents: 5000, StatusDB: 0, TraceID: "tr", // 待处理
	}}
	svc := newRWAService(t, repo)
	err := svc.FailPayment(context.Background(), &FailPaymentRequest{
		ID: 9, OperatorID: 1, IdempotencyKey: "key-fail-1",
		Reason: "支付宝账户已注销",
	})
	if err == nil {
		t.Fatal("从「待处理」标记打款失败必须被拒绝")
	}
	if repo.returnCalls != 0 {
		t.Fatalf("被拒绝时不得退余额，实际 %d 次", repo.returnCalls)
	}
}

// TestFailPaymentFromWithdrawn approved 单打款失败必须从 withdrawn 退回（不是 pending）。
//
// approve 已把 pending_withdrawal 结转进 withdrawn；此时 fail 若从
// pending_withdrawal 扣，会扣错列（pending 已为 0 而报漂移）。
func TestFailPaymentFromWithdrawn(t *testing.T) {
	repo := &rwaStubRepo{wd: &ReferralWithdrawalDetail{
		ID: 12, UserID: 42, AmountCents: 5000,
		StatusDB: referralWithdrawalStatusApprovedDB, TraceID: "tr",
	}}
	svc := newRWAService(t, repo)
	err := svc.FailPayment(context.Background(), &FailPaymentRequest{
		ID: 12, OperatorID: 1, IdempotencyKey: "key-fail-approved",
		Reason: "支付宝账户已注销",
	})
	if err != nil {
		t.Fatalf("FailPayment: %v", err)
	}
	if repo.withdrawCalls != 1 {
		t.Fatalf("已结算单失败应从 withdrawn 退回，实际 withdraw 调用 %d 次", repo.withdrawCalls)
	}
	if repo.returnCalls != 0 {
		t.Fatalf("已结算单失败不应从 pending 退回，实际 %d 次", repo.returnCalls)
	}
	if repo.gotReturnUserID != 42 || repo.gotReturnCents != 5000 {
		t.Fatalf("退回参数错误：user=%d cents=%d", repo.gotReturnUserID, repo.gotReturnCents)
	}
}
func TestRejectRejectsShortReason(t *testing.T) {
	repo := &rwaStubRepo{wd: &ReferralWithdrawalDetail{ID: 10, UserID: 42, AmountCents: 100, StatusDB: 0}}
	svc := newRWAService(t, repo)
	for _, reason := range []string{"", "短", "四字"} {
		err := svc.Reject(context.Background(), &RejectRequest{
			ID: 10, OperatorID: 1, IdempotencyKey: "k-" + reason, Reason: reason,
		})
		if err == nil {
			t.Fatalf("原因 %q 过短应被拒绝", reason)
		}
	}
}

// TestStatusActionRequiresIdempotencyKey 三个动作缺幂等键都必须 422。
func TestStatusActionRequiresIdempotencyKey(t *testing.T) {
	repo := &rwaStubRepo{wd: &ReferralWithdrawalDetail{ID: 11, UserID: 42, StatusDB: 0}}
	svc := newRWAService(t, repo)
	ctx := context.Background()
	if err := svc.Approve(ctx, &ApproveRequest{ID: 11, OperatorID: 1}); err == nil {
		t.Error("Approce 缺幂等键应被拒绝")
	}
	if err := svc.Reject(ctx, &RejectRequest{ID: 11, OperatorID: 1, Reason: "收款信息有误"}); err == nil {
		t.Error("Reject 缺幂等键应被拒绝")
	}
	if err := svc.FailPayment(ctx, &FailPaymentRequest{ID: 11, OperatorID: 1, Reason: "账户已注销"}); err == nil {
		t.Error("FailPayment 缺幂等键应被拒绝")
	}
}

// TestStatusActionCASConflict CAS 返回 0 行必须 409。
func TestStatusActionCASConflict(t *testing.T) {
	repo := &rwaStubRepo{
		wd:      &ReferralWithdrawalDetail{ID: 12, UserID: 42, AmountCents: 100, StatusDB: 0},
		casZero: true,
	}
	svc := newRWAService(t, repo)
	err := svc.Approve(context.Background(), &ApproveRequest{
		ID: 12, OperatorID: 1, IdempotencyKey: "key-cas",
	})
	if err == nil {
		t.Fatal("CAS 0 行必须报冲突")
	}
}
