package finance

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// memOps 是 OperationRepository 的内存实现。
type memOps struct {
	mu     sync.Mutex
	ops    map[string]*Operation // key: scope|actorType|actorID|requestKey
	nextID uint64
	// beginErr 注入 Begin 失败
	beginErr error
}

func newMemOps() *memOps { return &memOps{ops: map[string]*Operation{}, nextID: 1} }

// keyOf 构造幂等键（唯一索引的四元组）。
func keyOf(op *Operation) string {
	return op.Scope + "\x00" + op.ActorType + "\x00" + itoa(op.ActorID) + "\x00" + op.RequestKey
}

func itoa(n uint64) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func (m *memOps) Begin(_ context.Context, op *Operation) (*Operation, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.beginErr != nil {
		return nil, false, m.beginErr
	}
	k := keyOf(op)
	if ex, ok := m.ops[k]; ok {
		// failed 允许重新占用，但**必须回传既有记录**（供调用方比对摘要）
		if ex.Status == OpFailed {
			ex.Status = OpProcessing
			c := *ex
			return &c, true, nil
		}
		c := *ex
		return &c, false, nil
	}
	id := m.nextID
	m.nextID++
	c := *op
	c.ID = id
	c.Status = OpProcessing
	c.CreatedAt = time.Now().UTC()
	m.ops[k] = &c
	op.ID = id
	return nil, true, nil
}

// Finish 条件更新：仅 processing → 终态，返回受影响行数。
func (m *memOps) Finish(_ context.Context, id uint64, status OperationStatus, result []byte, errMsg string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, op := range m.ops {
		if op.ID != id {
			continue
		}
		if op.Status != OpProcessing { // CAS：状态已被推进
			return 0, nil
		}
		op.Status = status
		op.ResultJSON = result
		op.ErrorMessage = errMsg
		now := time.Now().UTC()
		op.FinishedAt = &now
		return 1, nil
	}
	return 0, errors.New("operation not found")
}

func (m *memOps) MarkAckPending(_ context.Context, id uint64, traceID string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if traceID == "" {
		return 0, errors.New("trace_id required") // 模拟迁移文件的 CHECK
	}
	for _, op := range m.ops {
		if op.ID != id {
			continue
		}
		if op.Status != OpProcessing {
			return 0, nil
		}
		op.Status = OpAckPending
		op.TraceID = traceID
		return 1, nil
	}
	return 0, errors.New("operation not found")
}

func (m *memOps) ResolveAckPending(_ context.Context, id, operatorID uint64, note string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if operatorID == 0 || note == "" {
		return 0, errors.New("operator and note required")
	}
	for _, op := range m.ops {
		if op.ID != id {
			continue
		}
		if op.Status != OpAckPending {
			return 0, nil // CAS：不是 ack_pending
		}
		op.Status = OpFailed // 核销后允许重试
		op.ErrorMessage = "manual resolve by " + itoa(operatorID) + ": " + note
		return 1, nil
	}
	return 0, errors.New("operation not found")
}

func (m *memOps) ListAckPending(_ context.Context, limit int) ([]Operation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Operation
	for _, op := range m.ops {
		if op.Status == OpAckPending {
			out = append(out, *op)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func newOpSvc(t *testing.T) (*OperationService, *memOps) {
	t.Helper()
	repo := newMemOps()
	s, err := NewOperationService(repo)
	if err != nil {
		t.Fatalf("NewOperationService: %v", err)
	}
	return s, repo
}

func testOp(payload []byte) *Operation {
	return &Operation{
		Scope: "invoice.pay", ActorType: "client", ActorID: 508,
		RequestKey:  "key-0123456789abcdef",
		RequestHash: HashRequest("invoice.pay", payload),
	}
}

// TestBeginFirstTime 首次请求应 Proceed。
func TestBeginFirstTime(t *testing.T) {
	s, _ := newOpSvc(t)
	res, err := s.Begin(context.Background(), testOp([]byte("p")))
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if !res.Proceed {
		t.Fatal("首次应 Proceed")
	}
	if res.ID == 0 {
		t.Error("应返回操作 ID")
	}
}

// TestBeginSameKeySameHashReplays 同键同 hash + succeeded → 重放，不执行。
func TestBeginSameKeySameHashReplays(t *testing.T) {
	s, _ := newOpSvc(t)
	ctx := context.Background()
	op := testOp([]byte("p"))

	res, err := s.Begin(ctx, op)
	if err != nil {
		t.Fatal(err)
	}
	if serr := s.Succeed(ctx, res.ID, []byte(`{"ok":true}`)); serr != nil {
		t.Fatal(serr)
	}

	// 再次 Begin 同键同内容
	op2 := testOp([]byte("p"))
	res2, err := s.Begin(ctx, op2)
	if err != nil {
		t.Fatalf("重放不应报错: %v", err)
	}
	if res2.Proceed {
		t.Fatal("重放不应 Proceed")
	}
	if res2.Replay == nil || string(res2.Replay.ResultJSON) != `{"ok":true}` {
		t.Fatalf("应返回首次结果，实际 %+v", res2.Replay)
	}
}

// TestBeginSameKeyDifferentHashConflicts 同键异 hash → 409，不执行不覆盖。
func TestBeginSameKeyDifferentHashConflicts(t *testing.T) {
	s, _ := newOpSvc(t)
	ctx := context.Background()

	if _, err := s.Begin(ctx, testOp([]byte("payload-A"))); err != nil {
		t.Fatal(err)
	}
	opB := testOp([]byte("payload-B")) // 同 key，不同内容
	_, err := s.Begin(ctx, opB)
	if err == nil {
		t.Fatal("同键异内容应冲突")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeFINIdempotencyConflict {
		t.Fatalf("应返回 FIN_IDEMPOTENCY_CONFLICT，实际 %v", err)
	}
}

// TestBeginFailedAllowsRetry 上次失败 → 允许同键重试。
func TestBeginFailedAllowsRetry(t *testing.T) {
	s, _ := newOpSvc(t)
	ctx := context.Background()
	op := testOp([]byte("p"))

	res, err := s.Begin(ctx, op)
	if err != nil {
		t.Fatal(err)
	}
	if ferr := s.Fail(ctx, res.ID, errors.New("余额不足")); ferr != nil {
		t.Fatal(ferr)
	}

	res2, err := s.Begin(ctx, testOp([]byte("p")))
	if err != nil {
		t.Fatalf("failed 后应允许重试: %v", err)
	}
	if !res2.Proceed {
		t.Fatal("重试应 Proceed")
	}
}

// TestBeginProcessingConflicts 并发中 → 409。
func TestBeginProcessingConflicts(t *testing.T) {
	s, _ := newOpSvc(t)
	ctx := context.Background()

	if _, err := s.Begin(ctx, testOp([]byte("p"))); err != nil {
		t.Fatal(err)
	}
	// 未 Finish，仍是 processing
	_, err := s.Begin(ctx, testOp([]byte("p")))
	if err == nil {
		t.Fatal("processing 中应冲突")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeFINIdempotencyConflict {
		t.Fatalf("错误码不符: %v", err)
	}
}

// TestAckPendingBlocksAndRequiresTrace ack_pending 必须带 trace_id。
func TestAckPendingBlocksAndRequiresTrace(t *testing.T) {
	s, _ := newOpSvc(t)
	ctx := context.Background()
	res, err := s.Begin(ctx, testOp([]byte("p")))
	if err != nil {
		t.Fatal(err)
	}

	// 不带 trace_id → 拒绝
	if err := s.AckPending(ctx, res.ID, ""); err == nil {
		t.Fatal("ack_pending 不带 trace_id 应被拒")
	}
	// 带 trace_id → 成功
	if err := s.AckPending(ctx, res.ID, "trace-abc"); err != nil {
		t.Fatalf("AckPending: %v", err)
	}
}

// TestAckPendingBlocksReplay **核心**：ack_pending 状态必须阻止同键请求（不重放不重试）。
//
// 这是旧系统最危险的缺口（P0 红队 B-1）：ack_pending 没有解除路径时，
// 同键请求永远 409，钱已扣、业务未完成、运营无法核销。
// 新系统必须：① 阻止重复执行；② 提供人工核销入口。
func TestAckPendingBlocksReplay(t *testing.T) {
	s, _ := newOpSvc(t)
	ctx := context.Background()

	res, err := s.Begin(ctx, testOp([]byte("p")))
	if err != nil {
		t.Fatal(err)
	}
	if ackErr := s.AckPending(ctx, res.ID, "trace-abc"); ackErr != nil {
		t.Fatal(ackErr)
	}

	// 同键再来：必须 409 FIN_ACK_PENDING，**不能**重放（资金状态不明）
	_, err = s.Begin(ctx, testOp([]byte("p")))
	if err == nil {
		t.Fatal("ack_pending 应阻止同键请求")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeFINAckPending {
		t.Fatalf("应返回 FIN_ACK_PENDING（而不是普通冲突），实际 %v", err)
	}
}

// TestResolveAckPendingUnblocks 人工核销后同键可重试（闭环）。
func TestResolveAckPendingUnblocks(t *testing.T) {
	s, _ := newOpSvc(t)
	ctx := context.Background()

	res, err := s.Begin(ctx, testOp([]byte("p")))
	if err != nil {
		t.Fatal(err)
	}
	if ackErr := s.AckPending(ctx, res.ID, "trace-abc"); ackErr != nil {
		t.Fatal(ackErr)
	}

	// 人工核销
	if rerr := s.Resolve(ctx, res.ID, 1, "已人工核对，按原单补记"); rerr != nil {
		t.Fatalf("Resolve: %v", rerr)
	}

	// 核销后同键应可重试（状态变为 failed）
	res2, err := s.Begin(ctx, testOp([]byte("p")))
	if err != nil {
		t.Fatalf("核销后应可重试: %v", err)
	}
	if !res2.Proceed {
		t.Fatal("核销后应 Proceed")
	}
}

// TestResolveRequiresOperatorAndNote 核销必须记录操作人与依据。
//
// 用**不校验** operator/note 的仓储，才能确认校验来自 service 层
// （否则仓储自身的检查会掩盖 service 的缺失）。
func TestResolveRequiresOperatorAndNote(t *testing.T) {
	repo := &lenientOps{memOps: newMemOps()}
	s, serr := NewOperationService(repo)
	if serr != nil {
		t.Fatal(serr)
	}
	ctx := context.Background()
	res, berr := s.Begin(ctx, testOp([]byte("p")))
	if berr != nil {
		t.Fatal(berr)
	}
	if aerr := s.AckPending(ctx, res.ID, "trace-abc"); aerr != nil {
		t.Fatal(aerr)
	}

	if err := s.Resolve(ctx, res.ID, 0, "note"); err == nil {
		t.Error("缺操作人应报错（service 层必须校验，不能依赖仓储）")
	}
	if err := s.Resolve(ctx, res.ID, 1, ""); err == nil {
		t.Error("缺依据应报错")
	}
}

// lenientOps 的 ResolveAckPending 不做任何校验——用于验证 service 层确实有校验。
type lenientOps struct{ *memOps }

func (l *lenientOps) ResolveAckPending(_ context.Context, id, _ uint64, _ string) (int64, error) {
	l.memOps.mu.Lock()
	defer l.memOps.mu.Unlock()
	for _, op := range l.memOps.ops {
		if op.ID == id {
			op.Status = OpFailed
			return 1, nil
		}
	}
	return 0, errors.New("operation not found")
}

// TestListAckPending 运营查询。
func TestListAckPending(t *testing.T) {
	s, _ := newOpSvc(t)
	ctx := context.Background()

	for i := uint64(0); i < 3; i++ {
		op := testOp([]byte("p"))
		op.RequestKey = "key-" + itoa(i) + "0123456789abc"
		res, err := s.Begin(ctx, op)
		if err != nil {
			t.Fatal(err)
		}
		if ackErr := s.AckPending(ctx, res.ID, "trace"); ackErr != nil {
			t.Fatal(ackErr)
		}
	}

	list, err := s.ListAckPending(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("应列出 3 条，实际 %d", len(list))
	}
}

// TestHashRequestIncludesScope 摘要必须包含 scope（不同业务同 key 不能撞）。
func TestHashRequestIncludesScope(t *testing.T) {
	payload := []byte("same")
	h1 := HashRequest("invoice.pay", payload)
	h2 := HashRequest("refund.create", payload)
	if h1 == h2 {
		t.Fatal("不同 scope 的摘要必须不同（否则跨业务会误判重放）")
	}
	if h1 != HashRequest("invoice.pay", payload) {
		t.Fatal("同输入摘要必须稳定")
	}
}

// TestValidateOperation 入参校验。
func TestValidateOperation(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*Operation)
	}{
		{"空 scope", func(o *Operation) { o.Scope = "" }},
		{"scope 超长", func(o *Operation) { o.Scope = string(make([]byte, 65)) }},
		{"空 actor_type", func(o *Operation) { o.ActorType = "" }},
		{"actor_id 为 0", func(o *Operation) { o.ActorID = 0 }},
		{"空 request_key", func(o *Operation) { o.RequestKey = "" }},
		{"key 超长", func(o *Operation) { o.RequestKey = string(make([]byte, 129)) }},
		{"空 hash", func(o *Operation) { o.RequestHash = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newOpSvc(t)
			op := testOp([]byte("p"))
			tc.mod(op)
			if _, err := s.Begin(context.Background(), op); err == nil {
				t.Error("应报错")
			}
		})
	}
}

// TestBeginPropagatesRepoError 仓储故障必须传播（不能当成「首次」）。
func TestBeginPropagatesRepoError(t *testing.T) {
	s, repo := newOpSvc(t)
	boom := errors.New("db down")
	repo.beginErr = boom

	_, err := s.Begin(context.Background(), testOp([]byte("p")))
	if !errors.Is(err, boom) {
		t.Fatalf("应传播仓储错误，实际 %v", err)
	}
}

// TestNewOperationServiceRejectsNil nil 仓储必须报错。
func TestNewOperationServiceRejectsNil(t *testing.T) {
	if _, err := NewOperationService(nil); err == nil {
		t.Fatal("nil 仓储应报错")
	}
}

// TestOperationStatusValid 状态校验。
func TestOperationStatusValid(t *testing.T) {
	for _, s := range []OperationStatus{OpProcessing, OpSucceeded, OpFailed, OpAckPending} {
		if !s.Valid() {
			t.Errorf("%q 应合法", s)
		}
	}
	for _, s := range []OperationStatus{"", "unknown", "PENDING"} {
		if s.Valid() {
			t.Errorf("%q 不应合法", s)
		}
	}
}

// TestBeginFailedRetryWithDifferentHashConflicts **HIGH-1 回归**（review-fin-1）。
//
// 场景：首次操作失败 → 用**同一个 Idempotency-Key** 提交**不同内容**。
// 必须 409。曾经的 bug：failed 重新占用时返回 acquired=true，
// 而摘要比对写在 acquired 分支之后 → 不同内容被放行执行。
func TestBeginFailedRetryWithDifferentHashConflicts(t *testing.T) {
	s, _ := newOpSvc(t)
	ctx := context.Background()

	// 首次：内容 A，失败
	opA := testOp([]byte("payload-A"))
	res, err := s.Begin(ctx, opA)
	if err != nil {
		t.Fatal(err)
	}
	if ferr := s.Fail(ctx, res.ID, errors.New("余额不足")); ferr != nil {
		t.Fatal(ferr)
	}

	// 同 key 提交内容 B：必须 409，而不是执行 B
	opB := testOp([]byte("payload-B"))
	_, err = s.Begin(ctx, opB)
	if err == nil {
		t.Fatal("failed 后用同 key 提交不同内容必须 409（否则可执行另一笔资金操作）")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeFINIdempotencyConflict {
		t.Fatalf("应返回 FIN_IDEMPOTENCY_CONFLICT，实际 %v", err)
	}
}

// TestBeginFailedRetrySameHashProceeds 同 key 同内容在 failed 后仍应允许重试。
func TestBeginFailedRetrySameHashProceeds(t *testing.T) {
	s, _ := newOpSvc(t)
	ctx := context.Background()

	res, err := s.Begin(ctx, testOp([]byte("p")))
	if err != nil {
		t.Fatal(err)
	}
	if ferr := s.Fail(ctx, res.ID, errors.New("临时故障")); ferr != nil {
		t.Fatal(ferr)
	}

	res2, err := s.Begin(ctx, testOp([]byte("p")))
	if err != nil {
		t.Fatalf("同内容重试应允许: %v", err)
	}
	if !res2.Proceed {
		t.Fatal("同内容重试应 Proceed")
	}
	if res2.ID != res.ID {
		t.Errorf("重试应复用原记录 ID（%d vs %d）", res2.ID, res.ID)
	}
}

// TestSucceedRejectedWhenStateAdvanced **HIGH 回归**（复审发现）。
//
// 迟到的 worker 不能在 operator 已核销（ack_pending→failed）之后
// 把状态覆写回 succeeded —— 那会清掉人工核销的证据链。
func TestSucceedRejectedWhenStateAdvanced(t *testing.T) {
	s, _ := newOpSvc(t)
	ctx := context.Background()

	res, err := s.Begin(ctx, testOp([]byte("p")))
	if err != nil {
		t.Fatal(err)
	}
	if aerr := s.AckPending(ctx, res.ID, "trace-abc"); aerr != nil {
		t.Fatal(aerr)
	}
	if rerr := s.Resolve(ctx, res.ID, 1, "人工已核对"); rerr != nil {
		t.Fatal(rerr)
	}

	// 迟到的 Succeed 必须被拒
	if serr := s.Succeed(ctx, res.ID, []byte(`{}`)); serr == nil {
		t.Fatal("状态已推进后 Succeed 必须报错（否则会覆写人工核销记录）")
	}
}

// TestDoubleResolveRejected 两个管理员并发核销，第二个必须失败。
func TestDoubleResolveRejected(t *testing.T) {
	s, _ := newOpSvc(t)
	ctx := context.Background()

	res, err := s.Begin(ctx, testOp([]byte("p")))
	if err != nil {
		t.Fatal(err)
	}
	if aerr := s.AckPending(ctx, res.ID, "trace"); aerr != nil {
		t.Fatal(aerr)
	}
	if rerr := s.Resolve(ctx, res.ID, 1, "管理员A"); rerr != nil {
		t.Fatal(rerr)
	}
	if rerr := s.Resolve(ctx, res.ID, 2, "管理员B"); rerr == nil {
		t.Fatal("重复核销必须被拒（否则会覆盖首个处理人的意见）")
	}
}

// TestRefundRequiresIdempotencyKey **HIGH 回归**（复审发现）。
//
// 没有幂等键时，并发提交同一账单的退款会各自落库 → 重复退款。
func TestRefundRequiresIdempotencyKey(t *testing.T) {
	s, _, _ := newRefundSvc(t)
	req := testRefundReq()
	req.IdempotencyKey = ""
	if _, err := s.Create(context.Background(), &req); err == nil {
		t.Fatal("缺 Idempotency-Key 的退款必须被拒")
	}
}
