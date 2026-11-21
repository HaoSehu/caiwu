package content

// 本文件补齐管理端内容（content）的两个**写**端点：
//
//	DELETE /admin/content/articles/{id}     adminDeleteContentArticle
//	POST   /admin/content/categories        adminCreateContentCategory
//
// # 为什么单独一个 Handler
//
// `HandlerDeps` 与 `AdminExtraDeps` 都是 fail-closed 的必填集合，把写能力塞进去
// 会让「只想读」的装配也必须提供写仓储（同 ticket.ExtraHandler、billing.
// AdminExtraHandler 的先例）。本批边界允许新增文件，因此用独立的
// `AdminWriteHandler`，装配层把 `MountAdminWrite` 与既有 `Mount*` 并列挂载。
//
// # 删除是**软删**，且**不释放 slug**
//
// 旧实现删除时把 slug 改写成 `{slug}_deleted_{id}`（Laravel deleting 钩子），
// 目的是释放 `uk_slug`。新 schema 明确保留「已删行仍占用 slug」的语义
// （见 `ErrArticleSlugTaken` 的注释与 db/queries/content/content.sql 的
// GetArticleBySlug 说明）：改写 slug 是不可逆的数据变更，一旦钩子漏跑或
// 事务回滚，slug 会永久错位。因此这里只写 `deleted_at`，**不动 slug**。
// 这是与旧实现的有意差异：删除后重建同 slug 文章会撞唯一键，管理端必须另起 slug。
//
// # 重复删除返回 409
//
// 契约声明 `204 已删除` 与 `409 Conflict`：第二次删除同一篇文章得到 409
// 「当前状态不允许该操作」而不是再次 204。理由：204 会让「我删的是不是刚
// 被别人删的那篇」无法区分，而软删是内容可见性的开关，误判成本高于多一次 409。
//
// # 分类创建：slug 由服务端生成，且 parent_id 必须为空
//
// 契约的 `adminCreateContentCategory` 请求体只有 name / kind / parent_id / sort，
// **没有 slug**——旧实现用 `Str::slug(name)` 生成，中文名会得到空串，再回落
// `{type}-category` + 数字后缀。本实现沿用该策略（确定性、可解释），
// 冲突由 `uk_type_slug` 判定后递增后缀重试。
//
// `parent_id` 在当前 schema **没有对应列**（迁移 000018 的 content_categories
// 是扁平表）。传了非空值一律 422：静默忽略会让「建了个子分类」看起来成功，
// 而站点分类树里它是根节点——这种「看起来对、实际不对」比报错难查得多。

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ErrArticleAlreadyDeleted 表示文章已被软删（重复删除）。
//
// 由适配器在 `UPDATE ... WHERE deleted_at IS NULL` 影响行数为 0 时返回；
// handler 翻译为 409（契约的 Conflict）。与「不存在」分开：前者是状态冲突，
// 后者是资源不存在，客户端处理方式不同（刷新列表 vs 检查 ID）。
var ErrArticleAlreadyDeleted = errors.New("content: 文章已被删除")

// ErrCategoryNameTaken 表示同类型下分类名称已存在（uk_type_name）。
var ErrCategoryNameTaken = errors.New("content: 同类型下分类名称已存在")

// ErrCategorySlugTaken 表示分类 slug 已被占用（uk_type_slug）。
var ErrCategorySlugTaken = errors.New("content: 分类 slug 已被占用")

// ArticleDeleter 是管理端软删文章的能力（由 `cmd/adapter` 实现）。
//
// 契约：不存在返回 ErrArticleNotFound；已软删（含并发删除导致影响行数 0）
// 返回 ErrArticleAlreadyDeleted；其余错误原样返回。
type ArticleDeleter interface {
	DeleteArticle(ctx context.Context, id, actorID uint64) error
}

// CategoryInput 是新建分类的领域输入。
type CategoryInput struct {
	Type        Type
	Name        string
	Slug        string
	Description *string
	Status      CategoryStatus
	SortOrder   int32
	ActorID     uint64
}

// Validate 校验分类输入（长度与 slug 形状与列宽一致）。
func (in *CategoryInput) Validate() error {
	if in == nil {
		return errs.New(errs.CodePLTInternal, "content: 分类输入为 nil")
	}
	if !in.Type.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"内容类型非法：%q（只允许 notice/help）", string(in.Type))
	}
	if err := validateRequiredText("分类 name", in.Name, maxCategoryNameRunes); err != nil {
		return err
	}
	if err := validateSlug(in.Slug, maxCategorySlugLen, "分类 slug"); err != nil {
		return err
	}
	if in.Description != nil {
		if err := validateOptionalText("分类 description", *in.Description, maxCategoryDescRunes); err != nil {
			return err
		}
	}
	if !in.Status.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"分类状态非法：%q（只允许 disabled/enabled）", string(in.Status))
	}
	if in.SortOrder < 0 {
		return errs.Newf(errs.CodePLTValidationFailed, "分类 sort 不能为负：%d", in.SortOrder)
	}
	if in.ActorID == 0 {
		return errs.New(errs.CodePLTValidationFailed,
			"操作人 ActorID 不能为 0（审计必须能定位到具体管理员）")
	}
	return nil
}

// validateWithoutSlug 校验除 slug 之外的字段（候选 slug 生成前使用）。
func (in *CategoryInput) validateWithoutSlug() error {
	saved := in.Slug
	in.Slug = "placeholder"
	err := in.Validate()
	in.Slug = saved
	return err
}

// CategoryCreator 是分类写入的持久化契约（由 `cmd/adapter` 实现）。
//
// 唯一键冲突必须翻译成 ErrCategoryNameTaken / ErrCategorySlugTaken，
// 其它错误原样返回；成功时返回的 Category 必须包含 DB 生成的主键与时间戳
// （Insert 后立即回读一行即可）。
type CategoryCreator interface {
	InsertCategory(ctx context.Context, in *CategoryInput) (*Category, error)
}

// AdminWriteDeps 是写端点的依赖集合（全部必须非 nil）。
type AdminWriteDeps struct {
	// Articles 提供管理端读（删除前判断存在与是否已删）。
	Articles *ArticleService
	// Deleter 执行软删。
	Deleter ArticleDeleter
	// Creators 执行分类插入。
	Creators CategoryCreator
	// ClaimsFrom 读取已校验的 claims（装配层注入 authz.ClaimsFrom）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// AdminWriteHandler 是管理端写端点的 HTTP 处理器（零值不可用）。
type AdminWriteHandler struct {
	articles   *ArticleService
	deleter    ArticleDeleter
	creators   CategoryCreator
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewAdminWriteHandler 构造处理器；任一依赖为 nil 即拒绝。
func NewAdminWriteHandler(deps AdminWriteDeps) (*AdminWriteHandler, error) {
	switch {
	case deps.Articles == nil:
		return nil, errs.New(errs.CodePLTInternal, "content: AdminWriteDeps.Articles 不能为 nil（handler 装配缺失）")
	case deps.Deleter == nil:
		return nil, errs.New(errs.CodePLTInternal, "content: AdminWriteDeps.Deleter 不能为 nil（删除未注入）")
	case deps.Creators == nil:
		return nil, errs.New(errs.CodePLTInternal, "content: AdminWriteDeps.Creators 不能为 nil（分类创建未注入）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "content: AdminWriteDeps.ClaimsFrom 不能为 nil（无法取审计主体）")
	}
	return &AdminWriteHandler{
		articles:   deps.Articles,
		deleter:    deps.Deleter,
		creators:   deps.Creators,
		claimsFrom: deps.ClaimsFrom,
	}, nil
}

// MountAdminWrite 注册管理端写路由（装配层负责套 `requireAuth(admin)`）。
func (h *AdminWriteHandler) MountAdminWrite(r chi.Router) {
	r.Delete("/admin/content/articles/{id}", h.handleAdminDeleteArticle)
	r.Post("/admin/content/categories", h.handleAdminCreateCategory)
}

// ── 删除文章 ──

// handleAdminDeleteArticle 处理 DELETE /admin/content/articles/{id}。
//
// 先 `GetForAdmin` 判存在与是否已删，再走 CAS 软删：
//   - 不存在 → 404（CNT_ARTICLE_NOT_FOUND）；
//   - 已软删 → 409（重复删除）；
//   - 并发删除（CAS 影响行数 0）→ 409（同形）。
//
// 先读后写不是多余的：CAS 只能区分「改到了 / 没改到」，无法区分「从来没有
// 这一行」与「已经被别人删了」，而这两者对客户端的含义不同。
func (h *AdminWriteHandler) handleAdminDeleteArticle(w http.ResponseWriter, r *http.Request) {
	actorID, err := h.actor(r.Context())
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	id, err := pathID(r, pathParamID)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	current, err := h.articles.GetForAdmin(r.Context(), id)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	if current.Deleted() {
		h.writeProblem(w, r, errs.New(errs.CodeIDNConflict, "文章已被删除（重复删除）"))
		return
	}
	if err := h.deleter.DeleteArticle(r.Context(), id, actorID); err != nil {
		h.writeProblem(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// ── 新建分类 ──

// categoryWriteRequest 是 POST /admin/content/categories 的请求体。
type categoryWriteRequest struct {
	Name        string  `json:"name"`
	Kind        string  `json:"kind"`
	ParentID    *string `json:"parent_id"`
	Sort        *int32  `json:"sort"`
	Description *string `json:"description"`
}

// handleAdminCreateCategory 处理 POST /admin/content/categories。
//
// 201 + Location。slug 由 `categorySlugCandidates` 生成并在唯一键冲突时递增
// 重试（见文件头）；重试次数上限 50，用尽即 500——那是 slug 空间被占满的
// 异常状态，不应伪装成用户输入错误。
func (h *AdminWriteHandler) handleAdminCreateCategory(w http.ResponseWriter, r *http.Request) {
	actorID, err := h.actor(r.Context())
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	var req categoryWriteRequest
	if derr := httpx.DecodeJSON(w, r, &req, 0); derr != nil {
		h.writeProblem(w, r, derr)
		return
	}
	in, err := req.toInput(actorID)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	var created *Category
	for _, slug := range categorySlugCandidates(in.Name, in.Type, 50) {
		candidate := *in
		candidate.Slug = slug
		if verr := candidate.Validate(); verr != nil {
			h.writeProblem(w, r, verr)
			return
		}
		row, ierr := h.creators.InsertCategory(r.Context(), &candidate)
		if ierr == nil {
			created = row
			break
		}
		if errors.Is(ierr, ErrCategorySlugTaken) {
			continue // 换下一个候选
		}
		h.writeProblem(w, r, ierr)
		return
	}
	if created == nil {
		h.writeProblem(w, r, errs.New(errs.CodePLTInternal,
			"分类 slug 生成失败：连续 50 个候选都被占用，请人工确认分类命名"))
		return
	}

	httpx.Created(w, adminCategoryLocationPrefix+formatID(created.ID), newAdminCategoryResponse(&AdminCategorySummary{
		Category: *created,
	}))
}

// adminCategoryLocationPrefix 是新建分类 Location 的前缀（与契约路径一致）。
const adminCategoryLocationPrefix = "/api/v1/admin/content/categories/"

// toInput 把请求体映射为领域输入（slug 留空，由候选生成器填写）。
func (req *categoryWriteRequest) toInput(actorID uint64) (*CategoryInput, error) {
	kind := Type(strings.TrimSpace(req.Kind))
	if !kind.Valid() {
		return nil, invalidField(fieldKind, "只允许 notice / help")
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, invalidField("name", "不能为空")
	}
	// parent_id：当前 schema 没有该列（见文件头）。非空值显式拒绝而不是静默丢弃。
	if req.ParentID != nil && strings.TrimSpace(*req.ParentID) != "" {
		return nil, invalidField("parent_id",
			"当前 schema 不支持父子分类（content_categories 无 parent_id 列），请传 null")
	}
	sortOrder := int32(0)
	if req.Sort != nil {
		sortOrder = *req.Sort
	}
	if sortOrder < 0 {
		return nil, invalidField("sort", "不能为负")
	}
	in := &CategoryInput{
		Type:        kind,
		Name:        name,
		Description: normalizeOptional(req.Description),
		// 契约的请求体没有 status 字段：新建一律启用（与旧实现默认 1 一致）。
		Status:    CategoryEnabled,
		SortOrder: sortOrder,
		ActorID:   actorID,
	}
	// 除 slug 外的字段在这里先校验：slug 尚未生成，交给候选循环逐次校验。
	if err := in.validateWithoutSlug(); err != nil {
		return nil, err
	}
	return in, nil
}

// categorySlugCandidates 生成 upTo 个候选 slug：`base`、`base-2` … `base-upTo`。
//
// 基础 slug 取名称里的 ASCII 字母数字段（小写、连字符分隔）；中文等非 ASCII
// 名称会得到空串，此时回落 `{type}-category`。这与旧实现 `Str::slug` +
// `{type}-category` 回落的策略一致，但**不做哈希**——派生可解释的 slug
// 才能让运营在静态化页面与对外链接上手工预测 URL。
func categorySlugCandidates(name string, kind Type, upTo int) []string {
	base := asciiSlug(name)
	if base == "" {
		base = string(kind) + "-category"
	}
	// 留出 `-NN` 后缀空间，避免拼接后超列宽。
	if len(base) > maxCategorySlugLen-4 {
		base = strings.Trim(base[:maxCategorySlugLen-4], "-")
	}
	if base == "" {
		base = string(kind) + "-category"
	}
	if upTo < 1 {
		upTo = 1
	}
	out := make([]string, 0, upTo)
	out = append(out, base)
	for i := 2; i <= upTo; i++ {
		out = append(out, base+"-"+strconv.Itoa(i))
	}
	return out
}

// asciiSlug 把任意文本压成 `[a-z0-9-]` 的 slug（非 ASCII 一律丢弃）。
func asciiSlug(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	prevHyphen := true // 首字符视作连字符之后，从而禁止以 - 开头
	for _, r := range strings.ToLower(raw) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			prevHyphen = false
		default:
			if !prevHyphen {
				b.WriteByte('-')
				prevHyphen = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// ── 鉴权与错误 ──

// actor 返回当前管理员 ID（审计主体；解析失败 403，不回退 0）。
func (h *AdminWriteHandler) actor(ctx context.Context) (uint64, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return 0, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	if terr := authz.RequireType(c, authz.TypAdmin); terr != nil {
		return 0, terr
	}
	id, perr := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if perr != nil || id == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的管理员 ID")
	}
	return id, nil
}

// writeProblem 把错误映射为 problem+json。
func (h *AdminWriteHandler) writeProblem(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil {
		errs.WriteProblem(w, r, e)
		return
	}
	switch {
	case errors.Is(err, ErrArticleNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodeCNTArticleNotFound, "文章不存在或不可见"))
	case errors.Is(err, ErrArticleAlreadyDeleted):
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNConflict, "文章已被删除（重复删除）"))
	case errors.Is(err, ErrCategoryNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "分类不存在"))
	case errors.Is(err, ErrCategoryNameTaken):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed,
			"同类型下分类名称已存在").WithFields(
			errs.FieldError{Field: "name", Message: "同类型下分类名称已存在"}))
	case errors.Is(err, ErrCategorySlugTaken):
		// 走到这里说明候选重试已用尽（正常路径在 handler 内部消费该哨兵）。
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed, "分类 slug 冲突"))
	default:
		errs.WriteProblem(w, r, errs.From(err))
	}
}
