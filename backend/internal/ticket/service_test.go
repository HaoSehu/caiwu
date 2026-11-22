package ticket

// 工单域单测。
//
// 覆盖重心是**拒绝路径**：状态机非法迁移、越权访问、关闭后回复、系统身份
// 冒名、附件与正文越界。这些路径正是旧系统「工单关不掉 / 越权能看到他人工单」
// 这类事故的入口，且都不需要数据库就能构造——用真库测要造大量前置数据，
// 结果通常只剩 happy path 被覆盖。
//
// 内存替身刻意实现为「CAS 语义」：条件不满足返回 0 行、InsertReply 遇到已
// 关闭返回 ErrTicketClosed，与 Repository 契约一致。若替身比真实适配器宽松，
// 测出来的保证就是假的。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// 固定时钟：断言时间相关行为时不依赖机器时间。
var testNow = time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)

func testClock() time.Time { return testNow }

// memRepo 是 Repository 的内存替身（CAS 语义）。
type memRepo struct {
	tickets map[uint64]*Ticket
	replies map[uint64]*Reply
	nextTID uint64
	nextRID uint64

	// 注入故障
	insertTicketErr error
	insertReplyErr  error
	getTicketErr    error
	getReplyErr     error
	advanceErr      error
	assignErr       error
	recallErr       error
	// reopenErr 注入重开失败
	reopenErr error
	// reopenCalls 记录 Reopen 的调用次数（断言「未关闭不写库」）
	reopenCalls int
	// forceCASMiss 让 CAS 操作返回 0 行，模拟并发修改
	forceCASMiss bool
	// advanceCalls 记录 AdvanceStatus 调用，用于断言「员工回复推进状态」
	advanceCalls []struct {
		from Status
		to   Status
	}
}

func newMemRepo(tickets ...*Ticket) *memRepo {
	m := &memRepo{tickets: map[uint64]*Ticket{}, replies: map[uint64]*Reply{}}
	for _, t := range tickets {
		m.tickets[t.ID] = t
		if t.ID > m.nextTID {
			m.nextTID = t.ID
		}
	}
	return m
}

func (m *memRepo) InsertTicket(_ context.Context, t *Ticket) (uint64, error) {
	if m.insertTicketErr != nil {
		return 0, m.insertTicketErr
	}
	m.nextTID++
	cp := *t
	cp.ID = m.nextTID
	m.tickets[cp.ID] = &cp
	return cp.ID, nil
}

func (m *memRepo) GetTicket(_ context.Context, id uint64) (*Ticket, error) {
	if m.getTicketErr != nil {
		return nil, m.getTicketErr
	}
	t, ok := m.tickets[id]
	if !ok {
		return nil, ErrTicketNotFound
	}
	cp := *t
	return &cp, nil
}

func (m *memRepo) InsertReply(_ context.Context, r *Reply) (uint64, error) {
	if m.insertReplyErr != nil {
		return 0, m.insertReplyErr
	}
	t, ok := m.tickets[r.TicketID]
	if !ok {
		return 0, ErrTicketNotFound
	}
	if !t.Status.CanReply() {
		return 0, ErrTicketClosed
	}
	m.nextRID++
	cp := *r
	cp.ID = m.nextRID
	m.replies[cp.ID] = &cp
	return cp.ID, nil
}

func (m *memRepo) GetReply(_ context.Context, id uint64) (*Reply, error) {
	if m.getReplyErr != nil {
		return nil, m.getReplyErr
	}
	r, ok := m.replies[id]
	if !ok {
		return nil, ErrReplyNotFound
	}
	cp := *r
	return &cp, nil
}

func (m *memRepo) AdvanceStatus(_ context.Context, id uint64, from, to Status, reason *CloseReason) (int64, error) {
	if m.advanceErr != nil {
		return 0, m.advanceErr
	}
	if m.forceCASMiss {
		return 0, nil
	}
	t, ok := m.tickets[id]
	if !ok || t.Status != from {
		return 0, nil
	}
	t.Status = to
	t.CloseReason = reason
	m.advanceCalls = append(m.advanceCalls, struct {
		from Status
		to   Status
	}{from, to})
	return 1, nil
}

func (m *memRepo) Assign(_ context.Context, id, assigneeID uint64, from, to Status) (int64, error) {
	if m.assignErr != nil {
		return 0, m.assignErr
	}
	if m.forceCASMiss {
		return 0, nil
	}
	t, ok := m.tickets[id]
	if !ok || t.Status != from {
		return 0, nil
	}
	t.AssigneeID = &assigneeID
	t.Status = to
	return 1, nil
}

func (m *memRepo) RecallReply(_ context.Context, replyID, authorID uint64, at time.Time) (int64, error) {
	if m.recallErr != nil {
		return 0, m.recallErr
	}
	if m.forceCASMiss {
		return 0, nil
	}
	r, ok := m.replies[replyID]
	if !ok || r.AuthorID != authorID || r.RecalledAt != nil {
		return 0, nil
	}
	ts := at
	r.RecalledAt = &ts
	return 1, nil
}

// Reopen 实现 closed → open 的 CAS 语义，与真实适配器契约一致：
// 只有当前状态是 closed 才生效，且**必须同时清空 close_reason**
// （否则 `Ticket.Validate` 会拒绝这张工单，测出来的保证就是假的）。
func (m *memRepo) Reopen(_ context.Context, id uint64) (int64, error) {
	if m.reopenErr != nil {
		return 0, m.reopenErr
	}
	if m.forceCASMiss {
		return 0, nil
	}
	t, ok := m.tickets[id]
	if !ok || t.Status != StatusClosed {
		return 0, nil
	}
	t.Status = StatusOpen
	t.CloseReason = nil
	m.reopenCalls++
	return 1, nil
}

// mustService 构造被测服务，失败直接终止用例。
func mustService(t *testing.T, repo Repository) *Service {
	t.Helper()
	svc, err := New(repo, testClock)
	if err != nil {
		t.Fatalf("构造 Service 失败: %v", err)
	}
	return svc
}

// wantCode 断言错误携带期望的业务错误码。
func wantCode(t *testing.T, err error, code errs.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("应返回错误 %s，实际 nil", code)
	}
	e := errs.As(err)
	if e == nil {
		t.Fatalf("应返回 *errs.Error(%s)，实际 %T: %v", code, err, err)
	}
	if e.Code != code {
		t.Fatalf("错误码应为 %s，实际 %s（%v）", code, e.Code, err)
	}
}

// existingTicket 构造一张既有工单。
func existingTicket(id, userID uint64, status Status) *Ticket {
	return &Ticket{
		ID:         id,
		UserID:     userID,
		Department: DefaultDepartment,
		Subject:    "服务器无法启动",
		Priority:   PriorityNormal,
		Status:     status,
		CreatedAt:  testNow,
		UpdatedAt:  testNow,
	}
}

func clientActor(id uint64) Actor { return Actor{Role: RoleClient, ID: id} }
func staffActor(id uint64) Actor  { return Actor{Role: RoleStaff, ID: id} }
func systemActor() Actor          { return Actor{Role: RoleSystem} }

// ── 构造器 fail-closed ─────────────────────────────────────────────

func TestNew_FailClosed(t *testing.T) {
	if _, err := New(nil, testClock); err == nil {
		t.Fatal("repo 为 nil 时必须拒绝构造")
	} else {
		wantCode(t, err, errs.CodePLTInternal)
	}
	if _, err := New(newMemRepo(), nil); err == nil {
		t.Fatal("clock 为 nil 时必须拒绝构造")
	} else {
		wantCode(t, err, errs.CodePLTInternal)
	}
	if _, err := New(nil, nil); err == nil {
		t.Fatal("两个依赖都为 nil 时必须拒绝构造")
	}
}

func TestZeroService_RejectedEverywhere(t *testing.T) {
	var zero Service
	if _, err := zero.Create(context.Background(), clientActor(1), CreateInput{UserID: 1, Subject: "x"}); err == nil {
		t.Fatal("零值 Service 的 Create 必须报错而不是 panic")
	} else {
		wantCode(t, err, errs.CodePLTInternal)
	}
	if _, err := zero.Reply(context.Background(), clientActor(1), 1, ReplyInput{Content: "x"}); err == nil {
		t.Fatal("零值 Service 的 Reply 必须报错")
	} else {
		wantCode(t, err, errs.CodePLTInternal)
	}
	if err := zero.Transition(context.Background(), staffActor(9), 1, StatusClosed); err == nil {
		t.Fatal("零值 Service 的 Transition 必须报错")
	} else {
		wantCode(t, err, errs.CodePLTInternal)
	}
	if _, err := zero.AutoClose(context.Background(), 1); err == nil {
		t.Fatal("零值 Service 的 AutoClose 必须报错")
	} else {
		wantCode(t, err, errs.CodePLTInternal)
	}
	if err := zero.Assign(context.Background(), staffActor(9), 1, 2); err == nil {
		t.Fatal("零值 Service 的 Assign 必须报错")
	} else {
		wantCode(t, err, errs.CodePLTInternal)
	}
	if err := zero.RecallReply(context.Background(), staffActor(9), 1); err == nil {
		t.Fatal("零值 Service 的 RecallReply 必须报错")
	} else {
		wantCode(t, err, errs.CodePLTInternal)
	}
	if err := zero.Reopen(context.Background(), staffActor(9), 1); err == nil {
		t.Fatal("零值 Service 的 Reopen 必须报错")
	} else {
		wantCode(t, err, errs.CodePLTInternal)
	}
}

// ── 状态机 ────────────────────────────────────────────────────────

func TestStatusMachine_ForwardOnly(t *testing.T) {
	cases := []struct {
		from, to Status
		ok       bool
	}{
		{StatusOpen, StatusInProgress, true},
		{StatusOpen, StatusResolved, false}, // 跨步：解决时长统计会失去意义
		{StatusOpen, StatusClosed, true},    // 直接关闭允许
		{StatusInProgress, StatusResolved, true},
		{StatusInProgress, StatusClosed, true},
		{StatusResolved, StatusClosed, true},
		{StatusClosed, StatusOpen, false}, // 回流
		{StatusClosed, StatusInProgress, false},
		{StatusClosed, StatusResolved, false},
		{StatusInProgress, StatusOpen, false}, // 回退
		{StatusResolved, StatusInProgress, false},
		{StatusOpen, StatusOpen, false}, // 原地不动不是迁移
	}
	for _, c := range cases {
		if got := c.from.CanTransitionTo(c.to); got != c.ok {
			t.Errorf("%s → %s 应为 %v，实际 %v", c.from, c.to, c.ok, got)
		}
	}
	// 非法编码参与迁移必须拒绝
	if Status(9).CanTransitionTo(StatusClosed) {
		t.Error("非法源状态不应允许任何迁移")
	}
	if Status(0).CanTransitionTo(Status(9)) {
		t.Error("非法目标状态不应被接受")
	}
}

func TestStatusHelpers(t *testing.T) {
	for _, s := range []Status{StatusOpen, StatusInProgress, StatusResolved, StatusClosed} {
		if !s.Valid() {
			t.Errorf("%s 应合法", s)
		}
		if s.CanReply() == s.Closed() {
			t.Errorf("%s 的可回复性应等于「非终态」", s)
		}
	}
	if Status(4).Valid() {
		t.Error("状态 4 超出范围，应非法")
	}
	if !StatusClosed.Closed() {
		t.Error("closed 应被判为终态")
	}
	next, ok := StatusOpen.Next()
	if !ok || next != StatusInProgress {
		t.Errorf("open 的下一个状态应为 in_progress，实际 %v/%v", next, ok)
	}
	if _, ok := StatusClosed.Next(); ok {
		t.Error("closed 之后不应有下一个状态")
	}
	// String 覆盖全部合法值 + 兜底
	names := map[Status]string{
		StatusOpen: "open", StatusInProgress: "in_progress",
		StatusResolved: "resolved", StatusClosed: "closed",
	}
	for s, want := range names {
		if s.String() != want {
			t.Errorf("%d 的名称应为 %s，实际 %s", uint8(s), want, s)
		}
	}
	if got := Status(7).String(); !strings.Contains(got, "7") {
		t.Errorf("非法状态的名称应包含原值，实际 %s", got)
	}
}

func TestPriorityAndCloseReason(t *testing.T) {
	// 名称必须与 spec 枚举逐字一致：api/openapi.yaml 三处都写
	// `[low, normal, high, urgent]`，实现吐出 `medium` 会让客户端拿到
	// 自己那份 enum 之外的值。
	wantNames := map[Priority]string{
		PriorityLow: "low", PriorityNormal: "normal",
		PriorityHigh: "high", PriorityUrgent: "urgent",
	}
	for _, p := range []Priority{PriorityLow, PriorityNormal, PriorityHigh, PriorityUrgent} {
		if !p.Valid() {
			t.Errorf("优先级 %d 应合法", uint8(p))
		}
		if got := p.String(); got != wantNames[p] {
			t.Errorf("优先级 %d 的名称应为 %q，实际 %q", uint8(p), wantNames[p], got)
		}
	}
	// DB 编码 2 仍是「中」：改名只发生在传输层，编码不动（历史行靠它读回）。
	if uint8(PriorityNormal) != 2 {
		t.Errorf("PriorityNormal 的 DB 编码必须仍是 2，实际 %d", uint8(PriorityNormal))
	}
	if PriorityMedium != PriorityNormal {
		t.Error("PriorityMedium 是 PriorityNormal 的旧名，必须同值")
	}
	if Priority(0).Valid() || Priority(5).Valid() {
		t.Error("0 与 5 都不是合法优先级")
	}
	if !strings.Contains(Priority(9).String(), "9") {
		t.Error("非法优先级的名称应包含原值")
	}
	for _, r := range []CloseReason{CloseByAdmin, CloseByClient, CloseByAuto} {
		if !r.Valid() {
			t.Errorf("关闭来源 %s 应合法", r)
		}
	}
	if CloseReason("hacker").Valid() || CloseReason("").Valid() {
		t.Error("未登记的关闭来源必须非法")
	}
}

// ── 操作人 ────────────────────────────────────────────────────────

func TestActorValidate(t *testing.T) {
	if err := clientActor(1).Validate(); err != nil {
		t.Fatalf("合法客户不应报错: %v", err)
	}
	if err := staffActor(1).Validate(); err != nil {
		t.Fatalf("合法员工不应报错: %v", err)
	}
	if err := systemActor().Validate(); err != nil {
		t.Fatalf("合法系统操作人不应报错: %v", err)
	}
	wantCode(t, (Actor{Role: 0, ID: 1}).Validate(), errs.CodeTKTStatusInvalid)
	wantCode(t, (Actor{Role: RoleClient, ID: 0}).Validate(), errs.CodeTKTStatusInvalid)
	wantCode(t, (Actor{Role: RoleStaff, ID: 0}).Validate(), errs.CodeTKTStatusInvalid)
	// 系统操作人带 ID = 冒名
	wantCode(t, (Actor{Role: RoleSystem, ID: 7}).Validate(), errs.CodeTKTStatusInvalid)
}

func TestCloseReasonForRole(t *testing.T) {
	cases := map[Role]CloseReason{
		RoleClient: CloseByClient,
		RoleStaff:  CloseByAdmin,
		RoleSystem: CloseByAuto,
	}
	for role, want := range cases {
		got, ok := closeReasonForRole(role)
		if !ok || got != want {
			t.Errorf("角色 %d 的关闭来源应为 %s，实际 %s/%v", uint8(role), want, got, ok)
		}
	}
	if _, ok := closeReasonForRole(Role(0)); ok {
		t.Error("未知角色不应有关闭来源")
	}
}

// ── Ticket / Reply / Attachment 校验 ─────────────────────────────

func TestTicketValidate(t *testing.T) {
	if err := (*Ticket)(nil).Validate(); err == nil {
		t.Fatal("nil 工单必须报错")
	}
	good := existingTicket(1, 1, StatusOpen)
	if err := good.Validate(); err != nil {
		t.Fatalf("合法工单不应报错: %v", err)
	}

	bad := []struct {
		name string
		mut  func(*Ticket)
	}{
		{"userID 为 0", func(t *Ticket) { t.UserID = 0 }},
		{"标题为空", func(t *Ticket) { t.Subject = "" }},
		{"标题超长", func(t *Ticket) { t.Subject = strings.Repeat("标", MaxSubjectRunes+1) }},
		{"部门为空", func(t *Ticket) { t.Department = "" }},
		{"部门超长", func(t *Ticket) { t.Department = strings.Repeat("部", MaxDepartmentRunes+1) }},
		{"优先级 0", func(t *Ticket) { t.Priority = 0 }},
		{"优先级 5", func(t *Ticket) { t.Priority = 5 }},
		{"状态越界", func(t *Ticket) { t.Status = 4 }},
		{"关闭来源非法", func(t *Ticket) {
			r := CloseReason("bogus")
			t.CloseReason = &r
			t.Status = StatusClosed
		}},
		{"未关闭却有关闭来源", func(t *Ticket) {
			r := CloseByAdmin
			t.CloseReason = &r
		}},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			cp := *good
			c.mut(&cp)
			if err := cp.Validate(); err == nil {
				t.Fatalf("%s 必须被拒绝", c.name)
			}
		})
	}

	// 已关闭 + 合法来源应通过
	closed := existingTicket(2, 1, StatusClosed)
	r := CloseByAuto
	closed.CloseReason = &r
	if err := closed.Validate(); err != nil {
		t.Fatalf("已关闭且来源合法不应报错: %v", err)
	}
	// 历史行：已关闭但来源为 NULL 必须放行（否则 ETL 整批失败）
	legacy := existingTicket(3, 1, StatusClosed)
	if err := legacy.Validate(); err != nil {
		t.Fatalf("历史已关闭工单（无关闭原因）应放行: %v", err)
	}
}

func TestTicketVisibleTo(t *testing.T) {
	tk := existingTicket(1, 42, StatusOpen)
	if !tk.VisibleTo(clientActor(42)) {
		t.Error("本人应可见")
	}
	if tk.VisibleTo(clientActor(43)) {
		t.Error("他人不得可见")
	}
	if tk.VisibleTo(clientActor(0)) {
		t.Error("ID 为 0 的客户不得可见")
	}
	if !tk.VisibleTo(staffActor(7)) {
		t.Error("员工应可见全量")
	}
	if !tk.VisibleTo(systemActor()) {
		t.Error("系统应可见全量")
	}
	if tk.VisibleTo(Actor{Role: 0}) {
		t.Error("未知角色不得可见")
	}
	if (*Ticket)(nil).VisibleTo(staffActor(1)) {
		t.Error("nil 工单不得可见")
	}
}

func TestAttachmentValidate(t *testing.T) {
	ok := Attachment{Name: "error.log", URL: "https://cdn.example/a.log", SizeBytes: 1024}
	if err := ok.Validate(); err != nil {
		t.Fatalf("合法附件不应报错: %v", err)
	}
	bad := []Attachment{
		{Name: "", URL: "https://x", SizeBytes: 0},
		{Name: strings.Repeat("名", MaxAttachmentNameRunes+1), URL: "https://x"},
		{Name: "a", URL: "", SizeBytes: 0},
		{Name: "a", URL: strings.Repeat("u", MaxAttachmentURLRunes+1)},
		{Name: "a", URL: "https://x", SizeBytes: -1},
		{Name: "a", URL: "https://x", SizeBytes: MaxAttachmentBytes + 1},
	}
	for i := range bad {
		if err := bad[i].Validate(); err == nil {
			t.Errorf("非法附件 #%d 必须被拒绝", i)
		}
	}
}

func TestReplyValidate(t *testing.T) {
	if err := (*Reply)(nil).Validate(); err == nil {
		t.Fatal("nil 回复必须报错")
	}
	good := &Reply{TicketID: 1, AuthorID: 1, Content: "你好"}
	if err := good.Validate(); err != nil {
		t.Fatalf("合法回复不应报错: %v", err)
	}
	cases := []struct {
		name string
		mut  func(*Reply)
	}{
		{"ticketID 为 0", func(r *Reply) { r.TicketID = 0 }},
		{"authorID 为 0", func(r *Reply) { r.AuthorID = 0 }},
		{"正文为空", func(r *Reply) { r.Content = "" }},
		{"正文超长", func(r *Reply) { r.Content = strings.Repeat("字", MaxReplyContentRunes+1) }},
		{"附件过多", func(r *Reply) {
			r.Attachments = make([]Attachment, MaxAttachments+1)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cp := *good
			cp.Attachments = nil
			c.mut(&cp)
			if err := cp.Validate(); err == nil {
				t.Fatalf("%s 必须被拒绝", c.name)
			}
		})
	}
}

// TestReplyValidate_AttachmentLimitMatchesSpec 附件上限必须等于 spec 的 maxItems。
//
// spec 两处（clientCreateTicketReply.attachments 与 adminCreateTicketReply.
// attachment_ids）都写 `maxItems: 10`。实现若比契约严格，传满 10 个附件的
// 请求会「通过前端校验后被服务端拒绝」，双方对同一份输入给出不同结论；
// 若比契约宽松，超出部分会被 DTO 层静默丢弃（JSON 列撑爆后整行写入失败）。
// 这里同时钉住「恰好 10 个通过、11 个被拒」两侧边界。
func TestReplyValidate_AttachmentLimitMatchesSpec(t *testing.T) {
	if MaxAttachments != 10 {
		t.Fatalf("MaxAttachments 必须等于 spec 的 maxItems: 10，实际 %d", MaxAttachments)
	}
	makeAtts := func(n int) []Attachment {
		out := make([]Attachment, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, Attachment{Name: "a.png", URL: "https://x/a.png", SizeBytes: 1})
		}
		return out
	}
	atLimit := &Reply{TicketID: 1, AuthorID: 1, Content: "x", Attachments: makeAtts(MaxAttachments)}
	if err := atLimit.Validate(); err != nil {
		t.Fatalf("恰好 %d 个附件必须通过（spec maxItems）: %v", MaxAttachments, err)
	}
	over := &Reply{TicketID: 1, AuthorID: 1, Content: "x", Attachments: makeAtts(MaxAttachments + 1)}
	if err := over.Validate(); err == nil {
		t.Fatalf("%d 个附件（超过 spec maxItems）必须被拒绝", MaxAttachments+1)
	}
}

// ── Create ───────────────────────────────────────────────────────

func TestCreate_HappyPathDefaults(t *testing.T) {
	repo := newMemRepo()
	svc := mustService(t, repo)
	id, err := svc.Create(context.Background(), clientActor(5), CreateInput{
		UserID:  5,
		Subject: "  磁盘满了  ",
		// Department/Priority 留空 → 默认 support / low
	})
	if err != nil {
		t.Fatalf("创建应成功: %v", err)
	}
	got := repo.tickets[id]
	if got.Subject != "磁盘满了" {
		t.Errorf("标题应去掉首尾空白，实际 %q", got.Subject)
	}
	if got.Department != DefaultDepartment {
		t.Errorf("部门应默认 %s，实际 %s", DefaultDepartment, got.Department)
	}
	if got.Priority != PriorityLow {
		t.Errorf("优先级应默认 low，实际 %v", got.Priority)
	}
	if got.Status != StatusOpen {
		t.Errorf("新工单状态应为 open，实际 %s", got.Status)
	}
	if got.AssigneeID != nil || got.CloseReason != nil {
		t.Error("新工单不得带指派人或关闭来源")
	}
	if !got.CreatedAt.Equal(testNow) {
		t.Errorf("创建时间应取注入时钟，实际 %v", got.CreatedAt)
	}
}

func TestCreate_Rejections(t *testing.T) {
	repo := newMemRepo()
	svc := mustService(t, repo)

	cases := []struct {
		name  string
		actor Actor
		in    CreateInput
		code  errs.Code
	}{
		{"员工不能建单", staffActor(1), CreateInput{UserID: 1, Subject: "x"}, errs.CodeTKTStatusInvalid},
		{"系统不能建单", systemActor(), CreateInput{UserID: 1, Subject: "x"}, errs.CodeTKTStatusInvalid},
		{"非法角色", Actor{Role: 0, ID: 1}, CreateInput{UserID: 1, Subject: "x"}, errs.CodeTKTStatusInvalid},
		{"userID 为 0", clientActor(1), CreateInput{Subject: "x"}, errs.CodePLTValidationFailed},
		{"替他人建单", clientActor(1), CreateInput{UserID: 2, Subject: "x"}, errs.CodeTKTStatusInvalid},
		{"标题纯空白", clientActor(1), CreateInput{UserID: 1, Subject: "   "}, errs.CodePLTValidationFailed},
		{"标题超长", clientActor(1), CreateInput{UserID: 1, Subject: strings.Repeat("x", MaxSubjectRunes+1)}, errs.CodePLTValidationFailed},
		{"优先级越界", clientActor(1), CreateInput{UserID: 1, Subject: "x", Priority: 9}, errs.CodePLTValidationFailed},
		{"部门超长", clientActor(1), CreateInput{UserID: 1, Subject: "x", Department: strings.Repeat("d", MaxDepartmentRunes+1)}, errs.CodePLTValidationFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := svc.Create(context.Background(), c.actor, c.in)
			wantCode(t, err, c.code)
		})
	}
	if len(repo.tickets) != 0 {
		t.Fatalf("被拒绝的创建请求不得落库，实际 %d 行", len(repo.tickets))
	}
}

func TestCreate_RepoError(t *testing.T) {
	repo := newMemRepo()
	boom := errors.New("db down")
	repo.insertTicketErr = boom
	svc := mustService(t, repo)
	_, err := svc.Create(context.Background(), clientActor(1), CreateInput{UserID: 1, Subject: "x"})
	if !errors.Is(err, boom) {
		t.Fatalf("应保留底层原因，实际 %v", err)
	}
	if e := errs.As(err); e != nil {
		t.Fatalf("适配器故障不应被包装成业务错误（否则 500 被报成 4xx），实际 %s", e.Code)
	}
}

// ── Reply ────────────────────────────────────────────────────────

func TestReply_HappyPathClientAndStaff(t *testing.T) {
	repo := newMemRepo(existingTicket(10, 5, StatusOpen))
	svc := mustService(t, repo)

	// 客户回复：不改变状态
	if _, err := svc.Reply(context.Background(), clientActor(5), 10, ReplyInput{Content: "补充一下"}); err != nil {
		t.Fatalf("客户回复应成功: %v", err)
	}
	if repo.tickets[10].Status != StatusOpen {
		t.Error("客户回复不应推进工单状态")
	}
	// 员工回复：open → in_progress
	if _, err := svc.Reply(context.Background(), staffActor(7), 10, ReplyInput{Content: "已受理"}); err != nil {
		t.Fatalf("员工回复应成功: %v", err)
	}
	if repo.tickets[10].Status != StatusInProgress {
		t.Errorf("员工首次回复应把工单推进到 in_progress，实际 %s", repo.tickets[10].Status)
	}
	if len(repo.advanceCalls) != 1 || repo.advanceCalls[0].from != StatusOpen || repo.advanceCalls[0].to != StatusInProgress {
		t.Errorf("状态推进调用不符合预期: %+v", repo.advanceCalls)
	}
	// 回复作者与员工标记来自操作人身份
	r := repo.replies[1]
	if r.IsStaff || r.AuthorID != 5 {
		t.Errorf("客户回复应记为客户且作者 5，实际 staff=%v author=%d", r.IsStaff, r.AuthorID)
	}
	r = repo.replies[2]
	if !r.IsStaff || r.AuthorID != 7 {
		t.Errorf("员工回复应记为员工且记 operator=7，实际 staff=%v author=%d", r.IsStaff, r.AuthorID)
	}
	if !r.CreatedAt.Equal(testNow) {
		t.Errorf("回复时间应取注入时钟，实际 %v", r.CreatedAt)
	}
}

func TestReply_StaffOnInProgressDoesNotReAdvance(t *testing.T) {
	repo := newMemRepo(existingTicket(10, 5, StatusInProgress))
	svc := mustService(t, repo)
	if _, err := svc.Reply(context.Background(), staffActor(7), 10, ReplyInput{Content: "继续跟进"}); err != nil {
		t.Fatalf("回复应成功: %v", err)
	}
	if len(repo.advanceCalls) != 0 {
		t.Errorf("已在 in_progress 时不应重复推进，实际 %+v", repo.advanceCalls)
	}
}

func TestReply_Rejections(t *testing.T) {
	repo := newMemRepo(existingTicket(10, 5, StatusOpen), existingTicket(11, 5, StatusClosed))
	svc := mustService(t, repo)

	cases := []struct {
		name     string
		actor    Actor
		ticketID uint64
		in       ReplyInput
		code     errs.Code
	}{
		{"非法角色", Actor{Role: 0, ID: 1}, 10, ReplyInput{Content: "x"}, errs.CodeTKTStatusInvalid},
		{"客户 ID 为 0", Actor{Role: RoleClient}, 10, ReplyInput{Content: "x"}, errs.CodeTKTStatusInvalid},
		{"系统不可回复", systemActor(), 10, ReplyInput{Content: "x"}, errs.CodeTKTStatusInvalid},
		{"工单 ID 为 0", clientActor(5), 0, ReplyInput{Content: "x"}, errs.CodePLTValidationFailed},
		{"工单不存在", clientActor(5), 99, ReplyInput{Content: "x"}, errs.CodeTKTNotFound},
		{"他人不可回复", clientActor(6), 10, ReplyInput{Content: "x"}, errs.CodeTKTNotFound},
		{"已关闭不可回复", clientActor(5), 11, ReplyInput{Content: "x"}, errs.CodeTKTStatusInvalid},
		{"员工也不能回复已关闭", staffActor(7), 11, ReplyInput{Content: "x"}, errs.CodeTKTStatusInvalid},
		{"正文纯空白", clientActor(5), 10, ReplyInput{Content: "  \n\t "}, errs.CodePLTValidationFailed},
		{"正文超长", clientActor(5), 10, ReplyInput{Content: strings.Repeat("字", MaxReplyContentRunes+1)}, errs.CodePLTValidationFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := svc.Reply(context.Background(), c.actor, c.ticketID, c.in)
			wantCode(t, err, c.code)
		})
	}
	if len(repo.replies) != 0 {
		t.Fatalf("被拒绝的回复不得落库，实际 %d 条", len(repo.replies))
	}
}

func TestReply_QuoteValidation(t *testing.T) {
	repo := newMemRepo(existingTicket(10, 5, StatusOpen), existingTicket(11, 6, StatusOpen))
	svc := mustService(t, repo)
	// 在 10 号工单上造两条回复：一条正常、一条已召回；另一条在 11 号工单
	repo.nextRID = 3
	repo.replies[1] = &Reply{ID: 1, TicketID: 10, AuthorID: 5, Content: "正常"}
	recalled := testNow
	repo.replies[2] = &Reply{ID: 2, TicketID: 10, AuthorID: 5, Content: "已召回", RecalledAt: &recalled}
	repo.replies[3] = &Reply{ID: 3, TicketID: 11, AuthorID: 6, Content: "别人的"}

	quote := func(id uint64) *uint64 { return &id }
	// 同工单引用：允许
	if _, err := svc.Reply(context.Background(), clientActor(5), 10, ReplyInput{Content: "回复", QuoteReplyID: quote(1)}); err != nil {
		t.Fatalf("同工单引用应允许: %v", err)
	}
	// 引用 0：拒绝
	_, err := svc.Reply(context.Background(), clientActor(5), 10, ReplyInput{Content: "回复", QuoteReplyID: quote(0)})
	wantCode(t, err, errs.CodePLTValidationFailed)
	// 引用不存在：拒绝
	_, err = svc.Reply(context.Background(), clientActor(5), 10, ReplyInput{Content: "回复", QuoteReplyID: quote(88)})
	wantCode(t, err, errs.CodePLTValidationFailed)
	// 跨工单引用：拒绝（否则是读取他人会话的旁路）
	_, err = svc.Reply(context.Background(), clientActor(5), 10, ReplyInput{Content: "回复", QuoteReplyID: quote(3)})
	wantCode(t, err, errs.CodeTKTStatusInvalid)
	// 引用已召回：拒绝
	_, err = svc.Reply(context.Background(), clientActor(5), 10, ReplyInput{Content: "回复", QuoteReplyID: quote(2)})
	wantCode(t, err, errs.CodeTKTStatusInvalid)
}

func TestReply_QuoteReadError(t *testing.T) {
	repo := newMemRepo(existingTicket(10, 5, StatusOpen))
	svc := mustService(t, repo)
	repo.getReplyErr = errors.New("db down")
	quote := uint64(1)
	_, err := svc.Reply(context.Background(), clientActor(5), 10, ReplyInput{Content: "x", QuoteReplyID: &quote})
	if err == nil || errs.As(err) != nil {
		t.Fatalf("读引用回复失败应保留为内部错误，实际 %v", err)
	}
}

func TestReply_ConcurrentCloseDuringInsert(t *testing.T) {
	// 读状态时未关闭，写入时已被并发关闭：仓储返回 ErrTicketClosed，
	// service 必须翻译成业务错误，而不是把裸哨兵漏成 500。
	repo := newMemRepo(existingTicket(10, 5, StatusOpen))
	svc := mustService(t, repo)
	repo.insertReplyErr = ErrTicketClosed
	_, err := svc.Reply(context.Background(), clientActor(5), 10, ReplyInput{Content: "x"})
	wantCode(t, err, errs.CodeTKTStatusInvalid)
}

func TestReply_InsertError(t *testing.T) {
	repo := newMemRepo(existingTicket(10, 5, StatusOpen))
	svc := mustService(t, repo)
	repo.insertReplyErr = errors.New("disk full")
	if _, err := svc.Reply(context.Background(), clientActor(5), 10, ReplyInput{Content: "x"}); err == nil {
		t.Fatal("写入失败必须报错")
	}
}

func TestReply_RepositoryGetTicketError(t *testing.T) {
	repo := newMemRepo(existingTicket(10, 5, StatusOpen))
	svc := mustService(t, repo)
	repo.getTicketErr = errors.New("timeout")
	if _, err := svc.Reply(context.Background(), clientActor(5), 10, ReplyInput{Content: "x"}); err == nil {
		t.Fatal("读工单失败必须报错")
	}
}

// ── Transition / Close ──────────────────────────────────────────

func TestTransition_RoleRestrictions(t *testing.T) {
	cases := []struct {
		name  string
		actor Actor
		from  Status
		to    Status
		ok    bool
		code  errs.Code
	}{
		{"员工 open→in_progress", staffActor(7), StatusOpen, StatusInProgress, true, ""},
		{"员工 in_progress→resolved", staffActor(7), StatusInProgress, StatusResolved, true, ""},
		{"员工 resolved→closed", staffActor(7), StatusResolved, StatusClosed, true, ""},
		{"客户只能关闭", clientActor(5), StatusOpen, StatusInProgress, false, errs.CodeTKTStatusInvalid},
		{"客户不能标已解决", clientActor(5), StatusInProgress, StatusResolved, false, errs.CodeTKTStatusInvalid},
		{"客户可关闭", clientActor(5), StatusResolved, StatusClosed, true, ""},
		{"系统只能关闭", systemActor(), StatusOpen, StatusInProgress, false, errs.CodeTKTStatusInvalid},
		{"系统可关闭", systemActor(), StatusOpen, StatusClosed, true, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := newMemRepo(existingTicket(10, 5, c.from))
			svc := mustService(t, repo)
			err := svc.Transition(context.Background(), c.actor, 10, c.to)
			if c.ok {
				if err != nil {
					t.Fatalf("应允许: %v", err)
				}
				if repo.tickets[10].Status != c.to {
					t.Errorf("状态应变为 %s，实际 %s", c.to, repo.tickets[10].Status)
				}
				return
			}
			wantCode(t, err, c.code)
			if repo.tickets[10].Status != c.from {
				t.Errorf("被拒绝的迁移不得改变状态，实际 %s", repo.tickets[10].Status)
			}
		})
	}
}

func TestTransition_IllegalEdges(t *testing.T) {
	// 状态机本身的非法边（顺序与不可逆）
	cases := []struct{ from, to Status }{
		{StatusOpen, StatusResolved},
		{StatusClosed, StatusOpen},
		{StatusInProgress, StatusOpen},
		{StatusResolved, StatusInProgress},
		{StatusOpen, StatusOpen},
	}
	for _, c := range cases {
		repo := newMemRepo(existingTicket(10, 5, c.from))
		svc := mustService(t, repo)
		if err := svc.Transition(context.Background(), staffActor(7), 10, c.to); err == nil {
			t.Errorf("%s → %s 必须被拒绝", c.from, c.to)
		} else {
			wantCode(t, err, errs.CodeTKTStatusInvalid)
		}
	}
}

func TestTransition_Rejections(t *testing.T) {
	repo := newMemRepo(existingTicket(10, 5, StatusOpen))
	svc := mustService(t, repo)
	// 非法目标编码
	wantCode(t, svc.Transition(context.Background(), staffActor(7), 10, Status(9)), errs.CodeTKTStatusInvalid)
	// 工单 ID 为 0
	wantCode(t, svc.Transition(context.Background(), staffActor(7), 0, StatusClosed), errs.CodePLTValidationFailed)
	// 非法操作人
	wantCode(t, svc.Transition(context.Background(), Actor{Role: 0, ID: 1}, 10, StatusClosed), errs.CodeTKTStatusInvalid)
	// 客户访问他人工单：按不存在处理
	wantCode(t, svc.Transition(context.Background(), clientActor(6), 10, StatusClosed), errs.CodeTKTNotFound)
	// 工单不存在
	wantCode(t, svc.Transition(context.Background(), clientActor(5), 77, StatusClosed), errs.CodeTKTNotFound)
}

func TestTransition_CASMiss(t *testing.T) {
	repo := newMemRepo(existingTicket(10, 5, StatusOpen))
	svc := mustService(t, repo)
	repo.forceCASMiss = true
	wantCode(t, svc.Transition(context.Background(), staffActor(7), 10, StatusInProgress), errs.CodeTKTStatusInvalid)
}

func TestTransition_AdvanceError(t *testing.T) {
	repo := newMemRepo(existingTicket(10, 5, StatusOpen))
	svc := mustService(t, repo)
	repo.advanceErr = errors.New("db down")
	if err := svc.Transition(context.Background(), staffActor(7), 10, StatusInProgress); err == nil {
		t.Fatal("写库失败必须报错")
	}
}

func TestClose_RecordsReasonByRole(t *testing.T) {
	cases := []struct {
		actor Actor
		want  CloseReason
	}{
		{clientActor(5), CloseByClient},
		{staffActor(7), CloseByAdmin},
		{systemActor(), CloseByAuto},
	}
	for _, c := range cases {
		repo := newMemRepo(existingTicket(10, 5, StatusOpen))
		svc := mustService(t, repo)
		if err := svc.Close(context.Background(), c.actor, 10); err != nil {
			t.Fatalf("关闭应成功: %v", err)
		}
		got := repo.tickets[10]
		if got.CloseReason == nil || *got.CloseReason != c.want {
			t.Errorf("角色 %d 关闭来源应为 %s，实际 %v", uint8(c.actor.Role), c.want, got.CloseReason)
		}
	}
}

// ── AutoClose ───────────────────────────────────────────────────

func TestAutoClose(t *testing.T) {
	t.Run("成功关闭并记 auto", func(t *testing.T) {
		repo := newMemRepo(existingTicket(10, 5, StatusOpen))
		svc := mustService(t, repo)
		closed, err := svc.AutoClose(context.Background(), 10)
		if err != nil || !closed {
			t.Fatalf("应关闭成功，实际 closed=%v err=%v", closed, err)
		}
		if repo.tickets[10].CloseReason == nil || *repo.tickets[10].CloseReason != CloseByAuto {
			t.Errorf("关闭来源应为 auto，实际 %v", repo.tickets[10].CloseReason)
		}
	})
	t.Run("已关闭时幂等返回 false", func(t *testing.T) {
		repo := newMemRepo(existingTicket(10, 5, StatusClosed))
		svc := mustService(t, repo)
		closed, err := svc.AutoClose(context.Background(), 10)
		if err != nil || closed {
			t.Fatalf("已关闭应返回 (false,nil)，实际 %v/%v", closed, err)
		}
	})
	t.Run("并发关闭按未关闭处理", func(t *testing.T) {
		repo := newMemRepo(existingTicket(10, 5, StatusOpen))
		svc := mustService(t, repo)
		repo.forceCASMiss = true
		closed, err := svc.AutoClose(context.Background(), 10)
		if err != nil || closed {
			t.Fatalf("CAS 未命中应返回 (false,nil)，实际 %v/%v", closed, err)
		}
	})
	t.Run("不存在", func(t *testing.T) {
		svc := mustService(t, newMemRepo())
		_, err := svc.AutoClose(context.Background(), 10)
		wantCode(t, err, errs.CodeTKTNotFound)
	})
	t.Run("工单 ID 为 0", func(t *testing.T) {
		svc := mustService(t, newMemRepo())
		_, err := svc.AutoClose(context.Background(), 0)
		wantCode(t, err, errs.CodePLTValidationFailed)
	})
	t.Run("读库失败", func(t *testing.T) {
		repo := newMemRepo(existingTicket(10, 5, StatusOpen))
		svc := mustService(t, repo)
		repo.getTicketErr = errors.New("timeout")
		if _, err := svc.AutoClose(context.Background(), 10); err == nil {
			t.Fatal("读库失败必须报错")
		}
	})
	t.Run("写库失败", func(t *testing.T) {
		repo := newMemRepo(existingTicket(10, 5, StatusOpen))
		svc := mustService(t, repo)
		repo.advanceErr = errors.New("db down")
		if _, err := svc.AutoClose(context.Background(), 10); err == nil {
			t.Fatal("写库失败必须报错")
		}
	})
}

// ── Assign ──────────────────────────────────────────────────────

func TestAssign(t *testing.T) {
	t.Run("open 工单指派后进入 in_progress", func(t *testing.T) {
		repo := newMemRepo(existingTicket(10, 5, StatusOpen))
		svc := mustService(t, repo)
		if err := svc.Assign(context.Background(), staffActor(7), 10, 8); err != nil {
			t.Fatalf("指派应成功: %v", err)
		}
		got := repo.tickets[10]
		if got.AssigneeID == nil || *got.AssigneeID != 8 {
			t.Errorf("指派人应为 8，实际 %v", got.AssigneeID)
		}
		if got.Status != StatusInProgress {
			t.Errorf("指派后状态应为 in_progress，实际 %s", got.Status)
		}
	})
	t.Run("in_progress 改派不改变状态", func(t *testing.T) {
		repo := newMemRepo(existingTicket(10, 5, StatusInProgress))
		svc := mustService(t, repo)
		if err := svc.Assign(context.Background(), staffActor(7), 10, 9); err != nil {
			t.Fatalf("改派应成功: %v", err)
		}
		if repo.tickets[10].Status != StatusInProgress {
			t.Error("改派不应改变状态")
		}
	})
	rejections := []struct {
		name       string
		actor      Actor
		status     Status
		ticketID   uint64
		assigneeID uint64
		code       errs.Code
	}{
		{"客户不能指派", clientActor(5), StatusOpen, 10, 8, errs.CodeTKTStatusInvalid},
		{"系统不能指派", systemActor(), StatusOpen, 10, 8, errs.CodeTKTStatusInvalid},
		{"工单 ID 为 0", staffActor(7), StatusOpen, 0, 8, errs.CodePLTValidationFailed},
		{"客服 ID 为 0", staffActor(7), StatusOpen, 10, 0, errs.CodePLTValidationFailed},
		{"已解决不可指派", staffActor(7), StatusResolved, 10, 8, errs.CodeTKTStatusInvalid},
		{"已关闭不可指派", staffActor(7), StatusClosed, 10, 8, errs.CodeTKTStatusInvalid},
	}
	for _, c := range rejections {
		t.Run(c.name, func(t *testing.T) {
			repo := newMemRepo(existingTicket(10, 5, c.status))
			svc := mustService(t, repo)
			wantCode(t, svc.Assign(context.Background(), c.actor, c.ticketID, c.assigneeID), c.code)
			if repo.tickets[10].AssigneeID != nil {
				t.Error("被拒绝的指派不得写入指派人")
			}
		})
	}
	t.Run("工单不存在", func(t *testing.T) {
		svc := mustService(t, newMemRepo())
		wantCode(t, svc.Assign(context.Background(), staffActor(7), 10, 8), errs.CodeTKTNotFound)
	})
	t.Run("指派并发未命中", func(t *testing.T) {
		repo := newMemRepo(existingTicket(10, 5, StatusOpen))
		svc := mustService(t, repo)
		repo.forceCASMiss = true
		wantCode(t, svc.Assign(context.Background(), staffActor(7), 10, 8), errs.CodeTKTStatusInvalid)
	})
	t.Run("指派写库失败", func(t *testing.T) {
		repo := newMemRepo(existingTicket(10, 5, StatusOpen))
		svc := mustService(t, repo)
		repo.assignErr = errors.New("db down")
		if err := svc.Assign(context.Background(), staffActor(7), 10, 8); err == nil {
			t.Fatal("写库失败必须报错")
		}
	})
}

// ── RecallReply ─────────────────────────────────────────────────

func TestRecallReply(t *testing.T) {
	newRepoWithReply := func(recalled bool) *memRepo {
		repo := newMemRepo(existingTicket(10, 5, StatusOpen))
		r := &Reply{ID: 1, TicketID: 10, AuthorID: 5, Content: "口误"}
		if recalled {
			ts := testNow
			r.RecalledAt = &ts
		}
		repo.replies[1] = r
		repo.nextRID = 1
		return repo
	}

	t.Run("本人召回成功且只做标记", func(t *testing.T) {
		repo := newRepoWithReply(false)
		svc := mustService(t, repo)
		if err := svc.RecallReply(context.Background(), clientActor(5), 1); err != nil {
			t.Fatalf("召回应成功: %v", err)
		}
		got := repo.replies[1]
		if got.RecalledAt == nil || !got.RecalledAt.Equal(testNow) {
			t.Errorf("召回时间应为注入时钟，实际 %v", got.RecalledAt)
		}
		if got.Content != "口误" {
			t.Error("召回不得物理删除正文（审计需要）")
		}
	})
	t.Run("员工可召回自己的回复", func(t *testing.T) {
		repo := newRepoWithReply(false)
		repo.replies[1].AuthorID = 7
		repo.replies[1].IsStaff = true
		svc := mustService(t, repo)
		if err := svc.RecallReply(context.Background(), staffActor(7), 1); err != nil {
			t.Fatalf("员工召回本人回复应成功: %v", err)
		}
	})
	rejections := []struct {
		name     string
		actor    Actor
		replyID  uint64
		recalled bool
		code     errs.Code
	}{
		{"系统不可召回", systemActor(), 1, false, errs.CodeTKTStatusInvalid},
		{"回复 ID 为 0", clientActor(5), 0, false, errs.CodePLTValidationFailed},
		{"他人回复不可召回", clientActor(6), 1, false, errs.CodeTKTNotFound},
		{"员工也不能召回客户发言", staffActor(7), 1, false, errs.CodeTKTStatusInvalid},
		{"重复召回", clientActor(5), 1, true, errs.CodeTKTStatusInvalid},
	}
	for _, c := range rejections {
		t.Run(c.name, func(t *testing.T) {
			repo := newRepoWithReply(c.recalled)
			svc := mustService(t, repo)
			wantCode(t, svc.RecallReply(context.Background(), c.actor, c.replyID), c.code)
		})
	}
	t.Run("回复不存在", func(t *testing.T) {
		repo := newRepoWithReply(false)
		svc := mustService(t, repo)
		wantCode(t, svc.RecallReply(context.Background(), clientActor(5), 88), errs.CodePLTValidationFailed)
	})
	t.Run("超过两分钟不能召回", func(t *testing.T) {
		repo := newRepoWithReply(false)
		repo.replies[1].CreatedAt = testNow.Add(-3 * time.Minute)
		svc := mustService(t, repo)
		wantCode(t, svc.RecallReply(context.Background(), clientActor(5), 1), errs.CodeTKTStatusInvalid)
	})
	t.Run("两分钟以内可召回", func(t *testing.T) {
		repo := newRepoWithReply(false)
		repo.replies[1].CreatedAt = testNow.Add(-90 * time.Second)
		svc := mustService(t, repo)
		if err := svc.RecallReply(context.Background(), clientActor(5), 1); err != nil {
			t.Fatalf("窗口内应可召回: %v", err)
		}
	})
	t.Run("读回复失败", func(t *testing.T) {
		repo := newRepoWithReply(false)
		svc := mustService(t, repo)
		repo.getReplyErr = errors.New("timeout")
		if err := svc.RecallReply(context.Background(), clientActor(5), 1); err == nil {
			t.Fatal("读库失败必须报错")
		}
	})
	t.Run("召回并发未命中", func(t *testing.T) {
		repo := newRepoWithReply(false)
		svc := mustService(t, repo)
		repo.forceCASMiss = true
		wantCode(t, svc.RecallReply(context.Background(), clientActor(5), 1), errs.CodeTKTStatusInvalid)
	})
	t.Run("召回写库失败", func(t *testing.T) {
		repo := newRepoWithReply(false)
		svc := mustService(t, repo)
		repo.recallErr = errors.New("db down")
		if err := svc.RecallReply(context.Background(), clientActor(5), 1); err == nil {
			t.Fatal("写库失败必须报错")
		}
	})
}

// ── 重开（closed → open）─────────────────────────────────────────────

// TestReopen_HappyPathByRole 客户（本人工单）与员工都能重开已关闭工单。
//
// 断言四件事，缺一条都可能是「看着成功、实际没生效」的假实现：
//  1. 返回 nil（契约 204）；
//  2. 状态真的变成 open；
//  3. **close_reason 被清空**——留着它会让 `Ticket.Validate` 拒绝该行，
//     统计也会把一张 open 工单算成已关闭；
//  4. 仓储被调用且只调一次（没有在读路径里偷偷写库）。
func TestReopen_HappyPathByRole(t *testing.T) {
	cases := []struct {
		name  string
		actor Actor
		owner uint64
	}{
		{"客户重开本人工单", clientActor(5), 5},
		{"员工重开任意工单", staffActor(9), 5},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			reason := CloseByClient
			ticket := existingTicket(10, c.owner, StatusClosed)
			ticket.CloseReason = &reason
			repo := newMemRepo(ticket)
			svc := mustService(t, repo)

			if err := svc.Reopen(context.Background(), c.actor, 10); err != nil {
				t.Fatalf("重开应成功，实际 %v", err)
			}
			got := repo.tickets[10]
			if got.Status != StatusOpen {
				t.Fatalf("状态应为 open，实际 %s", got.Status)
			}
			if got.CloseReason != nil {
				t.Fatalf("close_reason 必须被清空，实际 %q", string(*got.CloseReason))
			}
			if repo.reopenCalls != 1 {
				t.Fatalf("仓储 Reopen 应被调用 1 次，实际 %d", repo.reopenCalls)
			}
			// 重开后的行必须自洽：这是 Ticket.Validate 唯一会拒绝的组合。
			if err := got.Validate(); err != nil {
				t.Fatalf("重开后的工单必须通过域校验: %v", err)
			}
		})
	}
}

// TestReopen_Rejections 覆盖全部拒绝路径。
//
// 「未关闭不可重开」这条**不得**落到仓储：它必须在服务层读状态后就被拒绝，
// 否则一次误调用会在库里产生一条 status 未变的空 UPDATE（reopenCalls 断言）。
func TestReopen_Rejections(t *testing.T) {
	cases := []struct {
		name    string
		actor   Actor
		status  Status
		owner   uint64
		ticket  uint64
		code    errs.Code
		noWrite bool
		// absent 为 true 表示**不预置**该工单（测「不存在」路径）
		absent bool
	}{
		{"系统不可重开", systemActor(), StatusClosed, 5, 10, errs.CodeTKTStatusInvalid, true, false},
		// 未关闭的工单是**状态冲突**（409）：契约只声明 204/409，且客户端
		// 的正确动作是「刷新后重试」而不是「改参数」。断言码必须是 409 族的
		// `IDN_CONFLICT`——退回 422 会让按契约写的 409 分支永远不触发。
		{"open 不可重开（409）", clientActor(5), StatusOpen, 5, 10, errs.CodeIDNConflict, true, false},
		{"in_progress 不可重开（409）", staffActor(9), StatusInProgress, 5, 10, errs.CodeIDNConflict, true, false},
		{"resolved 不可重开（409）", staffActor(9), StatusResolved, 5, 10, errs.CodeIDNConflict, true, false},
		{"他人工单不可重开（404 而非 403）", clientActor(6), StatusClosed, 5, 10, errs.CodeTKTNotFound, true, false},
		{"工单不存在", staffActor(9), StatusClosed, 5, 99, errs.CodeTKTNotFound, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var repo *memRepo
			if c.absent {
				// 空仓储：被测 ID 根本不存在。
				repo = newMemRepo()
			} else {
				repo = newMemRepo(existingTicket(c.ticket, c.owner, c.status))
			}
			svc := mustService(t, repo)
			wantCode(t, svc.Reopen(context.Background(), c.actor, c.ticket), c.code)
			if c.noWrite && repo.reopenCalls != 0 {
				t.Fatalf("拒绝路径不得写库，实际 Reopen 被调用 %d 次", repo.reopenCalls)
			}
		})
	}
}

// TestReopen_FailClosedAndRepoErrors 零值服务、ID 为 0、读库/写库失败、CAS 未命中。
func TestReopen_FailClosedAndRepoErrors(t *testing.T) {
	t.Run("零值 Service", func(t *testing.T) {
		var zero Service
		wantCode(t, zero.Reopen(context.Background(), staffActor(9), 10), errs.CodePLTInternal)
	})
	t.Run("ID 为 0", func(t *testing.T) {
		svc := mustService(t, newMemRepo())
		wantCode(t, svc.Reopen(context.Background(), staffActor(9), 0), errs.CodePLTValidationFailed)
	})
	t.Run("读工单失败", func(t *testing.T) {
		repo := newMemRepo()
		repo.getTicketErr = errors.New("timeout")
		svc := mustService(t, repo)
		if err := svc.Reopen(context.Background(), staffActor(9), 10); err == nil {
			t.Fatal("读库失败必须报错")
		}
	})
	t.Run("写库失败", func(t *testing.T) {
		repo := newMemRepo(existingTicket(10, 5, StatusClosed))
		repo.reopenErr = errors.New("db down")
		svc := mustService(t, repo)
		if err := svc.Reopen(context.Background(), staffActor(9), 10); err == nil {
			t.Fatal("写库失败必须报错")
		}
	})
	t.Run("CAS 未命中", func(t *testing.T) {
		repo := newMemRepo(existingTicket(10, 5, StatusClosed))
		repo.forceCASMiss = true
		svc := mustService(t, repo)
		// 并发下状态已变也是 409（契约只声明 204/409）。
		wantCode(t, svc.Reopen(context.Background(), staffActor(9), 10), errs.CodeIDNConflict)
	})
}

// TestReopen_NotPartOfGenericTransition 重开**不得**从通用状态图获得。
//
// 这是本次改动最容易出的事故：把回流边加进 `CanTransitionTo` 会让所有调用
// `Transition` 的路径（指派、流转、自动闭单）顺带获得重开能力，而它们各自
// 的角色判定并不覆盖这种语义。本用例把「能力边界」钉死。
func TestReopen_NotPartOfGenericTransition(t *testing.T) {
	if StatusClosed.CanTransitionTo(StatusOpen) {
		t.Fatal("通用状态图不得包含 closed → open（重开是独立入口）")
	}
	if !StatusClosed.CanReopen() {
		t.Fatal("closed 应可重开")
	}
	for _, s := range []Status{StatusOpen, StatusInProgress, StatusResolved} {
		if s.CanReopen() {
			t.Errorf("%s 不应可重开（只有终态可重开）", s)
		}
	}
	if Status(9).CanReopen() {
		t.Error("非法状态编码不应可重开")
	}

	// 员工（唯一能走任意流转的角色）直接 Transition 到 open 必须被拒。
	repo := newMemRepo(existingTicket(10, 5, StatusClosed))
	svc := mustService(t, repo)
	wantCode(t, svc.Transition(context.Background(), staffActor(9), 10, StatusOpen),
		errs.CodeTKTStatusInvalid)
	if repo.reopenCalls != 0 {
		t.Fatal("Transition 不得触碰重开通道")
	}
}

// TestAutoCloseDoesNotReopen 自动闭单这一系统任务同样不得获得重开能力。
//
// 它走的是 Transition（RoleSystem → StatusClosed），本用例证明那条路径在
// 重开方向上仍然被拒，而不是被新加的边意外放开。
func TestAutoCloseDoesNotReopen(t *testing.T) {
	repo := newMemRepo(existingTicket(10, 5, StatusOpen))
	svc := mustService(t, repo)
	closed, err := svc.AutoClose(context.Background(), 10)
	if err != nil || !closed {
		t.Fatalf("自动闭单应成功: closed=%v err=%v", closed, err)
	}
	// 系统身份重开必须被拒，且不得写库。
	wantCode(t, svc.Reopen(context.Background(), systemActor(), 10), errs.CodeTKTStatusInvalid)
	if repo.reopenCalls != 0 {
		t.Fatal("系统身份不得重开工单")
	}
}
