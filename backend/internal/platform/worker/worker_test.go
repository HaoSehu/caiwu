// worker_test.go —— 执行循环的不变量。
package worker

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/background"
)

// fakeQueue 是内存队列。
type fakeQueue struct {
	mu       sync.Mutex
	tasks    []*background.Task
	claimed  []uint64
	progress []uint8
	done     []uint64
	failed   map[uint64]string
}

func newFakeQueue(tasks ...*background.Task) *fakeQueue {
	return &fakeQueue{tasks: tasks, failed: map[uint64]string{}}
}

func (q *fakeQueue) ClaimNext(_ context.Context, _ time.Time) (*background.Task, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.tasks) == 0 {
		return nil, nil
	}
	t := q.tasks[0]
	q.tasks = q.tasks[1:]
	t.Status = background.StatusRunning
	q.claimed = append(q.claimed, t.ID)
	return t, nil
}

func (q *fakeQueue) Progress(_ context.Context, _ uint64, p uint8) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.progress = append(q.progress, p)
	return nil
}

func (q *fakeQueue) Complete(_ context.Context, id uint64, _ any) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.done = append(q.done, id)
	return nil
}

func (q *fakeQueue) Fail(_ context.Context, id uint64, cause error) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.failed[id] = cause.Error()
	return nil
}

// stubHandler 是可控处理器。
type stubHandler struct {
	kind    background.TaskKind
	err     error
	panics  bool
	handled int32
}

func (h *stubHandler) Kind() background.TaskKind { return h.kind }

func (h *stubHandler) Handle(_ context.Context, _ *background.Task,
	progress func(uint8)) (any, error) {
	atomic.AddInt32(&h.handled, 1)
	progress(50)
	if h.panics {
		panic("boom")
	}
	return map[string]string{"ok": "1"}, h.err
}

// TestRunExecutesAndCompletes：取到任务后执行并写完成。
func TestRunExecutesAndCompletes(t *testing.T) {
	q := newFakeQueue(&background.Task{ID: 1, Kind: background.KindLogCleanup})
	h := &stubHandler{kind: background.KindLogCleanup}
	reg := NewRegistry()
	if err := reg.Register(h); err != nil {
		t.Fatalf("Register: %v", err)
	}
	r, err := NewRunner(RunnerDeps{Queue: q, Registry: reg, PollInterval: time.Millisecond})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		// 等任务被处理
		for atomic.LoadInt32(&h.handled) == 0 {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(5 * time.Millisecond)
		cancel()
	}()
	r.Run(ctx)

	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.done) != 1 || q.done[0] != 1 {
		t.Fatalf("应完成任务 1，实际 %v", q.done)
	}
	if len(q.failed) != 0 {
		t.Fatalf("不应失败：%v", q.failed)
	}
}

// TestNoHandlerFailsTask：没有处理器时标失败（而不是留在 running 到超时）。
func TestNoHandlerFailsTask(t *testing.T) {
	q := newFakeQueue(&background.Task{ID: 7, Kind: background.KindPluginScan})
	reg := NewRegistry() // 空注册表
	r, err := NewRunner(RunnerDeps{Queue: q, Registry: reg, PollInterval: time.Millisecond})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	r.Run(ctx)

	q.mu.Lock()
	defer q.mu.Unlock()
	msg, ok := q.failed[7]
	if !ok {
		t.Fatal("无处理器的任务必须标失败")
	}
	if msg == "" {
		t.Fatal("失败原因不能为空")
	}
	if len(q.done) != 0 {
		t.Fatal("无处理器时不得标记完成")
	}
}

// TestHandlerPanicBecomesFailure：处理器 panic 不能带崩 worker 循环。
func TestHandlerPanicBecomesFailure(t *testing.T) {
	q := newFakeQueue(&background.Task{ID: 9, Kind: background.KindLogCleanup})
	h := &stubHandler{kind: background.KindLogCleanup, panics: true}
	reg := NewRegistry()
	_ = reg.Register(h)
	r, err := NewRunner(RunnerDeps{Queue: q, Registry: reg, PollInterval: time.Millisecond})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for atomic.LoadInt32(&h.handled) == 0 {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(5 * time.Millisecond)
		cancel()
	}()
	r.Run(ctx) // 不应 panic

	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.failed[9]; !ok {
		t.Fatal("panic 必须转成 failed")
	}
}

// TestHandlerErrorFailsTask：处理器返回错误 → failed，错误文本落库。
func TestHandlerErrorFailsTask(t *testing.T) {
	q := newFakeQueue(&background.Task{ID: 3, Kind: background.KindLogCleanup})
	h := &stubHandler{kind: background.KindLogCleanup, err: errors.New("disk full")}
	reg := NewRegistry()
	_ = reg.Register(h)
	r, _ := NewRunner(RunnerDeps{Queue: q, Registry: reg, PollInterval: time.Millisecond})

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for atomic.LoadInt32(&h.handled) == 0 {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(5 * time.Millisecond)
		cancel()
	}()
	r.Run(ctx)

	q.mu.Lock()
	defer q.mu.Unlock()
	if q.failed[3] == "" || !contains(q.failed[3], "disk full") {
		t.Fatalf("失败原因应含原始错误，实际 %q", q.failed[3])
	}
}

// TestRunExitsOnCancel：空闲时取消 ctx 必须及时退出（不卡在轮询）。
func TestRunExitsOnCancel(t *testing.T) {
	q := newFakeQueue()
	reg := NewRegistry()
	r, _ := NewRunner(RunnerDeps{Queue: q, Registry: reg, PollInterval: time.Hour})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("取消后必须立即退出，不能等完整个轮询间隔")
	}
}

// TestRegistryRejectsInvalid：空 kind 的处理器必须拒绝注册。
func TestRegistryRejectsInvalid(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(nil); err == nil {
		t.Fatal("nil 处理器必须拒绝")
	}
	if err := reg.Register(&stubHandler{kind: ""}); err == nil {
		t.Fatal("空 kind 必须拒绝")
	}
}

// TestPayloadAs：空 payload 视为无参数；坏 JSON 报错。
func TestPayloadAs(t *testing.T) {
	var v struct{ A int }
	if err := PayloadAs(&background.Task{}, &v); err != nil {
		t.Fatalf("空 payload 不应报错: %v", err)
	}
	if err := PayloadAs(&background.Task{Payload: []byte(`{"a":5}`)}, &v); err != nil {
		t.Fatalf("合法 payload: %v", err)
	}
	if v.A != 5 {
		t.Fatalf("解析结果 = %d，期望 5", v.A)
	}
	if err := PayloadAs(&background.Task{Payload: []byte(`{bad`)}, &v); err == nil {
		t.Fatal("坏 JSON 必须报错")
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (len(sub) == 0 || indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
