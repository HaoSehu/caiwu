package ticket

// 工单用例层：创建、回复、状态流转、指派、召回与自动闭单。
//
// 本文件只做**编排与判定**，SQL 细节全部落在 Repository 契约里，由 `cmd/`
// 用 dbgen.Queries 适配注入，单测用内存替身。这样做的理由不是「分层好看」，
// 而是工单的每条不变量都必须在**没有数据库**时也能被测试直接驱动：
// 状态机非法迁移、越权访问、关闭后回复这些路径，用真库测要造一堆前置数据，
// 写的人自然会退化成只测 happy path。

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// Repository 是工单域的持久化契约。
//
// **并发约定（适配器必须实现，否则状态机只是「大概率」正确）**：
//   - AdvanceStatus / Assign / RecallReply 必须是条件更新（CAS），返回受影响
//     行数；0 行表示前置状态已变，由 service 翻译为业务错误。
//   - InsertReply 必须原子地拒绝向已关闭工单写回复（例如
//     `INSERT … SELECT … FROM tickets WHERE id=? AND status<>3`），返回 0 行时
//     返回 ErrTicketClosed。若先查状态再插入，两步之间的关闭操作会让工单在
//     关闭后又长出一条回复，且这条回复的时间戳晚于关闭时间——审计时无法判断
//     到底是谁错了。
type Repository interface {
	// InsertTicket 写入工单并返回新 ID。
	InsertTicket(ctx context.Context, t *Ticket) (uint64, error)
	// GetTicket 按主键读工单；无行时返回 ErrTicketNotFound（不要 (nil, nil)）。
	GetTicket(ctx context.Context, id uint64) (*Ticket, error)
	// InsertReply 追加回复；若工单已关闭返回 ErrTicketClosed。
	InsertReply(ctx context.Context, r *Reply) (uint64, error)
	// GetReply 按主键读回复；无行时返回 ErrReplyNotFound。
	GetReply(ctx context.Context, id uint64) (*Reply, error)
	// AdvanceStatus 以 CAS 方式迁移状态：
	// `UPDATE tickets SET status=?, close_reason=? WHERE id=? AND status=?`。
	AdvanceStatus(ctx context.Context, id uint64, from, to Status, reason *CloseReason) (int64, error)
	// Assign 指派客服并（必要时）推进状态：
	// `UPDATE tickets SET assignee_id=?, status=? WHERE id=? AND status=?`。
	Assign(ctx context.Context, id, assigneeID uint64, from, to Status) (int64, error)
	// RecallReply 召回本人的回复：
	// `UPDATE ticket_replies SET recalled_at=? WHERE id=? AND user_id=? AND recalled_at IS NULL`。
	// 返回 0 行可能因为「不是本人」「已召回」或「不存在」，由 service 区分。
	RecallReply(ctx context.Context, replyID, authorID uint64, at time.Time) (int64, error)
	// Reopen 以 CAS 方式把**已关闭**工单重开：
	// `UPDATE tickets SET status=0, close_reason=NULL WHERE id=? AND status=3`。
	//
	// 必须同时清空 close_reason：`Ticket.Validate` 拒绝「未关闭却带关闭原因」，
	// 也不存在「重开但仍保留关闭来源」的合法语义（关闭来源描述的是最后一次
	// 关闭动作，留着它会让按 close_reason 的统计把一张 open 工单算成已关闭）。
	//
	// 返回受影响行数：0 表示工单在读取与写入之间被并发改动（或已被别人重开），
	// 由 service 翻译为业务错误。适配器不做重试。
	Reopen(ctx context.Context, id uint64) (int64, error)
}

// Service 是工单用例层。
type Service struct {
	repo  Repository
	clock func() time.Time
}

// recallWindow 是「召回回复」的时间窗（C-TKT-006 的两分钟内）。
// 超出后回复已构成纠纷证据，不能自助撤回。
const recallWindow = 2 * time.Minute

// New 构造工单服务。
//
// **fail-closed**：repo 与 clock 任一为 nil 立即拒绝，而不是等第一次调用才
// panic。装配错误必须在启动阶段暴露——尤其 clock：若默认成 time.Now，单测里
// 「关闭时间早于回复时间」这类断言会随机器时钟抖动而偶发失败，而失败原因
// 看起来像业务 bug。
func New(repo Repository, clock func() time.Time) (*Service, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"ticket: Repository 不能为 nil（服务装配缺失）")
	}
	if clock == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"ticket: clock 不能为 nil（时间源必须显式注入，否则单测不可复现）")
	}
	return &Service{repo: repo, clock: clock}, nil
}

// CreateInput 是创建工单的入参。
//
// 刻意不含 Status / AssigneeID / CreatedAt：这些由服务端决定。把它们放进入参
// 就必然有人从 HTTP body 直接反序列化进来，于是客户端可以自建「已关闭的工单」
// 或伪造创建时间。
type CreateInput struct {
	// UserID 必须是**当前登录会员**，由 HTTP 层从会话取，不能取自请求体
	UserID     uint64
	Department string
	Subject    string
	// Priority 为 0 时归一为低优先级；1..4 之外一律拒绝
	Priority Priority
	// ServiceID 可选，跨域只存 ID
	ServiceID *uint64
}

// Create 创建工单。
//
// 新工单固定为 open、无指派人、无关闭原因——这是状态机的起点，不能由调用方
// 指定，否则「创建即已解决」的假工单会污染解决时长统计。
func (s *Service) Create(ctx context.Context, actor Actor, in CreateInput) (uint64, error) {
	if err := s.ready(); err != nil {
		return 0, err
	}
	// 只有客户能开工单：员工侧没有「代客建单」的能力项（C-TKT-001 限 client）。
	// 若将来需要代客建单，应显式新增能力并以被代理会员的 ID 落库，
	// 而不是在这里悄悄放行员工身份。
	if actor.Role != RoleClient {
		return 0, errs.New(errs.CodeTKTStatusInvalid,
			"只有会员可以创建工单")
	}
	if err := actor.Validate(); err != nil {
		return 0, err
	}
	if in.UserID == 0 {
		return 0, errs.New(errs.CodePLTValidationFailed, "创建工单必须指定会员（userID 不能为 0）")
	}
	// 会员只能给自己开工单：入参里的 UserID 与实际操作人不一致，通常是越权
	// 尝试或前端串号，两种都不应静默按操作人身份改写。
	if in.UserID != actor.ID {
		return 0, errs.New(errs.CodeTKTStatusInvalid,
			"不能替其他会员创建工单")
	}

	subject := strings.TrimSpace(in.Subject)
	department := strings.TrimSpace(in.Department)
	if department == "" {
		department = DefaultDepartment
	}
	priority := in.Priority
	if priority == 0 {
		priority = PriorityLow
	}

	now := s.clock()
	t := &Ticket{
		UserID:     in.UserID,
		Department: department,
		Subject:    subject,
		Priority:   priority,
		Status:     StatusOpen,
		ServiceID:  in.ServiceID,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := t.Validate(); err != nil {
		return 0, err
	}
	id, err := s.repo.InsertTicket(ctx, t)
	if err != nil {
		return 0, fmt.Errorf("ticket: 写入工单失败: %w", err)
	}
	return id, nil
}

// ReplyInput 是追加回复的入参。
type ReplyInput struct {
	Content     string
	Attachments []Attachment
	// QuoteReplyID 可选，必须指向**同一工单**的回复
	QuoteReplyID *uint64
}

// Reply 追加一条回复。
//
// 客户 / 员工两类回复共用同一张表，IsStaff 与作者由**操作人身份**决定，
// 不接受入参指定——否则客户可以伪造一条 is_staff=1 的回复，管理端列表会把
// 它当成官方答复。
//
// 员工在 open 工单上回复会同时把工单推进到 in_progress：员工一旦开口，就说明
// 已接手。这条推进放在 Reply 里而不是让调用方额外调一次 Transition，是因为
// 漏调会让工单永远停在 open，自动闭单（C-TKT-008）按「长期 open」筛选时会把
// 已在处理的工单一起关掉。
func (s *Service) Reply(ctx context.Context, actor Actor, ticketID uint64, in ReplyInput) (uint64, error) {
	if err := s.ready(); err != nil {
		return 0, err
	}
	if err := actor.Validate(); err != nil {
		return 0, err
	}
	if actor.Role == RoleSystem {
		// 系统自动闭单不产生回复；允许系统回复会造出「无作者」的会话内容。
		return 0, errs.New(errs.CodeTKTStatusInvalid, "系统操作不可回复工单")
	}
	if ticketID == 0 {
		return 0, errs.New(errs.CodePLTValidationFailed, "工单 ID 不能为 0")
	}
	t, err := s.loadVisible(ctx, actor, ticketID)
	if err != nil {
		return 0, err
	}
	if !t.Status.CanReply() {
		return 0, errs.Newf(errs.CodeTKTStatusInvalid,
			"工单 %d 已关闭，不可再回复（关闭后追加回复会让工单永远关不掉）", t.ID)
	}

	content := strings.TrimSpace(in.Content)
	if content == "" {
		return 0, errs.New(errs.CodePLTValidationFailed, "回复正文不能为空（纯空白视为空）")
	}

	r := &Reply{
		TicketID:     t.ID,
		AuthorID:     actor.ID,
		IsStaff:      actor.Role == RoleStaff,
		Content:      content,
		Attachments:  in.Attachments,
		QuoteReplyID: in.QuoteReplyID,
		CreatedAt:    s.clock(),
	}
	if verr := r.Validate(); verr != nil {
		return 0, verr
	}
	if qerr := s.checkQuote(ctx, t.ID, in.QuoteReplyID); qerr != nil {
		return 0, qerr
	}

	id, err := s.repo.InsertReply(ctx, r)
	if err != nil {
		// 读状态与写回复之间被并发关闭：翻译成业务错误而不是把仓储哨兵
		// 漏到 HTTP 层（哨兵不是 *errs.Error，会被当成 500）。
		if errors.Is(err, ErrTicketClosed) {
			return 0, errs.Newf(errs.CodeTKTStatusInvalid,
				"工单 %d 已关闭，不可再回复", t.ID)
		}
		return 0, fmt.Errorf("ticket: 写入回复失败: %w", err)
	}

	// 员工回复推进 open → in_progress。CAS 失败不算失败：另一名员工可能刚刚
	// 已推进到 in_progress（目标状态一致），或工单刚好被关闭——关闭后回复
	// 会被 InsertReply 挡住，这里能拿到 0 行的情形只剩「状态已被推进到别处」。
	// 回复本身已经落库，此时返回错误会让调用方重试并写入重复回复。
	if actor.Role == RoleStaff && t.Status == StatusOpen {
		// 用 Warn 而不是 Error：0 行是并发下的正常结果（另一名员工已推进），
		// 只有真正的写库错误才需要告警——两者在仓储契约里都表现为「未生效」，
		// 因此按返回值分别记录，避免把良性并发刷成错误风暴。
		affected, aerr := s.repo.AdvanceStatus(ctx, t.ID, StatusOpen, StatusInProgress, nil)
		switch {
		case aerr != nil:
			slog.WarnContext(ctx, "ticket: 员工回复后推进状态失败，工单将停留在 open",
				"ticket_id", t.ID, "reply_id", id, "error", aerr)
		case affected == 0:
			slog.DebugContext(ctx, "ticket: 推进状态未命中（并发已推进）",
				"ticket_id", t.ID, "reply_id", id)
		}
	}
	return id, nil
}

// checkQuote 校验引用回复属于同一工单且未召回。
//
// 跨工单引用是一条静默越权通道：客户 A 引用客户 B 工单里的回复 ID 后，
// 前端拿引用 ID 去取正文就能读到别人的会话。已召回的回复同理——召回的目的
// 就是让正文不再对客户展示，引用它等于把内容又贴回来一次。
func (s *Service) checkQuote(ctx context.Context, ticketID uint64, quoteID *uint64) error {
	if quoteID == nil {
		return nil
	}
	if *quoteID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "引用的回复 ID 不能为 0")
	}
	quoted, err := s.repo.GetReply(ctx, *quoteID)
	if err != nil {
		if errors.Is(err, ErrReplyNotFound) {
			return errs.Newf(errs.CodePLTValidationFailed, "引用的回复 %d 不存在", *quoteID)
		}
		return fmt.Errorf("ticket: 读取被引用回复失败: %w", err)
	}
	if quoted.TicketID != ticketID {
		return errs.Newf(errs.CodeTKTStatusInvalid,
			"不能引用其他工单的回复（回复 %d 属于工单 %d）", quoted.ID, quoted.TicketID)
	}
	if quoted.RecalledAt != nil {
		return errs.Newf(errs.CodeTKTStatusInvalid,
			"回复 %d 已被召回，不可引用", quoted.ID)
	}
	return nil
}

// Transition 推进工单状态。
//
// 规则全部集中在 Status.CanTransitionTo 与下面的角色判定里：状态图回答
// 「有没有这条边」，角色回答「谁能走这条边」。分开的理由是自动闭单的调度器
// 与 HTTP 处理共用同一套边集，若把角色混进类型层，调度器就得伪造一个员工身份。
func (s *Service) Transition(ctx context.Context, actor Actor, ticketID uint64, to Status) error {
	if err := s.ready(); err != nil {
		return err
	}
	if err := actor.Validate(); err != nil {
		return err
	}
	if ticketID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "工单 ID 不能为 0")
	}
	if !to.Valid() {
		return errs.Newf(errs.CodeTKTStatusInvalid, "目标状态 %s 非法", to)
	}
	if !roleMayTransition(actor.Role, to) {
		return errs.Newf(errs.CodeTKTStatusInvalid,
			"角色 %d 不允许把工单推进到 %s", uint8(actor.Role), to)
	}
	t, err := s.loadVisible(ctx, actor, ticketID)
	if err != nil {
		return err
	}
	if !t.Status.CanTransitionTo(to) {
		// 覆盖两类拒绝：回流（closed → 任意、in_progress → open）与跨步
		// （open → resolved）。后者的存在意义是保证解决时长统计里一定
		// 经过 in_progress，否则「首次响应时间」无从计算。
		return errs.Newf(errs.CodeTKTStatusInvalid,
			"工单 %d 不能从 %s 迁移到 %s（状态单向不可逆，且只能逐级推进或直接关闭）",
			t.ID, t.Status, to)
	}

	var reason *CloseReason
	if to == StatusClosed {
		r, ok := closeReasonForRole(actor.Role)
		if !ok {
			return errs.Newf(errs.CodeTKTStatusInvalid, "角色 %d 不能关闭工单", uint8(actor.Role))
		}
		reason = &r
	}
	affected, err := s.repo.AdvanceStatus(ctx, t.ID, t.Status, to, reason)
	if err != nil {
		return fmt.Errorf("ticket: 迁移工单状态失败: %w", err)
	}
	if affected == 0 {
		// 读后写窗口里状态被改过。没有专用的「并发」错误码，用状态非法表达
		// 最贴近——对客户端而言，正确动作都是「刷新后重试」。
		return errs.Newf(errs.CodeTKTStatusInvalid,
			"工单 %d 状态已被并发修改，请刷新后重试", t.ID)
	}
	return nil
}

// Close 关闭工单（客户 / 员工 / 系统各自记录来源）。
func (s *Service) Close(ctx context.Context, actor Actor, ticketID uint64) error {
	return s.Transition(ctx, actor, ticketID, StatusClosed)
}

// Reopen 重开已关闭工单（closed → open）。
//
// # 为什么单独一个入口，而不复用 Transition
//
// `Transition` 的状态图是**单向**的：它拒绝 closed → 任意目标，这条拒绝是
// 自动闭单扫描、待处理队列与解决时长统计的共同前提。把重开塞进去会让所有
// 调用 `Transition` 的路径同时获得回流能力，而它们的角色判定并不覆盖这种语义
// （例如系统身份只能关闭，却会因此能重开）。
//
// # 谁能重开
//
// 客户只能重开**自己的**工单（`loadVisible` 已把「不存在」与「不可见」合并成
// 同一个 404，不给 ID 探测留信号）；员工不受归属限制。系统身份不能重开——
// 自动任务没有「重新开始处理」的诉求，允许它在审计里冒充人为重开只会污染
// 关闭/重开统计。
//
// # 为什么目标状态固定是 open
//
// 关闭前的中间状态（in_progress / resolved 及其指派）没有被保存，无法恢复。
// 猜一个会让「谁在处理」凭空出现，而固定回到 open 至少语义诚实：这张工单
// 重新进入待认领队列。
func (s *Service) Reopen(ctx context.Context, actor Actor, ticketID uint64) error {
	if err := s.ready(); err != nil {
		return err
	}
	if err := actor.Validate(); err != nil {
		return err
	}
	if actor.Role == RoleSystem {
		// 系统自动闭单不产生重开；允许它会让「重开」统计里混入无人发起的动作。
		return errs.New(errs.CodeTKTStatusInvalid, "系统操作不可重开工单")
	}
	if ticketID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "工单 ID 不能为 0")
	}

	t, err := s.loadVisible(ctx, actor, ticketID)
	if err != nil {
		return err
	}
	if !t.Status.CanReopen() {
		// 未关闭的工单没有「重开」语义：它已经在处理队列里。
		//
		// **409 而不是 422**：契约（`clientReopenTicket` / `adminReopenTicket`）
		// 只声明 204 与 409，没有 422。语义上这也确实是 409——请求参数没错，
		// 是对象当前状态做不了这个动作，客户端应「刷新后重试」而不是「改参数重发」。
		// 422 会让按契约写的 409 分支永远不触发。
		//
		// 错误码复用 `CodeIDNConflict`（标题「当前状态不允许该操作」）：
		// `platform/errs` 没有 TKT 域的冲突码，而本批不允许改 platform。
		// 先例：`internal/catalog/marketing_group.go` / `cpu_model.go` 在同样的
		// 边界下做了同一取舍。补上 `TKT_CONFLICT` 后只需改这一处（已入 coordinatorTodo）。
		return errs.Newf(errs.CodeIDNConflict,
			"工单 %d 当前状态为 %s，只有已关闭的工单可以重开", t.ID, t.Status)
	}

	affected, rerr := s.repo.Reopen(ctx, t.ID)
	if rerr != nil {
		return fmt.Errorf("ticket: 重开工单失败: %w", rerr)
	}
	if affected == 0 {
		// 读后写窗口里状态被改过（另一名客服刚把它重开、或客户重新提交后又关闭）。
		// 对客户端而言正确动作是「刷新后重试」，与 409 的语义完全一致；
		// 仍用 `CodeIDNConflict` 的理由见上方 CanReopen 分支。
		return errs.Newf(errs.CodeIDNConflict,
			"工单 %d 状态已被并发修改，请刷新后重试", t.ID)
	}
	return nil
}

// AutoClose 是自动闭单用的**幂等**关闭入口（C-TKT-008）。
//
// 已关闭时返回 (false, nil) 而不是错误：调度器按索引扫描一批候选工单，
// 扫描结果与真正执行之间工单可能被客户关掉，此时把它记成失败会让每轮调度
// 都产生一批假告警，运维很快会学会忽略这个任务。返回 bool 让调用方统计
// 「本轮实际关闭了多少」。
func (s *Service) AutoClose(ctx context.Context, ticketID uint64) (bool, error) {
	if err := s.ready(); err != nil {
		return false, err
	}
	if ticketID == 0 {
		return false, errs.New(errs.CodePLTValidationFailed, "工单 ID 不能为 0")
	}
	t, err := s.repo.GetTicket(ctx, ticketID)
	if err != nil {
		if errors.Is(err, ErrTicketNotFound) {
			return false, errs.Newf(errs.CodeTKTNotFound, "工单 %d 不存在", ticketID)
		}
		return false, fmt.Errorf("ticket: 读取工单失败: %w", err)
	}
	if t.Status.Closed() {
		return false, nil
	}
	actor := Actor{Role: RoleSystem}
	if err := s.Transition(ctx, actor, ticketID, StatusClosed); err != nil {
		// 并发关闭：Transition 的 CAS 失败会报状态非法，但对自动闭单而言
		// 目标已经达成，同样按「本轮未关闭」处理。
		if e := errs.As(err); e != nil && e.Code == errs.CodeTKTStatusInvalid {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Assign 指派客服。
//
// 指派到 open 工单会同时推进到 in_progress：工单进了某人的工作台就不再是
// 「无人接手」，继续标 open 会让「待认领」列表与实际工作量不符。
// 已解决（resolved）的工单不允许再指派——那会让「谁处理的」变成两个答案。
func (s *Service) Assign(ctx context.Context, actor Actor, ticketID, assigneeID uint64) error {
	if err := s.ready(); err != nil {
		return err
	}
	if err := actor.Validate(); err != nil {
		return err
	}
	if actor.Role != RoleStaff {
		return errs.New(errs.CodeTKTStatusInvalid, "只有员工可以指派工单")
	}
	if ticketID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "工单 ID 不能为 0")
	}
	if assigneeID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "被指派的客服 ID 不能为 0")
	}
	t, err := s.loadVisible(ctx, actor, ticketID)
	if err != nil {
		return err
	}
	var next Status
	switch t.Status {
	case StatusOpen:
		next = StatusInProgress
	case StatusInProgress:
		// 改派：状态不变，只换人
		next = StatusInProgress
	case StatusResolved, StatusClosed:
		// 已解决/已关闭的工单再指派，会让「谁处理的」出现第二个答案。
		return errs.Newf(errs.CodeTKTStatusInvalid,
			"工单 %d 处于 %s，不能指派（只有 open/in_progress 可指派）", t.ID, t.Status)
	default:
		// 库里的状态编码越界：数据损坏，按非法状态拒绝而不是猜一个目标状态。
		return errs.Newf(errs.CodeTKTStatusInvalid,
			"工单 %d 的状态编码 %d 非法", t.ID, uint8(t.Status))
	}
	affected, err := s.repo.Assign(ctx, t.ID, assigneeID, t.Status, next)
	if err != nil {
		return fmt.Errorf("ticket: 指派工单失败: %w", err)
	}
	if affected == 0 {
		return errs.Newf(errs.CodeTKTStatusInvalid,
			"工单 %d 状态已被并发修改，请刷新后重试", t.ID)
	}
	return nil
}

// RecallReply 召回回复。
//
// 召回只做标记（recalled_at），不物理删除：工单是纠纷处理证据，删掉的正文
// 无法向审计解释「当时到底说了什么」；对客户不展示即可。
//
// 只允许召回**本人**的回复。员工的召回同样走这里（C-TKT-006），因此不按角色
// 额外区分——按作者判定已经足够，且能避免「员工可以召回客户发言」这种越权。
func (s *Service) RecallReply(ctx context.Context, actor Actor, replyID uint64) error {
	if err := s.ready(); err != nil {
		return err
	}
	if err := actor.Validate(); err != nil {
		return err
	}
	if actor.Role == RoleSystem {
		return errs.New(errs.CodeTKTStatusInvalid, "系统操作不可召回回复")
	}
	if replyID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "回复 ID 不能为 0")
	}
	r, err := s.repo.GetReply(ctx, replyID)
	if err != nil {
		if errors.Is(err, ErrReplyNotFound) {
			return errs.Newf(errs.CodePLTValidationFailed, "回复 %d 不存在", replyID)
		}
		return fmt.Errorf("ticket: 读取回复失败: %w", err)
	}
	// 客户对本人回复的召回前，仍要确认该回复所在的工单对他可见；否则
	// 只要猜中回复 ID 就能通过「召回成功 / 不存在」的差异确认他人工单内容。
	if _, verr := s.loadVisible(ctx, actor, r.TicketID); verr != nil {
		return verr
	}
	if r.AuthorID != actor.ID {
		return errs.New(errs.CodeTKTStatusInvalid, "只能召回本人的回复")
	}
	if r.RecalledAt != nil {
		return errs.Newf(errs.CodeTKTStatusInvalid, "回复 %d 已被召回，不能重复召回", r.ID)
	}
	// 召回时间窗：只允许召回发出后 2 分钟内的回复（C-TKT-006 的「两分钟内」）。
	// 超出窗口的回复已构成纠纷证据，不能撤回——客服的撤回动作应走审核而非自助召回。
	if !r.CreatedAt.IsZero() && s.clock().Sub(r.CreatedAt) > recallWindow {
		return errs.Newf(errs.CodeTKTStatusInvalid,
			"回复 %d 已超过 %s 召回时限，无法召回", r.ID, recallWindow)
	}
	affected, err := s.repo.RecallReply(ctx, r.ID, actor.ID, s.clock())
	if err != nil {
		return fmt.Errorf("ticket: 召回回复失败: %w", err)
	}
	if affected == 0 {
		return errs.Newf(errs.CodeTKTStatusInvalid,
			"回复 %d 已被并发召回，请刷新后重试", r.ID)
	}
	return nil
}

// ready 防零值 Service 与 nil 依赖。
//
// 零值 Service 只可能是因为调用方绕过了 New（字面量构造、结构体嵌入等），
// 此时 repo 为 nil，放行只会换来 nil 解引用 panic——panic 会把同一进程里
// 其他请求一起带走，而一次可定位的 500 不会。
func (s *Service) ready() error {
	if s == nil || s.repo == nil || s.clock == nil {
		return errs.New(errs.CodePLTInternal,
			"ticket: Service 未初始化（必须用 New 构造）")
	}
	return nil
}

// loadVisible 读取工单并校验可见性。
//
// 不存在与无权访问**返回同一个错误**：区分两者等于给了「工单 ID 是否存在」
// 的探测接口，攻击者可以据此枚举全站工单量级与提交节奏。
func (s *Service) loadVisible(ctx context.Context, actor Actor, ticketID uint64) (*Ticket, error) {
	t, err := s.repo.GetTicket(ctx, ticketID)
	if err != nil {
		if errors.Is(err, ErrTicketNotFound) {
			return nil, errs.Newf(errs.CodeTKTNotFound, "工单 %d 不存在", ticketID)
		}
		return nil, fmt.Errorf("ticket: 读取工单失败: %w", err)
	}
	if t == nil || !t.VisibleTo(actor) {
		return nil, errs.Newf(errs.CodeTKTNotFound, "工单 %d 不存在", ticketID)
	}
	return t, nil
}

// roleMayTransition 回答「该角色能否走向目标状态」。
//
// 客户只能关闭：把工单标成「已解决」是员工确认故障修复的动作，客户单方面
// 标解决会让「已解决但客户仍来追问」的工单占满待关闭队列。系统只能关闭
// （自动闭单），不能推进到 in_progress/resolved——那需要真实员工判断。
func roleMayTransition(role Role, to Status) bool {
	switch role {
	case RoleClient:
		return to == StatusClosed
	case RoleStaff:
		return to.Valid()
	case RoleSystem:
		return to == StatusClosed
	}
	return false
}
