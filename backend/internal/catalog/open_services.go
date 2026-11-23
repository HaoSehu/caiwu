// 开放 API 的服务只读投影（列表 / 详情 / 电源状态）。
//
// # 为什么不复用 client 端 handler
//
// client 端 handler 从 JWT claims 取 userID；开放端从 HMAC 身份取。
// 其余逻辑（归属校验、裁剪、无快照时的默认值）完全相同——因此这里复用
// **用例层**（`ServiceService` / `ServiceRuntimeReader`），不复用 HTTP handler。
//
// # 裁剪
//
// 不下发 `provision_data`（内含加密凭据）、`renew_coupon_snapshot`、
// `locked_pricing`、`operator`、`trace_id`。这些是内部运营数据或凭据。
package catalog

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/apauth"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// OpenServiceView 是开放 API 的服务投影。
type OpenServiceView struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Domain       string `json:"domain"`
	ProductID    string `json:"product_id"`
	BillingCycle string `json:"billing_cycle"`
	AmountCents  int64  `json:"amount_cents"`
	Status       string `json:"status"`
	ExpiresAt    *string `json:"expires_at"`
	AutoRenew    bool   `json:"auto_renew"`
	CreatedAt    *string `json:"created_at"`
}

// newOpenServiceView 把领域模型映射成开放投影。
func newOpenServiceView(s *Service) OpenServiceView {
	return OpenServiceView{
		ID:           formatID(s.ID),
		Name:         s.Name,
		Domain:       s.Domain,
		ProductID:    formatID(s.ProductID),
		BillingCycle: string(s.BillingCycle),
		AmountCents:  s.AmountCents,
		Status:       string(s.Status),
		ExpiresAt:    formatTime(s.ExpiresAt),
		AutoRenew:    s.AutoRenew,
		CreatedAt:    formatTime(s.CreatedAt),
	}
}

// OpenServicesHandler 提供开放 API 的服务端点。
type OpenServicesHandler struct {
	services *ServiceService
	runtime  ServiceRuntimeReader
}

// NewOpenServicesHandler 构造。
//
// `runtime` 可为 nil：此时电源状态恒为 unknown（与 client 端「无快照」同口径），
// 而不是让整个服务投影不可用。
func NewOpenServicesHandler(services *ServiceService, runtime ServiceRuntimeReader) (*OpenServicesHandler, error) {
	if services == nil {
		return nil, errs.New(errs.CodePLTInternal, "catalog: OpenServicesHandler 需要 ServiceService")
	}
	return &OpenServicesHandler{services: services, runtime: runtime}, nil
}

// MountOpen 注册开放 API 的服务路由。
func (h *OpenServicesHandler) MountOpen(r chi.Router) {
	r.Get("/open/services", h.handleList)
	r.Get("/open/services/{id}", h.handleGet)
	r.Get("/open/services/{id}/power_status", h.handlePowerStatus)
}

// openServiceUserID 取 HMAC 身份里的归属用户。
func openServiceUserID(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	ident, ok := apauth.OpenIdentityFrom(r.Context())
	if !ok || ident.UserID == 0 {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "鉴权上下文缺失"))
		return 0, false
	}
	return ident.UserID, true
}

// handleList 处理 GET /open/services。
func (h *OpenServicesHandler) handleList(w http.ResponseWriter, r *http.Request) {
	userID, ok := openServiceUserID(w, r)
	if !ok {
		return
	}
	req, err := httpx.ParsePage(r, 15, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	page, err := h.services.ListByUser(r.Context(), userID,
		int32(req.Page), int32(req.PageSize))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items := make([]OpenServiceView, len(page.Items))
	for i := range page.Items {
		items[i] = newOpenServiceView(&page.Items[i])
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(req, int(page.Total), items, r))
}

// handleGet 处理 GET /open/services/{id}。
func (h *OpenServicesHandler) handleGet(w http.ResponseWriter, r *http.Request) {
	svc, ok := h.loadOwnService(w, r)
	if !ok {
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newOpenServiceView(svc))
}

// handlePowerStatus 处理 GET /open/services/{id}/power_status。
//
// 三条规则与 client 端一致：先校归属 → 无快照返回 unknown（不是 404）→
// 未知状态键原样透传不猜。
func (h *OpenServicesHandler) handlePowerStatus(w http.ResponseWriter, r *http.Request) {
	svc, ok := h.loadOwnService(w, r)
	if !ok {
		return
	}
	state := "unknown"
	updatedAt := formatTime(svc.UpdatedAt)
	if h.runtime != nil {
		rt, err := h.runtime.ReadRuntime(r.Context(), svc.ID)
		if err != nil {
			errs.WriteProblem(w, r, errs.Newf(errs.CodePLTInternal, "读取运行态失败: %v", err))
			return
		}
		if rt != nil {
			if k := mapPowerState(rt.StatusKey); k != "" {
				state = k
			}
			if rt.SyncedAt != nil {
				updatedAt = formatTime(rt.SyncedAt)
			}
		}
	}
	httpx.WriteJSON(w, http.StatusOK, struct {
		State     string  `json:"state"`
		UpdatedAt *string `json:"updated_at"`
	}{State: state, UpdatedAt: updatedAt})
}

// loadOwnService 解析路径 id、读服务、校验归属。
//
// 越权与不存在统一 404：开放端不应让集成商从状态码区分二者。
func (h *OpenServicesHandler) loadOwnService(w http.ResponseWriter, r *http.Request) (*Service, bool) {
	userID, ok := openServiceUserID(w, r)
	if !ok {
		return nil, false
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "服务不存在"))
		return nil, false
	}
	svc, err := h.services.Get(r.Context(), id)
	if err != nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "服务不存在").WithCause(err))
		return nil, false
	}
	if svc.UserID != userID {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "服务不存在"))
		return nil, false
	}
	return svc, true
}
