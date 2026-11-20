package finance

// 滞留余额回补的只读查询与重放授权。
//
// # 域边界
//
// 「重放」这件事本身属于 billing（`MixPaymentService.ReplayPending` 知道 ref 怎么用），
// 但**列表与记录**属于财务域：滞留的是资金，运营在财务后台处理。
// 因此本文件只做两件事：
//   1. 分页列出滞留记录（供 admin/finance/stuck_payments）；
//   2. 按 id 取一条并交给调用方（billing 侧适配器）执行回补。
//
// 本域**不执行**回补：那需要 `AccountService` + `LedgerService` + `LotService`
// 的编排，已在 billing 的 `MixPaymentService.ReplayPending` 里，重复实现会
// 出现两条加钱路径。

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ErrPendingRestoreNotFound 表示滞留记录不存在（或已闭环）。
var ErrPendingRestoreNotFound = errors.New("finance: 滞留回补记录不存在")

// PendingRestore 是一条滞留的余额回补（对外投影，**不含 ref**）。
//
// ref 是回补凭据：知道 ref 就能让系统给某个账户加钱。它只在
// 「按 id 取详情供内部重放」时返回，不进列表面向客户端的响应。
type PendingRestore struct {
	ID          uint64
	InvoiceID   uint64
	UserID      uint64
	AmountCents int64
	LastError   string
	CreatedAt   time.Time
}

// PendingRestoreDetail 是重放所需的完整记录（含 ref）。
type PendingRestoreDetail struct {
	PendingRestore
	Ref string
	// ReplayedAt 非 nil 表示已闭环；重放必须拒绝这种记录。
	ReplayedAt *time.Time
}

// PendingRestoreRepository 是滞留记录的持久化契约。
type PendingRestoreRepository interface {
	// ListPending 只返回未闭环记录，按创建时间升序（先进先出）。
	ListPending(ctx context.Context, limit, offset int32) ([]PendingRestore, int64, error)
	// Get 按 id 读一条（含 ref 与闭环状态）；不存在返回 ErrPendingRestoreNotFound。
	Get(ctx context.Context, id uint64) (*PendingRestoreDetail, error)
}

// StuckPaymentService 是管理端滞留支付的查询用例。
type StuckPaymentService struct {
	repo PendingRestoreRepository
}

// NewStuckPaymentService 构造；repo 为 nil 直接拒绝（fail-closed）。
func NewStuckPaymentService(repo PendingRestoreRepository) (*StuckPaymentService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"finance: PendingRestoreRepository 不能为 nil（滞留支付查询装配缺失）")
	}
	return &StuckPaymentService{repo: repo}, nil
}

// List 分页列出未闭环的滞留记录。
func (s *StuckPaymentService) List(ctx context.Context, limit, offset int32) ([]PendingRestore, int64, error) {
	if limit < 1 || limit > MaxQueryLimit || offset < 0 {
		return nil, 0, errs.New(errs.CodePLTValidationFailed, "无效的分页范围")
	}
	return s.repo.ListPending(ctx, limit, offset)
}

// Detail 按 id 取一条完整的滞留记录（含 ref），供重放执行方使用。
//
// **已闭环的记录一律拒绝**：对它重放会按已认领的 ref 去加钱，
// 轻则报错、重则（若实现不严）重复入账。
func (s *StuckPaymentService) Detail(ctx context.Context, id uint64) (*PendingRestoreDetail, error) {
	if id == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "滞留记录 ID 不能为 0")
	}
	d, err := s.repo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if d.ReplayedAt != nil {
		return nil, errs.Newf(errs.CodeFINAmountInvalid,
			"滞留记录 %d 已于 %s 闭环，不可重复重放",
			id, d.ReplayedAt.UTC().Format(time.RFC3339))
	}
	return d, nil
}

// ── HTTP ────────────────────────────────────────────────────────────────

// stuckPaymentDTO 是滞留记录对客户端可见的子集。
//
// **不含 ref**：它能证明「哪次扣款」，同时也是回补凭据；列在响应里
// 等于把加钱凭据交给任何有管理端读权限的人。
type stuckPaymentDTO struct {
	ID          string  `json:"id"`
	InvoiceID   string  `json:"invoice_id"`
	UserID      string  `json:"user_id"`
	AmountCents int64   `json:"amount_cents"`
	LastError   string  `json:"last_error"`
	CreatedAt   string  `json:"created_at"`
}

// handleAdminListStuckPayments 处理 GET /admin/finance/stuck_payments。
func (h *Handler) handleAdminListStuckPayments(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}
	page, err := httpx.ParsePage(r, adminLedgerDefaultPageSize, nil)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	page = clampPage(page)

	items, total, err := h.stuck.List(ctx, int32(page.PageSize), int32(page.Offset()))
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	out := make([]stuckPaymentDTO, 0, len(items))
	for i := range items {
		p := &items[i]
		out = append(out, stuckPaymentDTO{
			ID:          strconv.FormatUint(p.ID, 10),
			InvoiceID:   strconv.FormatUint(p.InvoiceID, 10),
			UserID:      strconv.FormatUint(p.UserID, 10),
			AmountCents: p.AmountCents,
			LastError:   p.LastError,
			CreatedAt:   p.CreatedAt.UTC().Format(time.RFC3339),
		})
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, pageTotal(total), out, r))
}
