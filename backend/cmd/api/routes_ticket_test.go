package main

// 路由表「wired=true ⇒ 真的有实现」的回归护栏。
//
// 背景（BE-TICKET-1 / BE-ROUTE-WIRED-LIE）：ticket 域的三条读路由曾标
// `wired=true`，但 `ticketReader` 里仍是返回 `unwiredErr(...)` 的错误桩，
// 于是网关不拦、请求直达桩、被 errs.From 归一成 500 PLT_INTERNAL——
// 用户看到「服务端 bug」，而路由表声称能力齐备。
//
// 这里用**惰性连接池**（sql.Open 不拨号）构造真实适配器并调用三个方法，
// 断言它们真的走到了 SQL：错误信息必须来自适配器的查询包装，而不是
// 「装配缺口」文案。连不上 DB 时的驱动错误同样算通过——关键是**没有桩**。

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	_ "github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/cmd/adapter"
	"caiwu/reconstruction/internal/ticket"
)

// ticketReaderForTest 构造指向「必然连不上」端口的 ticketReader。
//
// 端口 1 不会有 MySQL 监听，查询会以连接错误失败；测试只关心错误来源。
func ticketReaderForTest(t *testing.T) ticketReader {
	t.Helper()
	db, err := sql.Open("mysql", "user:pass@tcp(127.0.0.1:1)/caiwu_test")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	repo, err := adapter.NewTicketRepo(db)
	if err != nil {
		t.Fatalf("NewTicketRepo: %v", err)
	}
	return ticketReader{repo: repo}
}

// assertReachedSQL 断言错误来自真实查询而不是「未接线」桩。
func assertReachedSQL(t *testing.T, label string, err error, wantSubstr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s：期望因连不上测试库而报错，实际 nil（说明根本没查库）", label)
	}
	msg := err.Error()
	for _, banned := range []string{"装配缺口", "未接线", "unwired"} {
		if strings.Contains(msg, banned) {
			t.Fatalf("%s：命中错误桩（%q），说明路由表 wired=true 但能力未实现: %v", label, banned, err)
		}
	}
	if !strings.Contains(msg, wantSubstr) {
		t.Fatalf("%s：错误应来自适配器查询（含 %q），实际: %v", label, wantSubstr, err)
	}
}

// TestTicketReaderIsNotStubbed 三个读方法都必须转发到适配器。
func TestTicketReaderIsNotStubbed(t *testing.T) {
	ctx := context.Background()
	r := ticketReaderForTest(t)

	_, _, err := r.ListTicketsByUser(ctx, 1, ticket.ListQuery{Limit: 10})
	assertReachedSQL(t, "ListTicketsByUser", err, "统计会员")

	_, _, err = r.ListTicketsForAdmin(ctx, ticket.ListQuery{Limit: 10})
	assertReachedSQL(t, "ListTicketsForAdmin", err, "统计管理端工单数")

	_, err = r.ListReplies(ctx, 1)
	assertReachedSQL(t, "ListReplies", err, "读取工单")
}

// TestTicketRoutesDeclaredWired 路由表里 ticket 域的条目必须全部 wired=true。
//
// 只改标记不改实现（或反之）都会让状态码说谎：false + 有实现 = 假 503，
// true + 桩 = 假 500。两处必须同时演进，这条测试钉住「标记」一侧。
func TestTicketRoutesDeclaredWired(t *testing.T) {
	seen := 0
	for _, rt := range apiRoutes {
		if rt.domain != "ticket" {
			continue
		}
		seen++
		if !rt.wired {
			t.Fatalf("%s %s 被标为未接线，但 ticketReader 已实现全部读方法", rt.method, rt.path)
		}
		if rt.missing != "" {
			t.Fatalf("%s %s 已接线却仍带缺口说明 %q", rt.method, rt.path, rt.missing)
		}
	}
	if seen == 0 {
		t.Fatal("路由表里没有 ticket 域条目（可疑）")
	}
}
