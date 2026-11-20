package httpx

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

var testSortWhitelist = map[string]bool{
	"created_at": true,
	"id":         true,
	"total":      true,
}

func TestParsePageDefaults(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/api/v1/client/invoices", http.NoBody)
	p, err := ParsePage(r, 15, testSortWhitelist)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Page != 1 || p.PageSize != 15 {
		t.Errorf("got page=%d size=%d, want 1/15", p.Page, p.PageSize)
	}
	if p.Offset() != 0 || p.Limit() != 15 {
		t.Errorf("offset=%d limit=%d", p.Offset(), p.Limit())
	}
}

func TestParsePageExplicit(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/x?page=3&page_size=50", http.NoBody)
	p, err := ParsePage(r, 20, testSortWhitelist)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Page != 3 || p.PageSize != 50 {
		t.Errorf("got page=%d size=%d", p.Page, p.PageSize)
	}
	if p.Offset() != 100 {
		t.Errorf("offset=%d, want 100", p.Offset())
	}
}

// TestParsePageRejectsOutOfRange 验证 page_size 边界。
// 关键：不能静默钳制（旧系统三种上限导致同参数不同行为，这是 P0 记过的坑）。
func TestParsePageRejectsOutOfRange(t *testing.T) {
	cases := []string{"page_size=0", "page_size=101", "page_size=-5"}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/x?"+c, http.NoBody)
		if _, err := ParsePage(r, 20, testSortWhitelist); err == nil {
			t.Errorf("%s 应被拒绝，但通过了", c)
		}
	}
}

func TestParsePageRejectsBadPage(t *testing.T) {
	for _, c := range []string{"page=0", "page=-1", "page=abc"} {
		r := httptest.NewRequest(http.MethodGet, "/x?"+c, http.NoBody)
		if _, err := ParsePage(r, 20, testSortWhitelist); err == nil {
			t.Errorf("%s 应被拒绝", c)
		}
	}
}

func TestParsePageSort(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/x?sort=-created_at,id", http.NoBody)
	p, err := ParsePage(r, 20, testSortWhitelist)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(p.Sort) != 2 {
		t.Fatalf("sort fields = %d, want 2", len(p.Sort))
	}
	if p.Sort[0].Field != "created_at" || !p.Sort[0].Desc {
		t.Errorf("sort[0] = %+v", p.Sort[0])
	}
	if p.Sort[1].Field != "id" || p.Sort[1].Desc {
		t.Errorf("sort[1] = %+v", p.Sort[1])
	}
}

// TestParsePageSortRejectsUnknown 验证排序白名单——这是 SQL 注入防线。
func TestParsePageSortRejectsUnknown(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/x?sort=password", http.NoBody)
	if _, err := ParsePage(r, 20, testSortWhitelist); err == nil {
		t.Error("非白名单排序字段应被拒绝")
	}
}

func TestParsePageSortRejectsInjection(t *testing.T) {
	// 用 url.Values 编码，避免 NewRequest 把注入串当作 HTTP 版本/头
	for _, s := range []string{"id;DROP TABLE users", "id--", "(SELECT 1)"} {
		q := url.Values{}
		q.Set("sort", s)
		r := httptest.NewRequest(http.MethodGet, "/x?"+q.Encode(), http.NoBody)
		if _, err := ParsePage(r, 20, testSortWhitelist); err == nil {
			t.Errorf("注入串 %q 应被拒绝", s)
		}
	}
}

func TestNewPage(t *testing.T) {
	req := PageRequest{Page: 2, PageSize: 20}
	r := httptest.NewRequest(http.MethodGet, "/api/v1/admin/orders?status=paid", http.NoBody)

	page := NewPage(req, 100, []string{"a", "b"}, r)

	if page.Data.Total != 100 || page.Data.TotalPages != 5 {
		t.Errorf("data = %+v", page.Data)
	}
	if page.Links.Next == nil || !strings.Contains(*page.Links.Next, "page=3") {
		t.Errorf("next link = %v", page.Links.Next)
	}
	if page.Links.Prev == nil || !strings.Contains(*page.Links.Prev, "page=1") {
		t.Errorf("prev link = %v", page.Links.Prev)
	}
	// 保留原有 query
	if !strings.Contains(page.Links.Self, "status=paid") {
		t.Errorf("self link 丢失了原有 query: %s", page.Links.Self)
	}
}

func TestNewPageFirstAndLast(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/x", http.NoBody)

	first := NewPage(PageRequest{Page: 1, PageSize: 10}, 30, []string{}, r)
	if first.Links.Prev != nil {
		t.Error("第 1 页不应有 prev")
	}
	if first.Links.Next == nil {
		t.Error("第 1 页应有 next")
	}

	last := NewPage(PageRequest{Page: 3, PageSize: 10}, 30, []string{}, r)
	if last.Links.Next != nil {
		t.Error("最后 1 页不应有 next")
	}
	if last.Links.Prev == nil {
		t.Error("最后 1 页应有 prev")
	}
}

// TestNewPageEmptySliceNotNull 验证空结果序列化为 [] 而非 null，
// 且**经 WriteJSON 出口**后是完整成功信封（code/message/data/links 平级）。
//
// 必须走 WriteJSON 而不是 json.Marshal(page)：信封只在那一个出口加，
// 直接 marshal Page 得到的是内部载体形状，不代表客户端看到的响应。
func TestNewPageEmptySliceNotNull(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/x", http.NoBody)
	page := NewPage[string](PageRequest{Page: 1, PageSize: 20}, 0, nil, r)

	rec := httptest.NewRecorder()
	WriteJSON(rec, http.StatusOK, page)
	b := rec.Body.String()

	if strings.Contains(b, `"list":null`) {
		t.Errorf("空结果不应序列化为 null: %s", b)
	}
	if !strings.Contains(b, `"list":[]`) {
		t.Errorf("空结果应为 []: %s", b)
	}
	// 分页必须自带信封，且不能被 WriteJSON 再包一层（否则出现 data.data）。
	for _, want := range []string{`"code":0`, `"message":"ok"`, `"data":{`, `"links":{`} {
		if !strings.Contains(b, want) {
			t.Errorf("分页响应缺少 %s: %s", want, b)
		}
	}
	if strings.Contains(b, `"data":{"data":`) {
		t.Errorf("分页被重复信封化: %s", b)
	}
}
