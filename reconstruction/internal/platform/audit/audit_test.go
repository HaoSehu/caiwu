package audit

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type memWriter struct {
	mu      sync.Mutex
	entries []Entry
	err     error
}

func (m *memWriter) Append(_ context.Context, e *Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.entries = append(m.entries, *e)
	return nil
}

func newRecorder(t *testing.T) (*Recorder, *memWriter) {
	t.Helper()
	w := &memWriter{}
	r, err := New(w, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return r, w
}

func validEntry() Entry {
	return Entry{
		ActorType:  ActorAdmin,
		ActorID:    "1",
		Action:     "invoice.refund",
		TargetType: "invoice",
		TargetID:   "3150",
		Result:     ResultSuccess,
	}
}

func TestRecordAppends(t *testing.T) {
	r, w := newRecorder(t)
	if err := record(t, r, entryPtr()); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if len(w.entries) != 1 {
		t.Fatalf("条目数 = %d", len(w.entries))
	}
	if w.entries[0].At.IsZero() {
		t.Error("应自动补齐时间")
	}
}

func TestRecordRedactsPII(t *testing.T) {
	r, w := newRecorder(t)
	e := validEntry()
	// 顺序刻意混排：身份证、银行卡、手机号、邮箱同时出现
	e.Detail = "用户 13812345678 用银行卡 6222021234567890123 绑定邮箱 alice@example.com，身份证 110101199001011234"
	if err := r.Record(context.Background(), &e); err != nil {
		t.Fatalf("Record: %v", err)
	}
	got := w.entries[0].Detail

	for _, raw := range []string{"13812345678", "6222021234567890123", "alice@example.com", "110101199001011234"} {
		if strings.Contains(got, raw) {
			t.Errorf("审计记录泄露了 PII %q，实际详情 = %q", raw, got)
		}
	}
	// 脱敏后应保留可读的掩码形态
	for _, want := range []string{"138****5678", "a***@example.com"} {
		if !strings.Contains(got, want) {
			t.Errorf("脱敏结果缺少 %q，实际 = %q", want, got)
		}
	}
}

func TestRedactCases(t *testing.T) {
	cases := []struct{ in, mustNotContain string }{
		{"手机 13912345678", "13912345678"},
		{"手机 139-1234-5678", "1391234"},
		{"邮箱 bob.smith@corp.cn", "bob.smith@corp.cn"},
		{"身份证 11010119900101123X", "11010119900101123X"},
		{"卡号 6222021234567890123", "6222021234567890123"},
	}
	for _, tc := range cases {
		got := Redact(tc.in)
		if strings.Contains(got, tc.mustNotContain) {
			t.Errorf("Redact(%q) = %q，仍含 %q", tc.in, got, tc.mustNotContain)
		}
	}
}

func TestRedactEmptyAndPlain(t *testing.T) {
	if got := Redact(""); got != "" {
		t.Errorf("空串应原样返回，实际 %q", got)
	}
	plain := "退款成功，金额 12345 分"
	if got := Redact(plain); got != plain {
		t.Errorf("无 PII 的文本不应被改写：%q -> %q", plain, got)
	}
}

func TestValidateRejectsBadEntries(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*Entry)
	}{
		{"未知 ActorType", func(e *Entry) { e.ActorType = "hacker" }},
		{"空 Action", func(e *Entry) { e.Action = "" }},
		{"空 TargetType", func(e *Entry) { e.TargetType = "" }},
		{"非法 Result", func(e *Entry) { e.Result = "ok" }},
		{"非 system 缺 ActorID", func(e *Entry) { e.ActorID = "" }},
	}
	for _, tc := range cases {
		r, w := newRecorder(t)
		e := validEntry()
		tc.mod(&e)
		if err := r.Record(context.Background(), &e); err == nil {
			t.Errorf("%s 应被拒绝", tc.name)
		}
		if len(w.entries) != 0 {
			t.Errorf("%s 被拒后不应写入半条记录", tc.name)
		}
	}
}

// TestSystemActorNeedsNoID 系统操作（定时任务）允许没有 ActorID。
func TestSystemActorNeedsNoID(t *testing.T) {
	r, w := newRecorder(t)
	e := validEntry()
	e.ActorType = ActorSystem
	e.ActorID = ""
	if err := r.Record(context.Background(), &e); err != nil {
		t.Fatalf("system 操作应允许空 ActorID: %v", err)
	}
	if len(w.entries) != 1 {
		t.Fatal("应写入 1 条")
	}
}

// TestWriterFailurePropagates 审计写入失败必须向上暴露，不能静默吞掉。
func TestWriterFailurePropagates(t *testing.T) {
	w := &memWriter{err: errors.New("db down")}
	r, err := New(w, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := record(t, r, entryPtr()); err == nil {
		t.Fatal("写入失败应向上返回（静默丢审计违反留痕要求）")
	}
}

// TestNewRejectsNilWriter nil writer 必须报错（不能降级为「不记审计」）。
func TestNewRejectsNilWriter(t *testing.T) {
	if _, err := New(nil, nil); err == nil {
		t.Fatal("nil Writer 应报错")
	}
}

// TestClockInjection 可注入时钟（测试不依赖真实时间）。
func TestClockInjection(t *testing.T) {
	fixed := time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)
	w := &memWriter{}
	r, rerr := New(w, func() time.Time { return fixed })
	if rerr != nil {
		t.Fatalf("New: %v", rerr)
	}
	if err := record(t, r, entryPtr()); err != nil {
		t.Fatal(err)
	}
	if !w.entries[0].At.Equal(fixed) {
		t.Errorf("At = %v，期望 %v", w.entries[0].At, fixed)
	}
}

// TestAppendOnlyAtInterfaceLevel Writer 接口只有 Append（append-only 的结构性保证）。
//
// 这是编译期断言的运行时补充：任何人都无法通过 Recorder 修改/删除已有记录。
func TestAppendOnlyAtInterfaceLevel(t *testing.T) {
	var w Writer = &memWriter{}
	// memWriter 只有 Append；若有人给 Writer 加 Update/Delete，本测试的
	// 意图就会被破坏，因此这里显式记录「接口面只有 append」。
	e := validEntry()
	if err := w.Append(context.Background(), &e); err != nil {
		t.Fatal(err)
	}
}

// record 是测试辅助：把值改为指针后调用 Record（152 字节的结构体按指针传）。
//
// gocritic 对形参体积有告警；这里保留值形参是因为测试里都是字面量构造，
// 可读性优先，且不在热路径。
func record(t *testing.T, r *Recorder, e *Entry) error {
	t.Helper()
	return r.Record(context.Background(), e)
}

// entryPtr 返回 validEntry 的指针（避免 152 字节结构体按值传递）。
func entryPtr() *Entry {
	e := validEntry()
	return &e
}
