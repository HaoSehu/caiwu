package finance

// 管理端「新客户日报」。
//
// # 为什么放在 finance 域
//
// 它统计的是 identity 域的数据（`identity_users.created_at`），但**语义**是
// 财务视角的获客曲线（与收入、充值一起看）。放在 finance 而不是 identity，
// 是因为调用方是财务后台、与其它财务报表同一入口。
//
// 跨域读表通过仓储接口（消费方定义，`cmd/adapter` 实现），不 import identity。

import (
	"context"
	"net/http"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// NewCustomerDay 是某一天的新增客户数。
type NewCustomerDay struct {
	// Day 是 UTC 自然日的零点。
	Day time.Time
	// Total 当日注册且未注销的客户数。
	Total int64
}

// NewCustomerDailyRepository 是新客户日报的持久化契约。
type NewCustomerDailyRepository interface {
	// CountByDay 统计 [from, to) 区间内按 UTC 自然日分组的新增客户。
	CountByDay(ctx context.Context, from, to time.Time) ([]NewCustomerDay, error)
}

// NewCustomerReportService 是日报用例。
type NewCustomerReportService struct {
	repo NewCustomerDailyRepository
}

// NewNewCustomerReportService 构造；repo 为 nil 直接拒绝。
func NewNewCustomerReportService(repo NewCustomerDailyRepository) (*NewCustomerReportService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"finance: NewCustomerDailyRepository 不能为 nil（日报装配缺失）")
	}
	return &NewCustomerReportService{repo: repo}, nil
}

// Daily 返回 [from, to] 闭区间内每天的注册数。
//
// 闭区间转半开：SQL 用 `>= from AND < to+1day`，避免 `<= to` 因时分秒
// 丢失当天的后半段。
func (s *NewCustomerReportService) Daily(ctx context.Context, from, to time.Time) ([]NewCustomerDay, error) {
	if !from.Before(to) && !from.Equal(to) {
		return nil, errs.New(errs.CodePLTValidationFailed, "起始日期不能晚于结束日期")
	}
	return s.repo.CountByDay(ctx, from, to.AddDate(0, 0, 1))
}

// ── HTTP ────────────────────────────────────────────────────────────────

// handleAdminNewCustomerDaily 处理 GET /admin/finance/reports/new_customer_daily。
func (h *Handler) handleAdminNewCustomerDaily(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}
	if h.newCustomers == nil {
		h.writeError(w, r, errs.New(errs.CodePLTNotFound, "新客户日报尚未接线"))
		return
	}

	from, err := parseDateParam(r, "from")
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	to, err := parseDateParam(r, "to")
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	days, err := h.newCustomers.Daily(ctx, from, to)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	out := make([]newCustomerDayDTO, 0, len(days))
	var total int64
	for _, d := range days {
		out = append(out, newCustomerDayDTO{
			Date:  d.Day.UTC().Format("2006-01-02"),
			Total: d.Total,
		})
		total += d.Total
	}
	httpx.WriteJSON(w, http.StatusOK, struct {
		Data  []newCustomerDayDTO `json:"data"`
		Total int64               `json:"total"`
	}{Data: out, Total: total})
}

// newCustomerDayDTO 是日报的一行。
type newCustomerDayDTO struct {
	// Date 是 `YYYY-MM-DD`（不带时区，避免客户端按本地时区再转一次）。
	Date  string `json:"date"`
	Total int64  `json:"total"`
}

// parseDateParam 解析 `YYYY-MM-DD` 查询参数为 UTC 零点。
func parseDateParam(r *http.Request, field string) (time.Time, error) {
	raw := r.URL.Query().Get(field)
	if raw == "" {
		return time.Time{}, errs.Newf(errs.CodePLTValidationFailed, "缺少 %s 参数", field)
	}
	d, err := time.ParseInLocation("2006-01-02", raw, time.UTC)
	if err != nil {
		return time.Time{}, errs.Newf(errs.CodePLTValidationFailed,
			"%s 必须是 YYYY-MM-DD 格式: %q", field, raw)
	}
	return d, nil
}
