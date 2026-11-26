// 本文件是 ticket 域「剩余端点」的 HTTP 适配层（并行批次，见 BATCH-PLAN.md）。
//
// # 覆盖范围（api/openapi.yaml 里路径含 /tickets 且 x-implemented: false 的全部 operation）
//
//	GET  /api/v1/client/tickets/{id}/replies   clientListTicketReplies
//	POST /api/v1/client/tickets/attachments    clientUploadTicketAttachment
//	GET  /api/v1/admin/tickets/summary         adminGetTicketSummary
//	GET  /api/v1/admin/tickets/{id}            adminGetTicket
//	POST /api/v1/admin/tickets/{id}/replies    adminCreateTicketReply
//	POST /api/v1/admin/tickets/{id}/close      adminCloseTicket
//
// # 刻意不实现的两条 spec 端点
//
//   - `POST /client/tickets/{id}/reopen` 与 `POST /admin/tickets/{id}/reopen`：
//     **已实现**（见本文件末尾的 handleClientReopen / handleAdminReopen 与
//     service.go 的 `Service.Reopen`）。此处保留标题是为了让读者知道这一节曾
//     长期存在「不提供重开」的裁决——它已被契约与旧系统行为推翻：
//     `api/openapi.yaml` 两条 operation 一直存在，旧 Laravel v2 的
//     `TicketService::reopen` 也一直可用（仅已关闭可重开、清空 close_reason）。
//     重开作为**独立受控入口**实现，通用状态图仍是单向的（见 model.go 不变量 1）。
//   - 旧 Laravel v2 的 `GET /client/tickets/service-options`、
//     `POST /client/tickets/{id}/replies/{reply}/recalls`、
//     `POST /admin/tickets/{id}/replies/{replyId}/recalls` 在**新契约里没有
//     任何路径**（已逐条核对 openapi.yaml）。召回的服务层与仓储
//     （`Service.RecallReply` / `Repository.RecallReply`）已就绪，缺的只是
//     契约路径与路由，补契约后即可接线；「服务选项」需要读 catalog 域的服务
//     列表，同样等契约确认形状后再做。
//
// # 为什么是独立的 Handler 类型
//
// 本批次允许修改的文件只有 `internal/ticket/client_extra.go` 与
// `cmd/adapter/ticket_extra.go`；既有的 `http.go` 不能动，因此不能往它的
// `MountClient` / `MountAdmin` 里加路由。与 billing 的 `AdminExtraHandler`
// 同一先例：这里提供 `ExtraHandler` + `MountClientExtra` / `MountAdminExtra`，
// 由装配层在已挂载的基础 handler 之外**追加**一次挂载（路径不重叠，chi 不会冲突）。
//
// 身份、越权、错误映射**全部复用** `Handler` 的既有实现（`clientActor` /
// `staffActor` / `writeError` / `reader` / `svc`）。不复制一份 claims 解析：
// 「解析失败一律 403、绝不回退 0」的口径必须全域一致，两份实现迟早漂移。
//
// # 装配清单（协调者在串行收口阶段必须完成）
//
// 本批次不允许改 `cmd/api/routes.go`，因此以下接线由协调者统一做：
//
//  1. 在 `buildHandlers` 里构造（`h.ticket` 是既有 handler；`extraRepo` 同时满足
//     ReplyPager / ReplyFetcher / TicketPeopleReader / TicketSummaryReader）：
//
//     extraRepo, err := adapter.NewTicketExtraRepo(db)
//     extra, err := ticket.NewExtraHandler(ticket.ExtraDeps{
//     Base:     h.ticket,              // 复用身份与错误映射
//     Replies:  extraRepo,             // ReplyPager
//     Fetcher:  extraRepo,             // ReplyFetcher（嵌入 TicketRepo 的 GetReply）
//     People:   extraRepo,             // TicketPeopleReader
//     Summary:  extraRepo,             // TicketSummaryReader
//     Uploader: nil,                   // 无存储实现 → 上传端点返回「尚未实现」
//     })
//
//  2. 在 client group 里 `extra.MountClientExtra(r)`、admin group 里
//     `extra.MountAdminExtra(r)`（各追加一次，路径与既有 Mount* 不重叠）。
//
//  3. `apiRoutes` 增加六条（domain 一律 `"ticket"`、wired=true）：
//     GET  /client/tickets/{id}/replies
//     POST /client/tickets/attachments
//     GET  /admin/tickets/summary
//     GET  /admin/tickets/{id}
//     POST /admin/tickets/{id}/replies
//     POST /admin/tickets/{id}/close
//
//  4. 把 spec 中对应的 operation 的 `x-implemented` 改为 true
//     （否则 `cmd/spectest` 会判出双向漂移）。
//
//  5. `reopen` 两条**已实现**（本批新增），但**不在本条清单里**：它们由
//     独立的 `MountClientReopen` / `MountAdminReopen` 注册（见那两个方法的
//     说明）。接线时 `apiRoutes` 必须**同批**追加
//     `POST /client/tickets/{id}/reopen` 与 `POST /admin/tickets/{id}/reopen`
//     （domain 一律 `"ticket"`、wired=true），再挂载、再把 spec 两条 operation
//     的 `x-implemented` 改为 true。服务层与仓储见 `Service.Reopen` /
//     `Repository.Reopen`；迁移口径详见 model.go 不变量 1。
//
// # 已实现但**契约缺失**、因此暂不挂载的旧系统能力
//
//   - 撤回回复 `POST /client/tickets/{id}/replies/{reply}/recalls`（会员）与
//     `POST /admin/tickets/{id}/replies/{replyId}/recalls`（管理端）：
//     服务层 `Service.RecallReply` 与仓储 `Repository.RecallReply` 已实现并有
//     单测（两分钟内、仅本人、已召回不可重复）。新契约里没有这两条路径，
//     补进 openapi.yaml 后加两个 handler 即可，不需要动领域代码。
//   - 工单服务选项 `GET /client/tickets/service-options`：需要读 catalog 域的
//     服务列表（消费方接口 + cmd/adapter 投影，同 `identity.UserServiceLister`）。
//     旧实现的返回形状（id/name/service_name/product_name/domain/status/
//     status_label）没有进入新契约，先定契约再实现，避免又造一处「字段无处落库」。
//
// # 可选能力为什么用接口并允许 nil
//
// 分页回复、会员/客服摘要、统计摘要、上传存储都是**跨域或外部能力**：
//   - 回复分页与单条回读的数据在本域表上，但读取实现按既有约定放在 cmd/adapter；
//   - 会员/客服摘要属 identity 域（只读投影，跨域只存 ID 的硬规则不允许本域 JOIN）；
//   - 上传需要对象存储，本项目**没有**存储抽象（content 域的 MediaStore 只存在于注释里，
//     生产没有任何实现）。
//
// 用消费方接口（先例：`identity.UserServiceLister`）+ 装配层注入，nil 时按
// 「能力缺失」显式降级：统计摘要不挂路由；会员摘要不输出 user/assignee
// （省略而不是伪造空账号）；上传端点明确返回「尚未实现」而不是写入假记录。
package ticket

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
	"caiwu/reconstruction/internal/platform/mediafiles"
)

const (
	// maxTicketImageBytes 是上传工单图片的单文件上限（spec：≤ 5 MB）。
	//
	// 注意它**小于**域模型的 MaxAttachmentBytes（20 MiB，那是回复附件元数据的
	// 上限，历史数据已按该口径存在）。上传通道是新事实，按 spec 收紧到 5 MB。
	maxTicketImageBytes = 5 << 20
	// ticketUploadFormField 是 multipart 表单里的文件字段名（spec：file）。
	ticketUploadFormField = "file"
	// ticketUploadFormSlack 是 multipart 边界与表单头的余量。
	//
	// MaxBytesReader 限制的是**整个请求体**（含 boundary、part 头），若只给
	// 5 MB，恰好 5 MB 的文件会被 multipart 解析判成超限，用户看到的是
	// 「格式错误」而不是「文件太大」。
	ticketUploadFormSlack = 1 << 20
)

// ticketImageExtByType 是「嗅探出的 MIME 类型 → 扩展名」的**唯一真源**。
//
// 它同时承担两个职责：白名单（表里没有的类型一律拒绝）与扩展名推导
// （上传文件名为空/危险时用它兜底）。合成一张表的理由是两者必须同步：
// 若分成「允许集合」与「扩展名 switch」两份，新增一种类型时只改一处，
// 用户上传成功却拿到一个没有扩展名的文件——这种缺陷在测试里很难发现，
// 因为上传本身确实成功了。
var ticketImageExtByType = map[string]string{
	"image/jpeg": ".jpg",
	"image/png":  ".png",
	"image/webp": ".webp",
}

// allowedTicketImageType 报告嗅探出的类型是否在允许列表内。
//
// 不信客户端声明的 Content-Type：它只是一个可任意填写的表单字段。按前 512
// 字节的真实魔数嗅探，`evil.html` 改名成 `.png` 会得到 text/html 而被拒绝。
func allowedTicketImageType(contentType string) bool {
	_, ok := ticketImageExtByType[contentType]
	return ok
}

// ─────────────────────────────────────────────────────────────
// 消费方接口（装配层注入）
// ─────────────────────────────────────────────────────────────

// ReplyPager 是回复分页的读取能力。
//
// 实现方要求：
//   - `total` 与 `items` 使用**逐字相同**的 WHERE（都只按 ticket_id 过滤）；
//   - 排序固定为 `created_at ASC, id ASC`（与 ListReplies 一致），否则翻页会
//     漏行或重行；
//   - 已召回的回复照样返回（正文隐藏是 DTO 层的事，SQL 过滤会让总数变化）。
//
// 未注入时 handler 退回 `Reader.ListReplies` 全量读 + 内存切片：结果正确，
// 只是单张工单的回复很多时多读一次；不会变成错误页。
type ReplyPager interface {
	ListRepliesPage(ctx context.Context, ticketID uint64, limit, offset int32) ([]Reply, int64, error)
}

// ReplyFetcher 是单条回复的定点读取能力（管理端回复成功后回读响应体用）。
//
// 无行时返回 `ErrReplyNotFound`（不要 (nil, nil)）。
type ReplyFetcher interface {
	GetReply(ctx context.Context, id uint64) (*Reply, error)
}

// MemberBrief 是管理端工单详情里的会员摘要（已按 identity 域的口径脱敏）。
//
// 不携带 email / phone 明文：详情页只需要「是谁、叫什么、什么类型」；
// 手机号只取 migration 保证的 phone_masked 列。
//
// **Account 由适配器脱敏后再填入**：`identity_users.account` 是「手机号 / 邮箱 /
// 用户名」三合一（见 000014_identity.up.sql 的列注释），原样输出就等于把完整
// 手机号或邮箱放进了响应体，违反本批次的 PII 红线。用户名形态（不含 `@`、
// 不含连续数字）保持原样，因为脱敏它只会让客服认不出是谁；需要完整账号时走
// `GET /admin/identity/users/{id}`（identity 域的显式授权入口）。
type MemberBrief struct {
	ID      uint64
	Account string
	// DisplayName 展示名
	DisplayName string
	// PhoneMasked 只来自 DB 的 phone_masked 列，永不回填明文
	PhoneMasked  *string
	CustomerType string
}

// StaffBrief 是管理端工单详情里的指派客服摘要。
type StaffBrief struct {
	ID          uint64
	DisplayName string
}

// TicketPeopleReader 是会员/客服摘要的批量读取能力（identity 域，只读投影）。
//
// 不存在返回 (nil, nil)——调用方按「用户已删除」省略该对象，
// **绝不伪造空账号**（那会把「已删除」显示成「账号为空串」）。
type TicketPeopleReader interface {
	GetMemberBrief(ctx context.Context, id uint64) (*MemberBrief, error)
	GetStaffBrief(ctx context.Context, id uint64) (*StaffBrief, error)
}

// TicketSummary 是管理端工单统计（spec `TicketSummary` 的必填部分）。
//
// `avg_first_response_minutes` 刻意不在此结构里：spec 未把它列为 required，
// 而「首次响应」的口径（是否算内部备注、系统消息、已召回回复）没有定义。
// 在口径定下来之前计算一个数字，等于制造一个没人能解释的指标。
type TicketSummary struct {
	Open       int64
	InProgress int64
	Resolved   int64
	Closed     int64
	// Unassigned 是「未关闭且未指派」的工单数（待认领队列的规模）。
	Unassigned int64
	// ClientReply 是「等待客服响应」的工单数（status=客户回复）。
	//
	// 与 Open 的区别：Open 是「已开启但员工未接手」，ClientReply 是
	// 「员工已回复过、客户又追问」——两者都属于待客服处理，但运营口径不同。
	ClientReply int64
	// ClosedToday 是今日关闭的工单数（按 status=closed 且 updated_at 落在今日）。
	ClosedToday int64
	// Total 是工单总数（含已关闭）。
	Total int64
}

// TicketSummaryReader 是管理端统计摘要的读取能力。
type TicketSummaryReader interface {
	TicketSummary(ctx context.Context) (TicketSummary, error)
}

// AttachmentUpload 是一次工单图片上传的输入（文件字节已读入内存）。
type AttachmentUpload struct {
	// Actor 是上传人（客户端为会员，管理端为管理员）；存储实现据此做命名/配额。
	Actor       Actor
	Filename    string
	ContentType string
	Data        []byte
}

// UploadedAttachment 是存储实现返回的附件结果。
//
// ID 必须由实现给出（它是对外可见的附件标识），URL 必须是可直接展示的地址；
// 任一为空都按实现违约处理（500），不拿本地文件名伪造。
type UploadedAttachment struct {
	ID          string
	URL         string
	Filename    string
	ContentType string
	SizeBytes   int64
}

// AttachmentUploader 是文件存储的消费方接口。
//
// **本项目当前没有任何实现**（无对象存储 / 本地落盘抽象），生产装配保持
// nil，上传端点因此明确返回「尚未实现」。接入存储时实现本接口即可，
// handler 侧的校验（大小、类型、字段）不需要改动。
type AttachmentUploader interface {
	UploadTicketAttachment(ctx context.Context, in AttachmentUpload) (*UploadedAttachment, error)
}

// ─────────────────────────────────────────────────────────────
// Handler
// ─────────────────────────────────────────────────────────────

// ExtraDeps 是剩余端点的依赖集合。
//
// Base 必填（身份与错误映射的唯一来源）；其余为可选能力，nil 时按注释降级。
type ExtraDeps struct {
	// Base 是既有的 ticket handler，复用 claims→操作人解析与错误映射。
	Base *Handler
	// Replies 可选：回复分页读取；nil 时退回 Reader.ListReplies 内存分页。
	Replies ReplyPager
	// Fetcher 可选：管理端回复成功后的单条回读；nil 时响应体用入参合成
	// （created_at 输出 null，而不是编一个时间）。
	Fetcher ReplyFetcher
	// People 可选：管理端详情的会员/客服摘要；nil 时省略这两个对象。
	People TicketPeopleReader
	// Summary 可选：管理端统计；nil 时端点仍注册，但返回明确的「尚未实现」
	// （不能让路径落进 `/admin/tickets/{id}` 被当成 ID 解析）。
	Summary TicketSummaryReader
	// Uploader 可选：工单图片存储；nil 时上传端点返回明确的「尚未实现」错误。
	Uploader AttachmentUploader
}

// ExtraHandler 是 ticket 剩余端点的 HTTP 处理器。无内部可变状态，可并发共享。
type ExtraHandler struct {
	base     *Handler
	replies  ReplyPager
	fetcher  ReplyFetcher
	people   TicketPeopleReader
	summary  TicketSummaryReader
	uploader AttachmentUploader
}

// NewExtraHandler 构造 handler；Base 为 nil 即拒绝（fail-closed）。
func NewExtraHandler(deps ExtraDeps) (*ExtraHandler, error) {
	if deps.Base == nil {
		return nil, errors.New("ticket: ExtraDeps.Base 不能为 nil（身份与错误映射必须复用既有 Handler）")
	}
	return &ExtraHandler{
		base:     deps.Base,
		replies:  deps.Replies,
		fetcher:  deps.Fetcher,
		people:   deps.People,
		summary:  deps.Summary,
		uploader: deps.Uploader,
	}, nil
}

// MountClientExtra 注册客户端剩余路由（装配层负责套 requireAuth(client)）。
//
// 路径相对 `/api/v1`，与既有 `MountClient` 的路径不重叠，可在同一 router 上追加。
//
// # 为什么上传路由按能力条件注册（与 summary 的处理**相反**）
//
// `/client/tickets/attachments` 是**静态段**，与既有 `/client/tickets/{id}`
// 在同一个 router 上共存：不注册它时，chi 会把 `attachments` 当成 `{id}` 解析，
// 用户收到的是「id 必须是正整数」——这虽然不理想，但**不会**让人以为上传已可用。
//
// 反过来，无条件注册一条没有存储实现的 POST 路由是真正的假绿：
//   - `cmd/spectest` 只核对「路由存在 + spec 标了 x-implemented」，
//     不核对「这个路由背后有没有真实能力」；
//   - 上线后每个请求都是 422「尚未实现」，但所有自动化检查全绿。
//
// 因此只有在注入了 `AttachmentUploader` 时才注册；未注入时该路径落回
// `{id}` 路由（或由装配层统一挂 503），能力缺口对运维可见。接入存储后
// 只需在装配层注入实现，handler 侧零改动。
func (h *ExtraHandler) MountClientExtra(r chi.Router) {
	r.Get("/client/tickets/{id}/replies", h.handleClientListReplies)
	if h.uploader != nil {
		r.Post("/client/tickets/attachments", h.handleClientUploadAttachment)
	}
}

// MountClientReopen 注册客户端重开路由（`POST /client/tickets/{id}/reopen`）。
//
// # 为什么单独一个 Mount，而不是塞进 MountClientExtra
//
// 与 notification 的 `MountClientNoticeFeed` 同一先例：路由的「注册」与它在
// `cmd/api/routes.go` 的 `apiRoutes` 表条目必须**同批**出现，否则
// `verifyRouteTable` 会在装配期 panic「已注册但不在 apiRoutes 表中」。
//
// 而本批的硬规则不允许改 `cmd/api/routes.go`。若把 reopen 直接写进
// `MountClientExtra`，协调者接线时只要还没加表条目，**整个服务启动即 panic**
// ——包括与 reopen 无关的所有端点。拆开之后，协调者可以「先加表、再挂载」
// 两步落地，中间不会出现起不来的窗口。
//
// 接线顺序（协调者）：
//
//  1. `apiRoutes` 追加两条（domain=`ticket`、wired=true）：
//     `POST /client/tickets/{id}/reopen`、
//     `POST /admin/tickets/{id}/reopen`
//  2. client / admin 路由组各追加一次 `MountClientReopen` / `MountAdminReopen`
//     （`probeCovered` 也要同步）；
//  3. spec 两条 operation 的 `x-implemented` 改为 true。
//
// 三步缺任何一步都会被现有机制发现：少 1 → 启动 panic；少 2 → spectest 报
// 「spec 说已实现、运行期没有路由」；少 3 → spectest 报双向漂移。
func (h *ExtraHandler) MountClientReopen(r chi.Router) {
	r.Post("/client/tickets/{id}/reopen", h.handleClientReopen)
}

// MountAdminExtra 注册管理端剩余路由（装配层负责套 requireAuth(admin)）。
//
// `summary` **总是注册**，即使没有注入数据来源：`/admin/tickets/summary` 与
// `/admin/tickets/{id}` 在同一 router 上共存，chi 优先匹配静态段；若不注册，
// 该路径会落进详情路由并把 "summary" 当成 ID 解析，用户看到的是一条与
// 统计无关的「id 必须是正整数」。能力缺失时由 handler 返回明确的
// 「尚未实现」，比 422 的 id 解析错误或 404 更能定位问题。
func (h *ExtraHandler) MountAdminExtra(r chi.Router) {
	r.Get("/admin/tickets/summary", h.handleAdminSummary)
	r.Get("/admin/tickets/{id}", h.handleAdminGet)
	r.Post("/admin/tickets/{id}/replies", h.handleAdminReply)
	r.Post("/admin/tickets/{id}/close", h.handleAdminClose)
}

// MountAdminReopen 注册管理端重开路由（`POST /admin/tickets/{id}/reopen`）。
//
// 拆分理由与接线顺序见 `MountClientReopen`：路由注册必须与 `apiRoutes` 表条目
// 同批出现，否则 `verifyRouteTable` 在装配期 panic，而本批不允许改该文件。
func (h *ExtraHandler) MountAdminReopen(r chi.Router) {
	r.Post("/admin/tickets/{id}/reopen", h.handleAdminReopen)
}

// ── 客户端 ──────────────────────────────────────────────────────────────

// handleClientListReplies 处理 GET /client/tickets/{id}/replies（分页回复列表）。
//
// 先按 claims 判定工单可见性再分页：不可见与他人工单一律 404，不泄露存在性。
func (h *ExtraHandler) handleClientListReplies(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	actor, err := h.base.clientActor(ctx)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	if _, lerr := h.base.loadVisible(ctx, actor, id); lerr != nil {
		h.base.writeError(w, r, lerr)
		return
	}

	// spec 的该 operation 只有 Page / PageSize（没有 Sort），因此白名单为 nil：
	// 传 sort 即 422，而不是声称支持却静默忽略。
	// 默认页大小取 spec `PageSize` 组件声明的 20（httpx.DefaultPageSize）：
	// 回复列表是长会话，旧系统同样按 20 分页；会员工单列表的 15 是该列表自己的
	// 既有口径（见 http.go 的 clientDefaultPageSize），不适用于会话流。
	page, perr := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if perr != nil {
		h.base.writeError(w, r, perr)
		return
	}
	if page.Page > maxPageParam {
		page.Page = maxPageParam
	}
	limit := int32(page.PageSize) //nolint:gosec // G115 误报：ParsePage 已把 PageSize 限制在 1..100
	offset := offsetOf(page)

	items, total, err := h.listRepliesPage(ctx, id, limit, offset)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	out := make([]replyDTO, 0, len(items))
	for i := range items {
		// 客户端视角：已召回回复只保留占位，正文输出 null。
		out = append(out, newReplyDTO(&items[i], true))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, pageTotal(total), out, r))
}

// listRepliesPage 读取一页回复：优先用分页能力，缺失时全量读 + 内存切片。
//
// 两条路径返回的 total 语义一致（同一 ticket_id 过滤下的总条数），因此
// 分页信封不会因装配差异而变形状。
func (h *ExtraHandler) listRepliesPage(
	ctx context.Context, ticketID uint64, limit, offset int32,
) ([]Reply, int64, error) {
	if h.replies != nil {
		return h.replies.ListRepliesPage(ctx, ticketID, limit, offset)
	}
	all, err := h.base.reader.ListReplies(ctx, ticketID)
	if err != nil {
		return nil, 0, err
	}
	return sliceReplies(all, int64(offset), int64(limit)), int64(len(all)), nil
}

// sliceReplies 对已按 created_at, id 升序的全量回复做内存分页。
//
// 越界返回空切片而不是 nil：JSON 的 `[]` 与 `null` 对前端是两种形状。
func sliceReplies(all []Reply, offset, limit int64) []Reply {
	if offset < 0 || limit <= 0 || offset >= int64(len(all)) {
		return []Reply{}
	}
	end := offset + limit
	if end > int64(len(all)) {
		end = int64(len(all))
	}
	out := make([]Reply, 0, end-offset)
	out = append(out, all[offset:end]...)
	return out
}

// handleClientReopen 处理 POST /client/tickets/{id}/reopen（重开自己的已关闭工单）。
//
// 返回 204（契约 `clientReopenTicket` 的成功响应）。归属由 `Service.Reopen` 内的
// `loadVisible` 判定：他人工单与不存在的工单返回**同一个** 404 TKT_NOT_FOUND，
// 不给「工单 ID 是否存在」留探测信号。
//
// 不用 `httpx.Created`：重开不是创建资源，Location 与 201 都会让客户端误以为
// 生成了新工单。
func (h *ExtraHandler) handleClientReopen(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	actor, err := h.base.clientActor(ctx)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	if rerr := h.base.svc.Reopen(ctx, actor, id); rerr != nil {
		h.base.writeError(w, r, rerr)
		return
	}
	httpx.NoContent(w)
}

// handleClientUploadAttachment 处理 POST /client/tickets/attachments（multipart 上传）。
//
// # 路由注册与能力检查是两道独立的闸
//
// `MountClientExtra` 只在注入了 `AttachmentUploader` 时才注册本路由（见那里的
// 说明：无条件注册一条永远 422 的路由是 spectest 看不见的假绿）。下面这段
// `h.uploader == nil` 检查是第二道闸，用于「绕过 Mount 直接调用 handler」
// 的场景（单测、将来的网关转发），保证它不会因为缺存储而 nil 解引用。
//
// # 为什么没有存储实现时返回 422 而不是 500/501
//
// `errs` 的错误码表里没有 501，而 `PLT_INTERNAL` 会在 WriteProblem 里清空
// detail——用户只会看到「内部错误」，既不知道原因也不知道该不该重试。
// billing 的混合支付对「尚未接线的纯网关分支」采用同一口径：422 + 指明缺口的
// detail（见 internal/billing/mixpay_http.go 的文件头）。这是本仓库既有的
// 「能力缺失显式拒绝」先例，不是把服务端问题伪装成参数问题。
func (h *ExtraHandler) handleClientUploadAttachment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	actor, err := h.base.clientActor(ctx)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	if h.uploader == nil {
		h.uploadUnavailable(w, r)
		return
	}

	// 先限整个请求体，再解析：否则恶意客户端可以先塞 1 GB 让 multipart 落临时盘。
	r.Body = http.MaxBytesReader(w, r.Body, maxTicketImageBytes+ticketUploadFormSlack)
	if perr := r.ParseMultipartForm(1 << 20); perr != nil {
		h.base.writeError(w, r, invalidField(ticketUploadFormField,
			"请求必须是 multipart/form-data，且文件不超过 5 MB"))
		return
	}
	file, header, ferr := r.FormFile(ticketUploadFormField)
	if ferr != nil {
		h.base.writeError(w, r, invalidField(ticketUploadFormField, "缺少 file 字段"))
		return
	}
	defer func() { _ = file.Close() }()

	// 多读 1 字节用于判定越界；ReadAll 的错误说明连接中断，属服务端视角的失败。
	data, rerr := io.ReadAll(io.LimitReader(file, maxTicketImageBytes+1))
	if rerr != nil {
		h.base.writeError(w, r, fmt.Errorf("ticket: 读取上传文件失败: %w", rerr))
		return
	}
	if len(data) == 0 {
		h.base.writeError(w, r, invalidField(ticketUploadFormField, "文件为空"))
		return
	}
	if len(data) > maxTicketImageBytes {
		h.base.writeError(w, r, invalidField(ticketUploadFormField,
			"文件超过 5 MB 上限"))
		return
	}

	contentType := http.DetectContentType(data)
	if !allowedTicketImageType(contentType) {
		h.base.writeError(w, r, invalidField(ticketUploadFormField,
			fmt.Sprintf("只支持 jpg/png/webp（嗅探到的类型是 %s）", contentType)))
		return
	}
	filename := sanitizeUploadFilename(header.Filename, contentType)

	res, uerr := h.uploader.UploadTicketAttachment(ctx, AttachmentUpload{
		Actor:       actor,
		Filename:    filename,
		ContentType: contentType,
		Data:        data,
	})
	if uerr != nil {
		// 类型不受支持是**用户输入错误**（422）：存储实现返回 mediafiles 的
		// 哨兵，这里翻成字段级错误。其它错误（写盘失败、DB 故障）保持 500。
		if errors.Is(uerr, mediafiles.ErrUnsupportedMediaType) {
			h.base.writeError(w, r, errs.New(errs.CodePLTValidationFailed, uerr.Error()))
			return
		}
		h.base.writeError(w, r, fmt.Errorf("ticket: 上传附件失败: %w", uerr))
		return
	}
	// 成功路径也必须自证完整：没有 ID/URL 的附件无法被回复引用，也无法展示。
	if res == nil || strings.TrimSpace(res.ID) == "" || strings.TrimSpace(res.URL) == "" {
		h.base.writeError(w, r, errs.New(errs.CodePLTInternal,
			"附件上传实现违约：未返回 ID 或 URL"))
		return
	}
	if res.Filename == "" {
		res.Filename = filename
	}
	if res.ContentType == "" {
		res.ContentType = contentType
	}
	size := res.SizeBytes
	if size <= 0 {
		// 存储实现没回传体积时用我们实际读到的字节数：这是已知事实，不是编造。
		size = int64(len(data))
	}
	// Location 指向附件集合而不是单条附件：本域没有单条附件的读取路由，
	// 指向一个必然 404 的 URL 比指向它所属的集合更糟（与回复端点的口径一致）。
	httpx.Created(w, "/api/v1/client/tickets/attachments", uploadedAttachmentDTO{
		ID:          res.ID,
		URL:         res.URL,
		Filename:    res.Filename,
		SizeBytes:   size,
		ContentType: res.ContentType,
	})
}

// uploadUnavailable 是「存储能力未接入」的显式拒绝。
func (h *ExtraHandler) uploadUnavailable(w http.ResponseWriter, r *http.Request) {
	h.base.writeError(w, r, invalidFieldError(ticketUploadFormField,
		"工单图片上传尚未实现：本版本没有对象存储/文件存储抽象（AttachmentUploader 未注入），上传通道未开放"))
}

// sanitizeUploadFilename 取文件名最后一段并兜底扩展名。
//
// 客户端传来的 filename 可能是 `../../etc/passwd` 或带控制字符：展示名只取
// 路径末段；仍为空或 `.`/`..` 时按嗅探出的类型生成一个名字。
func sanitizeUploadFilename(raw, contentType string) string {
	base := path.Base(strings.ReplaceAll(raw, "\\", "/"))
	base = strings.TrimSpace(base)
	if base == "" || base == "." || base == "/" || base == ".." {
		return "ticket-image" + extensionForContentType(contentType)
	}
	return base
}

// extensionForContentType 返回嗅探类型对应的扩展名。
//
// 查表而不是 switch：扩展名与白名单必须来自同一张表（见 ticketImageExtByType
// 的说明）。未知类型返回空串——调用方（sanitizeUploadFilename）只在类型已通过
// 白名单后才会走到这里，返回空串意味着「表里没登记」，不应编造一个扩展名。
func extensionForContentType(contentType string) string {
	return ticketImageExtByType[contentType]
}

// ── 管理端 ──────────────────────────────────────────────────────────────

// handleAdminSummary 处理 GET /admin/tickets/summary。
//
// 未注入 TicketSummaryReader 时返回 422 明确说明缺口（与上传端点同一口径）：
// 既不伪造零值统计（「全站 0 张工单」会被当真），也不让请求落进详情路由。
func (h *ExtraHandler) handleAdminSummary(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, err := h.base.staffActor(ctx); err != nil {
		h.base.writeError(w, r, err)
		return
	}
	if h.summary == nil {
		h.base.writeError(w, r, errs.New(errs.CodePLTValidationFailed,
			"工单统计摘要尚未实现：TicketSummaryReader 未注入（无数据来源），统计端点未开放"))
		return
	}
	summary, serr := h.summary.TicketSummary(ctx)
	if serr != nil {
		h.base.writeError(w, r, fmt.Errorf("ticket: 读取工单统计失败: %w", serr))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, ticketSummaryDTO{
		Open:        summary.Open,
		InProgress:  summary.InProgress,
		Resolved:    summary.Resolved,
		Closed:      summary.Closed,
		Unassigned:  summary.Unassigned,
		ClientReply: summary.ClientReply,
		ClosedToday: summary.ClosedToday,
		Total:       summary.Total,
	})
}

// handleAdminGet 处理 GET /admin/tickets/{id}（管理端详情）。
//
// 与客户端详情走同一个 `loadVisible`：不存在与不可见返回**同一个** 404
// （错误码 TKT_NOT_FOUND），不给「工单 ID 是否存在」留探测信号。
// 会员/客服摘要由 People 能力补充；未注入时省略对象（AdminTicket 的两个
// 属性都不是 required），而不是伪造空账号。
func (h *ExtraHandler) handleAdminGet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	actor, err := h.base.staffActor(ctx)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	t, gerr := h.base.loadVisible(ctx, actor, id)
	if gerr != nil {
		h.base.writeError(w, r, gerr)
		return
	}

	out := adminTicketDTO{ticketDTO: newTicketDTO(t)}
	if h.people != nil {
		user, uerr := h.people.GetMemberBrief(ctx, t.UserID)
		if uerr != nil {
			h.base.writeError(w, r, fmt.Errorf("ticket: 读取会员摘要失败: %w", uerr))
			return
		}
		if user != nil {
			out.User = &memberBriefDTO{
				ID:           formatID(user.ID),
				Account:      user.Account,
				DisplayName:  user.DisplayName,
				PhoneMasked:  user.PhoneMasked,
				CustomerType: user.CustomerType,
			}
		}
		if t.AssigneeID != nil {
			staff, serr := h.people.GetStaffBrief(ctx, *t.AssigneeID)
			if serr != nil {
				h.base.writeError(w, r, fmt.Errorf("ticket: 读取客服摘要失败: %w", serr))
				return
			}
			if staff != nil {
				out.Assignee = &staffBriefDTO{ID: formatID(staff.ID), DisplayName: staff.DisplayName}
			}
		}
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

// handleAdminReply 处理 POST /admin/tickets/{id}/replies（员工回复）。
//
// 作者与 is_staff 由操作人身份决定（Service.Reply），不接受请求体指定；
// open 工单被员工回复后推进到 in_progress 也在服务层完成。
//
// 两处 fail-closed：
//   - `internal=true`：新库 `ticket_replies` **没有内部备注列**，接受后静默
//     当成普通回复会让「对会员不可见」的承诺落空，因此明确 422。
//   - 非空 `attachment_ids`：上传通道未开放（没有附件表/存储），任何 ID 都
//     不可能存在；静默丢弃附件比拒绝更糟。
func (h *ExtraHandler) handleAdminReply(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	actor, err := h.base.staffActor(ctx)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	var body adminReplyRequest
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		h.base.writeError(w, r, derr)
		return
	}
	if body.Internal {
		h.base.writeError(w, r, invalidFieldError("internal",
			"内部备注尚未实现：ticket_replies 没有内部标记列，本版本只支持对会员可见的回复"))
		return
	}
	if len(body.AttachmentIDs) > 0 {
		h.base.writeError(w, r, invalidFieldError("attachment_ids",
			"附件上传通道未开放（无附件存储），无法引用附件 ID；请先以纯文本回复"))
		return
	}

	input := ReplyInput{Content: body.Content}
	replyID, rerr := h.base.svc.Reply(ctx, actor, id, input)
	if rerr != nil {
		h.base.writeError(w, r, rerr)
		return
	}
	// Location 指向回复所属集合：本域没有单条回复的读取路由。
	httpx.Created(w, r.URL.Path, h.adminReplyDTO(ctx, id, actor, replyID, input))
}

// adminReplyDTO 构造管理端回复的响应体。
//
// 优先用 Fetcher 回读真实行（拿到落库后的 created_at）；回读失败**不改变
// 「已回复」这一事实**，退化为入参合成的 DTO（created_at 输出 null）。
// 这里绝不因为回读失败而返回 5xx：客户端重试会产生重复回复。
func (h *ExtraHandler) adminReplyDTO(
	ctx context.Context, ticketID uint64, actor Actor, replyID uint64, in ReplyInput,
) replyDTO {
	if h.fetcher != nil {
		got, err := h.fetcher.GetReply(ctx, replyID)
		switch {
		case err != nil:
			slog.WarnContext(ctx, "ticket: 管理端回复成功后回读失败，响应体使用入参合成",
				"ticket_id", ticketID, "reply_id", replyID, "error", err)
		case got == nil || got.ID != replyID || got.TicketID != ticketID:
			slog.WarnContext(ctx, "ticket: 管理端回复回读结果错位，响应体使用入参合成",
				"ticket_id", ticketID, "reply_id", replyID)
		default:
			// 员工视角：召回正文仍可审计，不隐藏。
			return newReplyDTO(got, false)
		}
	}
	return newReplyDTO(&Reply{
		ID:       replyID,
		TicketID: ticketID,
		AuthorID: actor.ID,
		IsStaff:  true,
		Content:  strings.TrimSpace(in.Content),
	}, false)
}

// handleAdminClose 处理 POST /admin/tickets/{id}/close。
//
// 关闭来源由服务层按操作人身份写成 admin（客户端不能自称 admin/auto）。
// 非法状态（已关闭）返回 422 TKT_STATUS_INVALID——与既有 clientCloseTicket
// 的实现口径一致（spec 写 409，实现统一用 422，见报告）。
func (h *ExtraHandler) handleAdminClose(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	actor, err := h.base.staffActor(ctx)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	if cerr := h.base.svc.Close(ctx, actor, id); cerr != nil {
		h.base.writeError(w, r, cerr)
		return
	}
	httpx.NoContent(w)
}

// handleAdminReopen 处理 POST /admin/tickets/{id}/reopen（员工重开任意已关闭工单）。
//
// 与客户端重开的唯一差别是身份：员工不受归属限制（`Ticket.VisibleTo` 对
// RoleStaff 恒真），其余判定（只有 closed 可重开、并发 CAS、清空 close_reason）
// 完全共用 `Service.Reopen`——两份实现迟早在「谁能重开、重开后是什么状态」
// 上分叉，而这类分叉就是审计事故。
//
// 返回 204（契约 `adminReopenTicket` 的成功响应）。
func (h *ExtraHandler) handleAdminReopen(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	actor, err := h.base.staffActor(ctx)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	if rerr := h.base.svc.Reopen(ctx, actor, id); rerr != nil {
		h.base.writeError(w, r, rerr)
		return
	}
	httpx.NoContent(w)
}

// ── 请求 / 响应 DTO ─────────────────────────────────────────────────────

// invalidFieldError 构造带字段清单的 422。
//
// `http.go` 的 `invalidField` 返回 `error`（接口），不能再链 `.WithFields`；
// 这里返回具体类型 `*errs.Error`，供需要补充多字段的场景使用。
func invalidFieldError(field, msg string) *errs.Error {
	return errs.Newf(errs.CodePLTValidationFailed, "%s：%s", field, msg).
		WithFields(errs.FieldError{Field: field, Message: msg})
}

// adminReplyRequest 是管理端回复的入参（spec：content / attachment_ids / internal）。
type adminReplyRequest struct {
	Content       string   `json:"content"`
	AttachmentIDs []string `json:"attachment_ids"`
	Internal      bool     `json:"internal"`
}

// memberBriefDTO 是 spec `AdminUserBrief` 的子集（管理端详情只输出这些字段）。
//
// phone_masked 用指针 + omitempty：列可空，spec 把它声明为非 nullable string，
// 因此 NULL 时**省略**而不是输出 null 或空串。
type memberBriefDTO struct {
	ID           string  `json:"id"`
	Account      string  `json:"account"`
	DisplayName  string  `json:"display_name"`
	PhoneMasked  *string `json:"phone_masked,omitempty"`
	CustomerType string  `json:"customer_type"`
}

// staffBriefDTO 是 spec `AdminTicket.assignee`。
type staffBriefDTO struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
}

// adminTicketDTO 是 spec `AdminTicket`（Ticket + user + assignee）。
type adminTicketDTO struct {
	ticketDTO
	User     *memberBriefDTO `json:"user,omitempty"`
	Assignee *staffBriefDTO  `json:"assignee,omitempty"`
}

// ticketSummaryDTO 是 spec `TicketSummary` 的必填部分。
//
// 不含 avg_first_response_minutes（非 required、口径未定义），理由见 TicketSummary。
type ticketSummaryDTO struct {
	Open       int64 `json:"open"`
	InProgress int64 `json:"in_progress"`
	Resolved   int64 `json:"resolved"`
	Closed     int64 `json:"closed"`
	Unassigned int64 `json:"unassigned"`
	// 与旧后台 `TicketSummaryResource` 对齐的三个字段。
	ClientReply int64 `json:"client_reply"`
	ClosedToday int64 `json:"closed_today"`
	Total       int64 `json:"total"`
}

// uploadedAttachmentDTO 是 spec `Attachment`（上传成功的响应体）。
type uploadedAttachmentDTO struct {
	ID          string `json:"id"`
	URL         string `json:"url"`
	Filename    string `json:"filename"`
	SizeBytes   int64  `json:"size_bytes"`
	ContentType string `json:"content_type"`
}
