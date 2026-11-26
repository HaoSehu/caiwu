package adapter

// 工单剩余端点适配器的 sqlmock 单测。
//
// 覆盖 `internal/ticket/client_extra.go` 声明的三个消费方能力：
// ReplyPager / TicketPeopleReader / TicketSummaryReader（ReplyFetcher 由
// 嵌入的 TicketRepo.GetReply 提供，已由 ticket_test.go 覆盖）。
//
// 每个方法至少覆盖：成功（钉死 SQL 片段 + 参数顺序 + 扫描目标）、无行/空结果、
// 数据库故障（不得返回零值）、零值适配器与非法入参。
//
// 复用 sqlmock_test.go 的 `newMockDB`（fragmentMatcher：空白归一后子串匹配，
// 既钉死列清单与占位符顺序，又不被缩进差异打碎）。

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/ticket"
)

// testTicketTime 是固定的行时间戳（断言时间原样搬运，不依赖机器时钟）。
var testTicketTime = time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)

// newTicketExtraRepo 用 sqlmock 构造适配器。
func newTicketExtraRepo(t *testing.T) (*TicketExtraRepo, sqlmock.Sqlmock) {
	t.Helper()
	db, mock := newMockDB(t)
	repo, err := NewTicketExtraRepo(db)
	if err != nil {
		t.Fatalf("NewTicketExtraRepo: %v", err)
	}
	return repo, mock
}

func TestNewTicketExtraRepo_RejectsNilDB(t *testing.T) {
	if _, err := NewTicketExtraRepo(nil); err == nil {
		t.Fatal("nil DB 必须拒绝构造")
	}
}

func TestTicketExtraRepo_ZeroValue(t *testing.T) {
	var zero TicketExtraRepo
	ctx := context.Background()
	if _, _, err := zero.ListRepliesPage(ctx, 1, 10, 0); !errors.Is(err, errTicketExtraRepoNotReady) {
		t.Errorf("ListRepliesPage err = %v，期望 errTicketExtraRepoNotReady", err)
	}
	if _, err := zero.GetMemberBrief(ctx, 1); !errors.Is(err, errTicketExtraRepoNotReady) {
		t.Errorf("GetMemberBrief err = %v，期望 errTicketExtraRepoNotReady", err)
	}
	if _, err := zero.GetStaffBrief(ctx, 1); !errors.Is(err, errTicketExtraRepoNotReady) {
		t.Errorf("GetStaffBrief err = %v，期望 errTicketExtraRepoNotReady", err)
	}
	if _, err := zero.TicketSummary(ctx); !errors.Is(err, errTicketExtraRepoNotReady) {
		t.Errorf("TicketSummary err = %v，期望 errTicketExtraRepoNotReady", err)
	}
}

// ── ListRepliesPage ─────────────────────────────────────────────────

func TestListRepliesPage_Success(t *testing.T) {
	repo, mock := newTicketExtraRepo(t)
	mock.ExpectQuery("SELECT COUNT(*) FROM ticket_replies WHERE ticket_id = ?").
		WithArgs(uint64(10)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
	// 列顺序与扫描目标逐一对齐（name/url/size_bytes 走附件 JSON 的兼容解析）。
	mock.ExpectQuery("FROM ticket_replies WHERE ticket_id = ? ORDER BY created_at ASC, id ASC LIMIT ? OFFSET ?").
		WithArgs(uint64(10), int32(20), int32(40)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "ticket_id", "user_id", "content", "is_staff",
			"attachments", "quote_reply_id", "recalled_at", "created_at",
		}).
			AddRow(uint64(1), uint64(10), uint64(5), "补充", int8(0),
				[]byte(`[{"name":"a.png","url":"https://x/a.png","size_bytes":1024}]`), nil, nil, testTicketTime).
			AddRow(uint64(2), uint64(10), uint64(9), "已受理", int8(1), nil, uint64(1), nil, testTicketTime))

	out, total, err := repo.ListRepliesPage(context.Background(), 10, 20, 40)
	if err != nil {
		t.Fatalf("ListRepliesPage: %v", err)
	}
	if total != 2 || len(out) != 2 {
		t.Fatalf("total=%d len=%d，期望 2/2", total, len(out))
	}
	if out[0].AuthorID != 5 || out[0].IsStaff || len(out[0].Attachments) != 1 ||
		out[0].Attachments[0].SizeBytes != 1024 {
		t.Fatalf("第 1 行的扫描/转换有误: %+v", out[0])
	}
	if !out[1].IsStaff || out[1].QuoteReplyID == nil || *out[1].QuoteReplyID != 1 {
		t.Fatalf("第 2 行的扫描/转换有误: %+v", out[1])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestListRepliesPage_EmptyReturnsSlice(t *testing.T) {
	repo, mock := newTicketExtraRepo(t)
	mock.ExpectQuery("SELECT COUNT(*) FROM ticket_replies").
		WithArgs(uint64(10)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))

	out, total, err := repo.ListRepliesPage(context.Background(), 10, 20, 0)
	if err != nil {
		t.Fatalf("ListRepliesPage: %v", err)
	}
	if total != 0 || out == nil || len(out) != 0 {
		t.Fatalf("空结果必须返回空切片而不是 nil，实际 total=%d out=%v", total, out)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestListRepliesPage_ArgsValidated(t *testing.T) {
	repo, _ := newTicketExtraRepo(t)
	ctx := context.Background()
	cases := []struct {
		name   string
		id     uint64
		limit  int32
		offset int32
	}{
		{"工单 ID 为 0", 0, 10, 0},
		{"limit 为 0", 1, 0, 0},
		{"limit 为负", 1, -1, 0},
		{"offset 为负", 1, 10, -1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, _, err := repo.ListRepliesPage(ctx, c.id, c.limit, c.offset); err == nil {
				t.Fatal("非法分页参数必须报错（不能把负数交给 SQL）")
			}
		})
	}
}

func TestListRepliesPage_DBFailures(t *testing.T) {
	repo, mock := newTicketExtraRepo(t)
	boom := errors.New("boom")
	mock.ExpectQuery("SELECT COUNT(*) FROM ticket_replies").WillReturnError(boom)
	if _, _, err := repo.ListRepliesPage(context.Background(), 10, 20, 0); !errors.Is(err, boom) {
		t.Fatalf("计数失败应透传原因，实际 %v", err)
	}

	repo2, mock2 := newTicketExtraRepo(t)
	mock2.ExpectQuery("SELECT COUNT(*) FROM ticket_replies").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock2.ExpectQuery("FROM ticket_replies").WillReturnError(boom)
	if _, _, err := repo2.ListRepliesPage(context.Background(), 10, 20, 0); !errors.Is(err, boom) {
		t.Fatalf("查询失败应透传原因，实际 %v", err)
	}
}

// ── GetMemberBrief / GetStaffBrief ─────────────────────────────────

func TestGetMemberBrief_Success(t *testing.T) {
	repo, mock := newTicketExtraRepo(t)
	mock.ExpectQuery("FROM identity_users WHERE id = ? AND deleted_at IS NULL").
		WithArgs(uint64(5)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "account", "display_name", "phone_masked", "customer_type"}).
			AddRow(uint64(5), "u5", "会员五", "138****0000", "personal"))

	brief, err := repo.GetMemberBrief(context.Background(), 5)
	if err != nil {
		t.Fatalf("GetMemberBrief: %v", err)
	}
	if brief == nil || brief.ID != 5 || brief.Account != "u5" || brief.CustomerType != "personal" {
		t.Fatalf("会员摘要映射有误: %+v", brief)
	}
	if brief.PhoneMasked == nil || *brief.PhoneMasked != "138****0000" {
		t.Fatalf("phone_masked 应原样搬运: %+v", brief.PhoneMasked)
	}
}

// TestGetMemberBrief_AccountIsMasked **PII 红线**：`identity_users.account` 是
// 「手机号 / 邮箱 / 用户名」三合一，手机号与邮箱形态必须在适配器内脱敏，
// 否则工单详情响应里会出现完整联系方式。
func TestGetMemberBrief_AccountIsMasked(t *testing.T) {
	cases := []struct {
		name    string
		account string
		want    string
	}{
		{"手机号形态必须脱敏", "13800001234", "138****1234"},
		{"邮箱形态必须脱敏", "alice@example.com", "al***@example.com"},
		{"已脱敏邮箱保持幂等", "al***@example.com", "al***@example.com"},
		{"已脱敏手机保持幂等", "138****1234", "138****1234"},
		{"用户名形态保持原样", "corp_ops", "corp_ops"},
		{"短数字用户名不打码", "12345", "12345"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo, mock := newTicketExtraRepo(t)
			mock.ExpectQuery("FROM identity_users").WithArgs(uint64(5)).
				WillReturnRows(sqlmock.NewRows(
					[]string{"id", "account", "display_name", "phone_masked", "customer_type"}).
					AddRow(uint64(5), c.account, "会员五", nil, "personal"))
			brief, err := repo.GetMemberBrief(context.Background(), 5)
			if err != nil || brief == nil {
				t.Fatalf("GetMemberBrief 失败: (%+v, %v)", brief, err)
			}
			if brief.Account != c.want {
				t.Fatalf("account 脱敏后应为 %q，实际 %q", c.want, brief.Account)
			}
		})
	}
}

// TestGetMemberBrief_ChattyPhoneMasked 库里的 phone_masked 被写成完整号码时，
// 适配器必须再过一次脱敏（与 sms 域同一处理）。
func TestGetMemberBrief_ChattyPhoneMasked(t *testing.T) {
	repo, mock := newTicketExtraRepo(t)
	mock.ExpectQuery("FROM identity_users").WithArgs(uint64(5)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "account", "display_name", "phone_masked", "customer_type"}).
			AddRow(uint64(5), "u5", "会员五", "13800001234", "personal"))
	brief, err := repo.GetMemberBrief(context.Background(), 5)
	if err != nil || brief == nil || brief.PhoneMasked == nil {
		t.Fatalf("GetMemberBrief 失败: (%+v, %v)", brief, err)
	}
	if *brief.PhoneMasked != "138****1234" {
		t.Fatalf("脏的 phone_masked 必须再次脱敏，实际 %q", *brief.PhoneMasked)
	}
}

func TestGetMemberBrief_NullPhoneAndNoRows(t *testing.T) {
	repo, mock := newTicketExtraRepo(t)
	mock.ExpectQuery("FROM identity_users").WithArgs(uint64(5)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "account", "display_name", "phone_masked", "customer_type"}).
			AddRow(uint64(5), "u5", "", nil, "enterprise"))
	brief, err := repo.GetMemberBrief(context.Background(), 5)
	if err != nil {
		t.Fatalf("GetMemberBrief: %v", err)
	}
	if brief.PhoneMasked != nil {
		t.Fatalf("phone_masked 为 NULL 时应保持 nil，实际 %v", *brief.PhoneMasked)
	}

	// 软删/不存在 → (nil, nil)，由 handler 省略 user 对象
	mock.ExpectQuery("FROM identity_users").WithArgs(uint64(6)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "account", "display_name", "phone_masked", "customer_type"}))
	gone, err := repo.GetMemberBrief(context.Background(), 6)
	if err != nil || gone != nil {
		t.Fatalf("不存在的会员应返回 (nil, nil)，实际 (%+v, %v)", gone, err)
	}
}

func TestGetMemberBrief_DBFailure(t *testing.T) {
	repo, mock := newTicketExtraRepo(t)
	boom := errors.New("boom")
	mock.ExpectQuery("FROM identity_users").WillReturnError(boom)
	if _, err := repo.GetMemberBrief(context.Background(), 5); !errors.Is(err, boom) {
		t.Fatalf("DB 故障应透传原因（不得返回 nil 摘要），实际 %v", err)
	}
}

func TestGetStaffBrief_SuccessAndFallbackName(t *testing.T) {
	repo, mock := newTicketExtraRepo(t)
	mock.ExpectQuery("FROM identity_admin_users WHERE id = ?").
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "username", "nickname"}).
			AddRow(uint64(42), "alice", "客服甲"))
	brief, err := repo.GetStaffBrief(context.Background(), 42)
	if err != nil || brief == nil || brief.DisplayName != "客服甲" {
		t.Fatalf("应优先使用 nickname，实际 (%+v, %v)", brief, err)
	}

	// nickname 为 NULL 时回退 username（admin_users.nickname 可空）
	mock.ExpectQuery("FROM identity_admin_users").WithArgs(uint64(43)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "username", "nickname"}).
			AddRow(uint64(43), "bob", nil))
	brief, err = repo.GetStaffBrief(context.Background(), 43)
	if err != nil || brief == nil || brief.DisplayName != "bob" {
		t.Fatalf("nickname 为空时应回退 username，实际 (%+v, %v)", brief, err)
	}
}

func TestGetStaffBrief_NoRowsAndFailure(t *testing.T) {
	repo, mock := newTicketExtraRepo(t)
	mock.ExpectQuery("FROM identity_admin_users").
		WillReturnRows(sqlmock.NewRows([]string{"id", "username", "nickname"}))
	gone, err := repo.GetStaffBrief(context.Background(), 42)
	if err != nil || gone != nil {
		t.Fatalf("不存在的客服应返回 (nil, nil)，实际 (%+v, %v)", gone, err)
	}

	boom := errors.New("boom")
	mock.ExpectQuery("FROM identity_admin_users").WillReturnError(boom)
	if _, err := repo.GetStaffBrief(context.Background(), 42); !errors.Is(err, boom) {
		t.Fatalf("DB 故障应透传原因，实际 %v", err)
	}
}

// ── TicketSummary ──────────────────────────────────────────────────

func TestTicketSummary_Success(t *testing.T) {
	repo, mock := newTicketExtraRepo(t)
	// COUNT(CASE …) 返回 BIGINT；五个扫描目标顺序必须与 SELECT 一致。
	mock.ExpectQuery("COUNT(CASE WHEN status = 0 THEN 1 END)").
		WillReturnRows(sqlmock.NewRows([]string{"open", "in_progress", "resolved", "closed", "unassigned"}).
			AddRow(int64(3), int64(2), int64(1), int64(9), int64(4)))
	// 三个补充计数（client_reply / closed_today / total）走另一条手写 SQL。
	mock.ExpectQuery("AS client_reply").
		WillReturnRows(sqlmock.NewRows([]string{"client_reply", "closed_today", "total"}).
			AddRow(int64(5), int64(7), int64(20)))

	got, err := repo.TicketSummary(context.Background())
	if err != nil {
		t.Fatalf("TicketSummary: %v", err)
	}
	want := ticket.TicketSummary{
		Open: 3, InProgress: 2, Resolved: 1, Closed: 9, Unassigned: 4,
		ClientReply: 5, ClosedToday: 7, Total: 20,
	}
	if got != want {
		t.Fatalf("统计映射有误: %+v，期望 %+v", got, want)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestTicketSummary_Failure(t *testing.T) {
	repo, mock := newTicketExtraRepo(t)
	boom := errors.New("boom")
	mock.ExpectQuery("FROM tickets").WillReturnError(boom)
	if _, err := repo.TicketSummary(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("DB 故障应透传原因（不得返回零值统计），实际 %v", err)
	}
}

// ── SQL 形状（审计要求：列清单与过滤条件必须有回归钉死）────────────────

// TestTicketExtraSQLShapes 钉死**跨域只读投影**的两条手写语句。
//
// 本域自己的三条查询（CountRepliesByTicket / ListRepliesByTicketPage /
// GetTicketSummary）已登记进 `db/queries/ticket/ticket.sql` 并由 sqlc 生成，
// 它们的形状由 SQL 文件本身保证（生成物与 SQL 不会漂移，`sqlc generate` 一跑
// 就对齐）。这里只剩会员/客服摘要两条手写语句需要回归——它们读 identity 域的
// 表，按域隔离规则不登记进 `db/queries/ticket/`。
func TestTicketExtraSQLShapes(t *testing.T) {
	// 会员摘要必须过滤软删行（与 GetUserByID 同口径）。
	if !strings.Contains(ticketMemberBriefSQL, "deleted_at IS NULL") {
		t.Fatalf("会员摘要未过滤软删行: %s", ticketMemberBriefSQL)
	}
	// PII：只允许出现 phone_masked，**不得**出现 phone / email 明文列。
	for _, forbidden := range []string{" phone,", " email,", " email\n", " phone\n"} {
		if strings.Contains(ticketMemberBriefSQL, forbidden) {
			t.Fatalf("会员摘要不得读取完整手机号/邮箱（PII 红线），语句: %s", ticketMemberBriefSQL)
		}
	}
	if !strings.Contains(ticketMemberBriefSQL, "phone_masked") {
		t.Fatalf("会员摘要必须读 phone_masked: %s", ticketMemberBriefSQL)
	}
	// 客服摘要按 id 定点读，不按 status 过滤（被禁用的客服仍要能显示）。
	if !strings.Contains(ticketStaffBriefSQL, "WHERE id = ?") {
		t.Fatalf("客服摘要必须按 id 定点读: %s", ticketStaffBriefSQL)
	}
	if strings.Contains(ticketStaffBriefSQL, "status") {
		t.Fatalf("客服摘要不得按 status 过滤（被禁用的 assignee 仍需展示）: %s", ticketStaffBriefSQL)
	}
}

// 断言编译期契约仍然成立（接口被改名时这里先失败）。
var (
	_ ticket.ReplyPager          = (*TicketExtraRepo)(nil)
	_ ticket.ReplyFetcher        = (*TicketExtraRepo)(nil)
	_ ticket.TicketPeopleReader  = (*TicketExtraRepo)(nil)
	_ ticket.TicketSummaryReader = (*TicketExtraRepo)(nil)
	_                            = sql.ErrNoRows
)
