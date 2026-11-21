package sms

// 资源包（sms_resource_packs / sms_pack_transactions / sms_package_skus）只读端点。
//
// # 对应端点
//
//	GET /api/v1/client/sms/packages                     → clientListSmsPackages
//	GET /api/v1/client/sms/packages/catalog             → clientGetSmsPackageCatalog
//	GET /api/v1/client/sms/packages/{id}/transactions   → clientListSmsPackageTransactions
//
// 三者都是**只读**：购包（`POST /client/sms/packages/orders`）依赖 billing 下单链路，
// 不在本文件范围。支付成功后由账单履约按 FEFO 入包，本文件不写任何行。
//
// # 口径（本文件最重要的一条）
//
// **资源包余额是「条数」，不是现金余额。** `remaining_count` / `total_count` /
// `delta_count` 都是整数条数，与 finance 域的 `available_cents`（金额分）是
// 两套完全不同的量纲，任何把两者相加、相比或互相换算的代码都是错的。
// 本域唯一的金额字段是 `unit_price_cents`（购买时折算单价，分）与
// `sms_package_skus.price_cents`（售价，分），一律 int64 分，不出现浮点。
//
// `unit_price_cents` **仅供成本核算，绝不下发给会员端**：
// 它可由售价与条数反推平台毛利，属于运营内部字段。
//
// # 可用性判据
//
// 契约（openapi.yaml 的 `clientListSmsPackages` 描述）：**可用性以过期时间为准，
// 不看状态（FEFO 扣减）**。因此：
//   - 列表**不过滤** `status`，也不过滤 `remaining_count`；
//   - 条数为 0 的资源包仍然出现在列表里（「已用完」是历史凭证，不是删除）；
//   - 排序把「未过期」的排前面，同组内按 `expires_at` 升序（先到期先用），
//     判据是 `expires_at` 与当前时刻的比较，仍然不读 `status`。
//
// # 域隔离
//
// 不 import 其它业务域。`user_id` 只作为过滤条件；归属校验由仓储在 SQL 里
// 用 `WHERE user_id = ?` 完成，使「他人的包」与「不存在的包」得到同一个
// 404，不泄露主键是否存在（越权 404 硬规则）。

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ─────────────────────────────────────────────────────────────
// 领域模型
// ─────────────────────────────────────────────────────────────

// ResourcePack 是一个租户持有的资源包实例（`sms_resource_packs` 的对外视图）。
//
// 条数类字段全部是**条数**（不是金额）：
//   - `TotalCount` 发放时的总条数
//   - `UsedCount` 已消耗条数
//   - `RemainingCount` 剩余条数（冗余列，FEFO 扣减时同步更新；过期后归零）
//
// **模型刻意不含 `unit_price_cents`**：库里有这一列（购买时折算单价，分），
// 但它是成本口径——可由售价与条数反推平台毛利——因此连领域模型都不携带，
// 让「顺手透出」在编译期就不可能发生。查询层同样不 SELECT 该列
// （见 `db/queries/sms/sms_package.sql`）。
type ResourcePack struct {
	ID        uint64
	UserID    uint64
	PackageNo string
	// SkuID 来源货架项；管理端发放可为 nil（库列可空）
	SkuID *uint64
	// Name 发放时的名称快照（库列 name_snapshot）：改价改名不影响存量
	Name string
	// Source 来源：purchase / admin_grant / compensation
	Source         string
	TotalCount     int64
	UsedCount      int64
	RemainingCount int64
	// Status 库中状态：active / expired / depleted。
	// **只供排障展示，不参与列表过滤**（契约以 expires_at 为准）。
	Status      string
	EffectiveAt time.Time
	ExpiresAt   time.Time
	CreatedAt   *time.Time
}

// PackTransaction 是资源包的一条只增流水（`sms_pack_transactions`）。
//
// 流水只增不改：Σ `DeltaCount` 可任意时刻重算剩余条数用于对账。
// `DeltaCount` 带符号——正数发放/恢复，负数消耗/过期/收回。
type PackTransaction struct {
	ID     uint64
	PackID uint64
	// Type 库中类型：grant / consume / restore / expire / revoke / adjust
	Type string
	// DeltaCount 变动条数，消耗为负、发放为正
	DeltaCount int64
	// BalanceAfter 变动后剩余条数快照
	BalanceAfter int64
	// SourceID 来源发送批次（库列 message_id）；非发送类流水为 nil
	SourceID  *uint64
	CreatedAt time.Time
}

// PackageSKU 是平台可售的资源包规格（`sms_package_skus`）。
//
// **不含任何成本字段**：库表只有售价 `price_cents`，没有 cost 列；
// 适配器也刻意不把 `unit_price_cents` 一类的派生单价带进来，
// 避免它在 DTO 层被顺手透出。
type PackageSKU struct {
	ID   uint64
	Code string
	Name string
	// Messages 包含发送条数（库列 `count`，避开 SQL 关键字改名）
	Messages int64
	// PriceCents 售价（分）
	PriceCents int64
	// ValidityDays 有效期天数（自发放起算）
	ValidityDays int64
	// Enabled 是否上架（库列 status）
	Enabled     bool
	SortOrder   int64
	Description string
}

// ─────────────────────────────────────────────────────────────
// 仓储契约
// ─────────────────────────────────────────────────────────────

// ResourcePackRepository 是资源包只读查询的持久化契约。
//
// 适配器必须实现的语义（写进接口而不是留给每个调用方记住）：
//   - 所有方法都按 `user_id` 过滤；越权行视同「不存在」；
//   - `GetOwned` 无行时返回 `ErrResourcePackNotFound`，**不要**返回 `(nil, nil)`。
//     `sql.ErrNoRows` 必须在适配器里翻译成该哨兵；
//   - 列表**不过滤** `status` 与 `remaining_count`（见文件头可用性判据）；
//   - `ListCatalog` 只返回上架（`status = 1`）的规格。
type ResourcePackRepository interface {
	// ListByUser 列出该租户的全部资源包（含已过期、已用完）。
	//
	// `now` 只用于排序：未过期的排在前面，同组内按 `expires_at` 升序。
	// 不用于过滤——过期包也是用户的历史资产，必须能看到。
	ListByUser(ctx context.Context, userID uint64, now time.Time, limit, offset int32) ([]ResourcePack, error)
	// CountByUser 统计该租户的资源包总数（与 ListByUser 同口径，不过滤状态）。
	CountByUser(ctx context.Context, userID uint64) (int64, error)
	// GetOwned 读取属于该租户的资源包；不存在或不属于该租户时返回哨兵。
	GetOwned(ctx context.Context, userID, packID uint64) (*ResourcePack, error)
	// ListTransactions 按包主键倒序（最新在前）列出流水。
	//
	// 同样带 `user_id` 过滤：即使调用方已用 GetOwned 校验过归属，
	// SQL 也不依赖「调用方记得先校验」这一约定。
	ListTransactions(ctx context.Context, userID, packID uint64, limit, offset int32) ([]PackTransaction, error)
	// CountTransactions 统计该包的流水条数（与 ListTransactions 同 WHERE）。
	CountTransactions(ctx context.Context, userID, packID uint64) (int64, error)
	// ListCatalog 返回上架规格，按 `sort_order`、`id` 升序。
	ListCatalog(ctx context.Context) ([]PackageSKU, error)
}

// ErrResourcePackNotFound 表示资源包不存在**或不属于当前租户**。
//
// 两种情形刻意共用同一个哨兵：上层一律映射为 404，不暴露「这个 ID 存在
// 但不是你的」——那会让攻击者可以枚举他人资源包主键。
var ErrResourcePackNotFound = errors.New("sms: 资源包不存在")

// ─────────────────────────────────────────────────────────────
// 分页
// ─────────────────────────────────────────────────────────────

// 分页参数（与 API-DESIGN §1.2 一致：默认 20、上限 100）。
const (
	defaultPackPageSize int32 = 20
	maxPackPageSize     int32 = 100
)

// int32 饱和上限：offset 来自 int64 运算，直接转 int32 会静默回绕成负数，
// 让 `LIMIT ? OFFSET ?` 报错或从头返回（前端表现为「翻页回到第一页」）。
const (
	maxPackTotalPages int32 = 1<<31 - 1
	maxPackOffset     int64 = 1<<31 - 1
)

// PackPage 是资源包列表的分页结果。
//
// 不复用其它域的 Page 类型（域隔离），形状与 API-DESIGN §1.2 对齐。
type PackPage struct {
	Items      []ResourcePack
	Page       int32
	PageSize   int32
	Total      int64
	TotalPages int32
}

// PackTransactionPage 是资源包流水的分页结果。
type PackTransactionPage struct {
	Items      []PackTransaction
	Page       int32
	PageSize   int32
	Total      int64
	TotalPages int32
}

// ─────────────────────────────────────────────────────────────
// 服务
// ─────────────────────────────────────────────────────────────

// PackageService 是资源包只读用例层。
type PackageService struct {
	repo  ResourcePackRepository
	clock func() time.Time
}

// NewPackageService 构造服务。
//
// **fail-closed**：repo 为 nil 直接拒绝构造，而不是在第一次查询时 panic。
// 漏注入依赖属于装配错误，必须在启动阶段暴露。
//
// clock 为 nil 时退化为 `time.Now`：它只决定「未过期排在前面」这一排序判据，
// 不参与任何金额或状态裁决，缺省值是安全的；测试可注入固定时钟消除抖动。
func NewPackageService(repo ResourcePackRepository, clock func() time.Time) (*PackageService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"sms: ResourcePackRepository 不能为 nil（服务装配缺失）")
	}
	if clock == nil {
		clock = time.Now
	}
	return &PackageService{repo: repo, clock: clock}, nil
}

// ListOwn 分页列出当前租户的资源包。
//
// page 从 1 开始；非法分页参数按**归一化**处理（默认 20、上限 100），
// 不返回 422——用户翻到越界页应看到空列表，而不是参数错误页。
//
// **不过滤状态与剩余条数**：条数为 0 的包是「已用完」的历史凭证，
// 隐藏它会让用户无法解释「我买过的包去哪了」。
func (s *PackageService) ListOwn(ctx context.Context, userID uint64, page, pageSize int32) (*PackPage, error) {
	if userID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "用户 ID 不能为 0")
	}
	page, pageSize = normalizePackPaging(page, pageSize)

	total, err := s.repo.CountByUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("sms: 统计资源包失败: %w", err)
	}
	if total < 0 {
		return nil, errs.Newf(errs.CodePLTInternal, "资源包计数为负：%d，数据或仓储适配器异常", total)
	}
	if total == 0 {
		return emptyPackPage(page, pageSize, 0), nil
	}

	offset := int64(page-1) * int64(pageSize)
	if offset >= total || offset > maxPackOffset {
		return emptyPackPage(page, pageSize, total), nil
	}

	//nolint:gosec // G115: 上面已用 maxPackOffset 把 offset 夹在 int32 正区间
	items, err := s.repo.ListByUser(ctx, userID, s.clock(), pageSize, int32(offset))
	if err != nil {
		return nil, fmt.Errorf("sms: 查询资源包失败: %w", err)
	}
	if items == nil {
		// 适配器返回 nil 切片时补空切片：Page.Items 非 nil 才会序列化成 `[]`。
		items = []ResourcePack{}
	}
	return &PackPage{
		Items:      items,
		Page:       page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: packTotalPages(total, pageSize),
	}, nil
}

// ListTransactions 分页列出某个资源包的流水。
//
// 先 `GetOwned` 校验归属：不属于当前租户时返回 `ErrResourcePackNotFound`，
// 上层映射为 404（不是 403，也不是空列表）。空列表会让用户以为
// 「包是我的但没流水」，而 403 会泄露主键存在性。
func (s *PackageService) ListTransactions(ctx context.Context, userID, packID uint64, page, pageSize int32) (*PackTransactionPage, error) {
	if userID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "用户 ID 不能为 0")
	}
	if packID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "资源包 ID 不能为 0")
	}
	page, pageSize = normalizePackPaging(page, pageSize)

	// 归属校验与 404 语义的唯一入口。
	if _, err := s.GetOwned(ctx, userID, packID); err != nil {
		return nil, err
	}

	total, err := s.repo.CountTransactions(ctx, userID, packID)
	if err != nil {
		return nil, fmt.Errorf("sms: 统计资源包流水失败: %w", err)
	}
	if total < 0 {
		return nil, errs.Newf(errs.CodePLTInternal, "资源包流水计数为负：%d，数据或仓储适配器异常", total)
	}
	if total == 0 {
		return emptyTransactionPage(page, pageSize, 0), nil
	}

	offset := int64(page-1) * int64(pageSize)
	if offset >= total || offset > maxPackOffset {
		return emptyTransactionPage(page, pageSize, total), nil
	}

	//nolint:gosec // G115: 上面已用 maxPackOffset 把 offset 夹在 int32 正区间
	items, err := s.repo.ListTransactions(ctx, userID, packID, pageSize, int32(offset))
	if err != nil {
		return nil, fmt.Errorf("sms: 查询资源包流水失败: %w", err)
	}
	if items == nil {
		items = []PackTransaction{}
	}
	return &PackTransactionPage{
		Items:      items,
		Page:       page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: packTotalPages(total, pageSize),
	}, nil
}

// GetOwned 读取属于当前租户的资源包。
//
// 仓储契约要求无行时返回哨兵；这里再兜一次 nil，否则调用方会拿到 nil
// 并在下一跳解引用 panic（错误被推迟到别处）。
func (s *PackageService) GetOwned(ctx context.Context, userID, packID uint64) (*ResourcePack, error) {
	if userID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "用户 ID 不能为 0")
	}
	if packID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "资源包 ID 不能为 0")
	}
	pack, err := s.repo.GetOwned(ctx, userID, packID)
	if err != nil {
		return nil, err
	}
	if pack == nil {
		return nil, ErrResourcePackNotFound
	}
	return pack, nil
}

// Catalog 返回平台可售的资源包规格（**不分页**，契约形状为 `{data: [...]}`）。
//
// 只返回上架规格由仓储保证（`status = 1`）。返回非 nil 空切片：
// JSON 里 `[]` 与 `null` 对前端是两种形状。
func (s *PackageService) Catalog(ctx context.Context) ([]PackageSKU, error) {
	items, err := s.repo.ListCatalog(ctx)
	if err != nil {
		return nil, fmt.Errorf("sms: 查询资源包货架失败: %w", err)
	}
	if items == nil {
		return []PackageSKU{}, nil
	}
	return items, nil
}

// normalizePackPaging 归一化分页参数。
func normalizePackPaging(page, pageSize int32) (normPage, normSize int32) {
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = defaultPackPageSize
	}
	if pageSize > maxPackPageSize {
		pageSize = maxPackPageSize
	}
	return page, pageSize
}

// packTotalPages 计算总页数（向上取整，饱和到 int32 上限）。
func packTotalPages(total int64, pageSize int32) int32 {
	if total <= 0 || pageSize <= 0 {
		return 0
	}
	pages := total / int64(pageSize)
	if total%int64(pageSize) != 0 {
		pages++
	}
	if pages > int64(maxPackTotalPages) {
		return maxPackTotalPages
	}
	//nolint:gosec // G115: 上面已饱和到 MaxInt32，转换不会截断
	return int32(pages)
}

// emptyPackPage 构造空页；Items 非 nil（序列化为 `[]`）。
func emptyPackPage(page, pageSize int32, total int64) *PackPage {
	return &PackPage{
		Items:      []ResourcePack{},
		Page:       page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: packTotalPages(total, pageSize),
	}
}

// emptyTransactionPage 构造空页；Items 非 nil（序列化为 `[]`）。
func emptyTransactionPage(page, pageSize int32, total int64) *PackTransactionPage {
	return &PackTransactionPage{
		Items:      []PackTransaction{},
		Page:       page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: packTotalPages(total, pageSize),
	}
}

// ─────────────────────────────────────────────────────────────
// HTTP 层
// ─────────────────────────────────────────────────────────────

// PackageDeps 是资源包 handler 的依赖集合。
//
// ClaimsFrom 由装配层注入（生产实现即 `authz.ClaimsFrom` / `cmd/api` 的
// claimsFromContext），使本层只依赖已校验的 claims。
type PackageDeps struct {
	Packs      *PackageService
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// PackageHandler 是资源包三个只读端点的 handler。
//
// 零值不可用；必须以 NewPackageHandler 构造（fail-closed）。
//
// 独立于同包其它 handler 类型存在，是为了把「资源包」这一组端点的依赖
// （只需仓储与 claims）与签名/模板/消息链路解耦：这条链路不依赖上游网关。
type PackageHandler struct {
	packs      *PackageService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewPackageHandler 构造 handler。
//
// **nil 即拒**：任一依赖为空都返回错误，而不是等到第一个请求才 panic。
func NewPackageHandler(deps PackageDeps) (*PackageHandler, error) {
	switch {
	case deps.Packs == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: PackageDeps.Packs 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: PackageDeps.ClaimsFrom 不能为 nil（handler 装配缺失）")
	}
	return &PackageHandler{packs: deps.Packs, claimsFrom: deps.ClaimsFrom}, nil
}

// MountClient 注册资源包客户端路由（装配层负责套 requireAuth(client)）。
//
// 路径相对 `/api/v1` 挂载点。`/packages/catalog` 是静态段，chi 的 radix 树
// 会优先匹配它，不会与 `/packages/{id}/transactions` 冲突。
func (h *PackageHandler) MountClient(r chi.Router) {
	r.Get("/client/sms/packages/catalog", h.handlePackageCatalog)
	r.Get("/client/sms/packages", h.handleListPackages)
	r.Get("/client/sms/packages/{id}/transactions", h.handleListPackageTransactions)
}

// handlePackageCatalog 处理 GET /client/sms/packages/catalog。
//
// 只读货架，无分页。**payload 直接是切片**，由 httpx.WriteJSON 包成
// `{"code":0,"message":"ok","data":[...]}`——与契约 schema 的
// `properties.data.type: array` 逐字对应。
//
// 不要写成 `struct{ Data []T }` 再交给 WriteJSON：那会产生
// `{"data":{"data":[...]}}` 的双层嵌套（`/site/product_types` 现有实现
// 正是这个形状，属于待修的历史偏差；此处不复制）。
func (h *PackageHandler) handlePackageCatalog(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.packageUserID(w, r); !ok {
		return
	}

	skus, err := h.packs.Catalog(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	out := make([]packageSKUDTO, 0, len(skus))
	for i := range skus {
		out = append(out, newPackageSKUDTO(&skus[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

// handleListPackages 处理 GET /client/sms/packages。
func (h *PackageHandler) handleListPackages(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.packageUserID(w, r)
	if !ok {
		return
	}

	preq, err := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	res, err := h.packs.ListOwn(r.Context(), userID,
		packageClampInt32(preq.Page), packageClampInt32(preq.PageSize))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	items := make([]packageDTO, 0, len(res.Items))
	for i := range res.Items {
		items = append(items, newPackageDTO(&res.Items[i]))
	}

	preq.Page = int(res.Page)
	preq.PageSize = int(res.PageSize)
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(preq, packageSafeInt(res.Total), items, r))
}

// handleListPackageTransactions 处理 GET /client/sms/packages/{id}/transactions。
func (h *PackageHandler) handleListPackageTransactions(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.packageUserID(w, r)
	if !ok {
		return
	}

	packID, err := packagePathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	preq, err := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	res, err := h.packs.ListTransactions(r.Context(), userID, packID,
		packageClampInt32(preq.Page), packageClampInt32(preq.PageSize))
	if err != nil {
		errs.WriteProblem(w, r, packageClassifyError(err))
		return
	}

	items := make([]packTransactionDTO, 0, len(res.Items))
	for i := range res.Items {
		items = append(items, newPackTransactionDTO(&res.Items[i]))
	}

	preq.Page = int(res.Page)
	preq.PageSize = int(res.PageSize)
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(preq, packageSafeInt(res.Total), items, r))
}

// packageUserID 从 claims 解析当前会员 ID。
//
// 用户身份**只**来自中间件写入的 claims；解析失败一律 403/401，
// 绝不 fallback 到 0（0 会命中「用户 0 的资源包」这类越权读取）。
// 额外校验令牌主体类型：admin 令牌不得当 client 令牌用。
func (h *PackageHandler) packageUserID(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	claims, ok := h.claimsFrom(r.Context())
	if !ok || claims == nil || claims.Subject == "" {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, "缺少有效的访问令牌"))
		return 0, false
	}
	if err := authz.RequireType(claims, authz.TypClient); err != nil {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNForbidden, "该令牌不能访问会员端资源"))
		return 0, false
	}
	userID, parseErr := strconv.ParseUint(claims.Subject, 10, 64)
	if parseErr != nil || userID == 0 {
		errs.WriteProblem(w, r,
			errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的用户 ID"))
		return 0, false
	}
	return userID, true
}

// packagePathID 解析路径里的 `{id}`。
func packagePathID(r *http.Request) (uint64, error) {
	raw := chi.URLParam(r, "id")
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 {
		return 0, errs.Newf(errs.CodePLTValidationFailed, "资源包 ID 必须是正整数：%q", raw).
			WithFields(errs.FieldError{Field: "id", Message: "必须是正整数"})
	}
	return id, nil
}

// packageClassifyError 把域哨兵错误映射为业务错误码。
//
// 越权与不存在共用同一个 404：403 会泄露「这个主键存在但不是你的」。
func packageClassifyError(err error) error {
	if errors.Is(err, ErrResourcePackNotFound) {
		return errs.New(errs.CodePLTNotFound, "资源包不存在")
	}
	return err
}

// ─────────────────────────────────────────────────────────────
// 响应映射
// ─────────────────────────────────────────────────────────────

// packageDTO 是资源包的对外表示（对应 schema SmsPackage）。
//
// **不含** `unit_price_cents`（成本）、`user_id`、`package_no`、`status`、
// `used_count`：前两者是内部字段，`status` 与 `used_count` 不在契约里，
// 声明了却不下发比不声明更糟。
type packageDTO struct {
	ID                string  `json:"id"`
	SkuID             string  `json:"sku_id"`
	SkuName           string  `json:"sku_name"`
	TotalMessages     int64   `json:"total_messages"`
	RemainingMessages int64   `json:"remaining_messages"`
	ExpiresAt         string  `json:"expires_at"`
	CreatedAt         *string `json:"created_at"`
	Source            string  `json:"source"`
}

// newPackageDTO 把领域资源包映射为响应 DTO。
//
// `sku_id` 用空串表示「无来源货架项」（管理端发放）：契约把该字段声明为
// required string，而库列可空；空串让客户端 `if (!sku_id)` 判空即可，
// 不必为 null 单独分支。
func newPackageDTO(p *ResourcePack) packageDTO {
	return packageDTO{
		ID:                packageFormatID(p.ID),
		SkuID:             packageFormatOptionalIDString(p.SkuID),
		SkuName:           p.Name,
		TotalMessages:     p.TotalCount,
		RemainingMessages: p.RemainingCount,
		ExpiresAt:         p.ExpiresAt.UTC().Format(time.RFC3339),
		CreatedAt:         packageFormatTime(p.CreatedAt),
		Source:            packageSourceCode(p.Source),
	}
}

// packageSourceCode 把库里的来源值映射到契约枚举。
//
// 库里的 `admin_grant` 在契约里叫 `grant`（schema SmsPackage.source 的
// enum: [purchase, grant, compensation]）；未知值**原样透传**而不是猜一个
// 默认值——历史数据可能有契约外的来源，猜错会让「包从哪来」失去可解释性。
func packageSourceCode(dbSource string) string {
	if dbSource == "admin_grant" {
		return "grant"
	}
	return dbSource
}

// packTransactionDTO 是资源包流水的对外表示（对应 schema SmsPackageTransaction）。
//
// `delta_messages` 带符号：负数表示扣减。`source_id` 是来源发送批次
// （库列 `message_id`），非发送类流水为 null。
type packTransactionDTO struct {
	ID            string  `json:"id"`
	PackageID     string  `json:"package_id"`
	Type          string  `json:"type"`
	DeltaMessages int64   `json:"delta_messages"`
	BalanceAfter  int64   `json:"balance_after"`
	SourceID      *string `json:"source_id"`
	CreatedAt     string  `json:"created_at"`
}

// newPackTransactionDTO 把领域流水映射为响应 DTO。
func newPackTransactionDTO(tx *PackTransaction) packTransactionDTO {
	return packTransactionDTO{
		ID:            packageFormatID(tx.ID),
		PackageID:     packageFormatID(tx.PackID),
		Type:          packTransactionTypeCode(tx.Type, tx.DeltaCount),
		DeltaMessages: tx.DeltaCount,
		BalanceAfter:  tx.BalanceAfter,
		SourceID:      packageFormatOptionalIDPtr(tx.SourceID),
		CreatedAt:     tx.CreatedAt.UTC().Format(time.RFC3339),
	}
}

// packTransactionTypeCode 把库里的 6 值流水类型映射到契约的 5 值枚举。
//
// 库与契约**不是一一对应**（000019_sms.up.sql 的 type 注释 vs
// openapi.yaml `SmsPackageTransaction.type` 的 enum）：
//
//	库值       契约值      依据
//	grant      grant       发放
//	consume    consume     消耗（delta 为负）
//	revoke     revoke      退款回收权益（R-26）
//	expire     expire      过期失效
//	restore    compensate  把错误消耗的条数还回，语义上属补偿
//	adjust     grant / revoke  手工调整按方向归入「发放」或「收回」
//
// 映射是**显式且带方向的**，不是静默兜底：契约的 enum 是闭集，原样透传
// `restore` / `adjust` 会让前端拿到枚举外的值（生成的 TS 联合类型覆盖不到），
// 而丢进任何默认值都会歪曲流水含义。方向判定用 `delta` 而不是类型名——
// 类型名只说明「谁改的」，改的方向才是用户关心的。
//
// TODO(contract): 若产品确认要保留 `restore` / `adjust` 的区分度，
// 应先在 `api/openapi.yaml` 的 enum 里补上这两个值，再删掉本函数的折叠逻辑。
func packTransactionTypeCode(dbType string, delta int64) string {
	switch dbType {
	case "grant", "consume", "revoke", "expire":
		return dbType
	case "restore":
		return "compensate"
	case "adjust":
		if delta < 0 {
			return "revoke"
		}
		return "grant"
	default:
		// 契约外的历史值原样透传，让脏数据可见而不是被折叠成某个合法值。
		return dbType
	}
}

// packageSKUDTO 是货架规格的对外表示（对应 schema SmsPackageSku）。
//
// **只有六个字段**：契约要求 id/name/messages/price_cents，另加
// validity_days 与 enabled。`code`、`sort_order`、`description`、
// 以及任何按条折算的单价都不下发——它们是运营/内部字段。
type packageSKUDTO struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Messages     int64  `json:"messages"`
	PriceCents   int64  `json:"price_cents"`
	ValidityDays int64  `json:"validity_days"`
	Enabled      bool   `json:"enabled"`
}

// newPackageSKUDTO 把领域规格映射为响应 DTO。
func newPackageSKUDTO(sku *PackageSKU) packageSKUDTO {
	return packageSKUDTO{
		ID:           packageFormatID(sku.ID),
		Name:         sku.Name,
		Messages:     sku.Messages,
		PriceCents:   sku.PriceCents,
		ValidityDays: sku.ValidityDays,
		Enabled:      sku.Enabled,
	}
}

// ─────────────────────────────────────────────────────────────
// 小工具
// ─────────────────────────────────────────────────────────────

// packageFormatID 把内部 ID 转成对外的十进制字符串（避开 JS 精度问题）。
func packageFormatID(id uint64) string {
	return strconv.FormatUint(id, 10)
}

// packageFormatOptionalIDString 把可空 ID 转成「空串表示无」的对外形式。
func packageFormatOptionalIDString(id *uint64) string {
	if id == nil {
		return ""
	}
	return packageFormatID(*id)
}

// packageFormatOptionalIDPtr 把可空 ID 转成 `*string`（用于可空字段）。
func packageFormatOptionalIDPtr(id *uint64) *string {
	if id == nil {
		return nil
	}
	s := packageFormatID(*id)
	return &s
}

// packageFormatTime 把可空时间格式化为 RFC 3339（UTC）。
func packageFormatTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

// packageClampInt32 把分页参数夹到 int32 正区间，避免 int→int32 回绕成负值。
func packageClampInt32(n int) int32 {
	if n < 1 {
		return 1
	}
	if int64(n) > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(n)
}

// packageSafeInt 把 int64 总数夹到 int 区间。
func packageSafeInt(n int64) int {
	if n < 0 {
		return 0
	}
	if n > int64(math.MaxInt) {
		return math.MaxInt
	}
	return int(n)
}
