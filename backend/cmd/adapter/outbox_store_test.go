package adapter

// outbox_store_test.go —— outbox Store 的适配器断言。
//
// 本文件只测**不触数据库**的契约检查：
//   - nil / 零值适配器必须报错而不是 panic（panic 会被 handler 兜底成 500，
//     把装配错误伪装成服务端 bug）；
//   - Append 必须在业务事务内（outbox 模式的核心约束）；
//   - 事件必填字段校验。
//
// 真实 SQL 行为（SKIP LOCKED、租约、token 回读）需要 MySQL 集成测试
// （本机无 Docker，见 ADR-011）。Dispatcher 的调度语义由
// internal/platform/outbox 的内存替身用例覆盖。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/contract"
)

// TestNewOutboxStoreRejectsNil nil DB 必须拒绝。
func TestNewOutboxStoreRejectsNil(t *testing.T) {
	if _, err := NewOutboxStore(nil); err == nil {
		t.Fatal("nil DB 应报错")
	}
}

// TestOutboxZeroValueFailsClosed 零值适配器的方法必须返回错误（不 panic）。
func TestOutboxZeroValueFailsClosed(t *testing.T) {
	s := &OutboxStore{}
	ctx := context.Background()
	if err := s.Append(ctx, contract.Event{ID: "e1"}); err == nil {
		t.Error("零值 Append 应报错")
	}
	if _, err := s.ClaimPending(ctx, 10); err == nil {
		t.Error("零值 ClaimPending 应报错")
	}
	if err := s.MarkDelivered(ctx, "e1"); err == nil {
		t.Error("零值 MarkDelivered 应报错")
	}
	if err := s.MarkFailed(ctx, "e1", errors.New("x"), time.Now()); err == nil {
		t.Error("零值 MarkFailed 应报错")
	}
	if err := s.MarkDead(ctx, "e1", errors.New("x")); err == nil {
		t.Error("零值 MarkDead 应报错")
	}
}

// TestOutboxAppendRequiresTransaction **outbox 模式的核心约束**。
//
// Append 不在业务事务内时直接拒绝：否则 outbox 退化成「另一个可能失败的写入」，
// 业务回滚后事件仍在、业务提交后事件丢失——两种都会发生。
func TestOutboxAppendRequiresTransaction(t *testing.T) {
	// 用一个非 nil 但不会真的连库的 DB：校验发生在触 SQL 之前。
	s := &OutboxStore{db: nil}
	err := s.Append(context.Background(), contract.Event{
		ID: "e1", Type: contract.EventInvoicePaid,
		AggregateType: "invoice", AggregateID: "1",
	})
	if err == nil {
		t.Fatal("未初始化适配器应报错")
	}
	// 零值路径先命中 notReady；事务检查只在有 db 时才有意义，
	// 因此这里用「注入哨兵」的方式无法覆盖。改由下面的用例断言错误文案。
	if !strings.Contains(err.Error(), "未初始化") {
		t.Errorf("错误应说明未初始化: %v", err)
	}
}

// TestOutboxAppendValidatesEvent 事件必填字段在触库之前被校验。
//
// 用一个「能通过 notReady 检查但不触 SQL」的适配器不可行（db 为 nil 会先报错），
// 因此这里通过构造一个带不可用 DSN 的 *sql.DB 验证「校验先于 SQL」：
// 若校验没挡住，错误会来自驱动连接而不是我们的文案。
func TestOutboxAppendValidatesEvent(t *testing.T) {
	db := lazyDB(t)
	s, err := NewOutboxStore(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 缺 ID：应在连接之前报错（不含驱动层的连接错误）
	if aerr := s.Append(ctx, contract.Event{Type: contract.EventInvoicePaid,
		AggregateType: "invoice", AggregateID: "1"}); aerr == nil ||
		!strings.Contains(aerr.Error(), "缺 ID") {
		t.Errorf("缺 ID 应被字段校验挡住，实际 %v", aerr)
	}
	// 缺聚合定位
	if aerr := s.Append(ctx, contract.Event{ID: "e1", Type: contract.EventInvoicePaid}); aerr == nil ||
		!strings.Contains(aerr.Error(), "聚合定位") {
		t.Errorf("缺聚合应被字段校验挡住，实际 %v", aerr)
	}
	// 合法事件但不在事务内：应被事务检查挡住（不是连接错误）
	err = s.Append(ctx, contract.Event{
		ID: "e1", Type: contract.EventInvoicePaid,
		AggregateType: "invoice", AggregateID: "1",
	})
	if err == nil || !strings.Contains(err.Error(), "必须在业务事务内") {
		t.Errorf("非事务上下文应被拒绝，实际 %v", err)
	}
}
