// Package httpx 提供 HTTP 层的统一实现。
//
// 设计依据：reconstruction/docs/API-DESIGN.md §1.2（分页）、§1.1（约定）
//
// 分页、筛选、排序的请求解析与响应结构**各只有一份实现**，业务代码不得自造。
package httpx

import (
	"net/http"
	"strconv"
	"strings"

	"caiwu/reconstruction/internal/platform/errs"
)

// PageLinks 是响应中的分页链接。
type PageLinks struct {
	Self string  `json:"self"`
	Next *string `json:"next"`
	Prev *string `json:"prev"`
}

// 分页约束。与旧系统 `Pagination::MAX_PAGE_SIZE` 对齐（前端已按 100 理解契约）。
const (
	DefaultPageSize = 20
	MinPageSize     = 1
	MaxPageSize     = 100
)

// PageRequest 是统一的分页 + 排序请求参数。
type PageRequest struct {
	Page     int
	PageSize int
	Sort     []SortField
}

// SortField 是一个排序字段。
type SortField struct {
	Field string
	Desc  bool
}

// Offset 返回 SQL OFFSET。
func (p PageRequest) Offset() int {
	return (p.Page - 1) * p.PageSize
}

// Limit 返回 SQL LIMIT。
func (p PageRequest) Limit() int { return p.PageSize }

// ParsePage 从 query 解析分页与排序。
//
// 参数：
//   - page：>=1，默认 1
//   - page_size：1..100，默认 defaultSize
//   - sort：`-created_at,id`（`-` 前缀降序），按白名单校验
//
// allowedSortFields 是排序白名单。**必须传**：直接把用户输入拼进 ORDER BY 是 SQL 注入面。
func ParsePage(r *http.Request, defaultSize int, allowedSortFields map[string]bool) (PageRequest, error) {
	q := r.URL.Query()

	p := PageRequest{
		Page:     1,
		PageSize: defaultSize,
	}

	if v := strings.TrimSpace(q.Get("page")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return PageRequest{}, errs.New(errs.CodePLTValidationFailed, "page 必须是正整数").
				WithFields(errs.FieldError{Field: "page", Message: "必须是正整数"})
		}
		p.Page = n
	}

	if v := strings.TrimSpace(q.Get("page_size")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return PageRequest{}, errs.New(errs.CodePLTValidationFailed, "page_size 必须是整数").
				WithFields(errs.FieldError{Field: "page_size", Message: "必须是整数"})
		}
		if n < MinPageSize || n > MaxPageSize {
			return PageRequest{}, errs.Newf(errs.CodePLTValidationFailed,
				"page_size 必须在 %d..%d 之间", MinPageSize, MaxPageSize).
				WithFields(errs.FieldError{
					Field:   "page_size",
					Message: "超出允许范围",
				})
		}
		p.PageSize = n
	}

	if v := strings.TrimSpace(q.Get("sort")); v != "" {
		fields, err := parseSort(v, allowedSortFields)
		if err != nil {
			return PageRequest{}, err
		}
		p.Sort = fields
	}

	return p, nil
}

// parseSort 解析并校验排序表达式。
func parseSort(raw string, allowed map[string]bool) ([]SortField, error) {
	parts := strings.Split(raw, ",")
	out := make([]SortField, 0, len(parts))

	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		desc := strings.HasPrefix(part, "-")
		field := strings.TrimPrefix(part, "-")

		if field == "" {
			return nil, errs.New(errs.CodePLTValidationFailed, "sort 字段不能为空").
				WithFields(errs.FieldError{Field: "sort", Message: "字段不能为空"})
		}
		// 白名单校验：防止把用户输入拼进 ORDER BY。
		if !allowed[field] {
			return nil, errs.Newf(errs.CodePLTValidationFailed, "不支持按 %s 排序", field).
				WithFields(errs.FieldError{Field: "sort", Message: "不支持的排序字段: " + field})
		}
		out = append(out, SortField{Field: field, Desc: desc})
	}

	if len(out) == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "sort 不能为空").
			WithFields(errs.FieldError{Field: "sort", Message: "不能为空"})
	}
	return out, nil
}

// PageData 是分页响应的 `data` 内容（ADR-014 §4.1）。
//
// 形状：`{"list": [...], "total": N, "page": N, "page_size": N, "total_pages": N}`。
// 外层再套成功信封，客户端最终看到：
//
//	{ "code": 0, "message": "ok",
//	  "data": { "list": [...], "total": 100, "page": 1, "page_size": 15, "total_pages": 7 },
//	  "links": { "self": ..., "next": ..., "prev": ... } }
//
// `list` 恒为数组（空结果序列化成 `[]` 而不是 `null`），避免客户端多写分支。
type PageData[T any] struct {
	List       []T `json:"list"`
	Total      int `json:"total"`
	Page       int `json:"page"`
	PageSize   int `json:"page_size"`
	TotalPages int `json:"total_pages"`
}

// Page 是列表响应的载体：`data`（含 list/total）+ `links`。
//
// 与旧系统把 `list/total` 平铺在响应顶层的做法不同，这里把列表放进 `data`，
// 与其它成功响应共用同一信封；`links` 由 WriteJSON 提到信封顶层。
//
// **不要**给它加 MarshalJSON：那会绕过统一信封，产生 `{"data":{"data":...}}`
// 这类双层嵌套（客户端无法解析）。信封只有一个出口——WriteJSON。
type Page[T any] struct {
	Data  PageData[T] `json:"data"`
	Links PageLinks   `json:"links"`
}

// PageCarrier 暴露分页载荷的公共部分。
//
// 存在理由：WriteJSON 拿到的是 `any`，而 Go 泛型无法用 `Page[any]` 断言具体实例化类型
// （`Page[Order]` 与 `Page[Invoice]` 在运行时是不同类型）。让 Page 实现这个非泛型接口，
// WriteJSON 就能在不损失类型安全的前提下识别「这是分页响应」。
type PageCarrier interface {
	PageData() any
	PageLinks() PageLinks
}

// PageData 返回分页的 data 载荷（list + 分页元数据）。
func (p Page[T]) PageData() any { return p.Data }

// PageLinks 返回翻页链接。
func (p Page[T]) PageLinks() PageLinks { return p.Links }

// NewPage 构造分页响应并按 request 生成 links。
func NewPage[T any](req PageRequest, total int, items []T, r *http.Request) Page[T] {
	totalPages := 0
	if req.PageSize > 0 {
		totalPages = (total + req.PageSize - 1) / req.PageSize
	}
	if items == nil {
		items = []T{} // 序列化为 [] 而不是 null
	}

	self := buildURL(r, req.Page)
	links := PageLinks{Self: self}
	if req.Page < totalPages {
		next := buildURL(r, req.Page+1)
		links.Next = &next
	}
	if req.Page > 1 {
		prev := buildURL(r, req.Page-1)
		links.Prev = &prev
	}

	return Page[T]{
		Data: PageData[T]{
			List:       items,
			Total:      total,
			Page:       req.Page,
			PageSize:   req.PageSize,
			TotalPages: totalPages,
		},
		Links: links,
	}
}

// buildURL 构造带 page 参数的 URL（保留其他 query）。
func buildURL(r *http.Request, page int) string {
	q := r.URL.Query()
	q.Set("page", strconv.Itoa(page))
	return r.URL.Path + "?" + q.Encode()
}
