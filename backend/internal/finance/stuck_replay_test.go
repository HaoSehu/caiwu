package finance

// stuck_replay_test.go —— 滞留回补「按 id 重放」的服务层与传输层测试。
//
// 覆盖四类：成功、参数/身份（401/403/422）、状态冲突（404/409）、依赖故障（500）。
//
// # 本文件钉死的三条资金不变量
//
//  1. **先闭环、后回补、同事务**：回补失败时闭环不得留在库里（否则钱没补、
//     记录却显示已补）。用 `stubReplayRepo` 的「事务回滚」语义验证。
//  2. **同键重放不重复回补**：同 key 同摘要第二次调用不得再进入执行器。
//  3. **回补成功但终态失败 → ack_pending**：不能返回普通失败让人重试。

import (
	"context"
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

// stubReplayRepo 是 PendingReplayRepository 的内存实现。
//
// 关键语义：**fn 返回错误时不得留下闭环标记**——真实的 ReplayLocked 靠事务
// 回滚保证这一点，替身必须同样实现，否则「回补失败但记录已闭环」的 bug
// 在测试里看不出来。
type stubReplayRepo struct {
	mu sync.Mutex
	// rows 是滞留记录（键为 ID）；已闭环的用 ReplayedAt 表示。
	rows map[uint64]*PendingRestoreDetail
	// lockErr 注入故障（模拟 DB 不可用）。
	lockErr error
	// recordErrCalls 记录回写原因的次数与内容。
	errCalls []string
	errFail  error
	// fnCalls 是 ReplayLocked 回调被调用的次数。
	fnCalls int
}

func newStubReplayRepo(rows ...*PendingRestoreDetail) *stubReplayRepo {
	m := make(map[uint64]*PendingRestoreDetail, len(rows))
	for _, r := range rows {
		m[r.ID] = r
	}
	return &stubReplayRepo{rows: m}
}

func (s *stubReplayRepo) ReplayLocked(
	ctx context.Context, id uint64,
	fn func(txCtx context.Context, locked *PendingRestoreDetail) error,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lockErr != nil {
		return s.lockErr
	}
	row, ok := s.rows[id]
	if !ok {
		return ErrPendingRestoreNotFound
	}
	if row.ReplayedAt != nil {
		return ErrPendingRestoreAlreadyReplayed
	}
	s.fnCalls++
	// 事务语义：先「闭环」到副本，fn 成功才提交。
	committed := *row
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	committed.ReplayedAt = &now
	// 传入调用方的 ctx（替身不开真事务，但要保持取消/trace 传播语义，
	// 也避免 contextcheck 把这里当成「凭空造 context」）。
	if err := fn(ctx, &committed); err != nil {
		// 回滚：原行不变。
		return err
	}
	s.rows[id] = &committed
	return nil
}

func (s *stubReplayRepo) RecordError(_ context.Context, _ uint64, message string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errCalls = append(s.errCalls, message)
	return s.errFail
}

// stubReplayer 是 PendingRestoreReplayer 的替身。
type stubReplayer struct {
	mu    sync.Mutex
	calls []replayCall
	err   error
	// onCall 在每次调用时执行（用于断言「回调里的 ctx 是事务 ctx」）。
	onCall func(ctx context.Context)
}

type replayCall struct {
	UserID      uint64
	AmountCents int64
	Ref         string
}

func (s *stubReplayer) ReplayByRef(ctx context.Context, userID uint64, amountCents int64, ref string) error {
	s.mu.Lock()
	s.calls = append(s.calls, replayCall{UserID: userID, AmountCents: amountCents, Ref: ref})
	onCall := s.onCall
	err := s.err
	s.mu.Unlock()
	if onCall != nil {
		onCall(ctx)
	}
	return err
}

func (s *stubReplayer) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

// stubOpsAuditor 是 OpsAuditor 的替身。
type stubOpsAuditor struct {
	mu      sync.Mutex
	events  []*OpsAudit
	err     error
	ignored bool
}

func (s *stubOpsAuditor) RecordOps(_ context.Context, ev *OpsAudit) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ignored {
		return nil
	}
	s.events = append(s.events, ev)
	return s.err
}

// ── 夹具 ────────────────────────────────────────────────────────────────

// srsSampleDetail 是一条未闭环的滞留记录。
func srsSampleDetail() *PendingRestoreDetail {
	return &PendingRestoreDetail{
		PendingRestore: PendingRestore{
			ID:          41,
			InvoiceID:   9007199254740,
			UserID:      508,
			AmountCents: 4200,
			LastError:   "网关超时",
			CreatedAt:   time.Date(2026, 11, 20, 3, 0, 0, 0, time.UTC),
		},
		Ref: "bal-abc123",
	}
}

// srsValidKey 是合法的 Idempotency-Key。
const srsValidKey = "stuck-replay-0123456789"

// all 返回幂等表替身里的全部记录（供断言落库内容；顺序无关）。
//
// 定义在本文件而不是 operation_test.go：它只服务于重放的持久化断言，
// 放在这里可以让 `memOps` 的定义保持最小。
func (m *memOps) all() []*Operation {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Operation, 0, len(m.ops))
	for _, op := range m.ops {
		c := *op
		out = append(out, &c)
	}
	return out
}

// srsFixture 是服务 + Handler 的组合夹具。
type srsFixture struct {
	repo     *stubReplayRepo
	replayer *stubReplayer
	auditor  *stubOpsAuditor
	// memOps 是幂等表的替身，保留一份引用以便断言落库内容
	// （例如 error_message 不得含 ref）。
	memOps  *memOps
	svc     *StuckReplayService
	handler *Handler
	claims  *authz.Claims
	router  chi.Router
}

func newSRSFixture(t *testing.T, withService bool) *srsFixture {
	t.Helper()
	f := &srsFixture{
		repo:     newStubReplayRepo(srsSampleDetail()),
		replayer: &stubReplayer{},
		auditor:  &stubOpsAuditor{},
	}

	f.memOps = newMemOps()
	ops, err := NewOperationService(f.memOps)
	if err != nil {
		t.Fatalf("NewOperationService: %v", err)
	}
	svc, err := NewStuckReplayService(f.repo, ops, f.replayer, f.auditor)
	if err != nil {
		t.Fatalf("NewStuckReplayService: %v", err)
	}
	f.svc = svc

	base := newFinFixture(t)
	deps := HandlerDeps{
		Accounts: base.accounts,
		Ledger:   base.ledger,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if f.claims == nil {
				return nil, false
			}
			return f.claims, true
		},
	}
	if withService {
		deps.StuckReplay = svc
	}
	h, err := NewHandler(deps)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	f.handler = h

	r := chi.NewRouter()
	h.MountClient(r)
	h.MountAdmin(r)
	h.MountAdminFinanceWrites(r)
	f.router = r
	return f
}

// asAdmin 让后续请求以管理员身份通过鉴权（管理员 ID 固定为 1）。
func (f *srsFixture) asAdmin() {
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
}

// asClient 让后续请求以会员身份通过鉴权（用于 403 用例）。
func (f *srsFixture) asClient() {
	f.claims = &authz.Claims{Subject: "508", Type: authz.TypClient, ID: "jti-c", Issuer: "caiwu"}
}

// do 发送一个 POST 请求到含两条资金写路由的 router（本批两条路由都是 POST）。
func (f *srsFixture) do(path, body string, headers map[string]string) *httptest.ResponseRecorder {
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

func replayPath(id string) string {
	return "/admin/finance/stuck_payments/" + id + "/replay"
}

func srsHeaders() map[string]string {
	return map[string]string{"Idempotency-Key": srsValidKey}
}

// replayBody 是合法的请求体。
const srsValidBody = `{"reason":"网关恢复后人工补跑"}`

// ── 服务层：成功路径 ────────────────────────────────────────────────────

// TestReplaySuccess 成功路径：回补一次、闭环一次、审计一条。
func TestReplaySuccess(t *testing.T) {
	f := newSRSFixture(t, true)

	out, err := f.svc.Replay(context.Background(), &ReplayRequest{
		ID:             41,
		OperatorID:     1,
		Reason:         "网关恢复后人工补跑",
		IdempotencyKey: srsValidKey,
	})
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if out.ID != 41 || out.InvoiceID != 9007199254740 || out.AmountCents != 4200 || out.UserID != 508 {
		t.Fatalf("结果字段有误: %+v", out)
	}
	if f.replayer.callCount() != 1 {
		t.Fatalf("应回补 1 次，实际 %d", f.replayer.callCount())
	}
	c := f.replayer.calls[0]
	if c.UserID != 508 || c.AmountCents != 4200 || c.Ref != "bal-abc123" {
		t.Fatalf("回补入参有误: %+v（必须用锁内真实值）", c)
	}
	if f.repo.rows[41].ReplayedAt == nil {
		t.Fatal("成功后记录必须闭环")
	}
	if len(f.auditor.events) != 1 {
		t.Fatalf("必须写 1 条审计，实际 %d", len(f.auditor.events))
	}
	ev := f.auditor.events[0]
	if ev.Action != StuckReplayAction || ev.SubjectType != "finance_pending_restore" || ev.SubjectID != 41 {
		t.Fatalf("审计字段有误: %+v", ev)
	}
	for _, want := range []string{"记录 41", "账单 9007199254740", "用户 508", "金额 4200 分", "网关恢复后人工补跑"} {
		if !strings.Contains(ev.Detail, want) {
			t.Fatalf("审计正文缺少 %q：%s", want, ev.Detail)
		}
	}
	// ref 是加钱凭据，绝不能进审计正文（审计会被导出、检索、长期留存）。
	if strings.Contains(ev.Detail, "bal-abc123") {
		t.Fatalf("审计正文不得包含 ref：%s", ev.Detail)
	}
}

// TestReplayIsIdempotent 同键同摘要重复调用不得再次回补。
func TestReplayIsIdempotent(t *testing.T) {
	f := newSRSFixture(t, true)
	req := func() *ReplayRequest {
		return &ReplayRequest{
			ID: 41, OperatorID: 1, Reason: "网关恢复后人工补跑", IdempotencyKey: srsValidKey,
		}
	}
	if _, err := f.svc.Replay(context.Background(), req()); err != nil {
		t.Fatalf("首次 Replay: %v", err)
	}
	out, err := f.svc.Replay(context.Background(), req())
	if err != nil {
		t.Fatalf("同键重放不应报错: %v", err)
	}
	if out.ID != 41 || out.AmountCents != 4200 {
		t.Fatalf("重放应返回首次结果，实际 %+v", out)
	}
	if f.replayer.callCount() != 1 {
		t.Fatalf("同键重放不得再次回补，实际调用 %d 次", f.replayer.callCount())
	}
	if f.repo.fnCalls != 1 {
		t.Fatalf("同键重放不得再进事务，实际 %d 次", f.repo.fnCalls)
	}
}

// TestReplayRejectsSameKeyDifferentPayload 同键异内容必须 409，且不执行。
func TestReplayRejectsSameKeyDifferentPayload(t *testing.T) {
	f := newSRSFixture(t, true)
	if _, err := f.svc.Replay(context.Background(), &ReplayRequest{
		ID: 41, OperatorID: 1, Reason: "网关恢复后人工补跑", IdempotencyKey: srsValidKey,
	}); err != nil {
		t.Fatalf("首次 Replay: %v", err)
	}
	_, err := f.svc.Replay(context.Background(), &ReplayRequest{
		ID: 41, OperatorID: 1, Reason: "另一个完全不同的理由", IdempotencyKey: srsValidKey,
	})
	if err == nil {
		t.Fatal("同键异内容必须报错")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeFINIdempotencyConflict {
		t.Fatalf("错误码应为 FIN_IDEMPOTENCY_CONFLICT，实际 %v", err)
	}
	if f.replayer.callCount() != 1 {
		t.Fatalf("冲突请求不得执行回补，实际 %d 次", f.replayer.callCount())
	}
}

// ── 服务层：状态冲突（钱没动）────────────────────────────────────────────

// TestReplayRejectsAlreadyReplayed 已闭环 → 409，且不调用回补。
func TestReplayRejectsAlreadyReplayed(t *testing.T) {
	f := newSRSFixture(t, true)
	now := time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)
	f.repo.rows[41].ReplayedAt = &now

	_, err := f.svc.Replay(context.Background(), &ReplayRequest{
		ID: 41, OperatorID: 1, Reason: "网关恢复后人工补跑", IdempotencyKey: srsValidKey,
	})
	if err == nil {
		t.Fatal("已闭环记录必须拒绝重放")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeFINConcurrentModified {
		t.Fatalf("已闭环必须是 409（FIN_CONCURRENT_MODIFIED），实际 %v", err)
	}
	if f.replayer.callCount() != 0 {
		t.Fatalf("已闭环不得调用回补，实际 %d 次", f.replayer.callCount())
	}
}

// TestReplayRejectsEmptyRef 缺 ref 的记录一律拒绝，绝不调用回补。
func TestReplayRejectsEmptyRef(t *testing.T) {
	for name, mutate := range map[string]func(*PendingRestoreDetail){
		"ref 为空": func(d *PendingRestoreDetail) { d.Ref = "  " },
		"金额为 0":  func(d *PendingRestoreDetail) { d.AmountCents = 0 },
		"金额为负":   func(d *PendingRestoreDetail) { d.AmountCents = -1 },
		"用户为 0":  func(d *PendingRestoreDetail) { d.UserID = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			f := newSRSFixture(t, true)
			mutate(f.repo.rows[41])
			_, err := f.svc.Replay(context.Background(), &ReplayRequest{
				ID: 41, OperatorID: 1, Reason: "网关恢复后人工补跑", IdempotencyKey: srsValidKey,
			})
			if err == nil {
				t.Fatal("数据不完整必须拒绝")
			}
			if e := errs.As(err); e == nil || e.Code != errs.CodeFINConcurrentModified {
				t.Fatalf("错误码应为 409，实际 %v", err)
			}
			if f.replayer.callCount() != 0 {
				t.Fatalf("数据不完整不得调用回补，实际 %d 次", f.replayer.callCount())
			}
			// 必须留下原因，运营据此判断要不要人工冲正。
			if len(f.repo.errCalls) != 1 {
				t.Fatalf("应回写 1 次原因，实际 %d", len(f.repo.errCalls))
			}
		})
	}
}

// TestReplayNotFound 记录不存在 → 404 业务错误（含记录 ID，便于排查）。
func TestReplayNotFound(t *testing.T) {
	f := newSRSFixture(t, true)
	_, err := f.svc.Replay(context.Background(), &ReplayRequest{
		ID: 999, OperatorID: 1, Reason: "网关恢复后人工补跑", IdempotencyKey: srsValidKey,
	})
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTNotFound {
		t.Fatalf("应返回 PLT_NOT_FOUND 业务错误，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "999") {
		t.Fatalf("错误说明应含记录 ID，实际 %v", err)
	}
}

// ── 服务层：资金已动但终态失败 ──────────────────────────────────────────

// TestReplayMarksAckPendingWhenSucceedFails 幂等终态写失败必须转 ack_pending，
// 且**不得**返回普通失败（那会让调用方重试，而钱已经补了）。
func TestReplayMarksAckPendingWhenSucceedFails(t *testing.T) {
	f := newSRSFixture(t, true)
	// Finish 恒定返回 0 行 = 状态已被推进（模拟终态写失败）。
	stale := &staleFinishOps{memOps: newMemOps()}
	ops, err := NewOperationService(stale)
	if err != nil {
		t.Fatalf("NewOperationService: %v", err)
	}
	svc, err := NewStuckReplayService(f.repo, ops, f.replayer, f.auditor)
	if err != nil {
		t.Fatalf("NewStuckReplayService: %v", err)
	}

	_, err = svc.Replay(context.Background(), &ReplayRequest{
		ID: 41, OperatorID: 1, Reason: "网关恢复后人工补跑", IdempotencyKey: srsValidKey,
	})
	if err == nil {
		t.Fatal("终态写失败必须报错")
	}
	// 必须让调用方看到「不能重试」：要么 FIN_ACK_PENDING（成功转 ack），
	// 要么 FIN_CONCURRENT_MODIFIED（ack 也失败）。绝不可是普通 500。
	if e := errs.As(err); e == nil ||
		(e.Code != errs.CodeFINAckPending && e.Code != errs.CodeFINConcurrentModified) {
		t.Fatalf("错误码应为 ack_pending 或 concurrent_modified，实际 %v", err)
	}
	if f.replayer.callCount() != 1 {
		t.Fatalf("钱已补一次，不得重复回补，实际 %d 次", f.replayer.callCount())
	}
}

// staleFinishOps 让 Finish 恒定返回 0 行（模拟终态写失败），其余转发给 memOps。
type staleFinishOps struct{ *memOps }

func (s *staleFinishOps) Finish(context.Context, uint64, OperationStatus, []byte, string) (int64, error) {
	return 0, nil
}

// TestReplayRollsBackClosureOnReplayerFailure 回补失败时闭环必须回滚。
//
// 这是本文件最重要的一条：若闭环留在库里，运营看到「已补」而钱没到账，
// 且 ref 未被消费却再也不会被重试。
func TestReplayRollsBackClosureOnReplayerFailure(t *testing.T) {
	f := newSRSFixture(t, true)
	boom := errors.New("余额服务不可用")
	f.replayer.err = boom

	_, err := f.svc.Replay(context.Background(), &ReplayRequest{
		ID: 41, OperatorID: 1, Reason: "网关恢复后人工补跑", IdempotencyKey: srsValidKey,
	})
	if err == nil {
		t.Fatal("回补失败必须报错")
	}
	if !strings.Contains(err.Error(), "余额服务不可用") {
		t.Fatalf("错误必须带上原因，实际 %v", err)
	}
	if f.repo.rows[41].ReplayedAt != nil {
		t.Fatal("回补失败时闭环必须回滚（否则记录显示已补而钱没补）")
	}
	if len(f.repo.errCalls) != 1 || !strings.Contains(f.repo.errCalls[0], "余额服务不可用") {
		t.Fatalf("必须把失败原因写回记录，实际 %v", f.repo.errCalls)
	}
}

// TestReplayRedactsRefInPersistedError 回补失败的错误串里若带 ref，
// 写进 `last_error` 之前必须被擦除。
//
// 为什么这是一条**安全用例**而不是格式用例：
//   - `last_error` 会被 `GET /admin/finance/stuck_payments` 原样返回给任何
//     持管理端读权限的人；
//   - 回补通道的错误文案确实会 `%q` 打印 ref（`BalanceBridge.Restore`）；
//   - ref 是「能让系统给该账户加钱」的凭据，落库即无法收回（审查 B2）。
//
// 适配器侧不再拼 ref 属于 billing 批次（本批不能改），所以这层兜底
// 必须自己证明有效，而不是靠注释保证。
func TestReplayRedactsRefInPersistedError(t *testing.T) {
	f := newSRSFixture(t, true)
	// 真实的 Restore 错误串形态：`回补凭据 "bal-<32hex>" 不存在`。
	f.replayer.err = errors.New(
		`adapter: 回补凭据 "bal-0123456789abcdef0123456789abcdef" 不存在（可能已回补或进程重启丢失）`)

	_, err := f.svc.Replay(context.Background(), &ReplayRequest{
		ID: 41, OperatorID: 1, Reason: "网关恢复后人工补跑", IdempotencyKey: srsValidKey,
	})
	if err == nil {
		t.Fatal("回补失败必须报错")
	}
	if len(f.repo.errCalls) != 1 {
		t.Fatalf("应回写 1 次原因，实际 %d", len(f.repo.errCalls))
	}
	persisted := f.repo.errCalls[0]
	if strings.Contains(persisted, "0123456789abcdef0123456789abcdef") {
		t.Fatalf("last_error 不得包含 ref（它会被列表端点原样返回）：%s", persisted)
	}
	if !strings.Contains(persisted, "[redacted]") {
		t.Fatalf("last_error 应保留可读上下文并标出已脱敏，实际 %s", persisted)
	}
	// 幂等记录的 error_message 同样会出现在 ack_pending 列表里。
	for _, op := range f.memOps.all() {
		if strings.Contains(op.ErrorMessage, "0123456789abcdef0123456789abcdef") {
			t.Fatalf("幂等记录的 error_message 不得包含 ref：%s", op.ErrorMessage)
		}
	}
}

// TestReplayAuditFailureDoesNotBlock 审计失败是旁路：不得影响成功结果。
func TestReplayAuditFailureDoesNotBlock(t *testing.T) {
	f := newSRSFixture(t, true)
	f.auditor.err = errors.New("审计库不可用")

	out, err := f.svc.Replay(context.Background(), &ReplayRequest{
		ID: 41, OperatorID: 1, Reason: "网关恢复后人工补跑", IdempotencyKey: srsValidKey,
	})
	if err != nil {
		t.Fatalf("审计失败不得阻断重放: %v", err)
	}
	if out.ID != 41 {
		t.Fatalf("结果有误: %+v", out)
	}
}

// ── 服务层：构造与参数 ──────────────────────────────────────────────────

// TestNewStuckReplayServiceFailClosed 任一依赖为 nil 必须拒绝构造。
func TestNewStuckReplayServiceFailClosed(t *testing.T) {
	repo := newStubReplayRepo()
	ops, err := NewOperationService(newMemOps())
	if err != nil {
		t.Fatalf("NewOperationService: %v", err)
	}
	replayer := &stubReplayer{}
	aud := &stubOpsAuditor{}
	if _, err := NewStuckReplayService(nil, ops, replayer, aud); err == nil {
		t.Fatal("nil repo 必须拒绝")
	}
	if _, err := NewStuckReplayService(repo, nil, replayer, aud); err == nil {
		t.Fatal("nil ops 必须拒绝")
	}
	if _, err := NewStuckReplayService(repo, ops, nil, aud); err == nil {
		t.Fatal("nil executor 必须拒绝")
	}
	if _, err := NewStuckReplayService(repo, ops, replayer, nil); err == nil {
		t.Fatal("nil auditor 必须拒绝")
	}
	if _, err := NewStuckReplayService(repo, ops, replayer, aud); err != nil {
		t.Fatalf("依赖齐全时不应报错: %v", err)
	}
}

// TestReplayValidatesInput 参数校验在消耗幂等键之前。
func TestReplayValidatesInput(t *testing.T) {
	f := newSRSFixture(t, true)
	cases := map[string]struct {
		req  *ReplayRequest
		code errs.Code
	}{
		"ID 为 0": {
			req:  &ReplayRequest{ID: 0, OperatorID: 1, Reason: "网关恢复后人工补跑", IdempotencyKey: srsValidKey},
			code: errs.CodePLTValidationFailed,
		},
		"缺操作人": {
			req:  &ReplayRequest{ID: 41, OperatorID: 0, Reason: "网关恢复后人工补跑", IdempotencyKey: srsValidKey},
			code: errs.CodeIDNForbidden,
		},
		"理由过短": {
			req:  &ReplayRequest{ID: 41, OperatorID: 1, Reason: "补", IdempotencyKey: srsValidKey},
			code: errs.CodePLTValidationFailed,
		},
		"理由占位": {
			req:  &ReplayRequest{ID: 41, OperatorID: 1, Reason: "test", IdempotencyKey: srsValidKey},
			code: errs.CodePLTValidationFailed,
		},
		"理由超长": {
			req:  &ReplayRequest{ID: 41, OperatorID: 1, Reason: strings.Repeat("补", 501), IdempotencyKey: srsValidKey},
			code: errs.CodePLTValidationFailed,
		},
		"缺幂等键": {
			req:  &ReplayRequest{ID: 41, OperatorID: 1, Reason: "网关恢复后人工补跑"},
			code: errs.CodePLTIdempotencyKeyInvalid,
		},
		"幂等键格式非法": {
			req:  &ReplayRequest{ID: 41, OperatorID: 1, Reason: "网关恢复后人工补跑", IdempotencyKey: "short"},
			code: errs.CodePLTIdempotencyKeyInvalid,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			before := f.replayer.callCount()
			_, err := f.svc.Replay(context.Background(), c.req)
			if err == nil {
				t.Fatal("应被拒绝")
			}
			if e := errs.As(err); e == nil || e.Code != c.code {
				t.Fatalf("错误码期望 %s，实际 %v", c.code, err)
			}
			if f.replayer.callCount() != before {
				t.Fatal("校验失败不得触及回补")
			}
		})
	}
}

// ── HTTP：身份与路由 ────────────────────────────────────────────────────

// TestReplayHTTPUnauthenticatedIs401 无 claims → 401。
func TestReplayHTTPUnauthenticatedIs401(t *testing.T) {
	f := newSRSFixture(t, true)
	w := f.do(replayPath("41"), srsValidBody, srsHeaders())
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("未认证应 401，实际 %d：%s", w.Code, w.Body.String())
	}
}

// TestReplayHTTPClientTokenIs403 会员令牌 → 403（不得被当成管理员）。
func TestReplayHTTPClientTokenIs403(t *testing.T) {
	f := newSRSFixture(t, true)
	f.asClient()
	w := f.do(replayPath("41"), srsValidBody, srsHeaders())
	if w.Code != http.StatusForbidden {
		t.Fatalf("会员令牌应 403，实际 %d：%s", w.Code, w.Body.String())
	}
	if f.replayer.callCount() != 0 {
		t.Fatal("鉴权失败不得触及回补")
	}
}

// TestReplayHTTPRequiresIdempotencyKey 缺幂等键 → 422。
func TestReplayHTTPRequiresIdempotencyKey(t *testing.T) {
	f := newSRSFixture(t, true)
	f.asAdmin()
	w := f.do(replayPath("41"), srsValidBody, nil)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺幂等键应 422，实际 %d：%s", w.Code, w.Body.String())
	}
	p := finProblem(t, w)
	if p.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Fatalf("错误码应为 PLT_IDEMPOTENCY_KEY_INVALID，实际 %s", p.Code)
	}
}

// TestReplayHTTPRejectsUnknownBodyField 请求体出现未知字段必须 422。
func TestReplayHTTPRejectsUnknownBodyField(t *testing.T) {
	f := newSRSFixture(t, true)
	f.asAdmin()
	w := f.do(replayPath("41"),
		`{"reason":"网关恢复后人工补跑","amount_cents":999999}`, srsHeaders())
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("未知字段应 422，实际 %d：%s", w.Code, w.Body.String())
	}
}

// TestReplayHTTPAccepts202 合法请求 → 202 + 最小可核对字段。
func TestReplayHTTPAccepts202(t *testing.T) {
	f := newSRSFixture(t, true)
	f.asAdmin()
	w := f.do(replayPath("41"), srsValidBody, srsHeaders())
	if w.Code != http.StatusAccepted {
		t.Fatalf("成功应 202，实际 %d：%s", w.Code, w.Body.String())
	}
	body := finDecode(t, w)
	data := finPayload(t, body)
	if data["id"] != "41" || data["invoice_id"] != "9007199254740" {
		t.Fatalf("响应字段有误：%v", data)
	}
	if got := finInt(t, data, "amount_cents"); got != 4200 {
		t.Fatalf("amount_cents = %d", got)
	}
	// ref 是加钱凭据，任何响应都不得出现。
	if strings.Contains(w.Body.String(), "bal-abc123") {
		t.Fatalf("响应不得包含 ref：%s", w.Body.String())
	}
}

// TestReplayHTTPNotFoundIs404 记录不存在 → 404（不是 409，也不是 500）。
func TestReplayHTTPNotFoundIs404(t *testing.T) {
	f := newSRSFixture(t, true)
	f.asAdmin()
	w := f.do(replayPath("999"), srsValidBody, srsHeaders())
	if w.Code != http.StatusNotFound {
		t.Fatalf("不存在应 404，实际 %d：%s", w.Code, w.Body.String())
	}
	p := finProblem(t, w)
	if p.Code != errs.CodePLTNotFound {
		t.Fatalf("错误码应为 PLT_NOT_FOUND，实际 %s", p.Code)
	}
}

// TestReplayHTTPAlreadyReplayedIs409 已闭环 → 409（不是 422）。
func TestReplayHTTPAlreadyReplayedIs409(t *testing.T) {
	f := newSRSFixture(t, true)
	f.asAdmin()
	now := time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)
	f.repo.rows[41].ReplayedAt = &now

	w := f.do(replayPath("41"), srsValidBody, srsHeaders())
	if w.Code != http.StatusConflict {
		t.Fatalf("已闭环应 409，实际 %d：%s", w.Code, w.Body.String())
	}
	if f.replayer.callCount() != 0 {
		t.Fatal("已闭环不得触及回补")
	}
}

// TestReplayHTTPRepoFailureIs500 存储故障 → 500，且不泄露内部细节。
func TestReplayHTTPRepoFailureIs500(t *testing.T) {
	f := newSRSFixture(t, true)
	f.asAdmin()
	f.repo.lockErr = errors.New("db down: secret-dsn")
	w := f.do(replayPath("41"), srsValidBody, srsHeaders())
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("存储故障应 500，实际 %d：%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "secret-dsn") {
		t.Fatalf("500 响应不得泄露内部错误：%s", w.Body.String())
	}
}

// TestReplayHTTPRejectsBadPathID 路径 ID 非正整数 → 422。
func TestReplayHTTPRejectsBadPathID(t *testing.T) {
	f := newSRSFixture(t, true)
	f.asAdmin()
	for _, id := range []string{"0", "abc", "-1", "1.5"} {
		w := f.do(replayPath(id), srsValidBody, srsHeaders())
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("路径 ID %q 应 422，实际 %d：%s", id, w.Code, w.Body.String())
		}
	}
}

// TestReplayHTTPNotWiredIs501 未装配服务时返回 501 + 解除条件，而不是 404。
//
// 与调账端点同一口径：404 让调用方无法区分「路径写错」「端点下线」
// 「能力还没做」；501 的 detail 本身就能回答，且必须是零副作用。
func TestReplayHTTPNotWiredIs501(t *testing.T) {
	f := newSRSFixture(t, false)
	f.asAdmin()
	w := f.do(replayPath("41"), srsValidBody, srsHeaders())
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("未接线应 501，实际 %d：%s", w.Code, w.Body.String())
	}
	p := finProblem(t, w)
	if p.Code != errs.CodePLTNotImplemented {
		t.Fatalf("错误码应为 PLT_NOT_IMPLEMENTED，实际 %s", p.Code)
	}
	for _, want := range []string{"PendingRestoreReplayer", "解除条件"} {
		if !strings.Contains(p.Detail, want) {
			t.Fatalf("detail 必须写明缺什么与解除条件，缺 %q：%s", want, p.Detail)
		}
	}
}

// TestReplayHTTPNotWiredValidatesBeforeRejecting 未接线时参数错误仍是 422。
//
// 理由与调账端点相同：能力缺失不该掩盖「请求写错了」。否则接线那天，
// 同一批请求会从 501 突然变成 422，调用方无从准备。
func TestReplayHTTPNotWiredValidatesBeforeRejecting(t *testing.T) {
	f := newSRSFixture(t, false)
	f.asAdmin()
	// 缺幂等键
	w := f.do(replayPath("41"), srsValidBody, nil)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺幂等键应 422，实际 %d：%s", w.Code, w.Body.String())
	}
	// 理由过短
	w = f.do(replayPath("41"), `{"reason":"补"}`, srsHeaders())
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("理由过短应 422，实际 %d：%s", w.Code, w.Body.String())
	}
}

// ── HTTP：手工调账（参数校验 + 显式拒绝）───────────────────────────────

// manualAdjustmentPath 是调账端点的固定路径（账户 61 属用户 508）。
const manualAdjustmentPath = "/admin/finance/accounts/61/manual_adjustments"

// manualAdjustmentBody 是**参数合法**的调账请求体。
//
// 理由必须 ≥5 字符：契约与领域层的 `validateAdjustmentReason` 同一口径。
const manualAdjustmentValidBody = `{"direction":"credit","amount_cents":10000,"reason":"客户补偿与对账差异"}`

// TestManualAdjustmentNotWiredIs501 执行器未装配 → 501（装配缺口），且零副作用。
//
// **行为在 2026-11-23 变更**：审批表（000049）与执行器都已落地，
// 装配后端点会真实落单。但当 `HandlerDeps.Adjustments` 为 nil（例如
// 本测试夹具）时，仍必须 501 而不是 500——缺的是装配，不是服务端故障。
func TestManualAdjustmentNotWiredIs501(t *testing.T) {
	f := newSRSFixture(t, true)
	f.asAdmin()
	w := f.do(manualAdjustmentPath, manualAdjustmentValidBody, srsHeaders())
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("执行器未装配应 501，实际 %d：%s", w.Code, w.Body.String())
	}
	p := finProblem(t, w)
	if p.Code != errs.CodePLTNotImplemented {
		t.Fatalf("错误码应为 PLT_NOT_IMPLEMENTED，实际 %s", p.Code)
	}
	for _, want := range []string{"未装配", "未做任何修改"} {
		if !strings.Contains(p.Detail, want) {
			t.Fatalf("detail 必须写明装配缺口与零副作用，缺 %q：%s", want, p.Detail)
		}
	}
}

// TestManualAdjustmentRequiresAdmin 调账拒绝仍然先鉴权（401/403 不能被 501 掩盖）。
func TestManualAdjustmentRequiresAdmin(t *testing.T) {
	f := newSRSFixture(t, true)
	w := f.do(manualAdjustmentPath, manualAdjustmentValidBody, srsHeaders())
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("未认证应 401，实际 %d：%s", w.Code, w.Body.String())
	}

	f2 := newSRSFixture(t, true)
	f2.asClient()
	w = f2.do(manualAdjustmentPath, manualAdjustmentValidBody, srsHeaders())
	if w.Code != http.StatusForbidden {
		t.Fatalf("会员令牌应 403，实际 %d：%s", w.Code, w.Body.String())
	}
}

// TestManualAdjustmentValidatesParams 参数非法必须 422，且**先于** 501。
//
// 顺序刻意的：能力缺失不该掩盖「请求本身写错了」。若一律 501，
// 调用方会一直改参数试到 501，却不知道自己的请求根本不合法；
// 而接线（解除阻塞）那天，这些请求会突然从 501 变成 422——定位成本更高。
func TestManualAdjustmentValidatesParams(t *testing.T) {
	cases := map[string]struct {
		path string
		body string
	}{
		"路径 ID 为 0": {path: "/admin/finance/accounts/0/manual_adjustments", body: manualAdjustmentValidBody},
		"路径 ID 非数字": {path: "/admin/finance/accounts/abc/manual_adjustments", body: manualAdjustmentValidBody},
		"方向缺失":      {path: manualAdjustmentPath, body: `{"amount_cents":10000,"reason":"客户补偿与对账差异"}`},
		"方向非法":      {path: manualAdjustmentPath, body: `{"direction":"add","amount_cents":10000,"reason":"客户补偿与对账差异"}`},
		"金额为 0":     {path: manualAdjustmentPath, body: `{"direction":"credit","amount_cents":0,"reason":"客户补偿与对账差异"}`},
		"金额为负":      {path: manualAdjustmentPath, body: `{"direction":"debit","amount_cents":-100,"reason":"客户补偿与对账差异"}`},
		"金额超上限":     {path: manualAdjustmentPath, body: `{"direction":"credit","amount_cents":1000000001,"reason":"客户补偿与对账差异"}`},
		"理由过短":      {path: manualAdjustmentPath, body: `{"direction":"credit","amount_cents":10000,"reason":"补偿"}`},
		"理由占位":      {path: manualAdjustmentPath, body: `{"direction":"credit","amount_cents":10000,"reason":"test"}`},
		"复核人非数字":    {path: manualAdjustmentPath, body: `{"direction":"credit","amount_cents":10000,"reason":"客户补偿与对账差异","reviewer_id":"x"}`},
		"未知字段":      {path: manualAdjustmentPath, body: `{"direction":"credit","amount_cents":10000,"reason":"客户补偿与对账差异","amount":1}`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newSRSFixture(t, true)
			f.asAdmin()
			w := f.do(c.path, c.body, srsHeaders())
			if w.Code != http.StatusUnprocessableEntity && w.Code != http.StatusConflict {
				t.Fatalf("参数非法应 422，实际 %d：%s", w.Code, w.Body.String())
			}
		})
	}
}

// TestManualAdjustmentRejectsSelfReview 复核人 = 申请人必须 403。
//
// 双人复核是调账唯一防线：这条规则在参数层就挡住，不把它押在
// 「调用方恰好传对」上（服务层的 Approve 也只比较 approver ≠ requestedBy）。
func TestManualAdjustmentRejectsSelfReview(t *testing.T) {
	f := newSRSFixture(t, true)
	f.asAdmin() // 管理员 ID = 1
	body := `{"direction":"credit","amount_cents":10000,"reason":"客户补偿与对账差异","reviewer_id":"1"}`
	w := f.do(manualAdjustmentPath, body, srsHeaders())
	if w.Code != http.StatusForbidden {
		t.Fatalf("自己复核自己应 403，实际 %d：%s", w.Code, w.Body.String())
	}
	p := finProblem(t, w)
	if p.Code != errs.CodeIDNForbidden {
		t.Fatalf("错误码应为 IDN_FORBIDDEN，实际 %s", p.Code)
	}
}

// TestManualAdjustmentDoesNotConsumeIdempotencyKey 拒绝必须是零副作用：
// 连幂等键都不该被要求（缺键也仍是 501，而不是「缺幂等键」422）。
//
// 幂等键只对真正落库的写操作有意义；这里若要求它，调用方会以为
// 补上键就能成功。
func TestManualAdjustmentDoesNotConsumeIdempotencyKey(t *testing.T) {
	f := newSRSFixture(t, true)
	f.asAdmin()
	w := f.do(manualAdjustmentPath, manualAdjustmentValidBody, nil)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("缺幂等键也应直接 501，实际 %d：%s", w.Code, w.Body.String())
	}
}

// TestFinanceWritesRoutesMounted 两条写路由必须由 MountAdminFinanceWrites 注册。
func TestFinanceWritesRoutesMounted(t *testing.T) {
	f := newSRSFixture(t, true)
	var got []string
	if err := chi.Walk(f.router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		got = append(got, method+" "+route)
		return nil
	}); err != nil {
		t.Fatalf("chi.Walk: %v", err)
	}
	for _, want := range []string{
		"POST /admin/finance/stuck_payments/{id}/replay",
		"POST /admin/finance/accounts/{id}/manual_adjustments",
	} {
		found := false
		for _, g := range got {
			if g == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("缺少路由 %q，实际 %v", want, got)
		}
	}
}
