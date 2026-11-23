// 开放 API 的资金流水只读投影（finance 域）。
//
// # 为什么在 finance 而不是 billing
//
// 流水表 `finance_ledger_entries` 属 finance 域，查询能力（`LedgerQueryReader`）
// 也在 finance。放进 billing 会让域之间互相 import——本仓硬规则禁止。
//
// # 裁剪原则
//
// 只下发「钱怎么变的」：变动额、变动后余额、事件类型、时间、备注。
// **不下发**：账户内部 ID、资金批次 ID、操作人（含姓名）、trace_id。
// 后两者分别暴露内部链路拓扑与运营人员身份。
package finance

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/apauth"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// OpenLedgerView 是开放 API 的流水投影。
type OpenLedgerView struct {
	ID                string    `json:"id"`
	EntryNo           string    `json:"entry_no"`
	AccountType       string    `json:"account_type"`
	EventType         EventType `json:"event_type"`
	ChangeCents       int64     `json:"change_cents"`
	BalanceAfterCents int64     `json:"balance_after_cents"`
	Currency          Currency  `json:"currency"`
	Remark            string    `json:"remark"`
	CreatedAt         string    `json:"created_at"`
}

// OpenLedgerHandler 提供开放 API 的流水端点。
type OpenLedgerHandler struct {
	ledger LedgerQueryReader
}

// NewOpenLedgerHandler 构造。
func NewOpenLedgerHandler(ledger LedgerQueryReader) (*OpenLedgerHandler, error) {
	if ledger == nil {
		return nil, errs.New(errs.CodePLTInternal, "finance: OpenLedgerHandler 需要 LedgerQueryReader")
	}
	return &OpenLedgerHandler{ledger: ledger}, nil
}

// MountOpen 注册开放 API 的流水路由（鉴权由装配层注入 HMAC 中间件）。
func (h *OpenLedgerHandler) MountOpen(r chi.Router) {
	r.Get("/open/ledger_entries", h.handleList)
}

// handleList 处理 GET /api/v1/open/ledger_entries。
func (h *OpenLedgerHandler) handleList(w http.ResponseWriter, r *http.Request) {
	// 归属用户只来自 HMAC 身份，**不从请求参数取**。
	ident, ok := apauth.OpenIdentityFrom(r.Context())
	if !ok || ident.UserID == 0 {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "鉴权上下文缺失"))
		return
	}
	req, err := httpx.ParsePage(r, openLedgerDefaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	// LedgerQuery 用 Limit/Offset（不是 page/page_size），这里换算。
	entries, total, err := h.ledger.QueryClient(r.Context(), ident.UserID, &LedgerQuery{
		UserID: ident.UserID,
		Limit:  req.PageSize,
		Offset: (req.Page - 1) * req.PageSize,
	})
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items := make([]OpenLedgerView, len(entries))
	for i := range entries {
		e := &entries[i]
		items[i] = OpenLedgerView{
			ID:                formatID(e.ID),
			EntryNo:           e.EntryNo,
			AccountType:       e.AccountType,
			EventType:         e.EventType,
			ChangeCents:       e.ChangeCents,
			BalanceAfterCents: e.BalanceAfterCents,
			Currency:          e.Currency,
			Remark:            e.Remark,
			CreatedAt:         e.CreatedAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
		}
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(req, pageTotal(total), items, r))
}

// openLedgerDefaultPageSize 是开放 API 流水的默认页大小。
//
// 与 client 端同值（15）：第三方批量对账时通常一页就够，而放大页大小会让
// 一次查询扫过多行，影响主库。
const openLedgerDefaultPageSize = 15
