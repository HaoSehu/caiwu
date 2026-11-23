// 开放 API 的调用记录只读投影。
//
// # 语义
//
// 「我这把密钥最近的调用记录」——归属密钥来自 HMAC 身份（`APIKeyID`），
// **不接受请求参数**：否则任一把密钥都能读他人的调用历史。
//
// # 裁剪
//
// 不下发 `user_id` / `api_key_id`：调用方自己就是这把密钥，重复下发只是
// 多暴露一个内部 ID。`path` 已在上传侧截断且不含 query（见调用记录中间件）。
package identity

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/apauth"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// OpenCallLogView 是开放 API 的调用记录投影。
type OpenCallLogView struct {
	ID           string `json:"id"`
	Method       string `json:"method"`
	Path         string `json:"path"`
	Status       int    `json:"status"`
	BusinessCode int    `json:"business_code"`
	IPAddress    string `json:"ip_address"`
	DurationMs   int    `json:"duration_ms"`
	RequestID    string `json:"request_id"`
	CreatedAt    string `json:"created_at"`
}

// OpenCallLogsHandler 提供开放 API 的调用记录端点。
type OpenCallLogsHandler struct {
	apiKeys *APIKeyService
}

// NewOpenCallLogsHandler 构造。
func NewOpenCallLogsHandler(apiKeys *APIKeyService) (*OpenCallLogsHandler, error) {
	if apiKeys == nil {
		return nil, errors.New("identity: OpenCallLogsHandler 需要 APIKeyService")
	}
	return &OpenCallLogsHandler{apiKeys: apiKeys}, nil
}

// MountOpen 注册开放 API 的调用记录路由。
func (h *OpenCallLogsHandler) MountOpen(r chi.Router) {
	r.Get("/open/call_logs", h.handleList)
}

// handleList 处理 GET /api/v1/open/call_logs。
func (h *OpenCallLogsHandler) handleList(w http.ResponseWriter, r *http.Request) {
	ident, ok := apauth.OpenIdentityFrom(r.Context())
	if !ok || ident.UserID == 0 || ident.APIKeyID == 0 {
		// 缺身份是装配错误（500），不是客户端错误。
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "鉴权上下文缺失"))
		return
	}

	req, err := httpx.ParsePage(r, openCallLogsPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	logs, total, err := h.apiKeys.ListCallLogs(r.Context(), ident.UserID, ident.APIKeyID,
		int32(req.PageSize), int32((req.Page-1)*req.PageSize))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	items := make([]OpenCallLogView, len(logs))
	for i := range logs {
		l := &logs[i]
		created := ""
		if l.CreatedAt != nil {
			created = l.CreatedAt.UTC().Format("2006-01-02T15:04:05Z07:00")
		}
		items[i] = OpenCallLogView{
			ID:           formatUint(l.ID),
			Method:       l.Method,
			Path:         l.Path,
			Status:       int(l.Status),
			BusinessCode: int(l.BusinessCode),
			IPAddress:    l.IPAddress,
			DurationMs:   int(l.DurationMs),
			RequestID:    l.RequestID,
			CreatedAt:    created,
		}
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(req, clampTotal(total), items, r))
}

// openCallLogsPageSize 是调用记录的默认页大小。
const openCallLogsPageSize = 20

// formatUint 把内部 ID 转成对外十进制字符串。
func formatUint(v uint64) string {
	// 与 billing/finance 的 formatID 同口径：对外一律字符串，避免 JS 精度问题。
	return strconv.FormatUint(v, 10)
}

// clampTotal 把 int64 总数收敛到 int。
func clampTotal(total int64) int {
	if total < 0 {
		return 0
	}
	if total > 1<<31-1 {
		return 1<<31 - 1
	}
	return int(total)
}
