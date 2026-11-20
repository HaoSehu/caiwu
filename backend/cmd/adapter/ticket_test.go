package adapter

// ticket 适配器的读路径自测。
//
// 覆盖范围刻意限定在**不依赖真实数据库**的部分：
//   - fail-closed（零值适配器报错而非 panic / 静默返回空列表）；
//   - 入参校验（user_id=0、limit<=0、offset<0、越界状态过滤）；
//   - 行 → 域模型的转换与脏数据拒绝。
//
// SQL 语义本身（COALESCE 过滤、排序、LIMIT/OFFSET）由迁移与 sqlc 生成物保证，
// 在集成环境用真实 MySQL 验证；这里不假装能测出来。

import (
	"context"
	"errors"
	"testing"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/ticket"
)

// TestTicketRepoZeroValueRejectsReads 零值适配器的三个读方法必须报未初始化，
// **不得**返回空切片：空列表会被当成「没有工单」，把装配缺口藏起来。
func TestTicketRepoZeroValueRejectsReads(t *testing.T) {
	ctx := context.Background()
	repo := &TicketRepo{}

	if _, _, err := repo.ListTicketsByUser(ctx, 1, ticket.ListQuery{Limit: 10}); !errors.Is(err, errTicketAdapterNotReady) {
		t.Fatalf("ListTicketsByUser 应返回未初始化错误，实际 %v", err)
	}
	if _, _, err := repo.ListTicketsForAdmin(ctx, ticket.ListQuery{Limit: 10}); !errors.Is(err, errTicketAdapterNotReady) {
		t.Fatalf("ListTicketsForAdmin 应返回未初始化错误，实际 %v", err)
	}
	if _, err := repo.ListReplies(ctx, 1); !errors.Is(err, errTicketAdapterNotReady) {
		t.Fatalf("ListReplies 应返回未初始化错误，实际 %v", err)
	}
}

// TestTicketRepoListByUserRejectsZeroUser 0 不是合法会员 ID。
//
// 放行会得到「查询成功但永远为空」——比报错更难排查。
func TestTicketRepoListByUserRejectsZeroUser(t *testing.T) {
	repo := &TicketRepo{}
	if _, _, err := repo.ListTicketsByUser(context.Background(), 0, ticket.ListQuery{Limit: 10}); err == nil {
		t.Fatal("user_id=0 应报错")
	}
}

// TestTicketRepoListRejectsZeroTicket ListReplies 的工单 ID 同样是必填正数。
func TestTicketRepoListRejectsZeroTicket(t *testing.T) {
	repo := &TicketRepo{}
	if _, err := repo.ListReplies(context.Background(), 0); err == nil {
		t.Fatal("ticket_id=0 应报错")
	}
}

// TestTicketPageArgs 分页参数校验：负数/零值不得传到 SQL。
//
// 负数 LIMIT 在 MySQL 里会被当成巨大的无符号值，分页会「成功」返回错误数据。
func TestTicketPageArgs(t *testing.T) {
	cases := []struct {
		name    string
		query   ticket.ListQuery
		wantErr bool
	}{
		{"正常", ticket.ListQuery{Limit: 20, Offset: 40}, false},
		{"limit 为 0", ticket.ListQuery{Limit: 0}, true},
		{"limit 为负", ticket.ListQuery{Limit: -1}, true},
		{"offset 为负", ticket.ListQuery{Limit: 20, Offset: -20}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			limit, offset, err := ticketPageArgs(tc.query)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("期望报错，实际 limit=%d offset=%d", limit, offset)
				}
				return
			}
			if err != nil {
				t.Fatalf("不应报错: %v", err)
			}
			if limit != tc.query.Limit || offset != tc.query.Offset {
				t.Fatalf("参数被改写: got (%d,%d) want (%d,%d)",
					limit, offset, tc.query.Limit, tc.query.Offset)
			}
		})
	}
}

// TestTicketStatusFilter 状态过滤翻译：nil → NULL（不过滤），越界 → 报错。
func TestTicketStatusFilter(t *testing.T) {
	none, err := ticketStatusFilter(nil)
	if err != nil {
		t.Fatalf("nil 状态不应报错: %v", err)
	}
	if none.Valid {
		t.Fatalf("nil 状态应翻译成 SQL NULL，实际 %+v", none)
	}

	closed := ticket.StatusClosed
	got, err := ticketStatusFilter(&closed)
	if err != nil {
		t.Fatalf("合法状态不应报错: %v", err)
	}
	if !got.Valid || got.Int16 != int16(ticket.StatusClosed) {
		t.Fatalf("状态过滤翻译错误: %+v", got)
	}

	invalid := ticket.Status(9)
	if _, err := ticketStatusFilter(&invalid); err == nil {
		t.Fatal("越界状态编码应报错而不是夹紧")
	}
}

// TestTicketRowsToDomainRejectsDirtyRows 脏行必须整批失败，不得跳过。
//
// 跳过会让列表「少一条」而没有任何信号；整批失败至少能在日志里看到。
func TestTicketRowsToDomainRejectsDirtyRows(t *testing.T) {
	valid := dbgen.Ticket{ID: 1, UserID: 2, Department: "support", Subject: "问题", Priority: 1, Status: 0}
	out, err := ticketRowsToDomain([]dbgen.Ticket{valid})
	if err != nil {
		t.Fatalf("合法行不应报错: %v", err)
	}
	if len(out) != 1 || out[0].ID != 1 {
		t.Fatalf("转换结果异常: %+v", out)
	}

	dirty := valid
	dirty.ID = 2
	dirty.Status = 9
	if _, derr := ticketRowsToDomain([]dbgen.Ticket{valid, dirty}); derr == nil {
		t.Fatal("越界状态的行应让整批转换失败")
	}

	dirtyStatus := valid
	dirtyStatus.Priority = 9
	if _, derr := ticketRowsToDomain([]dbgen.Ticket{dirtyStatus}); derr == nil {
		t.Fatal("越界优先级的行应让转换失败")
	}

	empty, err := ticketRowsToDomain(nil)
	if err != nil {
		t.Fatalf("空输入不应报错: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("空输入应返回空切片而不是 nil: %#v", empty)
	}
}
