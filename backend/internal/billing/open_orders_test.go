// open_orders_test.go —— 开放 API 订单投影的归属与裁剪不变量。
package billing

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/apauth"
)

// memOrderRepo 是可控的订单仓储。
type memOrderRepo struct {
	orders []Order
	getErr error
}

func (m *memOrderRepo) Get(_ context.Context, id uint64) (*Order, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	for i := range m.orders {
		if m.orders[i].ID == id {
			o := m.orders[i]
			return &o, nil
		}
	}
	return nil, ErrOrderNotFound
}

func (m *memOrderRepo) ListByUser(_ context.Context, userID uint64, _ string, _ bool, _, _ int32) ([]Order, error) {
	var out []Order
	for _, o := range m.orders {
		if o.UserID == userID {
			out = append(out, o)
		}
	}
	return out, nil
}

func (m *memOrderRepo) CountByUser(_ context.Context, userID uint64) (int64, error) {
	var n int64
	for _, o := range m.orders {
		if o.UserID == userID {
			n++
		}
	}
	return n, nil
}

func newOpenOrdersFixture(t *testing.T, repo *memOrderRepo) (*OpenOrdersHandler, chi.Router) {
	t.Helper()
	svc, err := NewOrderService(repo)
	if err != nil {
		t.Fatalf("NewOrderService: %v", err)
	}
	h, err := NewOpenOrdersHandler(svc)
	if err != nil {
		t.Fatalf("NewOpenOrdersHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountOpen(r)
	return h, r
}

// withOpenUser 给请求挂上 HMAC 身份。
func withOpenUser(r *http.Request, userID uint64) *http.Request {
	return r.WithContext(apauth.WithOpenIdentity(r.Context(),
		apauth.OpenIdentity{APIKeyID: 1, UserID: userID}))
}

// TestOpenOrderGetRejectsForeignOrder：读他人订单必须 404（与「不存在」同形）。
//
// 403 会泄露「这个 ID 存在」，让订单 ID 变成可枚举。
func TestOpenOrderGetRejectsForeignOrder(t *testing.T) {
	repo := &memOrderRepo{orders: []Order{
		{ID: 7, OrderNo: "O7", UserID: 999, Status: OrderPaid},
	}}
	_, r := newOpenOrdersFixture(t, repo)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, withOpenUser(httptest.NewRequest(http.MethodGet, "/open/orders/7", nil), 508))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("他人订单必须 404，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestOpenOrderGetReturnsOwnOrder：本人订单 200，且**不含内部字段**。
func TestOpenOrderGetReturnsOwnOrder(t *testing.T) {
	productID := uint64(42)
	repo := &memOrderRepo{orders: []Order{{
		ID: 7, OrderNo: "O7", UserID: 508, ProductID: &productID,
		Status: OrderPaid, AmountCents: 10000, PaidCents: 10000,
	}}}
	_, r := newOpenOrdersFixture(t, repo)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, withOpenUser(httptest.NewRequest(http.MethodGet, "/open/orders/7", nil), 508))
	if rec.Code != http.StatusOK {
		t.Fatalf("本人订单应 200，实际 %d", rec.Code)
	}

	// 响应是信封 {code,message,data}；投影在 data 里。
	var env struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	for _, banned := range []string{"user_id", "product_id", "service_id", "product_snapshot", "refund_cents"} {
		if _, ok := env.Data[banned]; ok {
			t.Errorf("开放投影不应包含内部字段 %q", banned)
		}
	}
	if env.Data["amount_cents"] != float64(10000) {
		t.Errorf("amount_cents = %v，期望 10000", env.Data["amount_cents"])
	}
}

// TestOpenOrderListFiltersByKeyOwner：列表只返回密钥归属用户的订单。
func TestOpenOrderListFiltersByKeyOwner(t *testing.T) {
	repo := &memOrderRepo{orders: []Order{
		{ID: 1, UserID: 508, Status: OrderPaid},
		{ID: 2, UserID: 999, Status: OrderPaid},
	}}
	_, r := newOpenOrdersFixture(t, repo)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, withOpenUser(httptest.NewRequest(http.MethodGet, "/open/orders", nil), 508))
	if rec.Code != http.StatusOK {
		t.Fatalf("列表应 200，实际 %d", rec.Code)
	}
	var body struct {
		Data struct {
			List []map[string]any `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if len(body.Data.List) != 1 {
		t.Fatalf("只应返回本人的 1 条，实际 %d 条", len(body.Data.List))
	}
	if body.Data.List[0]["id"] != "1" {
		t.Fatalf("返回了非本人订单：%v", body.Data.List[0]["id"])
	}
}

// TestOpenOrderMissingIdentityIs500：缺身份是装配错误（500），不是 401。
func TestOpenOrderMissingIdentityIs500(t *testing.T) {
	repo := &memOrderRepo{}
	_, r := newOpenOrdersFixture(t, repo)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/open/orders", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("缺身份应 500，实际 %d", rec.Code)
	}
}
