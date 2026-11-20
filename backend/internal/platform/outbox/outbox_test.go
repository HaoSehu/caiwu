package outbox

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/contract"
)

// memStore 是 Store 的内存实现。
type memStore struct {
	records   map[string]*Record
	order     []string
	appendErr error
	claimErr  error
	markErr   error
	// claimedPerCall 记录每次 ClaimPending 返回的数量（用于断言租约语义）
	claimedPerCall []int32
}

func newMemStore() *memStore {
	return &memStore{records: map[string]*Record{}}
}

func (m *memStore) Append(_ context.Context, ev contract.Event) error {
	// ev 按值传递：Store 接口由生产侧定义，测试替身必须匹配签名
	if m.appendErr != nil {
		return m.appendErr
	}
	m.records[ev.ID] = &Record{Event: ev, Status: StatusPending, Attempts: 0}
	m.order = append(m.order, ev.ID)
	return nil
}

func (m *memStore) ClaimPending(_ context.Context, limit int32) ([]Record, error) {
	if m.claimErr != nil {
		return nil, m.claimErr
	}
	m.claimedPerCall = append(m.claimedPerCall, limit)
	var out []Record
	now := time.Now()
	for _, id := range m.order {
		r := m.records[id]
		if r.Status != StatusPending && r.Status != StatusFailed {
			continue
		}
		// 退避未到期的跳过
		if !r.NextAttemptAt.IsZero() && r.NextAttemptAt.After(now) {
			continue
		}
		out = append(out, *r)
		if len(out) >= int(limit) {
			break
		}
	}
	return out, nil
}

func (m *memStore) MarkDelivered(_ context.Context, eventID string) error {
	if m.markErr != nil {
		return m.markErr
	}
	if r, ok := m.records[eventID]; ok {
		r.Status = StatusDelivered
	}
	return nil
}

func (m *memStore) MarkFailed(_ context.Context, eventID string, cause error, next time.Time) error {
	if m.markErr != nil {
		return m.markErr
	}
	if r, ok := m.records[eventID]; ok {
		r.Status = StatusFailed
		r.Attempts++
		r.LastError = cause.Error()
		r.NextAttemptAt = next
	}
	return nil
}

func (m *memStore) MarkDead(_ context.Context, eventID string, cause error) error {
	if m.markErr != nil {
		return m.markErr
	}
	if r, ok := m.records[eventID]; ok {
		r.Status = StatusDead
		r.LastError = cause.Error()
	}
	return nil
}

// fakeHandler 是可编程的 Handler。
type fakeHandler struct {
	eventType string
	err       error
	handled   []string
}

func (h *fakeHandler) EventType() string { return h.eventType }
func (h *fakeHandler) Handle(_ context.Context, ev contract.Event) error {
	// ev 按值传递：Handler 接口由生产侧定义
	h.handled = append(h.handled, ev.ID)
	return h.err
}

func testEvent(id, typ string) contract.Event {
	return contract.Event{
		ID: id, Type: typ, AggregateType: "invoice", AggregateID: "1",
		OccurredAt: time.Now(), Payload: []byte(`{}`),
	}
}

// TestDispatchDelivers 成功投递。
func TestDispatchDelivers(t *testing.T) {
	store := newMemStore()
	h := &fakeHandler{eventType: contract.EventInvoicePaid}
	d, err := NewDispatcher(store, []Handler{h}, DispatcherConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	if aerr := store.Append(ctx, testEvent("e1", contract.EventInvoicePaid)); aerr != nil {
		t.Fatal(aerr)
	}

	res, err := d.DispatchOnce(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.Delivered != 1 {
		t.Fatalf("应投递 1 条，实际 %d", res.Delivered)
	}
	if store.records["e1"].Status != StatusDelivered {
		t.Errorf("状态 = %q，期望 delivered", store.records["e1"].Status)
	}
	if len(h.handled) != 1 || h.handled[0] != "e1" {
		t.Errorf("Handler 未收到事件: %v", h.handled)
	}
}

// TestDispatchRetriesThenDead **重试耗尽必须转 dead，不能无限循环**。
func TestDispatchRetriesThenDead(t *testing.T) {
	store := newMemStore()
	h := &fakeHandler{eventType: contract.EventInvoicePaid, err: errors.New("下游挂了")}
	d, err := NewDispatcher(store, []Handler{h}, DispatcherConfig{
		MaxAttempts: 3,
		// 退避为零，让每次 DispatchOnce 都能立即重试
		Backoff: func(int32) time.Duration { return 0 },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if aerr := store.Append(ctx, testEvent("e1", contract.EventInvoicePaid)); aerr != nil {
		t.Fatal(aerr)
	}

	// 第 1、2 次失败（可重试）
	for i := 0; i < 2; i++ {
		res, derr := d.DispatchOnce(ctx, 10)
		if derr != nil {
			t.Fatal(derr)
		}
		if res.Failed != 1 {
			t.Fatalf("第 %d 次应记为 failed，实际 res=%+v", i+1, res)
		}
	}
	// 第 3 次达到上限 → dead
	res, err := d.DispatchOnce(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.Dead != 1 {
		t.Fatalf("第 3 次应转 dead，实际 res=%+v", res)
	}
	if store.records["e1"].Status != StatusDead {
		t.Errorf("状态 = %q，期望 dead", store.records["e1"].Status)
	}
	if !strings.Contains(store.records["e1"].LastError, "下游挂了") {
		t.Errorf("LastError 应保留原始原因，实际 %q", store.records["e1"].LastError)
	}
}

// TestDispatchRetriesThenSucceeds 重试后成功。
func TestDispatchRetriesThenSucceeds(t *testing.T) {
	store := newMemStore()
	h := &fakeHandler{eventType: contract.EventInvoicePaid, err: errors.New("临时故障")}
	d, err := NewDispatcher(store, []Handler{h}, DispatcherConfig{
		Backoff: func(int32) time.Duration { return 0 },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if aerr := store.Append(ctx, testEvent("e1", contract.EventInvoicePaid)); aerr != nil {
		t.Fatal(aerr)
	}

	if _, derr := d.DispatchOnce(ctx, 10); derr != nil {
		t.Fatal(derr)
	}
	// 下游恢复
	h.err = nil
	res, err := d.DispatchOnce(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.Delivered != 1 {
		t.Fatalf("恢复后应投递成功，实际 res=%+v", res)
	}
}

// TestDispatchNoHandlerCountsSkipped 无消费者的类型必须计数（配置遗漏信号）。
func TestDispatchNoHandlerCountsSkipped(t *testing.T) {
	store := newMemStore()
	h := &fakeHandler{eventType: contract.EventInvoicePaid}
	d, err := NewDispatcher(store, []Handler{h}, DispatcherConfig{
		Backoff: func(int32) time.Duration { return 0 },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if aerr := store.Append(ctx, testEvent("e1", "some.unregistered")); aerr != nil {
		t.Fatal(aerr)
	}

	res, err := d.DispatchOnce(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped != 1 {
		t.Fatalf("应记为 skipped，实际 res=%+v", res)
	}
	if !strings.Contains(store.records["e1"].LastError, "no handler") {
		t.Errorf("应记录缺 Handler 的原因，实际 %q", store.records["e1"].LastError)
	}
}

// TestDispatchRespectsContextCancel 上下文取消时提前返回，不丢事件。
func TestDispatchRespectsContextCancel(t *testing.T) {
	store := newMemStore()
	h := &fakeHandler{eventType: contract.EventInvoicePaid}
	d, err := NewDispatcher(store, []Handler{h}, DispatcherConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, id := range []string{"e1", "e2", "e3"} {
		if aerr := store.Append(ctx, testEvent(id, contract.EventInvoicePaid)); aerr != nil {
			t.Fatal(aerr)
		}
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel() // 立即取消

	res, err := d.DispatchOnce(cancelled, 10)
	if err == nil {
		t.Fatal("取消后应返回错误")
	}
	if res.Claimed != 3 {
		t.Errorf("Claimed = %d，期望 3", res.Claimed)
	}
	if res.Delivered != 0 {
		t.Errorf("取消后不应投递，实际 %d", res.Delivered)
	}
}

// TestNewDispatcherRejectsInvalid 构造期校验。
func TestNewDispatcherRejectsInvalid(t *testing.T) {
	store := newMemStore()
	if _, err := NewDispatcher(nil, []Handler{&fakeHandler{eventType: "x"}}, DispatcherConfig{}); err == nil {
		t.Error("nil store 应报错")
	}
	if _, err := NewDispatcher(store, nil, DispatcherConfig{}); err == nil {
		t.Error("空 handlers 应报错（否则事件只会堆积到 dead）")
	}
	if _, err := NewDispatcher(store, []Handler{nil}, DispatcherConfig{}); err == nil {
		t.Error("nil handler 应报错")
	}
	if _, err := NewDispatcher(store, []Handler{&fakeHandler{eventType: ""}}, DispatcherConfig{}); err == nil {
		t.Error("空 EventType 应报错")
	}
	// 同类型重复注册
	dup := []Handler{
		&fakeHandler{eventType: contract.EventInvoicePaid},
		&fakeHandler{eventType: contract.EventInvoicePaid},
	}
	if _, err := NewDispatcher(store, dup, DispatcherConfig{}); err == nil {
		t.Error("同类型重复注册应报错")
	}
}

// TestDefaultBackoffCapsAt10Min 退避必须有上限。
//
// 不设上限会让重试间隔涨到几天，事件事实上不再被投递。
func TestDefaultBackoffCapsAt10Min(t *testing.T) {
	const maxDelay = 10 * time.Minute
	for attempts := int32(1); attempts <= 30; attempts++ {
		d := defaultBackoff(attempts)
		if d > maxDelay {
			t.Errorf("attempts=%d 退避 %v 超过上限 %v", attempts, d, maxDelay)
		}
		if d <= 0 {
			t.Errorf("attempts=%d 退避应为正，实际 %v", attempts, d)
		}
	}
	// 早期应是指数增长
	if defaultBackoff(1) >= defaultBackoff(3) {
		t.Error("退避应随次数增长")
	}
}

// TestDispatchPropagatesStoreErrors 仓储错误必须上抛（不静默吞掉）。
func TestDispatchPropagatesStoreErrors(t *testing.T) {
	store := newMemStore()
	store.claimErr = errors.New("db down")
	h := &fakeHandler{eventType: contract.EventInvoicePaid}
	d, err := NewDispatcher(store, []Handler{h}, DispatcherConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if _, derr := d.DispatchOnce(context.Background(), 10); derr == nil {
		t.Fatal("ClaimPending 失败应上抛")
	}
}

// TestStatusValid 状态校验。
func TestStatusValid(t *testing.T) {
	for _, s := range []Status{StatusPending, StatusDelivered, StatusFailed, StatusDead} {
		if !s.Valid() {
			t.Errorf("%q 应合法", s)
		}
	}
	for _, s := range []Status{"", "unknown", "PENDING"} {
		if s.Valid() {
			t.Errorf("%q 不应合法", s)
		}
	}
}
