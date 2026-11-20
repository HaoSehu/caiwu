package finance

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ServiceLedgerEntry is a client-visible read projection, not a second ledger.
type ServiceLedgerEntry struct {
	ID          uint64    `json:"id,string"`
	EntryNo     string    `json:"entry_no"`
	InvoiceNo   string    `json:"invoice_no"`
	EventType   EventType `json:"event_type"`
	ChangeCents int64     `json:"change_cents"`
	CreatedAt   time.Time `json:"created_at"`
	Remark      *string   `json:"remark"`
}

type ServiceLedgerSummary struct {
	IncomeCents  int64 `json:"income_cents"`
	ExpenseCents int64 `json:"expense_cents"`
	RefundCents  int64 `json:"refund_cents"`
}

type ServiceLedgerResult struct {
	Entries []ServiceLedgerEntry
	Total   int64
	Summary ServiceLedgerSummary
}

type ServiceLedgerReader interface {
	ReadServiceLedger(ctx context.Context, userID, serviceID uint64, limit, offset int) (ServiceLedgerResult, error)
}

func (s *LedgerQueryService) ReadServiceLedger(ctx context.Context, userID, serviceID uint64, limit, offset int) (ServiceLedgerResult, error) {
	if userID == 0 || serviceID == 0 || limit < 1 || limit > MaxQueryLimit || offset < 0 {
		return ServiceLedgerResult{}, errs.New(errs.CodePLTValidationFailed, "无效的服务流水查询范围")
	}
	return s.repo.ReadServiceLedger(ctx, userID, serviceID, limit, offset)
}

func (h *Handler) handleServiceLedger(w http.ResponseWriter, r *http.Request) {
	userID, err := h.clientUserID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	for key := range r.URL.Query() {
		if key != "page" && key != "page_size" {
			h.writeError(w, r, invalidField(key, "服务流水只接受分页参数"))
			return
		}
	}
	serviceID, err := positiveUint64(chi.URLParam(r, "serviceId"), "serviceId")
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	page, err := httpx.ParsePage(r, clientLedgerDefaultPageSize, nil)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	page = clampPage(page)
	result, err := h.ledger.ReadServiceLedger(r.Context(), userID, serviceID, page.PageSize, page.Offset())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WritePageBody(w, http.StatusOK,
		httpx.NewPage(page, pageTotal(result.Total), result.Entries, r),
		map[string]any{"summary": result.Summary})
}
