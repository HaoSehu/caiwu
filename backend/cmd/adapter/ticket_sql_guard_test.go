package adapter

// `db/queries/ticket/ticket.sql` 的**源文件守卫**。
//
// # 为什么需要源文件级断言
//
// 执行用例（ticket_repo_test.go / ticket_extra_test.go）只能证明「当前映射
// 正确」；它们发现不了「有人在 SQL 里加了一列但没人 Scan」或「三条会话流查询
// 里只有一条改了列清单」这类漂移——因为 sqlc 生成物会跟着 SQL 一起变，
// 而手写语句的扫描目标不会。
//
// `ticket.sql` 的注释把「列清单 / 过滤条件 / 排序三者必须逐字一致」列为硬约束：
// 不一致的后果已在注释里写明（详情页与列表页对同一条回复解读不同、翻页漏行、
// items 与 total 对不上）。注释不是机制，这里把它变成机制。
//
// 断言对象是 sqlc 的**输入文件**：生成物的常量未导出，包外无法检查。

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// ticketQuerySource 读取 `db/queries/ticket/ticket.sql`。
//
// 用 `runtime.Caller` 定位而不是假定 cwd：`go test` 默认在包目录运行，但
// `go test ./...` 与 IDE 的 cwd 未必一致。向上逐级查找，不假定层级深度
// （与 plugin_test.go 的同类做法一致）。
func ticketQuerySource(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("无法定位测试文件路径")
	}
	dir := filepath.Dir(file)
	for i := 0; i < 6; i++ {
		candidate := filepath.Join(dir, "db", "queries", "ticket", "ticket.sql")
		if _, err := os.Stat(candidate); err == nil {
			raw, readErr := os.ReadFile(candidate)
			if readErr != nil {
				t.Fatalf("读取查询真源失败: %v", readErr)
			}
			return string(raw)
		}
		dir = filepath.Dir(dir)
	}
	t.Fatal("在上级目录中找不到 db/queries/ticket/ticket.sql")
	return ""
}

// ticketQueryBlock 取出某个 `-- name: Xxx` 查询的 SQL 正文（到下一个 name 为止）。
//
// 去掉注释行：注释可以提到列名（本文件的说明性注释就提到），只有 SQL 正文
// 才是要钉死的东西。
func ticketQueryBlock(t *testing.T, source, name string) string {
	t.Helper()
	marker := "-- name: " + name + " "
	idx := strings.Index(source, marker)
	if idx < 0 {
		t.Fatalf("查询文件里找不到 %s", name)
	}
	rest := source[idx+len(marker):]
	if nl := strings.Index(rest, "\n"); nl >= 0 {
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
	return normalizeSQL(b.String())
}

// normalizeSQL 去掉全部空白：缩进与换行不影响语义，列清单与占位符序列才是。
func normalizeSQL(s string) string {
	return strings.Join(strings.Fields(s), "")
}

// TestTicketQueryColumnListsAgree 三条会话流查询的 SELECT 列清单必须逐字一致。
//
// 这是 ticket.sql 注释里点名的硬约束，也是**唯一**能拦住「只有一条查询被改」
// 的检查：单看任何一条都合法，三条一起看才暴露出「详情页与回复列表对同一条
// 回复的解读不同」。
func TestTicketQueryColumnListsAgree(t *testing.T) {
	source := ticketQuerySource(t)
	const columns = "SELECTid,ticket_id,user_id,content,is_staff,attachments,quote_reply_id,recalled_at,created_atFROMticket_replies"
	for _, name := range []string{"GetReplyByID", "ListRepliesByTicket", "ListRepliesByTicketPage"} {
		block := ticketQueryBlock(t, source, name)
		if !strings.Contains(block, columns) {
			t.Fatalf("%s 的 SELECT 列清单与 ListRepliesByTicket 不一致（列清单漂移会让同一条回复在不同入口被解读成不同形状）:\n%s",
				name, block)
		}
	}
}

// TestTicketReplyPageAndCountShareFilter 分页查询与计数查询的 WHERE 必须逐字相同。
//
// `CountRepliesByTicket` 的 WHERE 只有 `ticket_id = ?`；分页版多出 ORDER BY/LIMIT，
// 但过滤条件一旦加上 `recalled_at IS NULL` 之类，items 与 total 就会对不上
// （已召回回复仍占行位但不再计数）→「列表有 3 页、总数 1 页」。
func TestTicketReplyPageAndCountShareFilter(t *testing.T) {
	source := ticketQuerySource(t)
	page := ticketQueryBlock(t, source, "ListRepliesByTicketPage")
	count := ticketQueryBlock(t, source, "CountRepliesByTicket")

	const where = "WHEREticket_id=?"
	if !strings.Contains(page, where) {
		t.Fatalf("ListRepliesByTicketPage 的 WHERE 必须恰好是 %s:\n%s", where, page)
	}
	if !strings.Contains(count, where) {
		t.Fatalf("CountRepliesByTicket 的 WHERE 必须恰好是 %s:\n%s", where, count)
	}
	// 已召回回复必须计入总数：SQL 层过滤 recalled_at 会让总数随召回动作跳动。
	for _, block := range []string{page, count} {
		idx := strings.Index(block, "WHERE")
		if idx < 0 {
			continue
		}
		if strings.Contains(block[idx:], "recalled_at") {
			t.Fatalf("会话流查询不得在 WHERE 里过滤 recalled_at（总数会随召回跳动）:\n%s", block)
		}
	}
}

// TestTicketSummaryCountsAreConsistent 统计摘要必须一次取回五个计数且口径自洽。
//
// three 个约束各有独立的失败后果：
//   - 拆成多条语句 → 读取过程中有工单被关闭时 open+in_progress+resolved+closed
//     ≠ 总数，而这张卡片通常正被用来核对总量；
//   - unassigned 若写成 `assignee_id IS NULL` 而不排除已关闭，待认领队列永远降不下去；
//   - 用 SUM(cond) 而不是 COUNT(CASE …) 会让 MySQL 返回 DECIMAL，扫描进 int64 失败。
func TestTicketSummaryCountsAreConsistent(t *testing.T) {
	source := ticketQuerySource(t)
	block := ticketQueryBlock(t, source, "GetTicketSummary")

	for _, want := range []string{
		"COUNT(CASEWHENstatus=0THEN1END)",
		"COUNT(CASEWHENstatus=1THEN1END)",
		"COUNT(CASEWHENstatus=2THEN1END)",
		"COUNT(CASEWHENstatus=3THEN1END)",
		"COUNT(CASEWHENstatus<>3ANDassignee_idISNULLTHEN1END)",
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("GetTicketSummary 缺少计数 %s（统计口径不得省略）:\n%s", want, block)
		}
	}
	if strings.Contains(strings.ToUpper(block), "SUM(") {
		t.Fatalf("统计摘要不得用 SUM()：MySQL 返回 DECIMAL，无法直接扫描进 int64:\n%s", block)
	}
	if strings.Contains(block, "JOIN") {
		t.Fatalf("统计摘要不得跨域 JOIN（域隔离硬规则）:\n%s", block)
	}
	// 必须只查一张表：多表 FROM 说明有人把跨域关联塞进来了。
	if n := strings.Count(block, "FROM"); n != 1 {
		t.Fatalf("统计摘要应只读 tickets 单表，实际 FROM 出现 %d 次:\n%s", n, block)
	}
}

// TestTicketQueriesNeverFilterSoftDelete 两张工单表都没有 deleted_at 列。
//
// 加上 `deleted_at IS NULL` 会让查询在运行时直接报 1054（未知列）——
// 这不是「更安全」，是「必然 500」。本域用 recalled_at 表达软撤回。
func TestTicketQueriesNeverFilterSoftDelete(t *testing.T) {
	source := ticketQuerySource(t)
	for i, line := range strings.Split(source, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "--") {
			continue
		}
		if strings.Contains(trimmed, "deleted_at") {
			t.Fatalf("第 %d 行引用了不存在的列 deleted_at（tickets/ticket_replies 无软删列）: %s", i+1, trimmed)
		}
	}
}
