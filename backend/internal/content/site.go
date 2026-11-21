package content

// 本文件实现「站点（site）」这一组公开端点与管理端 Hero 配置：
//
//	GET  /site/config                                 siteGetConfig
//	GET  /site/home                                   siteGetHome
//	GET  /site/purchase_context                       siteGetPurchaseContext
//	GET  /site/seo/landing_pages/{slug}               siteGetSeoLandingPage
//	GET  /site/products/{id}/stock                    siteGetProductStock
//	POST /site/products/{id}/quotes                   siteCreateProductQuote
//	GET  /site/sms_packages                           siteListSmsPackages
//	GET  /admin/site/hero                             adminGetSiteHero
//	PUT  /admin/site/hero                             adminUpdateSiteHero
//
// # 为什么这些端点是「配置驱动」的
//
// 站点配置、首页 Hero、SEO 落地页在库里**没有专属业务表**：旧系统把它们放在
// `settings` 表（新库 `platform_settings`）的几个分组里，运营改一次即全站生效。
// 新库沿用同一套载体（`platform_settings` 的 group_key/item_key），因此本文件
// 的读路径是：读分组键值 → 缺失则用内置默认值；写路径是：校验 → upsert 单个 JSON。
//
// 分组与键（与旧系统 `HomeHeroService::GROUP` 等常量对齐）：
//
//	basic      site_name / site_logo / browser_title / service_phone / service_email
//	           locale / icp / address / social_links / terms_url / privacy_url
//	home_hero  hero（本文件定义的 HomeHero 形状，**一个 JSON 对象**）
//	seo_landing <slug>（每个 slug 一个 JSON 对象）
//
// # 与旧库的形状差异（有意为之，必须显式记录）
//
// 旧 `home_hero` 分组里的 `slides` 是前端轮播结构（rail_title / desc / video /
// shape / ribbon…），而本契约的 `HomeHero.slides` 只有 image_url / title / link。
// 两者没有可靠映射（旧 slide 没有 image_url，只有 video），**因此不读旧的
// `slides` / `features` 键**：把旧结构硬套进新形状会产出 image_url 为空的
// 幻灯片，等于给官网一个渲染不出图的首页。ETL 应按新形状写入 `hero` 键
// （已记入 coordinatorTodo）。
//
// # 公开端点不读 claims
//
// `/site/*` 全部 `security: []`：官网构建期/边缘缓存匿名取数。本文件的 handler
// **不调用 claimsFrom**，`TestSiteHandlersDoNotReadClaims` 用计数替身钉住这条
// 边界。`siteGetPurchaseContext` 的 `authenticated` 因此恒为 false——登录态
// 购买上下文需要「可选鉴权」的挂载方式（当前装配层没有），已记入 coordinatorTodo。
//
// # 跨域数据经消费方接口（装配层桥接）
//
// 商品价格、库存、一级分组、属性 Schema 属于 catalog 域。域隔离规则禁止
// content import catalog，因此这里声明最小能力的 `SiteCatalogReader`，
// 由 `cmd/adapter` 用 SQL 实现（见 adapter/site.go）。本域只消费结果，
// 不感知表结构。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
	"caiwu/reconstruction/internal/platform/ratelimit"
)

// ─────────────────────────────────────────────────────────────
// 配置分组与键
// ─────────────────────────────────────────────────────────────

const (
	// siteSettingGroupBasic 是站点基础配置分组（旧 `SiteConfigPayload::SETTING_GROUP_BASIC`）。
	siteSettingGroupBasic = "basic"
	// siteSettingGroupHero 是首页 Hero 分组（旧 `HomeHeroService::GROUP`）。
	siteSettingGroupHero = "home_hero"
	// siteSettingGroupSEO 是 SEO 落地页分组。
	siteSettingGroupSEO = "seo_landing"
	// siteHeroItemKey 是 hero 分组下承载整个 HomeHero JSON 的键。
	siteHeroItemKey = "hero"

	// 基础配置的键名（与旧库逐字一致，ETL 不需要改名）。
	siteKeySiteName    = "site_name"
	siteKeySiteLogo    = "site_logo"
	siteKeyServiceMail = "service_email"
	siteKeyServiceTel  = "service_phone"
	siteKeyLocale      = "locale"
	siteKeyICP         = "icp"
	siteKeyAddress     = "address"
	siteKeySocialLinks = "social_links"

	// 站点默认值（旧 `SiteConfigPayload` 的同类默认值）。
	defaultSiteName = "创欧云"
	defaultLocale   = "zh-CN"

	// quoteTTL 是报价单的有效期。报价不是下单凭证（没有落库，也没有签名令牌），
	// 它的唯一用途是给购买页展示「这一刻算出来多少钱」。
	quoteTTL = 15 * time.Minute

	// maxQuoteQuantity 是单次报价的数量上限（与旧实现「权益型 1-10」一致）。
	maxQuoteQuantity = 10
	// recurringMaxQuantity 是实例型商品一次可购数量：实例型只能买一个。
	recurringMaxQuantity = 1
)

// ErrSiteSettingsUnavailable 表示 `platform_settings` 尚未迁移（MySQL 1146）。
//
// 读路径**回落默认值而不是 500**：站点首页在库未就绪时仍应可渲染品牌与文案，
// 否则一次未执行的迁移会把官网变成错误页。写路径必须 500——「保存成功」
// 却什么都没写进去，比明确失败难查得多。
var ErrSiteSettingsUnavailable = errors.New("content: 平台设置表尚不可用")

// ErrSiteProductNotFound 表示商品不存在、已软删或不可售（跨域读的哨兵）。
var ErrSiteProductNotFound = errors.New("content: 商品不存在或不可售")

// ─────────────────────────────────────────────────────────────
// 消费方契约
// ─────────────────────────────────────────────────────────────

// SiteSetting 是一条平台设置（含写入时刻，用于 hero 的 updated_at）。
type SiteSetting struct {
	Value string
	// UpdatedAt 是行级更新时间；来自 upsert 之后回读，或列表查询的列值。
	UpdatedAt *time.Time
}

// SiteSettingsStore 是 `platform_settings` 的读写能力（由 `cmd/adapter` 实现）。
//
// 读返回 `map[item_key]SiteSetting`；分组不存在时返回**空 map + nil**，
// 不是错误（「没配过」是正常状态）。表尚未迁移时返回 ErrSiteSettingsUnavailable。
type SiteSettingsStore interface {
	ListGroup(ctx context.Context, group string) (map[string]SiteSetting, error)
	UpsertGroup(ctx context.Context, group string, values map[string]string) error
}

// SiteProductGroup 是站点首页用到的一级分组投影（最小字段集）。
type SiteProductGroup struct {
	ID          uint64
	Name        string
	Slug        string
	ProductType string
}

// SiteProduct 是商品在站点侧的只读投影（只含定价与售卖判据）。
type SiteProduct struct {
	ID uint64
	// GroupID 为 nil 表示未挂分组（旧站点只展示挂了分组的商品）。
	GroupID *uint64
	// ProductType 是产品类型 code。
	ProductType string
	// BillingMode 取自 `catalog_product_types.billing_mode`（recurring/one_time/usage）。
	BillingMode string
	// PricingCents 是「周期 → 单价（分）」，键与 BillingCycle 枚举一致。
	PricingCents map[string]int64
	// SetupFeeCents 是初装费（分），只收一次。
	SetupFeeCents int64
	// Stock 是库存：-1 表示不限，0 表示售罄，其余为正数。
	Stock int32
	// Status 是**已派生**的对外状态：on_sale / off_sale / sold_out。
	Status string
}

// Sellable 报告商品能否参与报价（上架且未售罄）。
//
// `sold_out` 是「上架 + 库存 0」的派生值：商品仍在架上，但**不能报价**——
// 报出一个买不到的价格，只会在下单环节失败。下架与售罄对购买页是两种
// 不同的提示（「已下架」/「已售罄」），因此状态本身保留区分，只在这里
// 统一收敛成「能不能报价」。
func (p *SiteProduct) Sellable() bool {
	return p != nil && p.Status == "on_sale"
}

// SiteCatalogReader 是站点端点需要的 catalog 只读能力（由 `cmd/adapter` 实现）。
//
// 契约：
//   - GetSiteProduct 无行 / 已软删返回 ErrSiteProductNotFound，**不要**返回 (nil, nil)；
//   - ListVisibleRootGroups 只返回 `is_visible = 1` 的一级分组，按 (sort_order, id) 排序；
//   - GetActiveAttributeSchema 返回该产品类型当前生效版本的 schema_json 原文；
//     没有版本时返回 (nil, nil)——「尚未配置属性」是正常状态。
type SiteCatalogReader interface {
	GetSiteProduct(ctx context.Context, id uint64) (*SiteProduct, error)
	ListVisibleRootGroups(ctx context.Context) ([]SiteProductGroup, error)
	GetActiveAttributeSchema(ctx context.Context, productTypeCode string) (json.RawMessage, error)
}

// SiteSmsPackageSKU 是站点货架上的一个短信资源包规格（`sms_package_skus` 投影）。
//
// 字段集**刻意只有四个**：契约 `SmsPackageSku` 声明的 id/name/messages/
// price_cents 是必填，另两个（validity_days / enabled）可选。这里不投影
// `code` / `sort_order` / `description`：前者是运营内部标识，后两者只影响
// 货架顺序与文案，排序在 SQL 里完成、文案不经本端点下发。
//
// `UnitPriceCents`（按条折算单价）**绝不能出现在这里**：它能由售价与条数
// 反推平台毛利（见 sms 包的包注释）。本类型只承载售价。
type SiteSmsPackageSKU struct {
	ID   uint64
	Name string
	// Messages 是包含的发送条数（库列 `count`）。这是**条数**不是金额。
	Messages int64
	// PriceCents 是售价（分），int64，禁止浮点。
	PriceCents int64
	// ValidityDays 是有效期天数（自发放起算）。
	ValidityDays int64
	// Enabled 是否上架；货架查询已按 `status = 1` 过滤，因此恒为 true。
	// 仍然保留：契约声明了该字段，硬编码 true 会让「查询忘了过滤」无从发现。
	Enabled bool
}

// SiteSmsPackageReader 是站点货架需要的 sms 只读能力（由 `cmd/adapter` 实现）。
//
// 实现方只能返回**上架**（`status = 1`）的规格，按 (sort_order, id) 升序。
// 契约 `siteListSmsPackages` 是 `security: []` 的公开端点：货架不含任何
// 租户数据，因此不需要 user_id 参数。
type SiteSmsPackageReader interface {
	ListOnSale(ctx context.Context) ([]SiteSmsPackageSKU, error)
}

// SiteSmsPackageHandler 承载站点短信资源包货架（`GET /site/sms_packages`）。
//
// # 为什么它是独立类型而不是 SiteHandler 的一个方法
//
// `cmd/api/routes.go` 的 `verifyRouteTable` 在装配期双向核对「已注册路由」与
// `apiRoutes` 表，而本批硬规则禁止改 `routes.go`。若把货架挂进 `MountSite`，
// 生产装配会立刻 panic（实测：`路由自检失败：已注册但不在 apiRoutes 表中`）；
// 若把依赖塞进 `SiteDeps`，`buildHandlers` 就必须改（同样是禁改文件）。
//
// 因此按 `identity.NewAdminExtensionHandler` 的既有先例处理：handler 独立
// 就绪并自测，由协调者在**同一批**完成接线（见 `MountSiteSmsPackages` 的清单）。
// 这样本批次不触碰任何共享文件，而代码在接线前就已完整可用。
type SiteSmsPackageHandler struct {
	packs SiteSmsPackageReader
}

// NewSiteSmsPackageHandler 构造处理器；nil 依赖直接拒绝（fail-closed）。
func NewSiteSmsPackageHandler(packs SiteSmsPackageReader) (*SiteSmsPackageHandler, error) {
	if packs == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: SiteSmsPackageReader 不能为 nil（sms 货架数据未注入）")
	}
	return &SiteSmsPackageHandler{packs: packs}, nil
}

// MountSiteSmsPackages 注册站点短信货架路由。
//
// **装配层负责把它挂在无鉴权的公开组里**（契约 `security: []`）。
func (h *SiteSmsPackageHandler) MountSiteSmsPackages(r chi.Router) {
	r.Get("/site/sms_packages", h.handleSiteListSmsPackages)
}

// ── 依赖集合 ──

// SiteDeps 是站点 handler 的依赖集合（全部必须非 nil，fail-closed）。
type SiteDeps struct {
	// Articles 提供公开列表读取（首页公告/帮助区块）。
	Articles *ArticleService
	// Settings 读写 `platform_settings`（站点配置 / Hero / SEO 覆盖）。
	Settings SiteSettingsStore
	// Catalog 读 catalog 域的商品投影（经装配层桥接，域间不直接 import）。
	Catalog SiteCatalogReader
	// ClaimsFrom 读取已校验的 claims。
	//
	// 只有 admin Hero 端点用它；`/site/*` 的 handler **不调用**它
	// （官网匿名可读，见文件头）。仍然设为必填：漏注入会让 Hero 变成
	// 匿名可写，那是比「公开端点少读一个依赖」严重得多的失败模式。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
	// Limiter 是报价端点的 IP 级限流（契约 siteCreateProductQuote 声明了 429）。
	//
	// **必填**：报价会读商品定价，匿名可达；没有限流时脚本可把它打成
	// 全表扫描风暴。进程内实现多实例下限额放大 N 倍（与既有端点同一已知债务）。
	Limiter ratelimit.AllowChecker
	// Now 是时间源（nil → time.Now）。
	Now func() time.Time
}

// SiteHandler 是站点端点的 HTTP 处理器（零值不可用）。
type SiteHandler struct {
	articles   *ArticleService
	settings   SiteSettingsStore
	catalog    SiteCatalogReader
	limiter    ratelimit.AllowChecker
	now        func() time.Time
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewSiteHandler 构造处理器；任一依赖为 nil 即拒绝。
func NewSiteHandler(deps SiteDeps) (*SiteHandler, error) {
	switch {
	case deps.Articles == nil:
		return nil, errs.New(errs.CodePLTInternal, "content: SiteDeps.Articles 不能为 nil（handler 装配缺失）")
	case deps.Settings == nil:
		return nil, errs.New(errs.CodePLTInternal, "content: SiteDeps.Settings 不能为 nil（handler 装配缺失）")
	case deps.Catalog == nil:
		return nil, errs.New(errs.CodePLTInternal, "content: SiteDeps.Catalog 不能为 nil（商品数据未注入）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "content: SiteDeps.ClaimsFrom 不能为 nil（否则 Hero 无法校验管理员）")
	case deps.Limiter == nil:
		return nil, errs.New(errs.CodePLTInternal, "content: SiteDeps.Limiter 不能为 nil（报价端点必须限流）")
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	return &SiteHandler{
		articles:   deps.Articles,
		settings:   deps.Settings,
		catalog:    deps.Catalog,
		limiter:    deps.Limiter,
		claimsFrom: deps.ClaimsFrom,
		now:        now,
	}, nil
}

// MountSite 注册公开站点路由（**不得**套鉴权中间件：官网匿名可读）。
//
// # 为什么 stock / quotes 不在这里
//
// `cmd/api/routes.go` 的 `verifyRouteTable` 在装配期做**双向**核对：任何已
// 注册但不在 `apiRoutes` 表里的路由都会让整个服务**启动即 panic**。本批的
// 硬规则禁止改 `routes.go`，而 `apiRoutes` 里目前没有这两行，因此
// `MountSite` 一旦注册它们，生产装配就起不来——已实测复现：
//
//	panic: 路由自检失败：已注册但不在 apiRoutes 表中: POST /site/products/{id}/quotes
//
// handler 本身已完整实现并有四类测试覆盖（成功 / 404 / 422 / 429 / 500），
// 走独立挂载点 `MountSiteProductCommerce`。协调者接线时在同批做四件事：
//
//  1. `apiRoutes` 加两行：
//     `{http.MethodGet, "/site/products/{id}/stock", authPublic, "content", true, ""}`
//     `{http.MethodPost, "/site/products/{id}/quotes", authPublic, "content", true, ""}`
//  2. 公开端分组调用 `handlers.contentSite.MountSiteProductCommerce(r)`
//  3. `probeCovered` 里同样调用一次
//  4. `api/openapi.yaml` 的 `siteGetProductStock` / `siteCreateProductQuote`
//     改 `x-implemented: true`（spectest 双向比对，只改一边会失败）
func (h *SiteHandler) MountSite(r chi.Router) {
	r.Get("/site/config", h.handleSiteGetConfig)
	r.Get("/site/home", h.handleSiteGetHome)
	r.Get("/site/purchase_context", h.handleSiteGetPurchaseContext)
	r.Get("/site/seo/landing_pages/{slug}", h.handleSiteGetSeoLandingPage)
}

// MountSiteProductCommerce 注册站点商品交易路由（库存 + 报价）。
//
// 见 `MountSite` 的注释：这两条暂不能进 `MountSite`，否则生产装配 panic。
func (h *SiteHandler) MountSiteProductCommerce(r chi.Router) {
	r.Get("/site/products/{id}/stock", h.handleSiteGetProductStock)
	r.Post("/site/products/{id}/quotes", h.handleSiteCreateProductQuote)
}

// MountAdmin 注册管理端 Hero 路由（装配层负责套 requireAuth(admin)）。
func (h *SiteHandler) MountAdmin(r chi.Router) {
	r.Get("/admin/site/hero", h.handleAdminGetSiteHero)
	r.Put("/admin/site/hero", h.handleAdminUpdateSiteHero)
}

// ── 站点：配置 ──

// siteConfigDTO 是 spec 的 `SiteConfig`。
type siteConfigDTO struct {
	SiteName    string            `json:"site_name"`
	Locale      string            `json:"locale"`
	LogoURL     string            `json:"logo_url,omitempty"`
	Contact     siteContactDTO    `json:"contact"`
	ICP         *string           `json:"icp"`
	SocialLinks map[string]string `json:"social_links,omitempty"`
}

// siteContactDTO 是站点联系方式（spec 的 contact 对象）。
type siteContactDTO struct {
	Phone   string `json:"phone,omitempty"`
	Email   string `json:"email,omitempty"`
	Address string `json:"address,omitempty"`
}

// handleSiteGetConfig 处理 GET /site/config。
//
// 读 `basic` 分组；缺键回落默认值。设置表未迁移时同样回落默认值
// （见 ErrSiteSettingsUnavailable 的说明），其它读取失败才 500。
func (h *SiteHandler) handleSiteGetConfig(w http.ResponseWriter, r *http.Request) {
	values, err := h.readSettingsGroup(r.Context(), siteSettingGroupBasic)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	cfg := siteConfigDTO{
		SiteName: settingOr(values, siteKeySiteName, defaultSiteName),
		Locale:   settingOr(values, siteKeyLocale, defaultLocale),
		LogoURL:  settingOr(values, siteKeySiteLogo, ""),
		Contact: siteContactDTO{
			Phone:   settingOr(values, siteKeyServiceTel, ""),
			Email:   settingOr(values, siteKeyServiceMail, ""),
			Address: settingOr(values, siteKeyAddress, ""),
		},
		SocialLinks: parseSocialLinks(values[siteKeySocialLinks].Value),
	}
	if icp := strings.TrimSpace(values[siteKeyICP].Value); icp != "" {
		cfg.ICP = &icp
	}

	h.writeSiteCachedJSON(w, r, cfg)
}

// parseSocialLinks 解析 social_links 的 JSON 对象。
//
// 形状非法时返回 nil 而不是报错：这是一段**展示用**配置，一条写错的 JSON
// 不应该让整个站点配置接口 500（页面上的页脚图标缺失是可接受的降级）。
// 值只保留字符串；数字/对象一律丢弃，避免把非字符串塞进 `additionalProperties: string`。
func parseSocialLinks(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		return nil
	}
	out := make(map[string]string, len(decoded))
	for key, value := range decoded {
		if s, ok := value.(string); ok && strings.TrimSpace(s) != "" {
			out[key] = s
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// settingOr 取分组内某键的值（去空白），空则用默认值。
func settingOr(values map[string]SiteSetting, key, fallback string) string {
	if v := strings.TrimSpace(values[key].Value); v != "" {
		return v
	}
	return fallback
}

// ── 站点：首页聚合 ──

// siteHomeDTO 是 spec 的 `SiteHome`。
type siteHomeDTO struct {
	Hero        homeHeroDTO          `json:"hero"`
	Sections    []siteHomeSectionDTO `json:"sections"`
	GeneratedAt string               `json:"generated_at"`
}

// siteHomeSectionDTO 是首页的一个内容区块（spec 的 sections 项）。
type siteHomeSectionDTO struct {
	Type  string `json:"type"`
	Title string `json:"title"`
	Items []any  `json:"items,omitempty"`
}

// 首页区块的条数上限（与站内内容概览的取值一致：公告 5、帮助 6）。
const (
	homeNoticeLimit int32 = 5
	homeHelpLimit   int32 = 6
)

// handleSiteGetHome 处理 GET /site/home。
//
// 三个区块：商品一级分组（catalog 桥接）、最新公告、帮助文章。
// 不拼 `featured_products`：推荐位需要发布包里的价格快照，本域读不到，
// 编一个「推荐」列表等于向官网撒谎（已记入 coordinatorTodo）。
//
// 任一数据源失败 → 500：首页是聚合端点，缺一块的首页比错误页更难发现
// （前端会把缺失当成「今天没有公告」）。
func (h *SiteHandler) handleSiteGetHome(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := h.now().UTC()

	hero, err := h.loadHero(ctx)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	groups, err := h.catalog.ListVisibleRootGroups(ctx)
	if err != nil {
		h.writeProblem(w, r, errs.Newf(errs.CodePLTInternal, "读取商品分组失败: %v", err))
		return
	}
	notices, err := h.articles.ListPublic(ctx, TypeNotice, nil, 1, homeNoticeLimit)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	helps, err := h.articles.ListPublic(ctx, TypeHelp, nil, 1, homeHelpLimit)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	sectionItems := make([]any, 0, len(groups))
	for i := range groups {
		sectionItems = append(sectionItems, siteGroupItemDTO{
			ID:          formatID(groups[i].ID),
			Name:        groups[i].Name,
			Slug:        groups[i].Slug,
			ProductType: groups[i].ProductType,
		})
	}
	noticeItems := make([]any, 0, len(notices.Items))
	for i := range notices.Items {
		noticeItems = append(noticeItems, newSiteNoticeSummaryDTO(&notices.Items[i]))
	}
	helpItems := make([]any, 0, len(helps.Items))
	for i := range helps.Items {
		helpItems = append(helpItems, newHelpArticleSummaryDTO(&helps.Items[i]))
	}

	out := siteHomeDTO{
		Hero: *hero,
		Sections: []siteHomeSectionDTO{
			{Type: "product_groups", Title: "产品分类", Items: sectionItems},
			{Type: "notices", Title: "最新公告", Items: noticeItems},
			{Type: "help_articles", Title: "帮助中心", Items: helpItems},
		},
		GeneratedAt: formatTime(now),
	}
	h.writeSiteCachedJSON(w, r, out)
}

// siteGroupItemDTO 是首页商品分组区块的条目。
type siteGroupItemDTO struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Slug        string `json:"slug"`
	ProductType string `json:"product_type,omitempty"`
}

// ── 站点：Hero ──

// homeHeroDTO 是 spec 的 `HomeHero`（首页轮播与主标题）。
type homeHeroDTO struct {
	Title     string             `json:"title"`
	Subtitle  string             `json:"subtitle"`
	CTAText   string             `json:"cta_text,omitempty"`
	CTAURL    string             `json:"cta_url,omitempty"`
	Slides    []homeHeroSlideDTO `json:"slides"`
	UpdatedAt *string            `json:"updated_at,omitempty"`
}

// homeHeroSlideDTO 是 Hero 的一张轮播（spec 的 slides 项）。
type homeHeroSlideDTO struct {
	ImageURL string `json:"image_url"`
	Title    string `json:"title,omitempty"`
	Link     string `json:"link,omitempty"`
}

// 首页 Hero 的默认内容：未配置时官网仍有可渲染的首屏。
//
// 文案与旧 `HomeHeroService::defaultSlides` 的主旨一致（多地节点 / 安全防护 /
// 实惠 / 客服），但形状是**新契约**（image_url + title + link）。图片走站内
// 静态资源路径（`/branding/*`），与旧 `DEFAULT_SITE_LOGO` 同一约定。
func defaultHomeHero() homeHeroDTO {
	return homeHeroDTO{
		Title:    defaultSiteName,
		Subtitle: "云服务器 · 高防 · 云电脑，一站式交付与运维",
		CTAText:  "立即选购",
		CTAURL:   "/products",
		Slides: []homeHeroSlideDTO{
			{ImageURL: "/branding/hero-nodes.svg", Title: "多地节点 · 全球低延迟", Link: "/products"},
			{ImageURL: "/branding/hero-security.svg", Title: "企业级安全 · 稳定交付", Link: "/products"},
			{ImageURL: "/branding/hero-value.svg", Title: "低门槛套餐 · 直享实惠", Link: "/products"},
			{ImageURL: "/branding/hero-support.svg", Title: "一对一专属服务", Link: "/help"},
		},
	}
}

// loadHero 读取 Hero：优先 `home_hero.hero` 的 JSON，缺失用默认值。
//
// 设置表未迁移同样回落默认值（站点可渲染优先）；JSON 损坏则 500——
// 那是运营保存时写坏的数据，静默回默认值会让「保存成功但页面没变」变成谜。
func (h *SiteHandler) loadHero(ctx context.Context) (*homeHeroDTO, error) {
	values, err := h.readSettingsGroup(ctx, siteSettingGroupHero)
	if err != nil {
		return nil, err
	}
	raw := strings.TrimSpace(values[siteHeroItemKey].Value)
	if raw == "" {
		hero := defaultHomeHero()
		return &hero, nil
	}
	var hero homeHeroDTO
	if jsonErr := json.Unmarshal([]byte(raw), &hero); jsonErr != nil {
		return nil, errs.New(errs.CodePLTInternal,
			"首页 Hero 配置不是合法 JSON，数据需要人工核查").
			WithCause(jsonErr)
	}
	if hero.Slides == nil {
		hero.Slides = []homeHeroSlideDTO{}
	}
	if updated := values[siteHeroItemKey].UpdatedAt; updated != nil {
		hero.UpdatedAt = formatOptTime(updated)
	}
	return &hero, nil
}

// handleAdminGetSiteHero 处理 GET /admin/site/hero。
//
// 管理端需要看到**当前生效值**（包括默认值），否则运营打开页面看到一片空白，
// 会以为「默认值不存在」。因此缺失时返回内置默认值而不是 `{}`。
func (h *SiteHandler) handleAdminGetSiteHero(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		h.writeProblem(w, r, err)
		return
	}
	hero, err := h.loadHero(r.Context())
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, hero)
}

// heroWriteRequest 是 PUT /admin/site/hero 的请求体。
//
// 用指针承载 cta_* 以区分「未提供」与空串：显式传空串表示清空按钮，
// 未提供则沿用当前值（与 PATCH 的合并语义一致；但本端点是 PUT，
// 契约把整个 HomeHero 作为 body，未提供的可选字段按「不改」处理更安全）。
type heroWriteRequest struct {
	Title    *string            `json:"title"`
	Subtitle *string            `json:"subtitle"`
	CTAText  *string            `json:"cta_text"`
	CTAURL   *string            `json:"cta_url"`
	Slides   []homeHeroSlideDTO `json:"slides"`
	// UpdatedAt 是响应回显字段：客户端可能把 GET 结果原样回传，
	// 收下但**忽略**（写入时刻由服务端决定）。
	UpdatedAt *string `json:"updated_at"`
}

// handleAdminUpdateSiteHero 处理 PUT /admin/site/hero。
//
// 校验（全部 422 且带字段定位）：
//   - title / subtitle 必填且不超长（spec 的 required + maxLength）；
//   - cta_url / slides[].image_url 必须是站内绝对路径或 http(s) URL
//     （与封面图同一道校验：`javascript:` / `data:` 会随 `<img src>` 进入页面）；
//   - slides 里的 link 是纯跳转路径，只做长度与协议校验。
func (h *SiteHandler) handleAdminUpdateSiteHero(w http.ResponseWriter, r *http.Request) {
	actorID, err := h.adminActor(r.Context())
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	current, err := h.loadHero(r.Context())
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	var req heroWriteRequest
	if derr := httpx.DecodeJSON(w, r, &req, 0); derr != nil {
		h.writeProblem(w, r, derr)
		return
	}
	hero, err := req.mergeInto(current)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	hero.UpdatedAt = nil

	encoded, err := json.Marshal(hero)
	if err != nil {
		h.writeProblem(w, r, errs.New(errs.CodePLTInternal, "首页 Hero 序列化失败").WithCause(err))
		return
	}
	if uerr := h.settings.UpsertGroup(r.Context(), siteSettingGroupHero, map[string]string{
		siteHeroItemKey: string(encoded),
	}); uerr != nil {
		if errors.Is(uerr, ErrSiteSettingsUnavailable) {
			h.writeProblem(w, r, errs.New(errs.CodePLTInternal,
				"平台设置表尚未迁移，无法保存首页 Hero").WithCause(uerr))
			return
		}
		h.writeProblem(w, r, errs.Newf(errs.CodePLTInternal, "保存首页 Hero 失败: %v", uerr))
		return
	}

	now := h.now().UTC()
	hero.UpdatedAt = formatOptTime(&now)
	if updated, rerr := h.loadHero(r.Context()); rerr == nil && updated.UpdatedAt != nil {
		hero.UpdatedAt = updated.UpdatedAt
	}
	// actorID 是审计主体。平台设置表没有 updated_by 列，「谁改的」只能进日志
	// （与 settings 域的旁路审计同一现状；接审计表已记入 coordinatorTodo）。
	slog.InfoContext(r.Context(), "site hero updated",
		slog.Uint64("actor_id", actorID),
		slog.Int("slides", len(hero.Slides)))
	httpx.WriteJSON(w, http.StatusOK, hero)
}

// mergeInto 把请求体合并进当前 Hero 并校验。
func (req *heroWriteRequest) mergeInto(current *homeHeroDTO) (*homeHeroDTO, error) {
	if current == nil {
		return nil, errs.New(errs.CodePLTInternal, "content: 当前 Hero 为空（实现缺陷）")
	}
	hero := *current
	if req.Title != nil {
		hero.Title = *req.Title
	}
	if req.Subtitle != nil {
		hero.Subtitle = *req.Subtitle
	}
	if req.CTAText != nil {
		hero.CTAText = *req.CTAText
	}
	if req.CTAURL != nil {
		hero.CTAURL = *req.CTAURL
	}
	if req.Slides != nil {
		hero.Slides = req.Slides
	}

	hero.Title = strings.TrimSpace(hero.Title)
	hero.Subtitle = strings.TrimSpace(hero.Subtitle)
	hero.CTAText = strings.TrimSpace(hero.CTAText)
	hero.CTAURL = strings.TrimSpace(hero.CTAURL)

	if err := validateRequiredText("首页 Hero 主标题", hero.Title, 200); err != nil {
		return nil, err
	}
	if err := validateRequiredText("首页 Hero 副标题", hero.Subtitle, 500); err != nil {
		return nil, err
	}
	if hero.CTAText != "" {
		if err := validateOptionalText("首页 Hero 按钮文案", hero.CTAText, 64); err != nil {
			return nil, err
		}
	}
	if hero.CTAURL != "" {
		if err := validateAssetURL(hero.CTAURL, "首页 Hero 按钮链接"); err != nil {
			return nil, err
		}
	}
	if hero.Slides == nil {
		hero.Slides = []homeHeroSlideDTO{}
	}
	for i := range hero.Slides {
		slide := &hero.Slides[i]
		slide.ImageURL = strings.TrimSpace(slide.ImageURL)
		slide.Title = strings.TrimSpace(slide.Title)
		slide.Link = strings.TrimSpace(slide.Link)
		if err := validateAssetURL(slide.ImageURL, fmt.Sprintf("slides[%d].image_url", i)); err != nil {
			return nil, err
		}
		if slide.Title != "" {
			if err := validateOptionalText(fmt.Sprintf("slides[%d].title", i), slide.Title, 200); err != nil {
				return nil, err
			}
		}
		if slide.Link != "" {
			if err := validateAssetURL(slide.Link, fmt.Sprintf("slides[%d].link", i)); err != nil {
				return nil, err
			}
		}
	}
	return &hero, nil
}

// ── 站点：SEO 落地页 ──

// seoLandingPageDTO 是 spec 的 `SeoLandingPage`。
type seoLandingPageDTO struct {
	Slug         string          `json:"slug"`
	Title        string          `json:"title"`
	Description  string          `json:"description"`
	CanonicalURL string          `json:"canonical_url,omitempty"`
	JSONLD       json.RawMessage `json:"json_ld,omitempty"`
	Sections     []seoSectionDTO `json:"sections"`
}

// seoSectionDTO 是落地页的内容区块（spec 的 sections 项）。
type seoSectionDTO struct {
	Type     string `json:"type"`
	Title    string `json:"title,omitempty"`
	Body     string `json:"body,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
}

// seoLandingSlugs 是契约闭集（spec 的 enum）。
var seoLandingSlugs = []string{"cloud-server", "high-defense", "hongkong", "usa", "cloud-desktop"}

// seoLandingDefaults 是五个落地页的内置内容。
//
// 为什么内置而不是查库：落地页是**营销文案**，正常运行时由运营在设置里覆盖；
// 一条都没配时若直接 404，官网的自然搜索流量会在上线当天全掉——而落地页
// 恰恰是 SEO 的入口。文案刻意保持平台事实级描述（节点/防护/交付方式），
// 不写价格与承诺，避免默认值变成过期的宣传口径。
var seoLandingDefaults = map[string]seoLandingPageDTO{
	"cloud-server": {
		Slug:        "cloud-server",
		Title:       "云服务器 — 弹性计算，按需开通",
		Description: "多地域云服务器，CPU/内存/带宽按需选择，开通后即可在控制台管理续费与监控。",
		Sections: []seoSectionDTO{
			{Type: "intro", Title: "产品说明", Body: "云服务器按配置售卖，支持月付、季付与年付；配置项与价格以商品页为准。"},
			{Type: "feature", Title: "交付方式", Body: "支持自动开通；开通完成后可在会员控制台查看实例、重置密码与续费。"},
		},
	},
	"high-defense": {
		Slug:        "high-defense",
		Title:       "高防服务器 — 抗 DDoS 与大流量清洗",
		Description: "面向长期稳定业务的高防产品，BGP 多线接入并配备流量清洗能力。",
		Sections: []seoSectionDTO{
			{Type: "intro", Title: "适用场景", Body: "游戏、金融、政企门户等对可用性要求高、可能遭遇攻击的业务。"},
			{Type: "feature", Title: "防护说明", Body: "具体防护峰值与线路以商品页配置为准；超出防护能力的攻击将触发黑洞策略。"},
		},
	},
	"hongkong": {
		Slug:        "hongkong",
		Title:       "香港节点 — 低延迟跨境互联",
		Description: "香港机房云服务器，三网优化线路，适合建站、代理与跨境业务。",
		Sections: []seoSectionDTO{
			{Type: "intro", Title: "线路说明", Body: "香港节点提供优化回国线路，实际延迟以各地网络环境为准。"},
			{Type: "feature", Title: "合规提示", Body: "跨境业务需自行确认业务所在地的合规要求。"},
		},
	},
	"usa": {
		Slug:        "usa",
		Title:       "美国节点 — 出海业务承载",
		Description: "美国机房云服务器，适合跨境电商、海外建站与分布式部署。",
		Sections: []seoSectionDTO{
			{Type: "intro", Title: "线路说明", Body: "美国节点面向海外用户访问优化，回国访问质量视线路而定。"},
			{Type: "feature", Title: "部署建议", Body: "跨境部署建议配合 CDN 与就近接入以降低端到端延迟。"},
		},
	},
	"cloud-desktop": {
		Slug:        "cloud-desktop",
		Title:       "云电脑 — 即开即用的远程桌面",
		Description: "按月订阅的云电脑，支持远程办公、外包协作与教学实训场景。",
		Sections: []seoSectionDTO{
			{Type: "intro", Title: "产品说明", Body: "云电脑按订阅周期售卖，开通后在控制台获取连接信息。"},
			{Type: "feature", Title: "使用提示", Body: "桌面性能与网络带宽共同决定体验，建议按实际负载选择配置。"},
		},
	},
}

// handleSiteGetSeoLandingPage 处理 GET /site/seo/landing_pages/{slug}。
//
// slug 不在契约闭集内 → 404（spec 的 enum + 404 响应）。闭集外的 slug 若
// 走「读设置 → 没有就默认」的路径，会允许任意字符串触发一次设置查询，
// 而且返回 200 等于告诉爬虫「这个落地页存在」。
func (h *SiteHandler) handleSiteGetSeoLandingPage(w http.ResponseWriter, r *http.Request) {
	slug := strings.TrimSpace(chi.URLParam(r, pathParamSlug))
	if !seoLandingSlugAllowed(slug) {
		h.writeProblem(w, r, errs.New(errs.CodePLTNotFound, "落地页不存在"))
		return
	}

	page, ok := seoLandingDefaults[slug]
	if override := h.loadSeoOverride(r.Context(), slug); override != nil {
		page = *override
		ok = true
	}
	if !ok {
		h.writeProblem(w, r, errs.New(errs.CodePLTNotFound, "落地页不存在"))
		return
	}
	h.writeSiteCachedJSON(w, r, page)
}

// loadSeoOverride 读取运营配置的落地页覆盖；没有 / 表未迁移 / JSON 非法时返回 nil。
//
// JSON 非法同样返回 nil（回落到内置内容）：落地页是公开营销页，一条写坏的
// 配置不应该让整页 500。与 Hero 的取舍不同——Hero 是首页首屏唯一内容源，
// 坏了必须让人看见；落地页有内置兜底，降级不损失可用性。
func (h *SiteHandler) loadSeoOverride(ctx context.Context, slug string) *seoLandingPageDTO {
	values, err := h.readSettingsGroup(ctx, siteSettingGroupSEO)
	if err != nil {
		return nil
	}
	raw := strings.TrimSpace(values[slug].Value)
	if raw == "" {
		return nil
	}
	var page seoLandingPageDTO
	if jsonErr := json.Unmarshal([]byte(raw), &page); jsonErr != nil {
		return nil
	}
	if strings.TrimSpace(page.Title) == "" || page.Slug != slug {
		// slug 不一致说明配置被拷错了键：宁可回落到内置内容，也不要把
		// 另一个落地页的标题挂到当前 URL 下。
		return nil
	}
	if page.Sections == nil {
		page.Sections = []seoSectionDTO{}
	}
	return &page
}

// seoLandingSlugAllowed 报告 slug 是否在契约闭集内。
func seoLandingSlugAllowed(slug string) bool {
	for _, allowed := range seoLandingSlugs {
		if slug == allowed {
			return true
		}
	}
	return false
}

// ── 站点：库存 ──

// productStockDTO 是 spec 的 `ProductStock`。
//
// `available` 在 `unlimited = true` 时为 0 且**不代表售罄**：契约要求该字段
// 必填且最小 0，而「不限库存」无法用有限数字表达。消费方必须先看 `unlimited`。
// 这一点已写进字段注释与 coordinatorTodo（建议契约把 available 改为可空）。
type productStockDTO struct {
	ProductID string `json:"product_id"`
	Available int32  `json:"available"`
	Unlimited bool   `json:"unlimited"`
	// Regions 恒为空：区域级可用量在上游实时库存里，本域读不到（见文件头）。
	Regions   []regionStockDTO `json:"regions,omitempty"`
	CheckedAt string           `json:"checked_at"`
}

// regionStockDTO 是分区库存（当前恒不返回）。
type regionStockDTO struct {
	Region    string `json:"region"`
	Available int32  `json:"available"`
}

// handleSiteGetProductStock 处理 GET /site/products/{id}/stock。
//
// `Cache-Control: no-store`（spec 明确要求）：库存不可缓存，否则购买页会拿
// 边缘节点的旧值去下单。`checked_at` 是本次读库时刻，不是上游同步时刻——
// 本实现没有上游库存通道，`regions` 恒空（已记入 coordinatorTodo）。
func (h *SiteHandler) handleSiteGetProductStock(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, pathParamID)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	product, err := h.catalog.GetSiteProduct(r.Context(), id)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	out := productStockDTO{
		ProductID: formatID(product.ID),
		Available: maxInt32(product.Stock, 0),
		Unlimited: product.Stock < 0,
		CheckedAt: formatTime(h.now().UTC()),
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, http.StatusOK, out)
}

// maxInt32 返回两个 int32 中较大者（负数归零）。
func maxInt32(a, b int32) int32 {
	if a > b {
		return a
	}
	return b
}

// ── 站点：报价 ──

// priceQuoteDTO 是 spec 的 `PriceQuote`。
type priceQuoteDTO struct {
	QuoteID             string `json:"quote_id"`
	Currency            string `json:"currency"`
	ListPriceCents      int64  `json:"list_price_cents"`
	DiscountCents       int64  `json:"discount_cents"`
	MemberDiscountCents int64  `json:"member_discount_cents"`
	AmountCents         int64  `json:"amount_cents"`
	BillingCycle        string `json:"billing_cycle"`
	ExpiresAt           string `json:"expires_at"`
}

// quoteRequest 是 POST /site/products/{id}/quotes 的请求体。
type quoteRequest struct {
	BillingCycle string         `json:"billing_cycle"`
	Quantity     *int32         `json:"quantity"`
	Config       map[string]any `json:"config"`
}

// handleSiteCreateProductQuote 处理 POST /site/products/{id}/quotes。
//
// 价格口径（全部整数分，禁止浮点）：
//
//	应付 = 单价 × 数量 + 初装费
//
// 会员折扣与优惠券**恒为 0**：本端点匿名可达（`security: []`），没有登录态
// 就取不到等级与持券，编一个折扣等于给用户一个下单时对不上的价格。
// 配置项的价格增量（旧 `CheckoutService::normalizeConfig`）也没有实现：
// 新库的增量价在发布包 manifest 里，本域读不到；请求里带了商品未声明的
// 配置键一律 422（拼错键名必须显式失败，不能静默按基础价报出去）。
//
// 报价单不落库、不是下单凭证：`quote_id` 只是随机标识，`expires_at` 提示
// 「这个价格到什么时刻为止」。真正的下单校验发生在 billing 域（已记入
// coordinatorTodo：需要报价令牌的签名与存储）。
func (h *SiteHandler) handleSiteCreateProductQuote(w http.ResponseWriter, r *http.Request) {
	if !h.allowQuote(w, r) {
		return
	}
	id, err := pathID(r, pathParamID)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	var req quoteRequest
	if derr := httpx.DecodeJSON(w, r, &req, 0); derr != nil {
		h.writeProblem(w, r, derr)
		return
	}

	product, err := h.catalog.GetSiteProduct(r.Context(), id)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	if !product.Sellable() {
		// 下架与售罄**都可查库存**（已购买用户要看自己的商品），但**都不可报价**：
		// 报出一个买不到的价格只会在下单环节失败。
		// 用 409（CAT_PRODUCT_OFF_SALE）而不是 404：购买页要能区分「没有这个商品」
		// 与「这个商品现在买不了」，后者应提示具体状态而不是「页面不存在」。
		detail := "商品已下架，无法报价"
		if product.Status == "sold_out" {
			detail = "商品已售罄，无法报价"
		}
		h.writeProblem(w, r, errs.New(errs.CodeCATProductOffSale, detail))
		return
	}

	cycle, err := resolveQuoteCycle(req.BillingCycle, product)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	quantity, err := resolveQuoteQuantity(req.Quantity, product)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	if err := h.validateQuoteConfig(r, product, req.Config); err != nil {
		h.writeProblem(w, r, err)
		return
	}

	unit, ok := product.PricingCents[cycle]
	if !ok || unit <= 0 {
		// 未定价 / 0 元：报 422 而不是把 0 写进报价——0 元账单在 billing 域
		// 无法支付（BIL-DISC-2），报出去只会把问题推到下单环节。
		h.writeProblem(w, r, errs.Newf(errs.CodeCATPriceInvalid,
			"商品未配置周期 %s 的有效价格", cycle))
		return
	}
	if unit > (1<<62)/int64(quantity) {
		h.writeProblem(w, r, errs.New(errs.CodeCATPriceInvalid, "报价金额溢出（数量过大）"))
		return
	}
	listPrice := unit*int64(quantity) + product.SetupFeeCents
	if listPrice < 0 {
		h.writeProblem(w, r, errs.New(errs.CodeCATPriceInvalid, "报价金额非法（负值）"))
		return
	}

	quoteID, err := newQuoteID()
	if err != nil {
		h.writeProblem(w, r, errs.New(errs.CodePLTInternal, "报价单号生成失败").WithCause(err))
		return
	}
	expiresAt := h.now().UTC().Add(quoteTTL)

	httpx.WriteJSON(w, http.StatusOK, priceQuoteDTO{
		QuoteID:        quoteID,
		Currency:       "CNY",
		ListPriceCents: listPrice,
		// 折扣恒 0：匿名端拿不到会员等级与券（见函数注释）。
		DiscountCents:       0,
		MemberDiscountCents: 0,
		AmountCents:         listPrice,
		BillingCycle:        cycle,
		ExpiresAt:           formatTime(expiresAt),
	})
}

// allowQuote 对报价端点做 IP 级限流；超限写 429 + Retry-After 并返回 false。
//
// 按 IP 而不是按用户：端点匿名可达，没有用户可依据。限流在读取商品**之前**，
// 这样被限流的请求不会触发任何查库。
func (h *SiteHandler) allowQuote(w http.ResponseWriter, r *http.Request) bool {
	res, rlErr := h.limiter.Allow(r.Context(), "content:site_quote:"+clientIPKey(r), ratelimit.SiteIP)
	if rlErr != nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "限流服务暂时不可用"))
		return false
	}
	if res.Allowed {
		return true
	}
	secs := int(res.RetryAfter.Seconds() + 0.5)
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	errs.WriteProblem(w, r, errs.New(errs.CodePLTRateLimited, "询价过于频繁，请稍后重试"))
	return false
}

// clientIPKey 取请求的对端 IP 作为限流键（RealIP 中间件已按可信代理解析）。
//
// 解析失败时退回 RemoteAddr 原文：限流键退化成「一个共享桶」，
// 比「解析失败即放行」安全。
func clientIPKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		return strings.TrimSpace(r.RemoteAddr)
	}
	return host
}

// resolveQuoteCycle 解析计费周期：空值取商品可用的默认周期。
//
// 「默认周期」= monthly 存在则 monthly，否则取字典序最小的已定价周期。
// 不接受商品未定价的周期：报价一个买不了的周期没有意义。
func resolveQuoteCycle(raw string, product *SiteProduct) (string, error) {
	cycle := strings.TrimSpace(raw)
	if cycle == "" {
		if fallback := defaultBillingCycle(product); fallback != "" {
			return fallback, nil
		}
		return "", errs.New(errs.CodeCATPriceInvalid, "商品未配置任何计费周期价格")
	}
	if _, ok := product.PricingCents[cycle]; ok {
		return cycle, nil
	}
	// 商品没这个价：区分「周期名非法」与「商品未定价」对客户端都是 422，
	// 但 detail 要指出来，否则运营会把「配置漏了」当成「参数写错」。
	allowed := sortedPricingCycles(product)
	if len(allowed) == 0 {
		return "", errs.Newf(errs.CodeCATPriceInvalid, "商品未配置任何计费周期价格")
	}
	return "", errs.Newf(errs.CodePLTValidationFailed,
		"计费周期 %q 不可用（该商品可选：%s）", cycle, strings.Join(allowed, "/"))
}

// sortedPricingCycles 返回已定价周期（字典序，稳定输出）。
func sortedPricingCycles(product *SiteProduct) []string {
	if product == nil {
		return nil
	}
	out := make([]string, 0, len(product.PricingCents))
	for cycle := range product.PricingCents {
		out = append(out, cycle)
	}
	sort.Strings(out)
	return out
}

// defaultBillingCycle 返回商品的默认周期（monthly 优先，否则字典序最小）。
func defaultBillingCycle(product *SiteProduct) string {
	if product == nil {
		return ""
	}
	if _, ok := product.PricingCents["monthly"]; ok {
		return "monthly"
	}
	cycles := sortedPricingCycles(product)
	if len(cycles) == 0 {
		return ""
	}
	return cycles[0]
}

// resolveQuoteQuantity 解析数量：缺省 1；实例型商品只允许 1。
func resolveQuoteQuantity(raw *int32, product *SiteProduct) (int32, error) {
	quantity := int32(1)
	if raw != nil {
		quantity = *raw
	}
	if quantity < 1 {
		return 0, invalidField("quantity", "必须 >= 1")
	}
	maxQty := purchaseMaxQuantity(product)
	if quantity > maxQty {
		return 0, errs.Newf(errs.CodePLTValidationFailed,
			"当前商品一次最多报价 %d 个（实例型商品一次只能购买一个实例）", maxQty)
	}
	return quantity, nil
}

// purchaseMaxQuantity 返回单次可购数量上限。
//
// 口径来自旧实现：实例型（recurring）一次只能买一个，权益型/一次性允许
// 1..10。billing_mode 缺失（未登记的产品类型）按 recurring 处理——更严格的
// 上限在报价阶段拒绝，比放过去到下单再失败更好。
func purchaseMaxQuantity(product *SiteProduct) int32 {
	if product != nil && product.BillingMode == "one_time" {
		return maxQuoteQuantity
	}
	return recurringMaxQuantity
}

// validateQuoteConfig 校验请求里的配置项都是商品声明过的键。
//
// 只校验键名，不校验取值：取值规则在属性 Schema（`config_schema`）里，
// 由购买上下文端点下发给前端；在报价端重复实现一套校验必然与 Schema 漂移。
// **价格增量不参与计算**（见 handleSiteCreateProductQuote 的说明）。
func (h *SiteHandler) validateQuoteConfig(r *http.Request, product *SiteProduct, config map[string]any) error {
	if len(config) == 0 {
		return nil
	}
	schema, err := h.catalog.GetActiveAttributeSchema(r.Context(), product.ProductType)
	if err != nil {
		return errs.Newf(errs.CodePLTInternal, "读取商品配置项定义失败: %v", err)
	}
	declared := attributeSchemaKeys(schema)
	for key := range config {
		if !declared[key] {
			return invalidField("config."+key,
				"商品未声明该配置项（拼错的键会按基础价报出去，因此拒绝）")
		}
	}
	return nil
}

// attributeSchemaKeys 从 schema_json 里取出全部字段 key。
//
// schema_json 的形状是「字段定义数组」（见 catalog_attribute_schemas 的列注释），
// 每个元素形如 `{"key": "cpu", ...}`。形状不认识时返回空集：调用方会把
// 「未声明」当作拒绝理由（fail-closed），而不是放行任意键。
func attributeSchemaKeys(raw json.RawMessage) map[string]bool {
	out := map[string]bool{}
	if len(raw) == 0 {
		return out
	}
	var fields []struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return out
	}
	for i := range fields {
		if key := strings.TrimSpace(fields[i].Key); key != "" {
			out[key] = true
		}
	}
	return out
}

// newQuoteID 生成报价单号（16 字节随机，crypto/rand）。
func newQuoteID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "q_" + hex.EncodeToString(buf), nil
}

// ── 站点：短信资源包货架 ──

// smsPackageSKUDTO 是 spec 的 `SmsPackageSku`（站点侧）。
//
// 必填四字段（id/name/messages/price_cents）恒在；`validity_days` 与
// `enabled` 在 spec 里可选，本实现总是给出——官网据此显示「有效期 N 天」
// 与「可购买」按钮，缺字段会让前端退化成硬编码文案。
type smsPackageSKUDTO struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Messages     int64  `json:"messages"`
	PriceCents   int64  `json:"price_cents"`
	ValidityDays int64  `json:"validity_days"`
	Enabled      bool   `json:"enabled"`
}

// handleSiteListSmsPackages 处理 GET /site/sms_packages。
//
// 为什么这个端点在 content 域：站点公开端点统一由本域承载（同一套缓存头、
// 同一套错误映射、同一份「不读 claims」的边界测试）。数据属于 sms 域，
// 因此经 `SiteSmsPackageReader` 消费方接口由装配层桥接，域之间不互相 import。
//
// 空货架返回 `{"data":[]}` 而不是 404：契约没有声明 404，且「还没上架任何
// 资源包」是正常运营状态——官网应显示「暂不可购买」，不是整页报错。
//
// 缓存：货架金额与条数是运营配置，变化不频繁，走站点公共缓存头（与
// `/site/product_groups` 同一策略）。**不**做「库存级 no-store」——货架
// 不是库存，把价格缓存几分钟不会造成买不到。
func (h *SiteSmsPackageHandler) handleSiteListSmsPackages(w http.ResponseWriter, r *http.Request) {
	skus, err := h.packs.ListOnSale(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, errs.Newf(errs.CodePLTInternal,
			"读取短信资源包货架失败: %v", err))
		return
	}

	// 非 nil 空切片：`null` 与 `[]` 对前端是两种形状，契约要的是数组。
	out := make([]smsPackageSKUDTO, 0, len(skus))
	for i := range skus {
		sku := &skus[i]
		if !sku.Enabled {
			// 仓储契约要求只返回上架项。真出现未上架的项说明实现违约，
			// 在出口处再过滤一次：官网绝不能看到隐藏货架的价格。
			continue
		}
		out = append(out, smsPackageSKUDTO{
			ID:           formatID(sku.ID),
			Name:         sku.Name,
			Messages:     sku.Messages,
			PriceCents:   sku.PriceCents,
			ValidityDays: sku.ValidityDays,
			Enabled:      true,
		})
	}
	// 直接传切片：WriteJSON 会把它包成 `{"code":0,...,"data":[...]}`，
	// 与契约的 `properties.data.type: array` 逐字对应。传结构体会变成双层嵌套。
	//
	// 缓存头与 ETag 与其它站点端点一致。不用 `SiteHandler.writeSiteCachedJSON`：
	// 那是另一个类型的方法（本 handler 独立于 SiteHandler，见类型注释）。
	setSiteCacheHeaders(w)
	etag := weakETagOf(out)
	w.Header().Set("ETag", etag)
	if matchesETag(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

// ── 站点：购买上下文 ──

// purchaseContextDTO 是 spec 的 `PurchaseContext`。
type purchaseContextDTO struct {
	ProductID     string            `json:"product_id"`
	Authenticated bool              `json:"authenticated"`
	CustomerType  *string           `json:"customer_type"`
	MemberLevel   *string           `json:"member_level"`
	Limits        *purchaseLimitDTO `json:"purchase_limits,omitempty"`
	ConfigSchema  json.RawMessage   `json:"config_schema"`
	DefaultCycle  string            `json:"default_billing_cycle,omitempty"`
}

// purchaseLimitDTO 是限购规则（spec 的 purchase_limits 对象）。
type purchaseLimitDTO struct {
	MaxQuantityPerOrder int32 `json:"max_quantity_per_order"`
	AlreadyOwned        int32 `json:"already_owned"`
	LimitReached        bool  `json:"limit_reached"`
}

// handleSiteGetPurchaseContext 处理 GET /site/purchase_context?product_id=。
//
// `authenticated` 恒 false、`customer_type` / `member_level` 恒 null：
// 本端点挂在公开路由组（`security: []`），装配层不注入 claims。
// 旧实现尝试用可选 Sanctum 用户判断登录态；新契约若需要该能力，必须给
// 这条路由一个「可选鉴权」中间件（已记入 coordinatorTodo）。
// **不得**改为读 claims：公开组没有 claims，读到的永远是 401，会把
// 购买页打成登录墙（与 /site/* 的既有边界一致）。
func (h *SiteHandler) handleSiteGetPurchaseContext(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("product_id"))
	if raw == "" {
		h.writeProblem(w, r, invalidField("product_id", "必填"))
		return
	}
	productID, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || productID == 0 {
		h.writeProblem(w, r, invalidField("product_id", "必须是正整数"))
		return
	}

	product, err := h.catalog.GetSiteProduct(r.Context(), productID)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	schema, err := h.catalog.GetActiveAttributeSchema(r.Context(), product.ProductType)
	if err != nil {
		h.writeProblem(w, r, errs.Newf(errs.CodePLTInternal, "读取商品配置项定义失败: %v", err))
		return
	}
	if len(schema) == 0 {
		schema = json.RawMessage(`{}`)
	}

	limit := purchaseMaxQuantity(product)
	out := purchaseContextDTO{
		ProductID:     formatID(product.ID),
		Authenticated: false,
		CustomerType:  nil,
		MemberLevel:   nil,
		Limits: &purchaseLimitDTO{
			MaxQuantityPerOrder: limit,
			AlreadyOwned:        0,
			LimitReached:        false,
		},
		ConfigSchema: schema,
		DefaultCycle: defaultBillingCycle(product),
	}
	h.writeSiteCachedJSON(w, r, out)
}

// ── 鉴权与错误 ──

// requireAdmin 校验管理端令牌（Hero 端点用）。
func (h *SiteHandler) requireAdmin(ctx context.Context) error {
	_, err := h.adminActor(ctx)
	return err
}

// adminActor 返回当前管理员 ID（审计主体；解析失败 403，不回退 0）。
func (h *SiteHandler) adminActor(ctx context.Context) (uint64, error) {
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

// writeProblem 把错误映射为 problem+json（站点端点专用映射）。
func (h *SiteHandler) writeProblem(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil {
		errs.WriteProblem(w, r, e)
		return
	}
	if errors.Is(err, ErrSiteProductNotFound) {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "商品不存在或已下架"))
		return
	}
	errs.WriteProblem(w, r, errs.From(err))
}

// readSettingsGroup 读设置分组；表未迁移时回落空分组（读路径的降级语义）。
func (h *SiteHandler) readSettingsGroup(ctx context.Context, group string) (map[string]SiteSetting, error) {
	values, err := h.settings.ListGroup(ctx, group)
	if err != nil {
		if errors.Is(err, ErrSiteSettingsUnavailable) {
			return map[string]SiteSetting{}, nil
		}
		return nil, errs.Newf(errs.CodePLTInternal, "读取站点设置失败: %v", err)
	}
	if values == nil {
		return map[string]SiteSetting{}, nil
	}
	return values, nil
}

// writeSiteCachedJSON 写站点响应：Cache-Control + 弱 ETag + If-None-Match 304。
//
// ETag 取 **payload 的 sha256 前 16 字节**：信封（`{code,message,data}`）是
// 固定常量，因此 payload 相同的响应体必然逐字节相同，ETag 不会撒谎。
// 用弱校验（`W/`）而不是强校验：响应经过 gzip 等传输层编码后字节会变，
// 强 ETag 会在中间层引入误判。
func (h *SiteHandler) writeSiteCachedJSON(w http.ResponseWriter, r *http.Request, payload any) {
	setSiteCacheHeaders(w)

	etag := weakETagOf(payload)
	w.Header().Set("ETag", etag)
	if matchesETag(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, payload)
}

// weakETagOf 计算 payload 的弱 ETag。
//
// 序列化失败时返回空串（调用方不写 ETag）：ETag 是锦上添花，
// 不能因为算不出来就让整个站点端点失败。
func weakETagOf(payload any) string {
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return `W/"` + hex.EncodeToString(sum[:16]) + `"`
}

// matchesETag 报告 If-None-Match 是否命中（支持逗号分隔与 `*`）。
func matchesETag(header, etag string) bool {
	header = strings.TrimSpace(header)
	if header == "" || etag == "" {
		return false
	}
	if header == "*" {
		return true
	}
	for _, candidate := range strings.Split(header, ",") {
		if strings.TrimSpace(candidate) == etag {
			return true
		}
	}
	return false
}
