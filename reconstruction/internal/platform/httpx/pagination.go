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

// PageMeta 是响应中的分页元数据。
type PageMeta struct {
	Page       int `json:"page"`
	PageSize   int `json:"page_size"`
	Total      int `json:"total"`
	TotalPages int `json:"total_pages"`
}

// PageLinks 是响应中的分页链接。
type PageLinks struct {
	Self string  `json:"self"`
	Next *string `json:"next"`
	Prev *string `json:"prev"`
}

// Page 是列表响应的统一信封：`data` + `meta` + `links`。
//
// 与旧系统 `list/total/page/page_size` 平铺在 data 里的做法不同，
// 新结构让 `data` 永远是数组，元数据独立。
type Page[T any] struct {
	Data  []T       `json:"data"`
	Meta  PageMeta  `json:"meta"`
	Links PageLinks `json:"links"`
}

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
		Data: items,
		Meta: PageMeta{
			Page:       req.Page,
			PageSize:   req.PageSize,
			Total:      total,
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
