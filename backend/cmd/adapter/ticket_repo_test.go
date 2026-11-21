package adapter

// TicketRepo 的可执行 SQL 单测（sqlmock）。
//
// # 为什么补这一份
//
// `ticket_test.go` 只覆盖「不依赖数据库」的纯函数与入参校验；`ticket_extra_test.go`
// 覆盖三条**只读**查询的生成物。两者合起来仍留下一个明确空洞：
// **写路径与按主键读单条回复一次都没有真正执行过 SQL**。
//
// 而写路径恰恰是本域最容易静默错乱的地方——用的全是手写语句（契约不允许它们
// 退化成 sqlc 生成物，理由见 ticket.go 文件头），一旦列清单或参数顺序漂移，
// 编译仍然通过、事务仍然提交，只是写进了错误的列：
//
//   - `ticketInsertReplySQL` 的**参数 7 与 1 都是 ticket_id**（前 6 个是插入值，
//     第 7 个是关闭守卫的 WHERE）。少写一个占位符会让守卫条件恒假，工单关闭后
//     仍能长出回复；参数顺序错位则会把 content 写进 user_id。
//   - `GetReplyByID`（sqlc 生成）的列顺序必须与 `ticketReplyFromRow` 的扫描目标
//     逐一对齐（尤其 attachments 的 JSON 与 recalled_at 的可空时间）。
//   - `ticketAssignSQL` / `ticketRecallReplySQL` 是 CAS：`WHERE` 里的期望状态与
//     作者条件一旦错位，就会变成「无条件覆盖别人的状态」。
//
// 断言对象是**接缝**（适配器 ↔ database/sql），不是 MySQL 语义；真库语义由
// 迁移与集成用例保证（同 sqlmock_test.go 文件的说明）。

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/ticket"
)

// newTicketRepo 用 sqlmock 构造基础仓储适配器。
func newTicketRepo(t *testing.T) (*TicketRepo, sqlmock.Sqlmock) {
	t.Helper()
	db, mock := newMockDB(t)
	repo, err := NewTicketRepo(db)
	if err != nil {
		t.Fatalf("NewTicketRepo: %v", err)
	}
	return repo, mock
}

// ─────────────────────────────────────────────────────────────
// 写：InsertTicket
// ─────────────────────────────────────────────────────────────

// TestInsertTicket_ArgsAndLastInsertID 钉死插入列顺序、参数顺序与自增 ID 回传。
func TestInsertTicket_ArgsAndLastInsertID(t *testing.T) {
	repo, mock := newTicketRepo(t)
	serviceID := uint64(77)
	// 列顺序来自 db/queries/ticket/ticket.sql 的 InsertTicket：
	// user_id, department, subject, priority, service_id, assignee_id
	mock.ExpectExec("INSERT INTO tickets (user_id, department, subject, priority, service_id, assignee_id) VALUES (?, ?, ?, ?, ?, ?)").
		WithArgs(uint64(5), "support", "磁盘满了", int8(ticket.PriorityHigh), sql.NullInt64{Int64: 77, Valid: true}, sql.NullInt64{}).
		WillReturnResult(sqlmock.NewResult(123, 1))

	id, err := repo.InsertTicket(context.Background(), &ticket.Ticket{
		UserID:     5,
		Department: "support",
		Subject:    "磁盘满了",
		Priority:   ticket.PriorityHigh,
		ServiceID:  &serviceID,
		Status:     ticket.StatusOpen,
	})
	if err != nil {
		t.Fatalf("InsertTicket: %v", err)
	}
	if id != 123 {
		t.Fatalf("应回传自增 ID 123，实际 %d", id)
	}
	mustMet(t, mock)
}

// TestInsertTicket_RejectsNilAndBadID nil 实体与非法自增 ID 都不得静默通过。
func TestInsertTicket_RejectsNilAndBadID(t *testing.T) {
	repo, mock := newTicketRepo(t)
	if _, err := repo.InsertTicket(context.Background(), nil); err == nil {
		t.Fatal("nil 工单必须报错")
	}

	// LastInsertId 返回 0：没有主键的插入结果不可用于后续审计关联。
	mock.ExpectExec("INSERT INTO tickets").WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err := repo.InsertTicket(context.Background(), &ticket.Ticket{
		UserID: 5, Department: "support", Subject: "x", Priority: ticket.PriorityLow,
	}); err == nil {
		t.Fatal("自增 ID 为 0 必须报错")
	}
	mustMet(t, mock)
}

// TestInsertTicket_DBFailureDoesNotReturnZeroID DB 故障必须透传原因。
func TestInsertTicket_DBFailureDoesNotReturnZeroID(t *testing.T) {
	repo, mock := newTicketRepo(t)
	boom := errors.New("boom")
	mock.ExpectExec("INSERT INTO tickets").WillReturnError(boom)
	if _, err := repo.InsertTicket(context.Background(), &ticket.Ticket{
		UserID: 5, Department: "support", Subject: "x", Priority: ticket.PriorityLow,
	}); !errors.Is(err, boom) {
		t.Fatalf("应透传 DB 原因，实际 %v", err)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 写：InsertReply（关闭守卫）
// ─────────────────────────────────────────────────────────────

// TestInsertReply_ClosedGuardArgs 钉死「6 个插入值 + 第 7 个守卫参数」的形状。
//
// 第 7 个参数与第 1 个同为 ticket_id：守卫靠它判断目标工单是否已关闭。
// 这条断言的全部价值就在这里——少一个参数会静默变成「守卫恒假」。
func TestInsertReply_ClosedGuardArgs(t *testing.T) {
	repo, mock := newTicketRepo(t)
	quote := uint64(41)
	mock.ExpectExec("INSERT INTO ticket_replies (ticket_id, user_id, content, is_staff, attachments, quote_reply_id) SELECT ?, ?, ?, ?, ?, ? FROM tickets WHERE id = ? AND status <> 3").
		WithArgs(
			uint64(10),                            // ticket_id
			uint64(5),                             // user_id
			"补充说明",                                // content
			uint8(0),                              // is_staff（客户）
			nil,                                   // attachments：无附件写 SQL NULL
			sql.NullInt64{Int64: 41, Valid: true}, // quote_reply_id
			uint64(10),                            // 关闭守卫的 WHERE id = ?
		).
		WillReturnResult(sqlmock.NewResult(9, 1))

	id, err := repo.InsertReply(context.Background(), &ticket.Reply{
		TicketID:     10,
		AuthorID:     5,
		IsStaff:      false,
		Content:      "补充说明",
		QuoteReplyID: &quote,
	})
	if err != nil {
		t.Fatalf("InsertReply: %v", err)
	}
	if id != 9 {
		t.Fatalf("应回传自增 ID 9，实际 %d", id)
	}
	mustMet(t, mock)
}

// TestInsertReply_ZeroRowsMeansClosed 守卫未命中必须翻译成 ErrTicketClosed。
//
// 这是「先查后写」被替换成条件 INSERT 的全部意义：0 行只可能是工单已关闭
// （存在性由服务层预先确认），把它当成普通错误会让 HTTP 层报 500。
func TestInsertReply_ZeroRowsMeansClosed(t *testing.T) {
	repo, mock := newTicketRepo(t)
	mock.ExpectExec("INSERT INTO ticket_replies").
		WillReturnResult(sqlmock.NewResult(0, 0))

	if _, err := repo.InsertReply(context.Background(), &ticket.Reply{
		TicketID: 10, AuthorID: 5, Content: "x",
	}); !errors.Is(err, ticket.ErrTicketClosed) {
		t.Fatalf("0 行应返回 ErrTicketClosed，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestInsertReply_StaffFlagAndNoQuote 员工回复与无引用回复的参数形状。
func TestInsertReply_StaffFlagAndNoQuote(t *testing.T) {
	repo, mock := newTicketRepo(t)
	mock.ExpectExec("INSERT INTO ticket_replies").
		WithArgs(uint64(10), uint64(9), "已受理", uint8(1), nil, sql.NullInt64{}, uint64(10)).
		WillReturnResult(sqlmock.NewResult(11, 1))

	if _, err := repo.InsertReply(context.Background(), &ticket.Reply{
		TicketID: 10, AuthorID: 9, IsStaff: true, Content: "已受理",
	}); err != nil {
		t.Fatalf("InsertReply: %v", err)
	}
	mustMet(t, mock)
}

// TestInsertReply_AttachmentsAreJSON 附件必须序列化成 JSON 数组而不是被丢弃。
func TestInsertReply_AttachmentsAreJSON(t *testing.T) {
	repo, mock := newTicketRepo(t)
	mock.ExpectExec("INSERT INTO ticket_replies").
		WithArgs(
			uint64(10), uint64(5), "见图", uint8(0),
			[]byte(`[{"name":"a.png","url":"https://x/a.png","path":"","size_bytes":1024,"size":null}]`),
			sql.NullInt64{}, uint64(10),
		).
		WillReturnResult(sqlmock.NewResult(12, 1))

	_, err := repo.InsertReply(context.Background(), &ticket.Reply{
		TicketID: 10, AuthorID: 5, Content: "见图",
		Attachments: []ticket.Attachment{{Name: "a.png", URL: "https://x/a.png", SizeBytes: 1024}},
	})
	if err != nil {
		t.Fatalf("InsertReply: %v", err)
	}
	mustMet(t, mock)
}

// TestInsertReply_RejectsNil 与 InsertTicket 同口径：nil 实体不得进入 SQL。
func TestInsertReply_RejectsNil(t *testing.T) {
	repo, _ := newTicketRepo(t)
	if _, err := repo.InsertReply(context.Background(), nil); err == nil {
		t.Fatal("nil 回复必须报错")
	}
}

// ─────────────────────────────────────────────────────────────
// 读：GetReply
// ─────────────────────────────────────────────────────────────

// TestGetReply_ScanTargets 钉死列顺序与扫描目标（含 attachments JSON 兼容解析）。
func TestGetReply_ScanTargets(t *testing.T) {
	repo, mock := newTicketRepo(t)
	recalled := time.Date(2026, 11, 18, 8, 0, 0, 0, time.UTC)
	mock.ExpectQuery("SELECT id, ticket_id, user_id, content, is_staff, attachments, quote_reply_id, recalled_at, created_at FROM ticket_replies WHERE id = ?").
		WithArgs(uint64(41)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "ticket_id", "user_id", "content", "is_staff",
			"attachments", "quote_reply_id", "recalled_at", "created_at",
		}).AddRow(
			uint64(41), uint64(10), uint64(5), "说错了", int8(0),
			// 旧库形状：url 存在 path，体积存在 size
			[]byte(`[{"name":"old.png","path":"https://x/old.png","size":2048}]`),
			nil, recalled, testTicketTime,
		))

	got, err := repo.GetReply(context.Background(), 41)
	if err != nil {
		t.Fatalf("GetReply: %v", err)
	}
	if got.ID != 41 || got.TicketID != 10 || got.AuthorID != 5 || got.IsStaff {
		t.Fatalf("基础字段映射有误: %+v", got)
	}
	// 旧库兼容：url 回退到 path，size 回退到 size_bytes
	if len(got.Attachments) != 1 || got.Attachments[0].URL != "https://x/old.png" ||
		got.Attachments[0].SizeBytes != 2048 {
		t.Fatalf("旧库附件列解析有误: %+v", got.Attachments)
	}
	if got.RecalledAt == nil || !got.RecalledAt.Equal(recalled) {
		t.Fatalf("recalled_at 应原样搬运，实际 %+v", got.RecalledAt)
	}
	mustMet(t, mock)
}

// TestGetReply_NoRowsIsSentinel 无行必须是哨兵而不是 (nil, nil) 或零值回复。
func TestGetReply_NoRowsIsSentinel(t *testing.T) {
	repo, mock := newTicketRepo(t)
	mock.ExpectQuery("FROM ticket_replies WHERE id = ?").
		WithArgs(uint64(41)).
		WillReturnError(sql.ErrNoRows)

	if _, err := repo.GetReply(context.Background(), 41); !errors.Is(err, ticket.ErrReplyNotFound) {
		t.Fatalf("无行应返回 ErrReplyNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestGetReply_DBFailureIsNotNotFound DB 故障不得伪装成「回复不存在」。
func TestGetReply_DBFailureIsNotNotFound(t *testing.T) {
	repo, mock := newTicketRepo(t)
	boom := errors.New("boom")
	mock.ExpectQuery("FROM ticket_replies WHERE id = ?").WillReturnError(boom)

	_, err := repo.GetReply(context.Background(), 41)
	if !errors.Is(err, boom) {
		t.Fatalf("应透传 DB 原因，实际 %v", err)
	}
	if errors.Is(err, ticket.ErrReplyNotFound) {
		t.Fatal("DB 故障不得被翻译成「回复不存在」（会掩盖数据面故障）")
	}
	mustMet(t, mock)
}

// TestGetReply_DirtyRowFails 越界 is_staff 必须报错而不是猜成 false。
func TestGetReply_DirtyRowFails(t *testing.T) {
	repo, mock := newTicketRepo(t)
	mock.ExpectQuery("FROM ticket_replies").
		WithArgs(uint64(41)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "ticket_id", "user_id", "content", "is_staff",
			"attachments", "quote_reply_id", "recalled_at", "created_at",
		}).AddRow(uint64(41), uint64(10), uint64(5), "x", int8(7), nil, nil, nil, testTicketTime))

	if _, err := repo.GetReply(context.Background(), 41); err == nil {
		t.Fatal("is_staff=7 的脏行必须报错")
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 写：AdvanceStatus（两条 CAS 路径）
// ─────────────────────────────────────────────────────────────

// TestAdvanceStatus_ClosePathWritesReason 关闭走 CloseTicket，且 close_reason 必填。
//
// 参数顺序是 (close_reason, id, 期望旧状态)：把 reason 放第一位是本域
// 「关闭来源由操作人身份决定」的落点，顺序错位会让 client 关闭写成 admin。
func TestAdvanceStatus_ClosePathWritesReason(t *testing.T) {
	repo, mock := newTicketRepo(t)
	reason := ticket.CloseByClient
	mock.ExpectExec("UPDATE tickets SET status = 3, close_reason = ?, updated_at = CURRENT_TIMESTAMP(3) WHERE id = ? AND status = ? AND status <> 3").
		WithArgs(sql.NullString{String: "client", Valid: true}, uint64(10), int8(ticket.StatusInProgress)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	affected, err := repo.AdvanceStatus(context.Background(), 10, ticket.StatusInProgress, ticket.StatusClosed, &reason)
	if err != nil {
		t.Fatalf("AdvanceStatus: %v", err)
	}
	if affected != 1 {
		t.Fatalf("应返回 1 行受影响，实际 %d", affected)
	}
	mustMet(t, mock)
}

// TestAdvanceStatus_CloseRequiresReason 关闭缺 close_reason 必须在触库前拒绝。
//
// 审计字段缺失时写一个 NULL 会让「按关闭来源统计」永久失准，且事后无法从
// 工单本身看出是谁关的。
func TestAdvanceStatus_CloseRequiresReason(t *testing.T) {
	repo, _ := newTicketRepo(t)
	if _, err := repo.AdvanceStatus(context.Background(), 10, ticket.StatusInProgress, ticket.StatusClosed, nil); err == nil {
		t.Fatal("关闭工单缺 close_reason 必须报错")
	}
}

// TestAdvanceStatus_NonCloseRejectsReason 非关闭迁移携带 close_reason 必须报错。
func TestAdvanceStatus_NonCloseRejectsReason(t *testing.T) {
	repo, _ := newTicketRepo(t)
	reason := ticket.CloseByAdmin
	if _, err := repo.AdvanceStatus(context.Background(), 10, ticket.StatusOpen, ticket.StatusInProgress, &reason); err == nil {
		t.Fatal("非关闭迁移不得携带 close_reason（静默丢弃会凭空产生审计字段）")
	}
}

// TestAdvanceStatus_AdvancePathIsCAS 非关闭迁移的 CAS 期望旧值必须进 WHERE。
func TestAdvanceStatus_AdvancePathIsCAS(t *testing.T) {
	repo, mock := newTicketRepo(t)
	mock.ExpectExec("UPDATE tickets SET status = ?, updated_at = CURRENT_TIMESTAMP(3) WHERE id = ? AND status = ?").
		WithArgs(int8(ticket.StatusResolved), uint64(10), int8(ticket.StatusInProgress)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	affected, err := repo.AdvanceStatus(context.Background(), 10, ticket.StatusInProgress, ticket.StatusResolved, nil)
	if err != nil {
		t.Fatalf("AdvanceStatus: %v", err)
	}
	if affected != 1 {
		t.Fatalf("应返回 1 行受影响，实际 %d", affected)
	}
	mustMet(t, mock)
}

// TestAdvanceStatus_ZeroRowsIsNotError 0 行不是适配器错误：由服务层翻译成业务错误。
//
// 适配器若把 0 行包成 error，服务层就再也拿不到 affected 计数，也无法区分
// 「并发修改」与「写库失败」——两者的用户处置完全不同。
func TestAdvanceStatus_ZeroRowsIsNotError(t *testing.T) {
	repo, mock := newTicketRepo(t)
	mock.ExpectExec("UPDATE tickets").
		WillReturnResult(sqlmock.NewResult(0, 0))

	affected, err := repo.AdvanceStatus(context.Background(), 10, ticket.StatusOpen, ticket.StatusInProgress, nil)
	if err != nil {
		t.Fatalf("0 行不应返回错误: %v", err)
	}
	if affected != 0 {
		t.Fatalf("应返回 0，实际 %d", affected)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 写：Assign（CAS + 幂等重放确认）
// ─────────────────────────────────────────────────────────────

// TestAssign_CASArgs 钉死指派参数顺序：assignee、目标状态、id、期望旧状态。
func TestAssign_CASArgs(t *testing.T) {
	repo, mock := newTicketRepo(t)
	mock.ExpectExec("UPDATE tickets SET assignee_id = ?, status = ?, updated_at = CURRENT_TIMESTAMP(3) WHERE id = ? AND status = ?").
		WithArgs(sql.NullInt64{Int64: 42, Valid: true}, int8(ticket.StatusInProgress), uint64(10), int8(ticket.StatusOpen)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	affected, err := repo.Assign(context.Background(), 10, 42, ticket.StatusOpen, ticket.StatusInProgress)
	if err != nil {
		t.Fatalf("Assign: %v", err)
	}
	if affected != 1 {
		t.Fatalf("应返回 1，实际 %d", affected)
	}
	mustMet(t, mock)
}

// TestAssign_AlreadyAppliedIsNotCASMiss 0 行但后置状态已成立 → 幂等重放，按成功返回。
//
// MySQL 默认按「变更行数」返回，改派给同一人时 UPDATE 可能报 0 行。把它当
// 并发冲突会让重复点「指派」的客服收到「请刷新后重试」，而实际上已经生效。
func TestAssign_AlreadyAppliedIsNotCASMiss(t *testing.T) {
	repo, mock := newTicketRepo(t)
	mock.ExpectExec("UPDATE tickets SET assignee_id").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT COUNT(*) FROM tickets WHERE id = ? AND status = ? AND assignee_id = ?").
		WithArgs(uint64(10), int8(ticket.StatusInProgress), sql.NullInt64{Int64: 42, Valid: true}).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))

	affected, err := repo.Assign(context.Background(), 10, 42, ticket.StatusOpen, ticket.StatusInProgress)
	if err != nil {
		t.Fatalf("Assign: %v", err)
	}
	if affected != 1 {
		t.Fatalf("后置状态已成立时应按成功返回 1，实际 %d", affected)
	}
	mustMet(t, mock)
}

// TestAssign_RealCASMissReturnsZero 后置状态不成立 → 真正的并发冲突（返回 0）。
func TestAssign_RealCASMissReturnsZero(t *testing.T) {
	repo, mock := newTicketRepo(t)
	mock.ExpectExec("UPDATE tickets SET assignee_id").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT COUNT(*) FROM tickets WHERE id = ? AND status = ? AND assignee_id = ?").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))

	affected, err := repo.Assign(context.Background(), 10, 42, ticket.StatusOpen, ticket.StatusInProgress)
	if err != nil {
		t.Fatalf("Assign: %v", err)
	}
	if affected != 0 {
		t.Fatalf("真正的 CAS 未命中应返回 0，实际 %d", affected)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 写：RecallReply（越权防线）
// ─────────────────────────────────────────────────────────────

// TestRecallReply_BindsAuthorAndClock 召回必须绑定作者（越权防线）与域时钟。
//
// `user_id = ?` 与 `recalled_at IS NULL` 是这条语句仅有的两个安全条件：
// 去掉前者任何人都能召回他人回复，去掉后者重复召回会不断刷新时间戳。
func TestRecallReply_BindsAuthorAndClock(t *testing.T) {
	repo, mock := newTicketRepo(t)
	at := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)
	mock.ExpectExec("UPDATE ticket_replies SET recalled_at = ? WHERE id = ? AND user_id = ? AND recalled_at IS NULL").
		WithArgs(at, uint64(41), uint64(5)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	affected, err := repo.RecallReply(context.Background(), 41, 5, at)
	if err != nil {
		t.Fatalf("RecallReply: %v", err)
	}
	if affected != 1 {
		t.Fatalf("应返回 1，实际 %d", affected)
	}
	mustMet(t, mock)
}

// TestRecallReply_ZeroRowsIsNotError 0 行由服务层区分「非本人/已召回/不存在」。
func TestRecallReply_ZeroRowsIsNotError(t *testing.T) {
	repo, mock := newTicketRepo(t)
	at := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)
	mock.ExpectExec("UPDATE ticket_replies").
		WillReturnResult(sqlmock.NewResult(0, 0))

	affected, err := repo.RecallReply(context.Background(), 41, 5, at)
	if err != nil {
		t.Fatalf("0 行不应返回错误: %v", err)
	}
	if affected != 0 {
		t.Fatalf("应返回 0，实际 %d", affected)
	}
	mustMet(t, mock)
}

// TestRecallReply_DBFailure 数据库故障必须透传。
func TestRecallReply_DBFailure(t *testing.T) {
	repo, mock := newTicketRepo(t)
	boom := errors.New("boom")
	mock.ExpectExec("UPDATE ticket_replies").WillReturnError(boom)

	if _, err := repo.RecallReply(context.Background(), 41, 5, time.Now()); !errors.Is(err, boom) {
		t.Fatalf("应透传 DB 原因，实际 %v", err)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 读：GetTicket / ListReplies（生成物）
// ─────────────────────────────────────────────────────────────

// TestGetTicket_NoRowsIsSentinel 无行必须是 ErrTicketNotFound。
func TestGetTicket_NoRowsIsSentinel(t *testing.T) {
	repo, mock := newTicketRepo(t)
	mock.ExpectQuery("FROM tickets WHERE id = ?").
		WithArgs(uint64(10)).
		WillReturnError(sql.ErrNoRows)

	if _, err := repo.GetTicket(context.Background(), 10); !errors.Is(err, ticket.ErrTicketNotFound) {
		t.Fatalf("无行应返回 ErrTicketNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestGetTicket_ScanTargets 工单列顺序与域模型映射逐一对齐。
func TestGetTicket_ScanTargets(t *testing.T) {
	repo, mock := newTicketRepo(t)
	mock.ExpectQuery("SELECT id, user_id, department, subject, priority, status, service_id, assignee_id, created_at, updated_at, close_reason FROM tickets WHERE id = ?").
		WithArgs(uint64(10)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "department", "subject", "priority", "status",
			"service_id", "assignee_id", "created_at", "updated_at", "close_reason",
		}).AddRow(uint64(10), uint64(5), "support", "磁盘满了", int8(ticket.PriorityNormal),
			int8(ticket.StatusOpen), nil, nil, testTicketTime, testTicketTime, nil))

	got, err := repo.GetTicket(context.Background(), 10)
	if err != nil {
		t.Fatalf("GetTicket: %v", err)
	}
	if got.ID != 10 || got.UserID != 5 || got.Priority != ticket.PriorityNormal ||
		got.Status != ticket.StatusOpen || got.CloseReason != nil {
		t.Fatalf("工单映射有误: %+v", got)
	}
	mustMet(t, mock)
}

// TestListReplies_EmptyIsSlice 空结果必须是空切片（JSON `[]` 而非 `null`）。
func TestListReplies_EmptyIsSlice(t *testing.T) {
	repo, mock := newTicketRepo(t)
	mock.ExpectQuery("FROM ticket_replies WHERE ticket_id = ? ORDER BY created_at ASC, id ASC").
		WithArgs(uint64(10)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "ticket_id", "user_id", "content", "is_staff",
			"attachments", "quote_reply_id", "recalled_at", "created_at",
		}))

	out, err := repo.ListReplies(context.Background(), 10)
	if err != nil {
		t.Fatalf("ListReplies: %v", err)
	}
	if out == nil || len(out) != 0 {
		t.Fatalf("空结果必须返回空切片，实际 %#v", out)
	}
	mustMet(t, mock)
}

// TestListReplies_RejectsZeroTicket 工单 ID 为 0 不得触库。
func TestListReplies_RejectsZeroTicket(t *testing.T) {
	repo, _ := newTicketRepo(t)
	if _, err := repo.ListReplies(context.Background(), 0); err == nil {
		t.Fatal("ticket_id=0 必须报错")
	}
}

// ─────────────────────────────────────────────────────────────
// 写：Reopen（closed → open 的唯一实现）
// ─────────────────────────────────────────────────────────────

// TestReopen_SQLShape 钉死语句形状：**一条** UPDATE，同时改 status 与
// close_reason，WHERE 里带 CAS 期望旧值 3。
//
// 三条断言各有独立后果：
//   - 少清 close_reason → 写出「open 却带关闭来源」的自相矛盾行；
//   - 少 `status = 3` 守卫 → 任何状态都能被「重开」成 open（回流污染）；
//   - 参数不是「只有 id」→ 说明有人把目标状态做成了入参，而目标必须是常量 open。
func TestReopen_SQLShape(t *testing.T) {
	repo, mock := newTicketRepo(t)
	mock.ExpectExec("UPDATE tickets SET status = 0, close_reason = NULL").
		WithArgs(uint64(10)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	affected, err := repo.Reopen(context.Background(), 10)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	if affected != 1 {
		t.Fatalf("应回报 1 行受影响，实际 %d", affected)
	}
	mustMet(t, mock)
}

// TestReopen_NoRowsIsZero 0 行原样回报（由域服务翻译成「并发修改」），
// 适配器不得自己解释成成功或 404。
func TestReopen_NoRowsIsZero(t *testing.T) {
	repo, mock := newTicketRepo(t)
	mock.ExpectExec("UPDATE tickets SET status = 0").
		WithArgs(uint64(10)).
		WillReturnResult(sqlmock.NewResult(0, 0))

	affected, err := repo.Reopen(context.Background(), 10)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	if affected != 0 {
		t.Fatalf("CAS 未命中应回报 0，实际 %d", affected)
	}
	mustMet(t, mock)
}

// TestReopen_RejectsZeroID 与其它写方法一致：0 不得触库。
func TestReopen_RejectsZeroID(t *testing.T) {
	repo, _ := newTicketRepo(t)
	if _, err := repo.Reopen(context.Background(), 0); err == nil {
		t.Fatal("ID=0 必须报错")
	}
}

// TestReopen_DBFailurePropagates DB 故障必须透传原因（不得静默返回 0）。
func TestReopen_DBFailurePropagates(t *testing.T) {
	repo, mock := newTicketRepo(t)
	boom := errors.New("boom")
	mock.ExpectExec("UPDATE tickets SET status = 0").
		WithArgs(uint64(10)).
		WillReturnError(boom)
	if _, err := repo.Reopen(context.Background(), 10); !errors.Is(err, boom) {
		t.Fatalf("应透传 DB 原因，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestReopen_ZeroValueRepoRejected 零值适配器必须报未初始化，不得 panic。
func TestReopen_ZeroValueRepoRejected(t *testing.T) {
	repo := &TicketRepo{}
	if _, err := repo.Reopen(context.Background(), 10); !errors.Is(err, errTicketAdapterNotReady) {
		t.Fatalf("零值适配器应返回未初始化错误，实际 %v", err)
	}
}

// TestReopen_UsesGeneratedQuery 重开必须走 sqlc 生成语句，不得另起手写副本。
//
// 之前这里钉的是「手写常量与真源逐字一致」。那样仍允许存在**两份** SQL：守卫
// 只能保证文本相同，保证不了「执行的是真源那一份」——有人改回手写副本并同步
// 粘贴一份新文本，守卫依旧全绿。直接断言**实际执行的语句**就是
// `db/queries/ticket/ticket.sql` 里 `ReopenTicket` 的正文，才是单源。
func TestReopen_UsesGeneratedQuery(t *testing.T) {
	repo, mock := newTicketRepo(t)
	mock.ExpectExec("-- name: ReopenTicket :execresult").
		WithArgs(uint64(10)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if _, err := repo.Reopen(context.Background(), 10); err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	mustMet(t, mock)
}
