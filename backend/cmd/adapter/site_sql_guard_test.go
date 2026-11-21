package adapter

// content「站点 + 管理端写」的手写 SQL 与查询真源守卫（site.go ↔ site.sql）。
//
// # 为什么需要这条守卫
//
// 本批硬规则不允许执行 `sqlc generate`，因此 site.go 里的语句是**手写常量**，
// 而 `db/queries/content/site.sql` 是它们的**声明真源**。两份文本一旦漂移，
// 后果是「协调者 generate 之后行为悄悄变了」——列清单少一列、参数顺序错位、
// WHERE 少一个可见性条件，都不会在编译期暴露。
//
// 这里把每个常量与真源块逐字比对（去掉注释行与空白），漂移即失败。
// 协调者执行 generate 后，把常量替换成 `q.Xxx(...)` 调用即可删除对应断言。
//
// # 比对口径
//
//   - 真源里的 `sqlc.arg('x')` / `sqlc.narg('x')` 在生成物里会变成 `?`：
//     守卫在比对前把它们统一替换成 `?`（与生成行为一致）。
//   - 真源末尾的 `;` 去掉：sqlc 生成的常量不带分号，mysql 驱动也不需要。
//   - 注释行（`--` 开头）整行丢弃；其余按空白归一后比较。

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// contentSiteQuerySource 读取 `db/queries/content/site.sql`。
func contentSiteQuerySource(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("无法定位测试文件路径")
	}
	dir := filepath.Dir(file)
	for i := 0; i < 6; i++ {
		candidate := filepath.Join(dir, "db", "queries", "content", "site.sql")
		if _, statErr := os.Stat(candidate); statErr == nil {
			raw, readErr := os.ReadFile(candidate)
			if readErr != nil {
				t.Fatalf("读取查询真源失败: %v", readErr)
			}
			return string(raw)
		}
		dir = filepath.Dir(dir)
	}
	t.Fatal("在上级目录中找不到 db/queries/content/site.sql")
	return ""
}

// sqlcNamedArgPattern 匹配 `sqlc.arg('x')` / `sqlc.narg('x')`（生成物里都是 `?`）。
var sqlcNamedArgPattern = regexp.MustCompile(`sqlc\.(?:n)?arg\('([a-zA-Z0-9_]+)'\)`)

// contentSiteQueryBlock 取出某个 `-- name: Xxx` 查询的 SQL 正文并归一到「生成物形状」。
func contentSiteQueryBlock(t *testing.T, source, name string) string {
	t.Helper()
	marker := "-- name: " + name + " "
	idx := strings.Index(source, marker)
	if idx < 0 {
		t.Fatalf("查询文件里找不到 %s", name)
	}
	rest := source[idx+len(marker):]
	if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
		rest = rest[nl+1:]
	}
	if next := strings.Index(rest, "-- name: "); next >= 0 {
		rest = rest[:next]
	}
	var b strings.Builder
	for _, line := range strings.Split(rest, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	text := sqlcNamedArgPattern.ReplaceAllString(b.String(), "?")
	text = strings.TrimSpace(text)
	text = strings.TrimSuffix(text, ";")
	return normalizeSQL(text)
}

// TestContentSiteSQLMatchesQuerySource 四条手写语句与查询真源逐字一致。
//
// 断言对象是**真正下发给驱动的文本**（常量本身），而不是另存的副本：
// 常量就是 site.go 里 Exec/Query 的入参，改常量不改真源（或反之）都会失败。
func TestContentSiteSQLMatchesQuerySource(t *testing.T) {
	source := contentSiteQuerySource(t)
	cases := []struct {
		name   string
		consts string
	}{
		{"SoftDeleteArticle", softDeleteArticleSQL},
		{"InsertContentCategory", insertContentCategorySQL},
		{"GetSiteProductByID", getSiteProductByIDSQL},
		{"ListVisibleRootProductGroups", listVisibleRootProductGroupsSQL},
		{"GetActiveAttributeSchemaJSON", getActiveAttributeSchemaJSONSQL},
		{"ListSiteSmsPackageSkusOnSale", listSiteSmsPackageSkusOnSaleSQL},
	}
	for _, tc := range cases {
		want := contentSiteQueryBlock(t, source, tc.name)
		got := normalizeSQL(strings.TrimSpace(tc.consts))
		if got != want {
			t.Fatalf("%s 与 db/queries/content/site.sql 不一致（是否忘了 sqlc generate）：\n实现=%s\n真源=%s",
				tc.name, got, want)
		}
	}
}

// TestContentSiteSQLHasNoUnregisteredStatements 每个手写常量都能在真源里找到对应查询。
//
// 反向守卫：site.go 里新加了一条语句却忘了登记进 site.sql 时，这里是唯一能
// 发现「生成后它不存在于 db/gen」的地方（编译期不会报错）。
func TestContentSiteSQLHasNoUnregisteredStatements(t *testing.T) {
	source := contentSiteQuerySource(t)
	for _, name := range []string{
		"SoftDeleteArticle",
		"InsertContentCategory",
		"GetSiteProductByID",
		"ListVisibleRootProductGroups",
		"GetActiveAttributeSchemaJSON",
		"ListSiteSmsPackageSkusOnSale",
	} {
		if !strings.Contains(source, "-- name: "+name+" ") {
			t.Fatalf("site.sql 缺少查询 %s（site.go 已实现但未登记）", name)
		}
	}
}

// TestSoftDeleteArticleKeepsVisibilityPredicate 软删必须带 `deleted_at IS NULL`。
//
// 单独一条断言（而不是只靠全文比对）：这条 WHERE 条件是「重复删除 → 409」
// 与「并发删除安全」的唯一依据，被删掉时全文比对的失败信息不够直白。
func TestSoftDeleteArticleKeepsVisibilityPredicate(t *testing.T) {
	normalized := normalizeSQL(softDeleteArticleSQL)
	if !strings.Contains(normalized, "deleted_atISNULL") {
		t.Fatalf("软删语句必须带 deleted_at IS NULL（否则重复删除会成功）：%s", normalized)
	}
	if strings.Contains(normalized, "slug") {
		t.Fatalf("软删不得改写 slug：%s", normalized)
	}
}

// TestInsertContentCategoryHasNoParentColumn content_categories 没有 parent_id 列。
//
// 迁移 000018 的 content_categories 是扁平表；写 parent_id 会 1054。
// 上层对非空 parent_id 已 422，这里是 SQL 侧的第二道保证。
func TestInsertContentCategoryHasNoParentColumn(t *testing.T) {
	staticPart := strings.SplitN(insertContentCategorySQL, "VALUES", 2)[0]
	if strings.Contains(staticPart, "parent_id") {
		t.Fatalf("INSERT 列清单不得包含 parent_id（列不存在）：%s", staticPart)
	}
}

// TestSiteSmsShelfNeverSelectsCostColumns 站点货架不得查任何成本口径列。
//
// `/site/sms_packages` 是 `security: []` 的**匿名**端点。`unit_price_cents`
// 是按条折算的购买单价，能由它反推平台毛利（见 internal/sms 包注释）；
// `code` 是运营内部标识。两者一旦被 SELECT 出来，就会被 DTO 层顺手透出。
// 本断言是 SQL 侧的唯一防线——DTO 层只看得到 `SiteSmsPackageSKU` 的字段。
func TestSiteSmsShelfNeverSelectsCostColumns(t *testing.T) {
	normalized := normalizeSQL(listSiteSmsPackageSkusOnSaleSQL)
	for _, forbidden := range []string{"unit_price_cents", "code", "description"} {
		if strings.Contains(normalized, forbidden) {
			t.Fatalf("站点货架不得查询 %q（匿名端点，成本/内部字段不可外泄）：%s",
				forbidden, normalized)
		}
	}
	// 上架过滤是「官网只能看到可买项」的唯一依据，被删掉会让隐藏货架的价格外泄。
	if !strings.Contains(normalized, "status=1") {
		t.Fatalf("货架查询必须带 status = 1（否则下架规格会被匿名读到）：%s", normalized)
	}
}
