// Package content 是内容域：公告 / 帮助文章、文章分类、媒体库登记。
//
// # 域边界
//
// 不得 import 其它业务域（identity / notification / plugin / catalog …）。
// 只依赖：标准库、`internal/platform`、`db/gen`（由 `cmd/` 适配注入）。
//
// 跨域引用一律**只存 ID、不建 FK、不 import 对方包**：
//   - 文章/分类的 created_by、updated_by → identity 域管理员 ID；
//   - media_files.uploaded_by → identity 域管理员 ID；
//   - media_files.disk → plugin 域存储驱动 slug（`local` 之外的取值）。
//
// 反向依赖：notification 域的 `notice_reads.article_id` 指向本域文章。
// 这条引用**是本域不变量 1 的根因**——文章一旦物理删除，已读记录就会悬空，
// 所以文章只允许软删。
//
// # 核心不变量
//
//  1. **文章有软删**：`content_articles.deleted_at` 是唯一删除判据
//     （SCHEMA-DESIGN §0-7、MIGRATION-MAP §15）。列表/统计默认过滤已删行；
//     管理端详情允许查看已删文章（审计与已读记录仍需能 join 到它），
//     公众端一律视为不存在——否则草稿与已下线内容可被枚举。
//  2. **slug 唯一且 URL 安全**：只允许小写字母、数字与连字符。slug 是 URL
//     路径段与 sitemap 键（C-CNT-009），大写或百分号编码会为同一篇文章
//     造出多个可索引 URL，稀释 SEO 权重，也让「按 slug 取文章」的路由
//     出现大小写分歧。
//  3. **分类树必须无环**：`parent_id` 自引用一旦成环，任何递归组装都会一路
//     下钻直到栈耗尽，而崩溃点离真正的坏行很远。环检测走显式边集
//     （见 category.go），遍历深度由数据量封顶。
//  4. **发布状态是显式状态机**：draft → published → offline → published。
//     不允许跳过状态，也不允许把已发布文章「再发布一次」——那会静默刷新
//     PublishAt，让站点的「最新公告」排序出现无法自证的变化。
//  5. 媒体登记不涉及金额；`size_bytes` 是文件字节数，不是钱的替代单位，
//     因此没有 `*_cents`。但文件名/路径/URL 必须通过安全校验：它们会被
//     透传到下载响应头与 `<img src>`，路径穿越与 `javascript:` / `data:`
//     协议都是真实可被利用的攻击面。
//  6. 校验错误统一用 `PLT_VALIDATION_FAILED`（422）。未登记专用码的
//     「不存在」用 `PLT_NOT_FOUND`（404）；文章不存在已登记
//     `CNT_ARTICLE_NOT_FOUND`，直接用。把入参错误报成 `PLT_INTERNAL`（500）
//     会让客户端把「填错了」当成「服务故障」而无脑重试。
//
// # 本批范围
//
// 文章：发布状态机、创建（含分类快照）、公开/管理端读取。
// 分类：读取 + 树组装（含环检测）。分类写路径由后续批次实现，届时必须复用
// `Category.Validate` 与同一套 slug 规则。
// 媒体：登记（上传后写库）、读取。物理删除与存储迁移（C-CNT-003）不在本批。
package content

import (
	"errors"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// ─────────────────────────────────────────────────────────────
// 枚举
// ─────────────────────────────────────────────────────────────

// Type 是文章/分类的内容类型（旧库 `content_type`：notice|help）。
//
// 用枚举而不是裸 string：文章与分类共享同一个类型键，拼错会导致
// 「公告分类下查不到公告」且两边都不会报错。
type Type string

const (
	// TypeNotice 公告
	TypeNotice Type = "notice"
	// TypeHelp 帮助文章
	TypeHelp Type = "help"
)

// Valid 报告内容类型是否合法。
func (t Type) Valid() bool {
	switch t {
	case TypeNotice, TypeHelp:
		return true
	default:
		return false
	}
}

// TypeFromDB 把库里的字符串转为内容类型。
//
// 迁移里有 CHECK 约束，出现其它值说明 ETL 或人工改库绕过了约束。
// 此时报内部错误而不是默默丢弃：一条「类型未知」的文章如果被归入默认
// 类型，用户端会以为它是公告。
func TypeFromDB(v string) (Type, error) {
	t := Type(v)
	if !t.Valid() {
		return "", errs.Newf(errs.CodePLTInternal,
			"content_type 出现非法值 %q（只允许 notice/help），数据需要人工核查", v)
	}
	return t, nil
}

// ArticleStatus 是文章的发布状态。
//
// 对应迁移 `status TINYINT` 的 0/1/2：草稿 / 已发布 / 已下线。
// 与 ProductStatus 一样，领域里用可读字符串，DB 边界由 FromDB/DBValue
// 显式转换——裸 int8 出现在用例层会让 `if status == 1` 这种判断失去含义。
type ArticleStatus string

const (
	// ArticleDraft 草稿（0）：不对外可见，可保存空正文。
	ArticleDraft ArticleStatus = "draft"
	// ArticlePublished 已发布（1）：对外可见，发布时间到达后出现在列表。
	ArticlePublished ArticleStatus = "published"
	// ArticleOffline 已下线（2）：曾经发布过，现已撤回。
	ArticleOffline ArticleStatus = "offline"
)

// Valid 报告状态是否合法。
func (s ArticleStatus) Valid() bool {
	switch s {
	case ArticleDraft, ArticlePublished, ArticleOffline:
		return true
	default:
		return false
	}
}

// ArticleStatusFromDB 把库里的 0/1/2 转为发布状态。
//
// 非法值报内部错误：状态决定可见性，默默当成草稿会让一篇线上公告
// 「凭空消失」且无人收到任何信号。
func ArticleStatusFromDB(v int8) (ArticleStatus, error) {
	switch v {
	case 0:
		return ArticleDraft, nil
	case 1:
		return ArticlePublished, nil
	case 2:
		return ArticleOffline, nil
	default:
		return "", errs.Newf(errs.CodePLTInternal,
			"content_articles.status 出现非法值 %d（只允许 0/1/2），数据需要人工核查", v)
	}
}

// DBValue 返回落库的整数状态。
//
// 独立成方法而不是在写库时裸强转：写路径必须拒绝非法状态，
// 否则一次拼写错误会写进一个既非草稿也非发布的值。
func (s ArticleStatus) DBValue() (int8, error) {
	switch s {
	case ArticleDraft:
		return 0, nil
	case ArticlePublished:
		return 1, nil
	case ArticleOffline:
		return 2, nil
	default:
		return 0, errs.Newf(errs.CodePLTValidationFailed,
			"文章状态非法：%q（只允许 draft/published/offline）", string(s))
	}
}

// PubliclyVisible 报告该状态在公众端是否可见。
//
// 只有 published 可见；offline 是「曾经发布、现已撤回」，撤回后
// 公开链接必须 404，否则等于没有下线。
func (s ArticleStatus) PubliclyVisible() bool { return s == ArticlePublished }

// CanTransitionTo 报告状态机是否允许 s → next。
//
// 图：
//
//	draft     → published
//	published → offline
//	offline   → published
//
// 刻意不提供 published → draft：从线上直接回到草稿会让「曾经发布过的
// 内容」在一瞬间失去审计语义（publish_at 已存在却从未发布过）。
// 同状态转换也一律拒绝：重复发布不是幂等操作——它会刷新 PublishAt。
func (s ArticleStatus) CanTransitionTo(next ArticleStatus) bool {
	switch s {
	case ArticleDraft:
		return next == ArticlePublished
	case ArticlePublished:
		return next == ArticleOffline
	case ArticleOffline:
		return next == ArticlePublished
	default:
		return false
	}
}

// CategoryStatus 是分类的启用状态（旧库 `status`：0=禁用 1=启用）。
type CategoryStatus string

const (
	// CategoryDisabled 禁用：不参与公众端分类导航，已挂文章仍保留归属。
	CategoryDisabled CategoryStatus = "disabled"
	// CategoryEnabled 启用
	CategoryEnabled CategoryStatus = "enabled"
)

// Valid 报告状态是否合法。
func (s CategoryStatus) Valid() bool {
	switch s {
	case CategoryDisabled, CategoryEnabled:
		return true
	default:
		return false
	}
}

// CategoryStatusFromDB 把库里的 0/1 转为分类状态。
func CategoryStatusFromDB(v int8) (CategoryStatus, error) {
	switch v {
	case 0:
		return CategoryDisabled, nil
	case 1:
		return CategoryEnabled, nil
	default:
		return "", errs.Newf(errs.CodePLTInternal,
			"content_categories.status 出现非法值 %d（只允许 0/1），数据需要人工核查", v)
	}
}

// DBValue 返回落库的整数状态。
func (s CategoryStatus) DBValue() (int8, error) {
	switch s {
	case CategoryDisabled:
		return 0, nil
	case CategoryEnabled:
		return 1, nil
	default:
		return 0, errs.Newf(errs.CodePLTValidationFailed,
			"分类状态非法：%q（只允许 disabled/enabled）", string(s))
	}
}

// MediaDisk 是媒体文件的存储驱动标识（`content_media_files.disk`）。
//
// 取值不是闭集：除 `local` 外都是 plugin 域的存储驱动 slug，插件安装后
// 才出现。因此这里只给 `local` 常量，校验规则是「小写 slug 形状」而非白名单。
type MediaDisk string

// MediaDiskLocal 是本地磁盘（默认值，`object_key` 必须为空）。
const MediaDiskLocal MediaDisk = "local"

// MediaGroup 是媒体文件的分组（旧列名 `group`，MySQL 保留字，新表改名 group_name）。
//
// 与 disk 同理不是闭集：`content` / `avatar` / `brand` 是已证实的三个分组，
// 后续页面还会新增。`Known()` 只用于统计口径，不用于拒读历史行。
type MediaGroup string

const (
	// MediaGroupContent 内容配图（默认分组）
	MediaGroupContent MediaGroup = "content"
	// MediaGroupAvatar 头像
	MediaGroupAvatar MediaGroup = "avatar"
	// MediaGroupBrand 品牌素材
	MediaGroupBrand MediaGroup = "brand"
)

// Known 报告分组是否已在当前代码中登记。
//
// 历史行出现未知分组是正常现象（插件可自定义），不得据此拒绝读取或删除。
func (g MediaGroup) Known() bool {
	switch g {
	case MediaGroupContent, MediaGroupAvatar, MediaGroupBrand:
		return true
	default:
		return false
	}
}

// ─────────────────────────────────────────────────────────────
// 实体
// ─────────────────────────────────────────────────────────────

// Article 是公告/帮助文章的对外视图，字段与 `content_articles` 一一对应。
//
// 时间字段中「旧库可能为 NULL」的一律用指针：nil 表示该列本来就是 NULL，
// 与零值时间语义不同（迁移不得把 NULL 伪造成迁移时刻）。
type Article struct {
	ID   uint64
	Type Type
	// CategoryID 指向本域分类（域内唯一外键，ON DELETE SET NULL）。
	CategoryID *uint64
	Title      string
	Slug       string
	Summary    *string
	// Excerpt 是摘要缓存：summary 为空时由正文预渲染固化。
	// 本批不生成它，读到 nil 时展示层应回退到 summary 或正文截断。
	Excerpt *string
	Content string
	// CategoryName 是分类名的冗余快照（旧库既有语义）。
	//
	// 分类改名不会回写历史文章：快照的目的是「分类被删除后仍能展示它当时
	// 属于哪一类」。因此它不保证与当前分类名一致，读取方不得用它反查分类。
	CategoryName *string
	Keywords     *string
	// CoverImage 是封面图 URL（媒体库 content_media_files 的条目）。
	CoverImage    *string
	Status        ArticleStatus
	IsPinned      bool
	IsRecommended bool
	SortOrder     int32
	ViewCount     uint64
	// RequireRereadAt 非 nil 表示该时间点之前已读的用户需要重新确认已读。
	RequireRereadAt *time.Time
	// PublishAt 是「对外可见起始时刻」，也是列表排序键。
	// nil 表示旧行未填：按「已发布即可见」处理（见 PubliclyVisible）。
	PublishAt       *time.Time
	LastPublishedAt *time.Time
	CreatedBy       *uint64
	UpdatedBy       *uint64
	Operator        *string
	Remark          *string
	TraceID         *string
	CreatedAt       time.Time
	UpdatedAt       time.Time
	// DeletedAt 是软删标记，也是唯一删除判据（见包注释不变量 1）。
	DeletedAt *time.Time
}

// Deleted 报告文章是否已软删（nil 接收者按已删处理）。
func (a *Article) Deleted() bool { return a == nil || a.DeletedAt != nil }

// PubliclyVisible 报告文章在 now 时刻是否允许公众端看到。
//
// 判据顺序即拒绝理由：
//  1. 已软删 → 不可见；
//  2. 状态不是 published → 不可见（草稿/已下线都不得被枚举）；
//  3. PublishAt 在未来 → 不可见（定时发布尚未到点）。
//
// PublishAt 为 nil 视为**立即可见**：旧库存在 status=1 且 publish_at 为 NULL
// 的公告行，若把 nil 当成「尚未到点」，迁移后所有历史公告会一起从站点消失。
func (a *Article) PubliclyVisible(now time.Time) bool {
	if a == nil || a.DeletedAt != nil {
		return false
	}
	if !a.Status.PubliclyVisible() {
		return false
	}
	if a.PublishAt != nil && a.PublishAt.After(now) {
		return false
	}
	return true
}

// TransitionTo 校验并应用一次发布状态转换（原地修改接收者）。
//
// 调用方必须传入副本：仓储返回的指针可能被多处共享，原地改会让
// 「写失败了但内存里已经变了」的状态泄漏到同一次请求的后续步骤。
//
// 时间语义：
//   - 发布时若 PublishAt 为空或已过去，刷新为 now（对外可见的起点、
//     列表排序键）；若 PublishAt 在未来（定时发布），保留原值；
//   - LastPublishedAt 每次发布都刷新为 now（审计：最近一次发布动作）；
//   - 下线不动 PublishAt/LastPublishedAt（历史发布时间是审计事实）。
func (a *Article) TransitionTo(next ArticleStatus, now time.Time) error {
	if a == nil {
		return errs.New(errs.CodePLTInternal, "content: 文章为 nil，不能变更发布状态")
	}
	if !next.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"目标发布状态非法：%q（只允许 draft/published/offline）", string(next))
	}
	if !a.Status.Valid() {
		return errs.Newf(errs.CodePLTInternal,
			"文章 %d 的当前状态 %q 非法，数据需要人工核查", a.ID, string(a.Status))
	}
	if !a.Status.CanTransitionTo(next) {
		return errs.Newf(errs.CodePLTValidationFailed,
			"文章 %d 不允许从 %s 直接变更为 %s（允许的流转：draft→published、published→offline、offline→published）",
			a.ID, string(a.Status), string(next))
	}

	switch next {
	case ArticleDraft:
		// CanTransitionTo 永远不会允许回到 draft；显式分支只为让状态机
		// 的「不变量」在代码里可见，而不是依赖另一处的布尔判断。
		return errs.Newf(errs.CodePLTValidationFailed,
			"文章 %d 不允许回退为草稿（从线上直接撤回会丢失审计语义，请改为下线）", a.ID)
	case ArticlePublished:
		// 发布前必须已有正文：空正文的公告上线后就是一个空白页，
		// 而站点侧没有「内容为空」的兜底。
		if strings.TrimSpace(a.Content) == "" {
			return errs.Newf(errs.CodePLTValidationFailed,
				"文章 %d 正文为空，不能发布（草稿阶段允许保存空正文）", a.ID)
		}
		if a.PublishAt == nil || !a.PublishAt.After(now) {
			publishAt := now
			a.PublishAt = &publishAt
		}
		lastPublishedAt := now
		a.LastPublishedAt = &lastPublishedAt
		a.Status = ArticlePublished
	case ArticleOffline:
		a.Status = ArticleOffline
	default:
		// next.Valid() 已挡住其它值，这里只是防御：漏加枚举时宁可报错，
		// 也不能把文章留在「状态未变」却不报错的静默失败里。
		return errs.Newf(errs.CodePLTInternal, "未处理的发布状态 %q（实现缺陷）", string(next))
	}
	return nil
}

// Category 是文章分类的对外视图，字段与 `content_categories` 对应。
//
// # 关于 ParentID
//
// `parent_id` 是本域分类树的父指针（自引用）。**当前迁移 000018 的
// content_categories 尚无该列**（旧库同样是扁平表），所以适配器现阶段
// 必须传 nil，组装出的树退化为「每个分类都是根」。
//
// 之所以仍在模型里保留它并实现完整的环检测：
//   - 分类树与 catalog 分组树同构是既定设计（DOMAIN-MODEL content 域）；
//   - parent_id 一旦落库（或 ETL 从别的维度生成层级），组装器必须已经
//     fail-closed——等列上线再补环检测，坏数据已经进库了；
//   - 环检测是纯函数，单测可以在没有该列的情况下直接驱动它。
//
// 列上线时必须同步迁移文件、ETL 与本注释，不得让「模型有字段、库里没有」
// 长期漂移。
type Category struct {
	ID          uint64
	Type        Type
	Name        string
	Slug        string
	Description *string
	Status      CategoryStatus
	SortOrder   int32
	CreatedBy   *uint64
	UpdatedBy   *uint64
	CreatedAt   time.Time
	UpdatedAt   time.Time
	// ParentID 父分类 ID；nil 表示根。见上方「关于 ParentID」。
	ParentID *uint64
}

// Validate 校验分类行自身是否合法（不含父子结构问题）。
//
// 只做**行级**校验：孤儿、越级、自指、成环属于结构问题，由
// buildCategoryTree 一次性汇总报出（见 category.go）。把结构问题塞进
// 行校验会让同一份脏数据只能报出一条、修一条、再跑出一条。
func (c *Category) Validate() error {
	if c == nil {
		return errs.New(errs.CodePLTInternal, "content: 分类为 nil")
	}
	if c.ID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "分类 ID 不能为 0")
	}
	if !c.Type.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"分类 %d 的内容类型非法：%q（只允许 notice/help）", c.ID, string(c.Type))
	}
	if err := validateRequiredText("分类 name", c.Name, maxCategoryNameRunes); err != nil {
		return err
	}
	if err := validateSlug(c.Slug, maxCategorySlugLen, "分类 slug"); err != nil {
		return err
	}
	if !c.Status.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"分类 %d 的状态非法：%q（只允许 disabled/enabled）", c.ID, string(c.Status))
	}
	if c.Description != nil {
		if err := validateOptionalText("分类 description", *c.Description, maxCategoryDescRunes); err != nil {
			return err
		}
	}
	if c.ParentID != nil && *c.ParentID == 0 {
		return errs.Newf(errs.CodePLTValidationFailed,
			"分类 %d 的父分类 ID 为 0（应为 nil 或非零 ID）", c.ID)
	}
	return nil
}

// MediaFile 是媒体登记的对外视图，字段与 `content_media_files` 对应。
//
// 媒体文件**没有软删**：旧表没有 deleted_at，且它不承载业务引用
// （文章只存 cover_image URL 字符串，不建外键）。删除是物理删除，
// 由后续批次的存储迁移（C-CNT-003）负责处理「对象还在、行先删」的顺序。
type MediaFile struct {
	ID       uint64
	Filename string
	// Path 是相对路径（如 /uploads/content/20260419/cover_xxx.jpg）。
	Path string
	// URL 是完整访问 URL（http(s)）或站内绝对路径（以 / 开头）。
	URL      string
	MimeType *string
	// SizeBytes 是文件字节数（非金额）。
	SizeBytes int64
	Width     *uint32
	Height    *uint32
	// Group 对应列 group_name（旧列名 `group` 是 MySQL 保留字）。
	Group MediaGroup
	Disk  MediaDisk
	// ObjectKey 是远程对象键（含 media/ 前缀段）；本地磁盘必须为 nil。
	ObjectKey  *string
	UploadedBy uint64
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// ─────────────────────────────────────────────────────────────
// 哨兵错误与业务错误
// ─────────────────────────────────────────────────────────────

// 仓储哨兵错误。
//
// 为什么同时存在哨兵与业务错误：
//   - 哨兵让适配器（`cmd/`）与单测替身能在**不依赖 HTTP 概念**的前提下
//     表达「没有这一行」，域内用 errors.Is 分支；
//   - 业务错误（errs.*）才是 API 契约要求的形状（problem+json 的状态码
//     由错误码唯一决定）。
//
// 服务层负责把哨兵翻译成业务错误；适配器**不得**直接返回业务错误，
// 否则域内判断会耦合到错误码表。
var (
	// ErrArticleNotFound 文章不存在（适配器在主键无行时返回）。
	ErrArticleNotFound = errors.New("content: 文章不存在")
	// ErrCategoryNotFound 分类不存在。
	ErrCategoryNotFound = errors.New("content: 分类不存在")
	// ErrMediaFileNotFound 媒体文件不存在。
	ErrMediaFileNotFound = errors.New("content: 媒体文件不存在")
	// ErrArticleStatusConflict 状态 CAS 写回时发现当前状态已变。
	//
	// 两个管理端页面同时发布同一篇文章时，后提交者必须失败重试；
	// 静默覆盖会让「谁在什么时候发布的」无法从数据自证。
	ErrArticleStatusConflict = errors.New("content: 文章状态已被并发修改")
	// ErrArticleSlugTaken 新建文章时 slug 已被占用（含已软删文章）。
	//
	// 已删文章仍占用 slug：旧实现靠「删除时把 slug 改成 {slug}_deleted_{id}」
	// 释放键，一旦钩子漏跑就永久占用；新 schema 的 uk_slug 是普通唯一键
	// （没有 alive_marker 生成列），因此这里明确保留「已删行仍占键」的语义，
	// 由管理端用 slug 后缀处理冲突，而不是在删除路径上做不可逆改写。
	ErrArticleSlugTaken = errors.New("content: 文章 slug 已被占用")
)

// articleNotFoundError 构造文章不存在的业务错误（404）。
//
// 已删/未发布/不存在对外**必须同形**：如果未发布返回 403 而删除返回 404，
// 攻击者就能靠状态码枚举出「哪些 ID 存在草稿」。
func articleNotFoundError(id uint64) error {
	return errs.Newf(errs.CodeCNTArticleNotFound, "文章 %d 不存在或不可见", id)
}

// categoryNotFoundError 构造分类不存在的业务错误（404）。
//
// 未登记 CNT_CATEGORY_NOT_FOUND，暂用 PLT_NOT_FOUND；专用码登记后必须替换，
// 以便前端按域区分文案。
func categoryNotFoundError(id uint64) error {
	return errs.Newf(errs.CodePLTNotFound, "分类 %d 不存在", id)
}

// mediaFileNotFoundError 构造媒体文件不存在的业务错误（404）。
//
// 同样待登记 CNT_MEDIA_NOT_FOUND 后替换。
func mediaFileNotFoundError(id uint64) error {
	return errs.Newf(errs.CodePLTNotFound, "媒体文件 %d 不存在", id)
}

// ─────────────────────────────────────────────────────────────
// 写入输入与校验
// ─────────────────────────────────────────────────────────────

// 列宽上限（字符数，与迁移里的 VARCHAR 长度一一对应）。
//
// 用 utf8.RuneCountInString 计数而不是 len：VARCHAR(n) 在 utf8mb4 下按
// **字符**计，len 会把一个汉字算成 3，中文标题会被误判超长。
const (
	maxArticleTitleRunes    = 200
	maxArticleSlugLen       = 220
	maxArticleSummaryRunes  = 500
	maxArticleKeywordsRunes = 255
	maxArticleOperatorRunes = 50
	maxArticleRemarkRunes   = 255
	maxCategoryNameRunes    = 80
	maxCategorySlugLen      = 120
	maxCategoryDescRunes    = 255
	maxMediaFilenameRunes   = 255
	maxMediaPathLen         = 500
	maxMediaURLLen          = 500
	maxMediaMimeLen         = 100
	maxMediaGroupRunes      = 50
	maxMediaDiskLen         = 24
	maxMediaObjectKeyLen    = 500
)

// ArticleInput 是管理端新建文章的输入。
//
// 状态刻意不在此列：新建一律为草稿，发布必须走 ChangeStatus 的状态机，
// 不存在「创建即上线」的后门。
type ArticleInput struct {
	Type            Type
	CategoryID      *uint64
	Title           string
	Slug            string
	Summary         *string
	Content         string
	Keywords        *string
	CoverImage      *string
	SortOrder       int32
	IsPinned        bool
	IsRecommended   bool
	RequireRereadAt *time.Time
	PublishAt       *time.Time
	Operator        *string
	Remark          *string
	// ActorID 是操作的管理员 ID（identity 域，只存 ID）。
	// 审计必须知道「谁建的」，因此拒绝 0。
	ActorID uint64
}

// Normalized 原地归一：去首尾空白、把空白可选字段归为 nil，并返回自身。
//
// 用指针接收者而不是返回值拷贝：结构体已超过 gocritic 的 hugeParam 阈值
// （144 字节），按值返回会让每次调用都复制一份；而输入在请求作用域内
// 只被消费一次，原地改写不会影响其它持有者（需要保留原值时调用方先拷贝）。
//
// 空串与 NULL 是两种存储形态：列表过滤 `IS NULL` 会漏掉存成空串的行，
// 而「没有摘要」在旧库里一律是 NULL。统一在入口归一，写库路径就不会
// 各自记一套规则。
func (in *ArticleInput) Normalized() *ArticleInput {
	in.Title = strings.TrimSpace(in.Title)
	// 正文刻意不 TrimSpace：换行与缩进是文章排版的一部分（代码块、列表缩进），
	// 裁剪会把渲染结果改变。
	in.Summary = normalizeOptional(in.Summary)
	in.Keywords = normalizeOptional(in.Keywords)
	in.CoverImage = normalizeOptional(in.CoverImage)
	in.Operator = normalizeOptional(in.Operator)
	in.Remark = normalizeOptional(in.Remark)
	return in
}

// Validate 校验输入并返回可映射 problem+json 的业务错误。
//
// Validate 内部先做一次 Normalized，因此直接调用也不会把「只有空白的
// 标题」判成合法；归一还是原地生效的（见 Normalized 的说明）。
func (in *ArticleInput) Validate() error {
	in = in.Normalized()
	if !in.Type.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"内容类型非法：%q（只允许 notice/help）", string(in.Type))
	}
	if in.CategoryID != nil && *in.CategoryID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "分类 ID 为 0（应为 nil 或非零 ID）")
	}
	if err := validateRequiredText("文章标题", in.Title, maxArticleTitleRunes); err != nil {
		return err
	}
	if err := validateSlug(in.Slug, maxArticleSlugLen, "文章 slug"); err != nil {
		return err
	}
	if in.Summary != nil {
		if err := validateOptionalText("文章 summary", *in.Summary, maxArticleSummaryRunes); err != nil {
			return err
		}
	}
	if in.Keywords != nil {
		if err := validateOptionalText("文章 keywords", *in.Keywords, maxArticleKeywordsRunes); err != nil {
			return err
		}
	}
	if in.CoverImage != nil {
		if err := validateAssetURL(*in.CoverImage, "文章封面 cover_image"); err != nil {
			return err
		}
	}
	if in.Operator != nil {
		if err := validateOptionalText("操作人 operator", *in.Operator, maxArticleOperatorRunes); err != nil {
			return err
		}
	}
	if in.Remark != nil {
		if err := validateOptionalText("备注 remark", *in.Remark, maxArticleRemarkRunes); err != nil {
			return err
		}
	}
	if in.ActorID == 0 {
		return errs.New(errs.CodePLTValidationFailed,
			"操作人 ActorID 不能为 0（审计必须能定位到具体管理员）")
	}
	return nil
}

// MediaInput 是媒体登记（上传完成后写库）的输入。
type MediaInput struct {
	Filename string
	Path     string
	URL      string
	MimeType *string
	// SizeBytes 用有符号类型接收：上传层拿到的长度可能为负（解析失败、
	// 分片偏移错误），必须显式拒绝而不是强转成巨大的 uint64。
	SizeBytes  int64
	Width      *uint32
	Height     *uint32
	Group      MediaGroup
	Disk       MediaDisk
	ObjectKey  *string
	UploadedBy uint64
}

// Normalized 原地归一（裁剪空白并统一小写）并返回自身。
//
// 与 ArticleInput.Normalized 同理用指针接收者，避免 128 字节的按值拷贝。
// disk/mime 是存储标识而非展示文案，统一小写避免 `Image/PNG` 与
// `image/png` 在按 mime 分组时变成两个桶。
func (in *MediaInput) Normalized() *MediaInput {
	in.Filename = strings.TrimSpace(in.Filename)
	in.Path = strings.TrimSpace(in.Path)
	in.URL = strings.TrimSpace(in.URL)
	in.Group = MediaGroup(strings.ToLower(strings.TrimSpace(string(in.Group))))
	in.Disk = MediaDisk(strings.ToLower(strings.TrimSpace(string(in.Disk))))
	in.MimeType = normalizeOptional(in.MimeType)
	if in.MimeType != nil {
		normalized := strings.ToLower(strings.TrimSpace(*in.MimeType))
		in.MimeType = &normalized
	}
	in.ObjectKey = normalizeOptional(in.ObjectKey)
	return in
}

// Validate 校验媒体登记输入（内部先归一）。
func (in *MediaInput) Validate() error {
	in = in.Normalized()
	if err := validateMediaFilename(in.Filename); err != nil {
		return err
	}
	if err := validateMediaPath(in.Path); err != nil {
		return err
	}
	if err := validateAssetURL(in.URL, "媒体 URL"); err != nil {
		return err
	}
	if in.MimeType != nil {
		if err := validateMimeType(*in.MimeType); err != nil {
			return err
		}
	}
	if in.SizeBytes < 0 {
		return errs.Newf(errs.CodePLTValidationFailed,
			"文件大小不能为负：%d 字节（上传层解析失败时应拒绝登记）", in.SizeBytes)
	}
	if in.Width != nil && *in.Width == 0 {
		return errs.New(errs.CodePLTValidationFailed, "图片宽度为 0（未知尺寸应传 null）")
	}
	if in.Height != nil && *in.Height == 0 {
		return errs.New(errs.CodePLTValidationFailed, "图片高度为 0（未知尺寸应传 null）")
	}
	if err := validateMediaGroup(in.Group); err != nil {
		return err
	}
	if err := validateMediaDisk(in.Disk); err != nil {
		return err
	}
	if in.Disk == MediaDiskLocal {
		// 本地文件的定位信息就是 path；多出一个 object_key 说明记录处于
		// 「存储迁移只写了一半」的中间态，后续删除/迁移会作用到错误的后端。
		if in.ObjectKey != nil {
			return errs.New(errs.CodePLTValidationFailed,
				"本地磁盘（disk=local）不得携带 object_key（该字段只属于远程存储）")
		}
	} else {
		// 反过来，远程存储没有 object_key 就无法定位对象：行在、文件取不到。
		if in.ObjectKey == nil {
			return errs.Newf(errs.CodePLTValidationFailed,
				"远程存储（disk=%s）必须提供 object_key", string(in.Disk))
		}
		if err := validateObjectKey(*in.ObjectKey); err != nil {
			return err
		}
	}
	if in.UploadedBy == 0 {
		return errs.New(errs.CodePLTValidationFailed,
			"上传人 UploadedBy 不能为 0（审计必须能定位到具体管理员）")
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 共享校验与分页工具
// ─────────────────────────────────────────────────────────────

// validateSlug 校验 URL 安全的 slug。
//
// 规则：小写字母/数字，以单个连字符分段，首尾不得为连字符。
// 拒绝大写：slug 会进入 URL 与 sitemap，大小写变体会被搜索引擎当成
// 两个页面；拒绝非 ASCII：中文 slug 需要百分号编码，而旧库的唯一键
// 建在原始字符串上，编码/未编码混用会让去重失效。
func validateSlug(slug string, maxLen int, field string) error {
	if slug == "" {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 不能为空", field)
	}
	if len(slug) > maxLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"%s 长度 %d 超过上限 %d", field, len(slug), maxLen)
	}
	if slug != strings.ToLower(slug) {
		return errs.Newf(errs.CodePLTValidationFailed,
			"%s 必须全小写：%q（不能出现大写变体）", field, slug)
	}
	prevHyphen := true // 首字符视作「前一个是连字符」，从而禁止以 - 开头
	for i := 0; i < len(slug); i++ {
		c := slug[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			prevHyphen = false
		case c == '-':
			if prevHyphen {
				return errs.Newf(errs.CodePLTValidationFailed,
					"%s 不能以连字符开头或出现连续连字符：%q", field, slug)
			}
			prevHyphen = true
		default:
			return errs.Newf(errs.CodePLTValidationFailed,
				"%s 只允许小写字母、数字与连字符（URL 安全）：%q", field, slug)
		}
	}
	if prevHyphen {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 不能以连字符结尾：%q", field, slug)
	}
	return nil
}

// validateRequiredText 校验必填短文本：非空、无控制字符、不超长。
//
// 控制字符（换行/制表/ESC）一律拒绝：这些字段会进入列表行、日志行与
// 页面的 title 属性，换行会把一条记录拆成看起来像两条的日志。
func validateRequiredText(field, value string, maxRunes int) error {
	if strings.TrimSpace(value) == "" {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 不能为空", field)
	}
	if hasControlRune(value) {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 不得包含控制字符", field)
	}
	if n := utf8.RuneCountInString(value); n > maxRunes {
		return errs.Newf(errs.CodePLTValidationFailed,
			"%s 长度 %d 超过上限 %d 个字符", field, n, maxRunes)
	}
	return nil
}

// validateOptionalText 校验可选的短文本（调用前应已归一为 nil 或非空）。
func validateOptionalText(field, value string, maxRunes int) error {
	if value == "" {
		return errs.Newf(errs.CodePLTValidationFailed,
			"%s 为空字符串（无值应传 null，统一 NULL 语义）", field)
	}
	if hasControlRune(value) {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 不得包含控制字符", field)
	}
	if n := utf8.RuneCountInString(value); n > maxRunes {
		return errs.Newf(errs.CodePLTValidationFailed,
			"%s 长度 %d 超过上限 %d 个字符", field, n, maxRunes)
	}
	return nil
}

// validateAssetURL 校验媒体/封面 URL。
//
// 允许两种形状：
//   - 站内绝对路径以 `/` 开头（不含 `..`）；
//   - 绝对 http(s) URL（带 host、不含 userinfo）。
//
// 明确拒绝其它协议：`javascript:` / `data:` / `vbscript:` 会随
// `<img src>`、CSS `url()` 或下载链接进入页面，是存储型 XSS 的经典载体；
// `file:` 则可能被下游用来读取本机文件。也拒绝协议相对 URL（`//host`）：
// 它会继承页面协议，https 页面一旦经 http 访问就会降级。
func validateAssetURL(raw, field string) error {
	if raw == "" {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 不能为空", field)
	}
	if len(raw) > maxMediaURLLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"%s 长度 %d 超过上限 %d", field, len(raw), maxMediaURLLen)
	}
	if hasControlRune(raw) {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 不得包含控制字符", field)
	}
	if strings.HasPrefix(raw, "//") {
		return errs.Newf(errs.CodePLTValidationFailed,
			"%s 不得使用协议相对 URL（%q）：它会随页面协议降级", field, raw)
	}
	if strings.HasPrefix(raw, "/") {
		if hasDotDotSegment(raw) {
			return errs.Newf(errs.CodePLTValidationFailed,
				"%s 不得包含 `..` 路径段：%q", field, raw)
		}
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 不是合法 URL：%q", field, raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "":
		return errs.Newf(errs.CodePLTValidationFailed,
			"%s 是相对路径时必须传入以 / 开头的站内绝对路径：%q", field, raw)
	case "http", "https":
		if u.Host == "" {
			return errs.Newf(errs.CodePLTValidationFailed, "%s 缺少主机名：%q", field, raw)
		}
		if u.User != nil {
			return errs.Newf(errs.CodePLTValidationFailed,
				"%s 不得内嵌凭据（user:pass@）：%q", field, raw)
		}
		return nil
	default:
		return errs.Newf(errs.CodePLTValidationFailed,
			"%s 只允许 http(s) 或站内绝对路径，拒绝协议 %q（可执行/内联协议会引入 XSS）",
			field, u.Scheme)
	}
}

// validateMediaFilename 校验原始文件名。
//
// 文件名会被写进下载响应头，也可能被下游拼接成路径：路径分隔符与
// `.`/`..` 必须在这里挡住（路径穿越的第一道闸）。
func validateMediaFilename(name string) error {
	if strings.TrimSpace(name) == "" {
		return errs.New(errs.CodePLTValidationFailed, "媒体文件名不能为空")
	}
	if hasControlRune(name) {
		return errs.New(errs.CodePLTValidationFailed, "媒体文件名不得包含控制字符")
	}
	if strings.ContainsAny(name, `/\`) {
		return errs.Newf(errs.CodePLTValidationFailed,
			"媒体文件名不得包含路径分隔符：%q", name)
	}
	if name == "." || name == ".." {
		return errs.Newf(errs.CodePLTValidationFailed, "媒体文件名非法：%q", name)
	}
	if n := utf8.RuneCountInString(name); n > maxMediaFilenameRunes {
		return errs.Newf(errs.CodePLTValidationFailed,
			"媒体文件名长度 %d 超过上限 %d 个字符", n, maxMediaFilenameRunes)
	}
	return nil
}

// validateMediaPath 校验存储相对路径。
func validateMediaPath(path string) error {
	if path == "" {
		return errs.New(errs.CodePLTValidationFailed, "媒体存储路径不能为空")
	}
	if len(path) > maxMediaPathLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"媒体存储路径长度 %d 超过上限 %d", len(path), maxMediaPathLen)
	}
	if hasControlRune(path) {
		return errs.New(errs.CodePLTValidationFailed, "媒体存储路径不得包含控制字符")
	}
	if strings.ContainsRune(path, '\\') {
		return errs.Newf(errs.CodePLTValidationFailed,
			"媒体存储路径不得包含反斜杠（不同平台解释不一致）：%q", path)
	}
	if !strings.HasPrefix(path, "/") {
		return errs.Newf(errs.CodePLTValidationFailed,
			"媒体存储路径必须以 / 开头（站内绝对路径）：%q", path)
	}
	if hasDotDotSegment(path) {
		return errs.Newf(errs.CodePLTValidationFailed,
			"媒体存储路径不得包含 `..` 路径段：%q", path)
	}
	return nil
}

// validateMimeType 校验 MIME 类型形状 `type/subtype`。
//
// 拒绝参数（`; charset=...`）：这个值会被原样回写进 Content-Type 响应头，
// 携带参数的字符串等于让上传者控制响应头的其余部分（如覆盖 charset）。
func validateMimeType(mime string) error {
	if len(mime) > maxMediaMimeLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"MIME 类型长度 %d 超过上限 %d", len(mime), maxMediaMimeLen)
	}
	if hasControlRune(mime) {
		return errs.New(errs.CodePLTValidationFailed, "MIME 类型不得包含控制字符")
	}
	if strings.ContainsRune(mime, ';') {
		return errs.Newf(errs.CodePLTValidationFailed,
			"MIME 类型不得携带参数（如 ; charset=utf-8）：%q", mime)
	}
	slash := strings.IndexByte(mime, '/')
	if slash <= 0 || slash == len(mime)-1 {
		return errs.Newf(errs.CodePLTValidationFailed,
			"MIME 类型必须为 type/subtype：%q", mime)
	}
	if !isMimePart(mime[:slash]) || !isMimePart(mime[slash+1:]) {
		return errs.Newf(errs.CodePLTValidationFailed,
			"MIME 类型的 type/subtype 只允许字母、数字与 !#$&^_.+-：%q", mime)
	}
	return nil
}

// isMimePart 报告一段 MIME 片段是否只含 RFC 6838 允许的 token 字符。
//
// 调用方负责先把整串转小写（MediaInput.Normalized），因此这里不再接受大写。
func isMimePart(part string) bool {
	if part == "" {
		return false
	}
	for i := 0; i < len(part); i++ {
		c := part[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '!' || c == '#' || c == '$' || c == '&' || c == '^' ||
			c == '_' || c == '.' || c == '+' || c == '-':
		default:
			return false
		}
	}
	return true
}

// validateMediaGroup 校验分组标识。
//
// 拒绝空白字符：分组用于按桶查询与前端 tab，带空格的分组会让
// `?group=brand assets` 在不同客户端被编码成不同形状。
func validateMediaGroup(group MediaGroup) error {
	value := string(group)
	if value == "" {
		return errs.New(errs.CodePLTValidationFailed, "媒体分组不能为空")
	}
	if hasControlRune(value) || strings.ContainsFunc(value, unicode.IsSpace) {
		return errs.Newf(errs.CodePLTValidationFailed,
			"媒体分组不得包含空白或控制字符：%q", value)
	}
	if n := utf8.RuneCountInString(value); n > maxMediaGroupRunes {
		return errs.Newf(errs.CodePLTValidationFailed,
			"媒体分组长度 %d 超过上限 %d 个字符", n, maxMediaGroupRunes)
	}
	return nil
}

// validateMediaDisk 校验存储驱动标识（`local` 或插件 slug）。
func validateMediaDisk(disk MediaDisk) error {
	value := string(disk)
	if value == "" {
		return errs.New(errs.CodePLTValidationFailed, "存储驱动 disk 不能为空")
	}
	if len(value) > maxMediaDiskLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"存储驱动标识长度 %d 超过上限 %d", len(value), maxMediaDiskLen)
	}
	prevBad := true
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			prevBad = false
		case c == '_' || c == '-':
			// slug 内部允许分隔符，但不得以分隔符开头或结尾：
			// 结尾分隔符多半是「拼上了前缀却漏了后半段」的中间态，
			// 两种拼写会指向不同的插件配置。
			if prevBad {
				return errs.Newf(errs.CodePLTValidationFailed,
					"存储驱动标识不得以分隔符开头：%q", value)
			}
			prevBad = true
		default:
			return errs.Newf(errs.CodePLTValidationFailed,
				"存储驱动标识只允许小写字母、数字、下划线与连字符：%q", value)
		}
	}
	if prevBad {
		return errs.Newf(errs.CodePLTValidationFailed,
			"存储驱动标识不得以分隔符结尾：%q", value)
	}
	return nil
}

// validateObjectKey 校验远程对象键。
//
// 对象键是存储后端内的定位符（如 media/2026/04/cover.jpg），不带前导 `/`
// （那会被部分后端解释成绝对路径而不是桶内键）。
func validateObjectKey(key string) error {
	if key == "" {
		return errs.New(errs.CodePLTValidationFailed, "object_key 不能为空")
	}
	if len(key) > maxMediaObjectKeyLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"object_key 长度 %d 超过上限 %d", len(key), maxMediaObjectKeyLen)
	}
	if hasControlRune(key) {
		return errs.New(errs.CodePLTValidationFailed, "object_key 不得包含控制字符")
	}
	if strings.HasPrefix(key, "/") {
		return errs.Newf(errs.CodePLTValidationFailed,
			"object_key 不得以 / 开头（应为桶内键）：%q", key)
	}
	if hasDotDotSegment(key) {
		return errs.Newf(errs.CodePLTValidationFailed,
			"object_key 不得包含 `..` 路径段：%q", key)
	}
	return nil
}

// normalizeOptional 把「可选字符串」的空白归一：全空白 → nil。
func normalizeOptional(value *string) *string {
	if value == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// hasControlRune 报告字符串是否含 Unicode 控制字符。
func hasControlRune(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// hasDotDotSegment 报告路径中是否出现 `..` 段。
//
// 不依赖 path.Clean：Clean 会把 `a/../b` 静默折叠成 `b`，而这里要的是
// 「发现即拒绝」，因为折叠后的路径可能已经跑出了允许的目录。
func hasDotDotSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// 分页约定（与 API-DESIGN §1.2 一致：默认 20、上限 100）。
const (
	defaultPageSize int32 = 20
	maxPageSize     int32 = 100
	// maxTotalPages / maxOffset 是 int32 饱和上限。
	//
	// total 与 offset 由 int64 运算得出，直接转 int32 会静默回绕成负数，
	// SQL 的 LIMIT/OFFSET 拿到负偏移要么报错要么从头返回。
	maxTotalPages int32 = 1<<31 - 1
	maxOffset     int64 = 1<<31 - 1
)

// normalizePaging 归一化分页参数（非法值按默认处理，不报 422）。
func normalizePaging(page, pageSize int32) (normPage, normSize int32) {
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = defaultPageSize
	}
	if pageSize > maxPageSize {
		pageSize = maxPageSize
	}
	return page, pageSize
}

// totalPages 计算总页数（向上取整，饱和到 int32 上限）。
func totalPages(total int64, pageSize int32) int32 {
	if total <= 0 || pageSize <= 0 {
		return 0
	}
	pages := total / int64(pageSize)
	if total%int64(pageSize) != 0 {
		pages++
	}
	if pages > int64(maxTotalPages) {
		return maxTotalPages
	}
	//nolint:gosec // G115: 上面已把 pages 饱和到 maxTotalPages（= MaxInt32），转换不会截断
	return int32(pages)
}

// pagingOffset 计算 SQL OFFSET；越界时返回 ok=false 由调用方返回空页。
func pagingOffset(page, pageSize int32) (offset int32, ok bool) {
	off := int64(page-1) * int64(pageSize)
	if off > maxOffset {
		return 0, false
	}
	//nolint:gosec // G115: 上面已把 off 夹在 int32 正区间，转换不会截断
	return int32(off), true
}
