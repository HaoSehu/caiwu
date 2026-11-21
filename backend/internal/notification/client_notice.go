package notification

// 本文件是客户端「消息中心」的 HTTP 适配层与领域模型（并行批次，见 BATCH-PLAN.md 4-F / 4-G）。
//
// # 覆盖范围（api/openapi.yaml 里 x-implemented: false 且路径前缀匹配的 operation）
//
//	GET  /api/v1/client/notices                     clientListNotices
//	GET  /api/v1/client/notices/{id}                clientGetNotice
//	PUT  /api/v1/client/notices/{id}/read_state     clientUpdateNoticeReadState
//	POST /api/v1/client/notices/read_all            clientMarkAllNoticesRead
//	GET  /api/v1/client/notifications               clientListNotifications
//	GET  /api/v1/client/notifications/unread_count  clientGetNotificationsUnreadCount
//	GET  /api/v1/client/notifications/feed          clientGetNotificationsFeed（第 2 批）
//	PUT  /api/v1/client/notifications/{id}/read_state clientUpdateNotificationReadState（第 2 批）
//	GET  /api/v1/client/help_articles               clientListHelpArticles
//
// # 路径以 spec 为准，不是旧系统路径
//
// 旧 Laravel 路由是 `PUT /v2/client/notices/{article}/read-state`、
// `POST /v2/client/notices/mark-all-read`、`GET /v2/client/notifications/unread-count`。
// 新契约统一为下划线固定段（ADR-014：路径固定段用 snake_case），因此本文件
// 实现的是 `read_state` / `read_all` / `unread_count`——**不做旧路径别名**
// （迁移规则明令禁止同一功能暴露两个 URL）。
//
// # 为什么是独立的 Handler 类型
//
// 并行批次在 `cmd/api/routes.go`、`internal/notification/http.go` 这类共享文件上
// 会互相踩死（BATCH-PLAN.md「并行硬约束」），因此不能往既有 `Handler.MountClient`
// 里加路由。与 ticket 的 `ExtraHandler`、billing 的 `AdminExtraHandler` 同一先例：
// 这里提供 `NoticeHandler` + `MountClientNotice`，装配层在已挂载的基础 handler
// 之外**追加**一次挂载（路径不重叠，chi 不会冲突）。
//
// 身份解析复用同包的 `subjectID`（http.go）：claims 缺失 401、令牌端不符 403、
// subject 非数字 403（**绝不回退成 0**），与既有 client 路由口径完全一致。
//
// # 身份与越权
//
// client 端用户身份**只**来自鉴权中间件写入 context 的 claims，绝不接受
// `user_id` 查询参数（出现即 422，显式拒绝而非静默忽略——静默忽略会让
// 「筛选没生效」变成难查的线上问题）。公告与帮助是全体可见内容，不存在
// 「他人的公告已读」这类可被枚举的资源：已读状态按当前 claims 的 user_id
// 左连接得出，服务层不提供按任意 user_id 查询的入口。
//
// 站内信列表天然按 claims 的 user_id 过滤（仓储层强制，见 adapter），
// 单条详情/已读不存在于本批契约，因此没有「读他人站内信」的入口。
//
// # 与旧实现的有意差异（必须显式记录，不静默改变行为）
//
//  1. `GET /client/notifications` 不再有「未读 + 最近 7 天已读」的隐藏窗口。
//     旧 InboxService::list 在 unread_only=false 时只返回未读与 7 天内已读；
//     这是旧前端的下拉面板优化，spec 的过滤参数只有 unread_only。按 spec 实现为
//     全部返回，并由分页控制窗口。
//  2. `GET /client/notices/{id}` **保留旧实现的「读取即已读」语义，但不自增
//     view_count**。旧 ContentController::noticeDetail 在读取时写 notice_reads
//     并 increment(view_count)；现有前端只在「铃铛下拉」里显式调 read_state，
//     公告详情页进入时不会自己调——若 GET 不标已读，用户点进正文后角标不会
//     清除，是可见的功能回归。因此读路径与旧实现一致地幂等标记已读（保留首次
//     时间），spec 的 `PUT .../read_state` 仍保留给前端主动标记的场景。
//     view_count 不搬：它属于 content 域计数器，Notice schema 也不暴露它。
//  3. `kind` 固定输出 `notice`：`content_articles` 只有 content_type（notice/help），
//     没有 announcement / maintenance 的持久化区分；spec 的三值枚举里只有
//     notice 可被真实推导，编造其余值等于向客户端撒谎。
//  4. `publish_at` 恒非 null：DB 允许为空（表示「未设置发布时间」），
//     此时回落到 created_at。spec 的 Notice 把发布时间列为必需字段，
//     返回 null 会让前端时间线排序出现空值。
//  5. `GET /client/notifications/feed` **返回已读公告**（旧 InboxService::feed
//     只返回未读公告）。理由见上方第 2 批说明第 3 条：新契约无 unread_only 参数
//     且条目带 is_read，只回未读会让该字段恒为 false。旧前端铃铛面板对已读条目
//     的展示样式（非高亮）本就能处理。
//  6. feed 的公告条目 `channel` 输出 `inapp`：公告只存在于站内消息中心，
//     没有 email/sms 版本；输出其它渠道等于暗示存在实际不存在的投递。
//
// # 装配清单（协调者在串行收口阶段必须完成）
//
// 本批次不允许改 `cmd/api/routes.go`，因此以下接线由协调者统一做：
//
//  1. `buildHandlers` 里构造：
//
//     noticeRepo, err := adapter.NewNotificationNoticeRepo(db)
//     noticeExtra, err := notification.NewNoticeHandler(notification.NoticeHandlerDeps{
//     Inbox:      noticeRepo,
//     ClaimsFrom: claimsFromContext,
//     })
//
//  2. client 路由组里追加 `noticeExtra.MountClientNotice(r)`（与
//     `handlers.notification.MountClient(r)` 并列，路径不重叠）。
//
//  3. `apiRoutes` 增加七条（domain 一律 `"notification"`、wired=true）。
//
//  4. 把 spec 中对应七个 operation 的 `x-implemented` 改为 true，
//     否则 `cmd/spectest` 会判出双向漂移。
//
//  5. 本文件新增的导出符号（Notice / InboxMessage / HelpArticle / NoticeQuery /
//     InboxQuery / HelpArticleQuery / UnreadCounts / ClientInbox /
//     NoticeHandler）按 api.go 的约定应登记进该文件的导出清单；api.go 不在
//     本批允许修改的文件内，留待协调者统一整理。
//
// # 第 2 批：消息流与站内信已读
//
// 本批追加两个端点（`clientGetNotificationsFeed` /
// `clientUpdateNotificationReadState`），语义如下：
//
//  1. **feed 是真正的混合时间线**：公告（content_articles，可见性谓词与公告
//     列表逐字一致）与站内信（identity_user_notifications）按
//     `COALESCE(publish_at, created_at)` / `created_at` 倒序归并后分页。
//     归并在 SQL 的 UNION ALL 里完成（适配器），内存只保留当前页——
//     若在 Go 里各取 offset+limit 再合并，深翻页会退化成 O(offset) 行扫描。
//
//  2. **feed 条目 ID 有两种形态**（有意为之，不统一）：
//     - 站内信：十进制字符串，可直接用于 `PUT /client/notifications/{id}/read_state`；
//     - 公告：`notice-<id>` 前缀。公告与站内信是两张表、主键各自从 1 开始，
//       裸用数字必然撞号；前缀既避免碰撞，也明确「这条已读要走公告端点」。
//     因此 read_state 只接受站内信 ID——对 `notice-12` 会以 422（非正整数）拒绝，
//     不会静默改错行。
//
//  3. **feed 返回已读条目**。旧 InboxService::feed 只返回未读公告（已读即从
//     下拉消失）。新契约没有 unread_only 参数，且条目 schema 带 `is_read`——
//     只有已读条目也能出现，这个字段才有意义；与 `clientListNotifications`
//     返回全部的口径一致。该差异在文件头显式记录（见「与旧实现的有意差异」）。
//
//  4. **read_state 幂等且保留首次阅读时间**：`read_at = COALESCE(read_at, now)`。
//     重复标记返回 204（已读是事实，不是错误）；不存在或不属于当前用户返回 404
//     （与不存在同形，反枚举）。
//
// # 尚未覆盖（本批范围外）
//
//   - `GET /client/help_articles/{id}`（clientGetHelpArticle）：
//     需要正文详情与分类树，属于 content 域的能力；本批只做列表。

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ErrNoticeNotFound 表示公告不存在或对客户端不可见。
//
// 「不存在 / 未发布 / 已软删 / 未到发布时间」对外同形（反枚举）：区分它们
// 等于把「某篇草稿公告存在」这一事实泄露给任意登录用户。
var ErrNoticeNotFound = errors.New("notification: 公告不存在或不可见")

// 查询参数名与取值约束。
const (
	// fieldUnreadOnly 是列表的「只看未读」开关。
	fieldUnreadOnly = "unread_only"
	// fieldCategoryID 是帮助文章的分类过滤。
	fieldCategoryID = "category_id"
	// fieldSearchQuery 是帮助文章的关键字。
	fieldSearchQuery = "q"

	// maxHelpSearchRunes 与 spec 的 `q.maxLength: 100` 一致。
	//
	// 按**字符数**而不是字节数校验：100 个汉字是 300 字节，按字节砍会让
	// 前端「输入 100 个字」变成随机截断。
	maxHelpSearchRunes = 100

	// noticeKind 是 Notice.kind 的固定取值（见文件头差异 3）。
	noticeKind = "notice"

	// notificationChannelInApp 是站内信渠道。
	// `identity_user_notifications` 只承载站内信，没有 email/sms 记录。
	notificationChannelInApp = "inapp"
)

// ── 领域模型 ────────────────────────────────────────────────────────────

// Notice 是客户端可见的公告（`content_articles` content_type='notice' 的只读投影）。
//
// Content 只在详情端点填充：列表不取 LONGTEXT 正文（与 content 域公开列表同口径）。
type Notice struct {
	ID      uint64
	Title   string
	Summary string
	Excerpt string
	Content string
	IsPinned bool
	// PublishAt 为 nil 表示「未设置发布时间」，可见性与展示时间回落到 CreatedAt。
	PublishAt       *time.Time
	CreatedAt       time.Time
	// RequireRereadAt 非 nil 时，早于它的已读记录不再算已读（强制复读）。
	RequireRereadAt *time.Time
	// ReadAt 是已读行的时间；nil 表示未读。may be 早于 RequireRereadAt。
	ReadAt *time.Time
}

// IsRead 报告该公告对当前用户是否「有效已读」。
//
// 有效已读 = 存在已读行，且（未设置强制复读，或已读时间不早于复读时间点）。
// 这是公告已读的唯一定义，未读数统计与列表的 is_read 必须同源——
// 两处各写一遍判断，会出现「列表说已读、角标还在加一」的经典漂移。
func (n *Notice) IsRead() bool {
	if n == nil || n.ReadAt == nil {
		return false
	}
	if n.RequireRereadAt != nil && n.ReadAt.Before(*n.RequireRereadAt) {
		return false
	}
	return true
}

// PublishedAt 返回展示用的发布时间：publish_at 优先，为空时回落 created_at。
func (n *Notice) PublishedAt() time.Time {
	if n == nil {
		return time.Time{}
	}
	if n.PublishAt != nil {
		return *n.PublishAt
	}
	return n.CreatedAt
}

// InboxMessage 是一条站内信（`identity_user_notifications` 的只读投影）。
//
// 命名为 InboxMessage 而不是 Notification：后者在包内会形成
// `notification.Notification` 的结巴（revive stutter），且「收件箱消息」
// 准确描述了它的来源（客户端消息中心），与投递链路的 Delivery 区分开。
//
// Scene 来自旧表的 `type` 列（order_paid / service_renew_reminder …），
// 与通知模板的 scene 编码同一套词表（spec 的 Notification.scene 即此含义）。
type InboxMessage struct {
	ID        uint64
	Scene     string
	Title     string
	Body      string
	Link      string
	ReadAt    *time.Time
	CreatedAt time.Time
}

// IsRead 报告站内信是否已读。
func (n *InboxMessage) IsRead() bool { return n != nil && n.ReadAt != nil }

// FeedItem 是消息流的一条（公告与站内信的**统一形状**，spec `Notification`）。
//
// Source 区分两种来源，决定 ID 的编码与「标记已读走哪个端点」：
//
//	SourceMessage：ID 是站内信主键（十进制字符串），已读走 PUT /client/notifications/{id}/read_state
//	SourceNotice ：ID 是 `notice-<公告主键>`，已读走 PUT /client/notices/{id}/read_state
//
// **两种 ID 不允许混用**：两张表主键各自从 1 开始，裸数字必然撞号，
// 而撞错行的后果是「标了一条与本意无关的公告/消息」。
type FeedItem struct {
	// Source 是来源标记（`message` / `notice`）。
	Source string
	// ID 是已编码的对外 ID（见上）。
	ID string
	// Scene 是消息场景 key；公告固定为 `notice`。
	Scene string
	Title string
	Body  string
	Link  string
	// IsRead 已含「强制复读」判定（公告的已读行早于 require_reread_at 视为未读），
	// 与未读数统计同源——两处各写一遍会出现「列表说已读、角标还在加一」。
	IsRead  bool
	ReadAt  *time.Time
	Created time.Time
}

// FeedQuery 是消息流的查询条件。
//
// 与列表不同，feed **不接受** UserID 以外的过滤：它是「最近发生了什么」的
// 时间线，任何额外筛选都会让前端的分页链接语义漂移。
type FeedQuery struct {
	UserID uint64
	Limit  int
	Offset int
}

// HelpArticle 是帮助文章列表项（`content_articles` content_type='help' 的只读投影）。
//
// 不含正文：列表只给摘要，详情端点（clientGetHelpArticle）尚未实现。
type HelpArticle struct {
	ID           uint64
	Title        string
	Slug         string
	CategoryID   *uint64
	CategoryName string
	Summary      string
	Excerpt      string
	ViewCount    uint64
	UpdatedAt    time.Time
}

// UnreadCounts 是未读数汇总。
//
// 两个数字分开给出而不是只给一个 total：前端有两处角标——侧栏「公告」只看
// notices，铃铛看 total；只回 total 会让公告菜单必须自己再请求一次。
type UnreadCounts struct {
	Notifications int64
	Notices       int64
}

// Total 返回合计未读数。
func (c UnreadCounts) Total() int64 { return c.Notifications + c.Notices }

// ── 能力接口 ────────────────────────────────────────────────────────────

// NoticeQuery 是公告列表的查询条件。
//
// UserID **必须**由 claims 得出，适配器不得信任其它来源。
type NoticeQuery struct {
	UserID     uint64
	UnreadOnly bool
	Limit      int
	Offset     int
}

// InboxQuery 是站内信列表的查询条件（UserID 同样只来自 claims）。
type InboxQuery struct {
	UserID     uint64
	UnreadOnly bool
	Limit      int
	Offset     int
}

// HelpArticleQuery 是帮助文章列表的查询条件。
//
// Keyword 是**用户原始输入**；LIKE 转义由适配器负责（`%` / `_` 不转义会让
// 一次搜索变成全表匹配）。CategoryID 为 nil 表示不过滤。
type HelpArticleQuery struct {
	CategoryID *uint64
	Keyword    string
	Limit      int
	Offset     int
}

// ClientInbox 是客户端消息中心的数据能力（由 `cmd/adapter` 实现并注入）。
//
// 九个端点放在同一个接口上：它们的依赖完全相同（一个 DB 句柄），且
// `NewNoticeHandler` 要求整体非 nil——拆成九个接口只会让装配层多八次
// nil 判断，没有任何隔离收益（同 NotificationAdminRepo 的理由）。
//
// 实现方必须保证：
//   - 所有方法按 UserID 收敛结果，不得把 UserID 当作可选过滤；
//   - UserID 为 0 返回错误而不是空列表（0 在库里是「不存在的用户」，
//     按 0 查询会静默返回空，把「claims 解析漏了」伪装成「没有数据」）；
//   - 不存在的公告返回 ErrNoticeNotFound（handler 映射 404）；
//   - ListFeed 的合并必须在 SQL 内完成（UNION ALL + 统一排序键），
//     不得在 Go 里各取 offset+limit 再合并——深翻页会退化成 O(offset) 扫描；
//   - MarkNotificationRead 对「不存在或不属于该用户」返回 ErrNoticeNotFound，
//     与公告已读同形（反枚举），且必须幂等保留首次阅读时间。
type ClientInbox interface {
	ListNotices(ctx context.Context, q *NoticeQuery) ([]Notice, int64, error)
	GetNotice(ctx context.Context, userID, noticeID uint64) (*Notice, error)
	MarkNoticeRead(ctx context.Context, userID, noticeID uint64) error
	MarkAllNoticesRead(ctx context.Context, userID uint64) error
	ListNotifications(ctx context.Context, q *InboxQuery) ([]InboxMessage, int64, error)
	CountUnread(ctx context.Context, userID uint64) (UnreadCounts, error)
	ListHelpArticles(ctx context.Context, q *HelpArticleQuery) ([]HelpArticle, int64, error)
	// ListFeed 返回公告与站内信归并后的消息流（按时间倒序分页）。
	ListFeed(ctx context.Context, q *FeedQuery) ([]FeedItem, int64, error)
	// MarkNotificationRead 标记一条站内信已读（幂等）。
	MarkNotificationRead(ctx context.Context, userID, notificationID uint64) error
}

// ── Handler ─────────────────────────────────────────────────────────────

// NoticeHandlerDeps 是消息中心 handler 的依赖集合。
//
// 全部字段**必须非 nil**：缺任何一环都应在启动时失败，而不是等第一个请求 panic。
type NoticeHandlerDeps struct {
	Inbox ClientInbox
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入 authz.ClaimsFrom）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NoticeHandler 是客户端消息中心的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewNoticeHandler 构造。
type NoticeHandler struct {
	inbox      ClientInbox
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewNoticeHandler 构造 handler；任一依赖为 nil 即拒绝（fail-closed）。
func NewNoticeHandler(deps NoticeHandlerDeps) (*NoticeHandler, error) {
	switch {
	case deps.Inbox == nil:
		return nil, errors.New("notification: NoticeHandlerDeps.Inbox 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errors.New("notification: NoticeHandlerDeps.ClaimsFrom 不能为 nil（否则无法取当前用户）")
	}
	return &NoticeHandler{inbox: deps.Inbox, claimsFrom: deps.ClaimsFrom}, nil
}

// MountClientNotice 注册客户端消息中心路由（装配层负责套 client 端鉴权）。
//
// 路径相对 `/api/v1` 挂载点。与既有 `Handler.MountClient` 注册的
// `/client/notifications/notice_reads` 不重叠：chi 允许同一 router 上
// 注册互不相同的 pattern。
//
// **第 2 批的两个端点在 MountClientNoticeFeed**：它们需要同时往
// `cmd/api/routes.go` 的 `apiRoutes` 追加条目（`verifyRouteTable` 会对
// 「已注册但不在表里」的路由 panic），而本批不允许改那个文件。拆成两个
// Mount 方法后，协调者可以「先加表、再挂载」两步完成接线，中间不会出现
// 启动即 panic 的窗口。
func (h *NoticeHandler) MountClientNotice(r chi.Router) {
	r.Get("/client/notices", h.handleListNotices)
	// 固定段 read_all 与参数段 {id} 同层：chi 的静态路由优先于参数路由，
	// 因此 POST /notices/read_all 不会被当成 id="read_all" 的详情请求。
	r.Get("/client/notices/{id}", h.handleGetNotice)
	r.Put("/client/notices/{id}/read_state", h.handleMarkNoticeRead)
	r.Post("/client/notices/read_all", h.handleMarkAllNoticesRead)

	r.Get("/client/notifications", h.handleListNotifications)
	r.Get("/client/notifications/unread_count", h.handleUnreadCount)

	r.Get("/client/help_articles", h.handleListHelpArticles)
}

// MountClientNoticeFeed 注册第 2 批的两个端点：消息流与站内信已读。
//
// **接线顺序（协调者）**：先往 `cmd/api/routes.go` 的 `apiRoutes` 追加
//
//	{http.MethodGet, "/client/notifications/feed",            authClient, "notification", true, ""}
//	{http.MethodPut, "/client/notifications/{id}/read_state", authClient, "notification", true, ""}
//
// 再在 client 路由组里调用本方法。顺序反了会在启动时 panic
// 「已注册但不在 apiRoutes 表中」（`verifyRouteTable` 的既定行为，
// 它防的正是「实现了却漏登记」）。
//
// 同时把 spec 里这两个 operation 的 `x-implemented` 改为 true。
func (h *NoticeHandler) MountClientNoticeFeed(r chi.Router) {
	// 固定段 feed 与参数段 {id} 同层：chi 的静态路由优先于参数路由，
	// 因此 GET /notifications/feed 不会被当成 id="feed"。
	r.Get("/client/notifications/feed", h.handleNotificationsFeed)
	r.Put("/client/notifications/{id}/read_state", h.handleMarkNotificationRead)
}

// Routes 返回包含本 handler 全部路由的子路由器（仅用于测试）。
//
// 生产装配应调用 MountClientNotice / MountClientNoticeFeed 以便套 requireAuth；
// **不要**与它们同时挂到同一个 router（chi 会因重复注册 panic）。
func (h *NoticeHandler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountClientNotice(r)
	h.MountClientNoticeFeed(r)
	return r
}

// ── 端点实现 ────────────────────────────────────────────────────────────

// handleListNotices 处理 GET /client/notices。
func (h *NoticeHandler) handleListNotices(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, ok := h.requireClient(w, r)
	if !ok {
		return
	}
	unreadOnly, err := parseUnreadOnly(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	page, err := httpx.ParsePage(r, clientDefaultPageSize, nil)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	page = clampPage(page)

	items, total, err := h.inbox.ListNotices(ctx, &NoticeQuery{
		UserID:     userID,
		UnreadOnly: unreadOnly,
		Limit:      page.Limit(),
		Offset:     page.Offset(),
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	out := make([]noticeDTO, 0, len(items))
	for i := range items {
		out = append(out, newNoticeDTO(&items[i], false))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, pageTotal(total), out, r))
}

// handleGetNotice 处理 GET /client/notices/{id}。
func (h *NoticeHandler) handleGetNotice(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, ok := h.requireClient(w, r)
	if !ok {
		return
	}
	id, err := positiveUint64(chi.URLParam(r, pathParamID), pathParamID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	n, err := h.inbox.GetNotice(ctx, userID, id)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if n == nil {
		// 契约要求成功时返回公告；返回 nil 是适配器缺陷，
		// 不能伪造一个空对象让调用方以为读到了内容。
		h.writeError(w, r, errs.New(errs.CodePLTInternal,
			"公告读取未返回数据（实现缺陷）"))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newNoticeDTO(n, true))
}

// handleMarkNoticeRead 处理 PUT /client/notices/{id}/read_state。
//
// 204：已读是幂等事实，没有可回传的资源。公告不可见时返回 404（不是 403）：
// 调用方无从判断公告是否存在，403 会泄露「它存在但你不行」。
func (h *NoticeHandler) handleMarkNoticeRead(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, ok := h.requireClient(w, r)
	if !ok {
		return
	}
	id, err := positiveUint64(chi.URLParam(r, pathParamID), pathParamID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if err := h.inbox.MarkNoticeRead(ctx, userID, id); err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// handleMarkAllNoticesRead 处理 POST /client/notices/read_all。
func (h *NoticeHandler) handleMarkAllNoticesRead(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, ok := h.requireClient(w, r)
	if !ok {
		return
	}
	if err := h.inbox.MarkAllNoticesRead(ctx, userID); err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// handleListNotifications 处理 GET /client/notifications。
func (h *NoticeHandler) handleListNotifications(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, ok := h.requireClient(w, r)
	if !ok {
		return
	}
	unreadOnly, err := parseUnreadOnly(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	page, err := httpx.ParsePage(r, clientDefaultPageSize, nil)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	page = clampPage(page)

	items, total, err := h.inbox.ListNotifications(ctx, &InboxQuery{
		UserID:     userID,
		UnreadOnly: unreadOnly,
		Limit:      page.Limit(),
		Offset:     page.Offset(),
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	out := make([]notificationDTO, 0, len(items))
	for i := range items {
		out = append(out, newNotificationDTO(&items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, pageTotal(total), out, r))
}

// handleNotificationsFeed 处理 GET /client/notifications/feed。
//
// 返回公告与站内信归并后的时间线（spec `Notification` 形状）。
// 分页走统一信封；total 是「两类来源合计」，不是当前页条数。
func (h *NoticeHandler) handleNotificationsFeed(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, ok := h.requireClient(w, r)
	if !ok {
		return
	}
	page, err := httpx.ParsePage(r, clientDefaultPageSize, nil)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	page = clampPage(page)

	items, total, err := h.inbox.ListFeed(ctx, &FeedQuery{
		UserID: userID,
		Limit:  page.Limit(),
		Offset: page.Offset(),
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	out := make([]feedItemDTO, 0, len(items))
	for i := range items {
		out = append(out, newFeedItemDTO(&items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, pageTotal(total), out, r))
}

// handleMarkNotificationRead 处理 PUT /client/notifications/{id}/read_state。
//
// 204：已读是幂等事实，没有可回传的资源。不存在或不属于当前用户一律 404
// （不是 403）——区分二者等于承认主键存在但归属他人，是枚举入口。
//
// **只接受站内信 ID**：feed 里的公告条目 ID 形如 `notice-12`，会在这里以
// 422（非正整数）被拒绝，而不是被解析成 12 后误标一条公告（公告有独立端点
// `PUT /client/notices/{id}/read_state`）。
func (h *NoticeHandler) handleMarkNotificationRead(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, ok := h.requireClient(w, r)
	if !ok {
		return
	}
	id, err := positiveUint64(chi.URLParam(r, pathParamID), pathParamID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if err := h.inbox.MarkNotificationRead(ctx, userID, id); err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// handleUnreadCount 处理 GET /client/notifications/unread_count。
func (h *NoticeHandler) handleUnreadCount(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, ok := h.requireClient(w, r)
	if !ok {
		return
	}

	counts, err := h.inbox.CountUnread(ctx, userID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	notices := nonNegative(counts.Notices)
	notifications := nonNegative(counts.Notifications)
	httpx.WriteJSON(w, http.StatusOK, unreadCountDTO{
		Notifications: notifications,
		Notices:       notices,
		Total:         notices + notifications,
	})
}

// handleListHelpArticles 处理 GET /client/help_articles。
func (h *NoticeHandler) handleListHelpArticles(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	// 帮助文章本身是公开内容，但客户端契约要求登录态（spec 的 401 分支）；
	// 这里只做身份校验，不把 user_id 传给仓储——帮助文章不分用户。
	if _, ok := h.requireClient(w, r); !ok {
		return
	}

	q := r.URL.Query()
	var categoryID *uint64
	if raw := strings.TrimSpace(q.Get(fieldCategoryID)); raw != "" {
		v, parseErr := strconv.ParseUint(raw, 10, 64)
		if parseErr != nil || v == 0 {
			h.writeError(w, r, invalidField(fieldCategoryID, "必须是正整数"))
			return
		}
		categoryID = &v
	}

	keyword := strings.TrimSpace(q.Get(fieldSearchQuery))
	if n := utf8.RuneCountInString(keyword); n > maxHelpSearchRunes {
		h.writeError(w, r, invalidField(fieldSearchQuery, "最多 100 个字符"))
		return
	}

	page, err := httpx.ParsePage(r, clientDefaultPageSize, nil)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	page = clampPage(page)

	items, total, err := h.inbox.ListHelpArticles(ctx, &HelpArticleQuery{
		CategoryID: categoryID,
		Keyword:    keyword,
		Limit:      page.Limit(),
		Offset:     page.Offset(),
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	out := make([]helpArticleDTO, 0, len(items))
	for i := range items {
		out = append(out, newHelpArticleDTO(&items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, pageTotal(total), out, r))
}

// ── 身份 ────────────────────────────────────────────────────────────────

// requireClient 是 client 端点共用的身份前置：校验令牌端 → 解析 subject →
// 拒绝 `user_id` 查询参数。
//
// 失败时已经写好 problem 响应并返回 ok=false，调用方直接 return。
// 抽出来是为了让「解析失败一律 403、绝不回退 0」与「client 端不收 user_id」
// 两条口径只有一份实现——每个端点各写一遍时，任何一处漏掉都会成为越权入口。
func (h *NoticeHandler) requireClient(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	ctx := r.Context()
	userID, err := h.clientUserID(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return 0, false
	}
	if qerr := rejectClientUserIDParam(r); qerr != nil {
		h.writeError(w, r, qerr)
		return 0, false
	}
	return userID, true
}

// claims 读取中间件写入的 claims；缺失即 401（不是 500、也不是匿名放行）。
func (h *NoticeHandler) claims(ctx context.Context) (*authz.Claims, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return nil, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	return c, nil
}

// clientUserID 返回 client 端当前用户 ID。
//
// 先校验令牌端（防止装配层漏套中间件时 admin 令牌混入），再解析 subject。
// 解析失败一律 403——**不得回退到 0**（0 在服务层会成为非法主体）。
func (h *NoticeHandler) clientUserID(ctx context.Context) (uint64, error) {
	c, err := h.claims(ctx)
	if err != nil {
		return 0, err
	}
	if terr := authz.RequireType(c, authz.TypClient); terr != nil {
		return 0, terr
	}
	return subjectID(c)
}

// rejectClientUserIDParam 显式拒绝 client 端传 `user_id`。
//
// 即使仓储层会强制用 claims 覆盖，也必须在这里明确拒绝：静默忽略会让
// 「按 user_id 过滤没生效」被误当成正确行为，而接受它则是越权枚举的入口。
func rejectClientUserIDParam(r *http.Request) error {
	raw := strings.TrimSpace(r.URL.Query().Get(fieldUserID))
	if raw == "" {
		return nil
	}
	return errs.New(errs.CodePLTValidationFailed,
		"client 端不接受 user_id，用户身份由访问令牌确定").
		WithFields(errs.FieldError{Field: fieldUserID, Message: "该参数仅管理端可用"})
}

// ── 请求解析 ────────────────────────────────────────────────────────────

// parseUnreadOnly 解析 `unread_only`（缺省 false）。
//
// 非法值返回 422 而不是静默当 false：静默会把「筛选没生效」变成
// 「列表里混着已读」这种难查的线上问题。
func parseUnreadOnly(r *http.Request) (bool, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(fieldUnreadOnly))
	if raw == "" {
		return false, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, invalidField(fieldUnreadOnly, "必须是 true 或 false")
	}
	return v, nil
}

// nonNegative 把计数收敛到 >= 0（spec 的 minimum: 0）。
//
// COUNT(*) 不可能为负，但本函数是 handler 与适配器契约之间的最后一道防线：
// 任何实现缺陷都不应让响应里的未读数带着负号渲染。
func nonNegative(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

// ── 错误映射 ────────────────────────────────────────────────────────────

// writeError 把服务层错误映射为 RFC 9457 problem+json。
//
// 顺序与既有 Handler.writeError 一致：业务错误原样输出 → 域哨兵按语义映射 →
// 其余交给 errs.From 归一为 PLT_INTERNAL（detail 不对外泄露）。
func (h *NoticeHandler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil {
		errs.WriteProblem(w, r, e)
		return
	}
	if errors.Is(err, ErrNoticeNotFound) {
		// 公告本质是 content 域的文章，沿用 CNT_ARTICLE_NOT_FOUND：
		// 前端对「内容不存在」只需一套处理，不必按调用来源分叉。
		errs.WriteProblem(w, r, errs.New(errs.CodeCNTArticleNotFound, "公告不存在或不可见"))
		return
	}
	errs.WriteProblem(w, r, errs.From(err))
}

// ── 响应 DTO 与映射 ─────────────────────────────────────────────────────

// noticeDTO 是公告的对外表示（spec `Notice`）。
//
// 只暴露该暴露的字段：不输出 excerpt / 内部排序键 / 发布状态。
type noticeDTO struct {
	ID       string  `json:"id"`
	Title    string  `json:"title"`
	Summary  *string `json:"summary"`
	Content  *string `json:"content,omitempty"`
	Kind     string  `json:"kind"`
	IsPinned bool    `json:"is_pinned"`
	IsRead   bool    `json:"is_read"`
	// PublishAt 恒非 null（publish_at 为空时回落 created_at）。
	PublishAt string `json:"publish_at"`
	// ReadAt 是已读行的时间；未读时为 null。
	// 强制复读场景下它与 is_read=false 同时出现：已读事实存在但已失效。
	ReadAt *string `json:"read_at"`
}

// newNoticeDTO 映射公告；withContent 为 true 时附带正文（仅详情端点）。
func newNoticeDTO(n *Notice, withContent bool) noticeDTO {
	summary := n.Summary
	if strings.TrimSpace(summary) == "" {
		// 摘要为空时用预渲染的 excerpt 兜底：列表要能显示一段可读文字，
		// 而不是让前端自己截正文（列表根本没有正文）。
		summary = n.Excerpt
	}
	dto := noticeDTO{
		ID:        formatID(n.ID),
		Title:     n.Title,
		Summary:   optString(summary),
		Kind:      noticeKind,
		IsPinned:  n.IsPinned,
		IsRead:    n.IsRead(),
		PublishAt: formatTime(n.PublishedAt()),
		ReadAt:    optFormattedTime(n.ReadAt),
	}
	if withContent {
		content := n.Content
		dto.Content = &content
	}
	return dto
}

// notificationDTO 是站内信的对外表示（spec `Notification`）。
type notificationDTO struct {
	ID        string  `json:"id"`
	Scene     string  `json:"scene"`
	Channel   string  `json:"channel"`
	Title     string  `json:"title"`
	Body      *string `json:"body"`
	Link      *string `json:"link"`
	IsRead    bool    `json:"is_read"`
	ReadAt    *string `json:"read_at"`
	CreatedAt string  `json:"created_at"`
}

// newNotificationDTO 映射站内信。
func newNotificationDTO(n *InboxMessage) notificationDTO {
	return notificationDTO{
		ID:        formatID(n.ID),
		Scene:     n.Scene,
		Channel:   notificationChannelInApp,
		Title:     n.Title,
		Body:      optString(n.Body),
		Link:      optString(n.Link),
		IsRead:    n.IsRead(),
		ReadAt:    optFormattedTime(n.ReadAt),
		CreatedAt: formatTime(n.CreatedAt),
	}
}

// helpArticleDTO 是帮助文章的对外表示（spec `HelpArticle`）。
//
// 不含 content：列表省略正文（spec 亦注明详情接口才返回完整 HTML）。
type helpArticleDTO struct {
	ID           string  `json:"id"`
	Title        string  `json:"title"`
	Slug         string  `json:"slug"`
	CategoryID   *string `json:"category_id"`
	CategoryName *string `json:"category_name"`
	Summary      *string `json:"summary"`
	ViewCount    uint64  `json:"view_count"`
	UpdatedAt    string  `json:"updated_at"`
}

// newHelpArticleDTO 映射帮助文章。
func newHelpArticleDTO(a *HelpArticle) helpArticleDTO {
	summary := a.Summary
	if strings.TrimSpace(summary) == "" {
		summary = a.Excerpt
	}
	return helpArticleDTO{
		ID:           formatID(a.ID),
		Title:        a.Title,
		Slug:         a.Slug,
		CategoryID:   formatOptUint64(a.CategoryID),
		CategoryName: optString(a.CategoryName),
		Summary:      optString(summary),
		ViewCount:    a.ViewCount,
		UpdatedAt:    formatTime(a.UpdatedAt),
	}
}

// unreadCountDTO 是未读计数响应（spec 的 `{notifications, notices, total}`）。
type unreadCountDTO struct {
	Notifications int64 `json:"notifications"`
	Notices       int64 `json:"notices"`
	Total         int64 `json:"total"`
}

// feedItemDTO 是消息流的对外表示（spec `Notification`）。
//
// `kind` / `publish_at` 是 spec 里 Notice 独有的字段，这里用 omitempty 让
// 站内信条目不出现空值字段；`id` 的编码规则见 FeedItem 注释。
//
// **不输出 source**：spec 的 Notification 没有该字段，来源信息已经编码在
// id 前缀里。多输出一个未声明字段会让前端出现两套判据（id 前缀 vs source），
// 长期必然漂移。
type feedItemDTO struct {
	ID        string  `json:"id"`
	Scene     string  `json:"scene"`
	Channel   string  `json:"channel"`
	Title     string  `json:"title"`
	Body      *string `json:"body"`
	Link      *string `json:"link"`
	IsRead    bool    `json:"is_read"`
	ReadAt    *string `json:"read_at"`
	CreatedAt string  `json:"created_at"`
}

// newFeedItemDTO 映射消息流条目。
func newFeedItemDTO(it *FeedItem) feedItemDTO {
	return feedItemDTO{
		ID:        it.ID,
		Scene:     it.Scene,
		Channel:   notificationChannelInApp,
		Title:     it.Title,
		Body:      optString(it.Body),
		Link:      optString(it.Link),
		IsRead:    it.IsRead,
		ReadAt:    optFormattedTime(it.ReadAt),
		CreatedAt: formatTime(it.Created),
	}
}

// optFormattedTime 把可空时间渲染为 RFC 3339（UTC）或 null。
func optFormattedTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := formatTime(*t)
	return &s
}

// formatOptUint64 把可空 ID 渲染为十进制字符串或 null（ID 对外一律字符串）。
func formatOptUint64(id *uint64) *string {
	if id == nil {
		return nil
	}
	s := formatID(*id)
	return &s
}
