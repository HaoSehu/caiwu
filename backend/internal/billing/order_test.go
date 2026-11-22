package billing

import (
	"context"
	"errors"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// memOrders 是 OrderRepository 的内存实现。
type memOrders struct {
	items  map[uint64]*Order
	getErr error
}

func newMemOrders(items ...*Order) *memOrders {
	m := &memOrders{items: map[uint64]*Order{}}
	for _, o := range items {
		c := *o
		m.items[o.ID] = &c
	}
	return m
}

func (m *memOrders) Get(_ context.Context, id uint64) (*Order, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	o, ok := m.items[id]
	if !ok {
		return nil, ErrOrderNotFound
	}
	c := *o
	return &c, nil
}

func (m *memOrders) ListByUser(_ context.Context, userID uint64, _ string, _ bool, limit, offset int32) ([]Order, error) {
	var all []Order
	for id := uint64(1); id <= 100; id++ {
		if o, ok := m.items[id]; ok && o.UserID == userID {
			all = append(all, *o)
		}
	}
	// 倒序
	for i, j := 0, len(all)-1; i < j; i, j = i+1, j-1 {
		all[i], all[j] = all[j], all[i]
	}
	start := int(offset)
	if start >= len(all) {
		return []Order{}, nil
	}
	end := start + int(limit)
	if end > len(all) {
		end = len(all)
	}
	return all[start:end], nil
}

func (m *memOrders) CountByUser(_ context.Context, userID uint64) (int64, error) {
	var n int64
	for _, o := range m.items {
		if o.UserID == userID {
			n++
		}
	}
	return n, nil
}

func testOrder(id, userID uint64, status OrderStatus) *Order {
	return &Order{
		ID: id, OrderNo: "OD" + string(rune('0'+id)), UserID: userID,
		Type: "new", Status: status, Currency: "CNY",
		AmountCents: 10000,
		CreatedAt:   time.Now(),
	}
}

func newOrderSvc(t *testing.T, items ...*Order) *OrderService {
	t.Helper()
	s, err := NewOrderService(newMemOrders(items...))
	if err != nil {
		t.Fatalf("NewOrderService: %v", err)
	}
	return s
}

// TestGetOrder 按 ID 查订单。
func TestGetOrder(t *testing.T) {
	s := newOrderSvc(t, testOrder(1, 508, OrderPending))
	o, err := s.Get(context.Background(), 1)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if o.UserID != 508 {
		t.Errorf("userID = %d", o.UserID)
	}
}

// TestGetOrderNotFound 不存在的订单返回哨兵错误。
func TestGetOrderNotFound(t *testing.T) {
	s := newOrderSvc(t)
	_, err := s.Get(context.Background(), 999)
	if !errors.Is(err, ErrOrderNotFound) {
		t.Fatalf("应返回 ErrOrderNotFound，实际 %v", err)
	}
}

// TestListOrdersPaging 分页。
func TestListOrdersPaging(t *testing.T) {
	var items []*Order
	for i := uint64(1); i <= 5; i++ {
		items = append(items, testOrder(i, 508, OrderPaid))
	}
	s := newOrderSvc(t, items...)

	page, err := s.ListByUser(context.Background(), 508, "", true, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Data) != 2 {
		t.Fatalf("第一页应有 2 条，实际 %d", len(page.Data))
	}
	if page.Meta.Total != 5 {
		t.Errorf("总数 = %d，期望 5", page.Meta.Total)
	}
	if page.Meta.TotalPages != 3 {
		t.Errorf("总页数 = %d，期望 3", page.Meta.TotalPages)
	}
}

// TestListOrdersNormalizesPaging 非法分页参数被归一化而非报错。
func TestListOrdersNormalizesPaging(t *testing.T) {
	s := newOrderSvc(t, testOrder(1, 508, OrderPaid))

	// page=0 → 1；size=0 → 默认；size=999 → 上限
	page, err := s.ListByUser(context.Background(), 508, "", true, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if page.Meta.Page != 1 {
		t.Errorf("page = %d，期望归一为 1", page.Meta.Page)
	}
	if page.Meta.PageSize != DefaultPageSize {
		t.Errorf("pageSize = %d，期望默认 %d", page.Meta.PageSize, DefaultPageSize)
	}

	page, err = s.ListByUser(context.Background(), 508, "", true, 1, 999)
	if err != nil {
		t.Fatal(err)
	}
	if page.Meta.PageSize != MaxPageSize {
		t.Errorf("pageSize = %d，期望上限 %d", page.Meta.PageSize, MaxPageSize)
	}
}

// TestListOrdersEmptyReturnsEmptySlice 空结果返回空切片而非 nil（JSON 序列化为 []）。
func TestListOrdersEmptyReturnsEmptySlice(t *testing.T) {
	s := newOrderSvc(t)
	page, err := s.ListByUser(context.Background(), 508, "", true, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if page.Data == nil {
		t.Fatal("应返回空切片而非 nil")
	}
	if len(page.Data) != 0 {
		t.Errorf("应为空，实际 %d", len(page.Data))
	}
}

// TestListOrdersRejectsZeroUserID 客户端查询必须带 userID。
func TestListOrdersRejectsZeroUserID(t *testing.T) {
	s := newOrderSvc(t)
	if _, err := s.ListByUser(context.Background(), 0, "", true, 1, 20); err == nil {
		t.Fatal("userID 为 0 应报错")
	}
}

// TestNewOrderServiceRejectsNil nil 仓储必须报错。
func TestNewOrderServiceRejectsNil(t *testing.T) {
	if _, err := NewOrderService(nil); err == nil {
		t.Fatal("nil 仓储应报错")
	}
}

// TestOrderStatusValid 状态校验。
func TestOrderStatusValid(t *testing.T) {
	for _, s := range []OrderStatus{OrderPending, OrderPaid, OrderCancelled, OrderRefunded} {
		if !s.Valid() {
			t.Errorf("%q 应合法", s)
		}
	}
	for _, s := range []OrderStatus{"", "unknown", "PAID"} {
		if s.Valid() {
			t.Errorf("%q 不应合法", s)
		}
	}
}

// TestMetaForUpwardRounding 总页数向上取整。
func TestMetaForUpwardRounding(t *testing.T) {
	cases := []struct {
		total      int64
		size, want int32
	}{
		{0, 20, 0},
		{1, 20, 1},
		{20, 20, 1},
		{21, 20, 2},
		{40, 20, 2},
		{41, 20, 3},
	}
	for _, c := range cases {
		got := metaFor(1, c.size, c.total)
		if got.TotalPages != c.want {
			t.Errorf("total=%d size=%d → %d 页，期望 %d", c.total, c.size, got.TotalPages, c.want)
		}
	}
}

// TestGetRejectsZeroID ID 为 0 必须返回 BIL_ORDER_STATUS_INVALID，
// 且**不得触达仓储**（此前只用 `var _ = errs.CodeBILOrderStatusInvalid`
// 消除 import，等于没有任何断言——审计 TEST-VOID-1）。
//
// 原来只断言 `err != nil`：把错误码从 BIL_ORDER_STATUS_INVALID 改成任何
// 别的码都不会变红，客户端据此区分「参数错误」的能力没有被保护。
func TestGetRejectsZeroID(t *testing.T) {
	s := newOrderSvc(t)
	_, err := s.Get(context.Background(), 0)
	if err == nil {
		t.Fatal("订单 ID 为 0 必须拒绝")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeBILOrderStatusInvalid {
		t.Fatalf("错误码应为 %s，实际 %v", errs.CodeBILOrderStatusInvalid, err)
	}
}
