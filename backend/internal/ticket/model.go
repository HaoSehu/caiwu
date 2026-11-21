// Package ticket 实现工单域的领域内核：会员提交问题、客户与员工双方回复、
// 单向状态流转（C-TKT-001~008 的领域部分）。
//
// # 域边界
//
// 本域只持有跨域对象的 **ID**：user_id（identity 会员）、service_id（catalog
// 服务实例）、assignee_id（identity 管理员）、回复人 user_id。不持有这些对象
// 的实体，也不建跨域外键——会员改昵称、服务被删都不应在本域留下副本，否则
// 工单里的名字会与服务详情页不一致，且删除服务要先扫全站工单。
//
// 需要跨域信息时由 `cmd/` 组装：先查好再传进来，或由 HTTP 层拼装视图。
// 本包只允许依赖 stdlib、internal/platform 与 db/gen（域隔离硬规则）。
//
// # 不变量（model 校验 + service 写入路径共同保证）
//
//  1. **通用状态图单向**：open → in_progress → resolved → closed。
//     唯一允许的「跨步」迁移是直接关闭（任意未关闭态 → closed）——自动闭单
//     （C-TKT-008）与客户主动关闭都是终态动作，跨步只会走向终点，不会让状态
//     往返。
//
//     **重开（closed → open）是一条独立的、受控的回流边，不在通用状态图里**：
//     契约（`clientReopenTicket` / `adminReopenTicket`，旧系统 C-TKT-003）要求
//     它存在，而把它塞进 `CanTransitionTo` 会让「逐级前进」这条不变量对**所有**
//     调用方（指派、流转、自动闭单）同时失效。因此：
//     - `Status.CanTransitionTo` / `Service.Transition` 仍然拒绝 closed → 任意；
//     - 只有 `Service.Reopen` 能走这条边，且只允许 closed → open；
//     - 重开**不恢复**关闭前的中间状态（in_progress / resolved 已不在库里，
//     猜一个会让解决时长与首次响应统计错位），固定回到 open。
//
//     # 统计口径必须显式处理重开（迁移差异，旧系统同样如此）
//
//     有了这条边，「按 status 单调」的统计不再天然成立：`GetTicketSummary`
//     的 closed 计数会在重开后下降，解决时长若按「closed_at − created_at」
//     计算，被重开过的工单会丢掉第一段处理时间。当前统计只数**当下**状态，
//     因此口径自洽；将来做时长类指标时必须按「重开次数」或「最后一次关闭」
//     取数，不能假设一张工单只关闭一次。
//
//  2. **已关闭的工单不可再回复**：否则「最后一条回复」永远晚于关闭时间，工单
//     永远关不掉；自动闭单刚扫完也会被下一封回复立刻推翻。
//
//  3. **回复分客户 / 员工两类**，员工回复必须记录 operator（落在 user_id 列，
//     沿用旧表结构，不新增列——新增 operator 列会让 ETL 面对「user_id 与
//     operator_id 谁才是作者」的二义性）。客户只能操作自己的工单，越权一律
//     按「不存在」处理，避免探测他人工单是否存在。
//
//  4. **关闭来源不可伪造**：客户只能以 client 关闭、员工以 admin 关闭、系统
//     自动闭单以 auto 关闭。close_reason 是审计字段，客户端不能自称 auto——
//     否则「自动闭单」的统计会混入用户主动关闭。
//
// # 金额
//
// 本域没有金额列。若后续加补偿、赔付等字段，同样用 int64 分，禁用 float。
package ticket

import (
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// 字段长度上限。
//
// 与迁移表结构逐一对齐（000016_ticket.up.sql）：
// subject VARCHAR(200)、department VARCHAR(30)。这些上限必须在这里先拦一次，
// 不能指望 MySQL：严格模式下超长写入报 1406 被适配器包成内部错误（500），
// 客户端拿不到「哪个字段太长」的定位信息；非严格模式则会静默截断，用户看到
// 的标题与提交的不同。
const (
	// MaxSubjectRunes 是工单标题上限。
	//
	// **取 spec 的 128，而不是列的 VARCHAR(200)**：契约
	// （clientCreateTicket.subject.maxLength）是唯一真源，实现比契约宽松会让
	// 「150 字标题能提交成功」这种请求在通过服务端后被前端/客户端校验判成非法，
	// 双方对同一份数据给出不同结论。列宽 200 是上限，不是许可——超出 128 的
	// 输入在写库前就该被拒。
	//
	// 这里仍必须自己拦一次，不能指望 MySQL：严格模式下超长写入报 1406 被适配器
	// 包成内部错误（500），客户端拿不到「哪个字段太长」的定位信息；非严格模式
	// 则会静默截断，用户看到的标题与提交的不同。
	MaxSubjectRunes = 128
	// MaxDepartmentRunes 是受理部门上限（VARCHAR(30) 按字符计）
	MaxDepartmentRunes = 30
	// DefaultDepartment 是未指定部门时的默认值（与旧库 DEFAULT 'support' 一致）
	DefaultDepartment = "support"
	// MaxReplyContentRunes 是回复正文上限。
	//
	// 列为 TEXT（64KB 字节）。中英文混排时 20000 个字符约 60KB，仍留得下余量；
	// 放宽到「字节数」会让纯中文回复的上限突然降到 21845 字，两侧表现不一致。
	MaxReplyContentRunes = 20000
	// MaxAttachments 是单条回复的附件数上限。
	//
	// **取 spec 的 10，而不是旧 Laravel 的 9**：`clientCreateTicketReply.attachments`
	// 与 `adminCreateTicketReply.attachment_ids` 两处都声明 `maxItems: 10`，契约是
	// 唯一真源。实现若仍按 9 拦，传 10 个附件的请求会在通过前端校验后被服务端
	// 拒绝，双方对同一份输入给出不同结论。旧系统 `TicketService::normalizeAttachments`
	// 的 `> 9` 是历史口径，不构成新契约依据。
	//
	// 只限制条数、不限制总体积：总体积由存储层配额管，这里拦的是「一次塞几百个
	// 附件」这种明显异常、且在 JSON 列里会直接撑爆行的形态。
	MaxAttachments = 10
	// MaxAttachmentNameRunes 是附件显示名上限
	MaxAttachmentNameRunes = 255
	// MaxAttachmentURLRunes 是附件地址上限
	MaxAttachmentURLRunes = 2048
	// MaxAttachmentBytes 是单个附件体积上限（20 MiB），字节而非 float。
	MaxAttachmentBytes = int64(20 << 20)
)

// Status 是工单生命周期状态，**编码与旧库 status TINYINT 逐位对齐**。
//
// 为什么沿用 0..3 而不是新起一套字符串码：迁移脚本刻意保留旧编码（见
// 000016_ticket.up.sql 的「旧状态位按原样保留为 TINYINT 编码」），ETL 只需
// 原样搬运一列；域内若换成字符串，每次读写都要多一层映射，映射漏掉一个值
// 历史行就会在读取时被判为非法——而历史行是不可再生的事实。
//
// 旧列注释把 1/2 写成「客户回复 / 员工回复」，那是**上一句是谁说的**，不是
// 生命周期位置。新系统把两个含义拆开：
//   - 生命周期只表达「推进到哪一步」（open → in_progress → resolved → closed）；
//   - 「最后回复方」从 ticket_replies 最新一行派生，不占状态位。
//
// 继续把两者塞进同一列，会导致「员工已接手但还没说话」与「员工说过话」无法
// 区分——自动闭单按「长时间无员工响应」筛选时会漏单。
type Status uint8

const (
	// StatusOpen 已开启，尚无员工接手
	StatusOpen Status = 0
	// StatusInProgress 处理中（员工已接手）
	StatusInProgress Status = 1
	// StatusResolved 已解决，等待关闭
	StatusResolved Status = 2
	// StatusClosed 已关闭（终态）
	StatusClosed Status = 3
)

// Valid 报告状态编码是否合法。
func (s Status) Valid() bool {
	return s <= StatusClosed
}

// Closed 报告是否为终态。
func (s Status) Closed() bool { return s == StatusClosed }

// CanReply 报告该状态是否允许追加回复。
//
// 只有终态禁止回复。resolved 仍允许回复：员工常要在结单前补一句说明，
// 客户也可能补充信息；把它也禁掉会逼着员工先关闭再重开（而重开不存在）。
func (s Status) CanReply() bool { return s.Valid() && !s.Closed() }

// Next 返回单向状态机里的下一个状态。
//
// 第二个返回值为 false 表示已是终态。调用方**不得**把「无下一状态」当成
// 循环回 open 的许可——那正是不可逆性的反面。
func (s Status) Next() (Status, bool) {
	if !s.Valid() || s.Closed() {
		return s, false
	}
	return s + 1, true
}

// CanTransitionTo 报告能否从当前状态迁移到 to。
//
// 规则集中在类型上而不是散落在 service：关闭之外的迁移必须**逐级前进**，
// 允许跨步就等于允许跳过 in_progress，解决时长与首次响应时长都会失去意义。
// 关闭是唯一例外（任意未关闭态 → closed），见包注释不变量 1。
//
// **重开不在本方法里**：closed → open 只由 `CanReopen` + `Service.Reopen` 表达。
// 把回流边混进这张图，任何调用 `Transition` 的代码路径（指派、流转、自动闭单）
// 都会同时获得重开能力，而它们各自的角色判定并不覆盖这种语义。
//
// 角色限制（谁能做哪一步）不在类型里——它需要操作人身份，由 service 判定；
// 本方法只回答「状态图上有没有这条边」。
func (s Status) CanTransitionTo(to Status) bool {
	if !s.Valid() || !to.Valid() || s.Closed() {
		return false
	}
	if to == StatusClosed {
		return true
	}
	next, ok := s.Next()
	return ok && next == to
}

// CanReopen 报告当前状态能否被重开（唯一来源：已关闭）。
//
// 只有终态可重开。未关闭的工单本来就在处理队列里，对它「重开」没有语义，
// 放行只会让客户端以为发生了状态变化。重开后的目标状态固定为 `StatusOpen`，
// 不由调用方指定——见包注释不变量 1。
func (s Status) CanReopen() bool { return s.Closed() }

// String 返回便于日志与错误文案的英文名。
func (s Status) String() string {
	switch s {
	case StatusOpen:
		return "open"
	case StatusInProgress:
		return "in_progress"
	case StatusResolved:
		return "resolved"
	case StatusClosed:
		return "closed"
	}
	return fmt.Sprintf("status(%d)", uint8(s))
}

// Priority 是工单优先级，编码与旧库 priority TINYINT 对齐（1..4）。
//
// 零值 0 在 Go 里天然代表「未指定」，但**不是合法优先级**：DB 有
// CHECK(priority BETWEEN 1 AND 4)，写 0 会被 MySQL 拒绝。Create 把 0 归一为
// 低优先级（用户不选就是低），其余越界值一律拒绝——静默夹紧到 4 会让用户以为
// 自己提交了「紧急」。
//
// # 对外名称以 spec 为准（`normal`，不是 `medium`）
//
// api/openapi.yaml 的三处 priority 枚举（clientCreateTicket 入参、Ticket.priority、
// AdminTicket 继承的同一枚举）都写作 `[low, normal, high, urgent]`。契约是唯一
// 真源，因此 String() 输出 `normal`：若继续输出 `medium`，客户端收到的响应值不在
// 自己那份 enum 里（TypeScript 侧会判为越界）；若反过来接受 `medium` 入参，
// 同一个状态就有了两个名字，之后每处比较都要多写一个分支。
//
// DB 编码 2 不变：这一列是 TINYINT，名称只活在传输层。
type Priority uint8

const (
	// PriorityLow 低
	PriorityLow Priority = 1
	// PriorityNormal 中（spec 名称 `normal`，DB 编码 2）
	PriorityNormal Priority = 2
	// PriorityHigh 高
	PriorityHigh Priority = 3
	// PriorityUrgent 紧急
	PriorityUrgent Priority = 4
)

// PriorityMedium 是 PriorityNormal 的**旧名**，只保留给既有调用点。
//
// Deprecated: 用 PriorityNormal。名称 `medium` 与 spec 枚举不符，
// 新代码不得再引用它。
const PriorityMedium = PriorityNormal

// Valid 报告优先级编码是否合法。
func (p Priority) Valid() bool { return p >= PriorityLow && p <= PriorityUrgent }

// String 返回优先级名（与 spec 枚举逐字一致）。
func (p Priority) String() string {
	switch p {
	case PriorityLow:
		return "low"
	case PriorityNormal:
		return "normal"
	case PriorityHigh:
		return "high"
	case PriorityUrgent:
		return "urgent"
	}
	return fmt.Sprintf("priority(%d)", uint8(p))
}

// CloseReason 是工单关闭来源，取值与 DB CHECK 一致（admin / client / auto）。
//
// 独立成类型而不是裸字符串：close_reason 是审计字段，错误的取值会污染
// 「自动闭单」与「用户主动关闭」的统计，且这类错误一旦落库就无法从工单本身
// 看出来。
type CloseReason string

const (
	// CloseByAdmin 员工关闭
	CloseByAdmin CloseReason = "admin"
	// CloseByClient 客户主动关闭
	CloseByClient CloseReason = "client"
	// CloseByAuto 系统自动闭单（C-TKT-008）
	CloseByAuto CloseReason = "auto"
)

// Valid 报告关闭来源是否合法。
func (r CloseReason) Valid() bool {
	switch r {
	case CloseByAdmin, CloseByClient, CloseByAuto:
		return true
	}
	return false
}

// Role 是操作人身份。
type Role uint8

const (
	// RoleClient 会员（客户端）
	RoleClient Role = 1
	// RoleStaff 管理员 / 客服
	RoleStaff Role = 2
	// RoleSystem 系统任务（自动闭单），不得对应任何真实账号
	RoleSystem Role = 3
)

// Valid 报告角色是否合法。
func (r Role) Valid() bool { return r >= RoleClient && r <= RoleSystem }

// Actor 是一次工单操作的操作人。
//
// System 的 ID 必须为 0：自动闭单拿不到真实账号，若允许填某个管理员 ID，
// 审计里就会出现「系统以某人身份关闭」的假记录，责任无法追溯。
type Actor struct {
	Role Role
	// ID 客户为会员 ID，员工为管理员 ID，系统为 0
	ID uint64
}

// Validate 校验操作人自洽。
func (a Actor) Validate() error {
	if !a.Role.Valid() {
		return errs.Newf(errs.CodeTKTStatusInvalid, "未知的操作人角色 %d", uint8(a.Role))
	}
	if a.Role == RoleSystem {
		if a.ID != 0 {
			return errs.Newf(errs.CodeTKTStatusInvalid,
				"系统操作人不得携带账号 ID（收到 %d），否则审计里会出现冒名记录", a.ID)
		}
		return nil
	}
	if a.ID == 0 {
		return errs.New(errs.CodeTKTStatusInvalid, "操作人 ID 不能为 0（无法审计是谁做的）")
	}
	return nil
}

// Ticket 是工单聚合根。
type Ticket struct {
	ID         uint64
	UserID     uint64
	Department string
	Subject    string
	Priority   Priority
	Status     Status
	// ServiceID 关联服务（catalog 域，跨域只存 ID）
	ServiceID *uint64
	// AssigneeID 指派客服（identity 域管理员，跨域只存 ID）
	AssigneeID *uint64
	// CreatedAt / UpdatedAt 由 service 写入；历史行可能为 NULL（旧库两列可空），
	// 适配器读出来按零值处理，展示层自行决定如何呈现「创建时间不详」。
	CreatedAt time.Time
	UpdatedAt time.Time
	// CloseReason 历史行可能为 nil（旧库存在 status=3 但 close_reason 为空的行），
	// 因此不能要求「已关闭必有原因」——那会让 ETL 整批失败。
	CloseReason *CloseReason
}

// Validate 校验工单自身一致性。
//
// 用于写入前自检与适配器读取后的兜底：脏行（越界优先级、非法状态码、
// 未关闭却带关闭原因）一旦进入状态机，后续判断都建立在错误前提上。
func (t *Ticket) Validate() error {
	if t == nil {
		return errs.New(errs.CodePLTValidationFailed, "工单不能为 nil")
	}
	if t.UserID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "工单必须归属会员（userID 不能为 0）")
	}
	if n := utf8.RuneCountInString(t.Subject); n == 0 || n > MaxSubjectRunes {
		return errs.Newf(errs.CodePLTValidationFailed,
			"工单标题长度必须在 1..%d 之间（当前 %d）", MaxSubjectRunes, n)
	}
	if n := utf8.RuneCountInString(t.Department); n == 0 || n > MaxDepartmentRunes {
		return errs.Newf(errs.CodePLTValidationFailed,
			"受理部门长度必须在 1..%d 之间（当前 %d）", MaxDepartmentRunes, n)
	}
	if !t.Priority.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"工单优先级 %d 非法，合法范围 1..4", uint8(t.Priority))
	}
	if !t.Status.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "工单状态 %s 非法", t.Status)
	}
	if t.CloseReason != nil {
		if !t.CloseReason.Valid() {
			return errs.Newf(errs.CodePLTValidationFailed,
				"关闭来源 %q 非法，合法值 admin/client/auto", string(*t.CloseReason))
		}
		// 未关闭却带关闭原因：说明状态或原因之一被绕过写入路径改过。
		// 放行会让「按 close_reason 统计关闭来源」与「按 status 统计」互相矛盾。
		if !t.Status.Closed() {
			return errs.Newf(errs.CodePLTValidationFailed,
				"工单状态为 %s 却携带关闭来源 %q（数据不一致）", t.Status, string(*t.CloseReason))
		}
	}
	return nil
}

// VisibleTo 报告 actor 是否有权读写该工单。
//
// 客户只能看到自己的工单；员工与系统不受限制（管理端列表需要全量，
// 自动闭单也需要扫全量）。客户越权时调用方应返回「不存在」而不是「无权限」
// ——存在性本身就是信息（可用来枚举他人工单 ID 区间）。
func (t *Ticket) VisibleTo(a Actor) bool {
	if t == nil {
		return false
	}
	switch a.Role {
	case RoleStaff, RoleSystem:
		return true
	case RoleClient:
		return a.ID != 0 && t.UserID == a.ID
	}
	return false
}

// Attachment 是回复附件的展示元数据。
//
// 只存元数据、不存二进制：文件本身进对象存储，本表 JSON 列只留「怎么找到它」。
// 体积用 int64 字节，禁用 float——float 在 20MiB 量级虽精确，但把「字节数」
// 这类整数量写成浮点是不必要的精度风险，且与全项目金额/容量约定不一致。
type Attachment struct {
	Name      string
	URL       string
	SizeBytes int64
}

// Validate 校验单个附件。
func (a Attachment) Validate() error {
	if n := utf8.RuneCountInString(a.Name); n == 0 || n > MaxAttachmentNameRunes {
		return errs.Newf(errs.CodePLTValidationFailed,
			"附件名长度必须在 1..%d 之间（当前 %d）", MaxAttachmentNameRunes, n)
	}
	if n := utf8.RuneCountInString(a.URL); n == 0 || n > MaxAttachmentURLRunes {
		return errs.Newf(errs.CodePLTValidationFailed,
			"附件地址长度必须在 1..%d 之间（当前 %d）", MaxAttachmentURLRunes, n)
	}
	if a.SizeBytes < 0 {
		return errs.Newf(errs.CodePLTValidationFailed, "附件体积不能为负（收到 %d 字节）", a.SizeBytes)
	}
	if a.SizeBytes > MaxAttachmentBytes {
		return errs.Newf(errs.CodePLTValidationFailed,
			"附件体积 %d 字节超过上限 %d 字节", a.SizeBytes, MaxAttachmentBytes)
	}
	return nil
}

// validateAttachments 校验附件列表。
func validateAttachments(items []Attachment) error {
	if len(items) > MaxAttachments {
		return errs.Newf(errs.CodePLTValidationFailed,
			"单条回复最多 %d 个附件（收到 %d 个）", MaxAttachments, len(items))
	}
	for i := range items {
		if err := items[i].Validate(); err != nil {
			return err
		}
	}
	return nil
}

// Reply 是工单回复。
type Reply struct {
	ID       uint64
	TicketID uint64
	// AuthorID 是回复人。员工回复时它是**管理员 ID（operator）**——
	// 旧表只有 user_id 一列，沿用它可以避免 ETL 面对「两个人格谁是作者」。
	AuthorID uint64
	// IsStaff 区分客户 / 员工回复
	IsStaff bool
	// Content 保留用户原始输入（只做「去空白后非空」校验，不改写正文）
	Content     string
	Attachments []Attachment
	// QuoteReplyID 引用的回复（同域自引用）
	QuoteReplyID *uint64
	// RecalledAt 非空表示已召回；召回是标记而非删除，保证审计可追溯
	RecalledAt *time.Time
	CreatedAt  time.Time
}

// Validate 校验回复自身一致性。
func (r *Reply) Validate() error {
	if r == nil {
		return errs.New(errs.CodePLTValidationFailed, "回复不能为 nil")
	}
	if r.TicketID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "回复必须挂在工单上（ticketID 不能为 0）")
	}
	if r.AuthorID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "回复人 ID 不能为 0")
	}
	if n := utf8.RuneCountInString(r.Content); n == 0 || n > MaxReplyContentRunes {
		return errs.Newf(errs.CodePLTValidationFailed,
			"回复正文长度必须在 1..%d 之间（当前 %d）", MaxReplyContentRunes, n)
	}
	return validateAttachments(r.Attachments)
}

// 仓储哨兵错误。
//
// 适配器必须把 sql.ErrNoRows 翻译成这些哨兵，service 才能区分「不存在」
// （404，可向客户端明说）与「读库失败」（500，只进日志）。两者混用会把一次
// 数据库抖动报成「工单不存在」，用户会以为工单被删了。
var (
	// ErrTicketNotFound 表示工单不存在
	ErrTicketNotFound = errors.New("ticket: 工单不存在")
	// ErrReplyNotFound 表示回复不存在
	ErrReplyNotFound = errors.New("ticket: 回复不存在")
	// ErrTicketClosed 表示目标工单已关闭，写入被拒绝。
	//
	// 由适配器在**写入语句内部**判定并返回（条件 INSERT），而不是 service 先读
	// 状态再写：两步之间工单可能被关闭，届时会出现「关闭之后又长出一条回复」，
	// 且这条回复的时间戳晚于关闭时间，审计无法判断谁错。
	ErrTicketClosed = errors.New("ticket: 工单已关闭")
)

// closeReasonForRole 返回某角色关闭工单时必须使用的原因。
//
// 映射写成表而不是让调用方传原因：关闭来源由**操作人身份**唯一决定，
// 允许调用方自选就给伪造留下了入口。
func closeReasonForRole(role Role) (CloseReason, bool) {
	switch role {
	case RoleClient:
		return CloseByClient, true
	case RoleStaff:
		return CloseByAdmin, true
	case RoleSystem:
		return CloseByAuto, true
	}
	return "", false
}
