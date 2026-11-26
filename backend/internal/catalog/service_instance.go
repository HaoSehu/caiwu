package catalog

// 服务实例查询（C-CAT-020~022），**只读**。
//
// 服务实例属交易四表：无软删、状态即生命周期。写路径（开通、暂停、续费、
// 终止）由 provisioning/billing 通过领域事件驱动，不在本文件里做；
// 本文件只回答「用户能查到什么」「该给谁发续费提醒」。
//
// 与 product.go 一样保留仓储接口：域内不出现 SQL，由 `cmd/` 用 `dbgen.Queries`
// 适配注入，单测用内存替身。

import (
	"context"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ServiceRepository 是服务实例读取的持久化契约。
//
// 适配器必须实现的语义（写进接口，别指望每个调用方记住）：
//   - 无行时返回 `ErrServiceNotFound`，不要返回 `(nil, nil)`；
//   - `ListByUser` 按 `id` 倒序（新购的服务在前），`limit/offset` 由调用方归一化；
//   - `ListExpiring` 的过滤条件见该方法注释，SQL 侧 MUST 与之一致。
type ServiceRepository interface {
	// Get 按主键读服务实例，**不按状态过滤**。
	Get(ctx context.Context, id uint64) (*Service, error)
	// ListByUser 列出某用户的服务实例（含已过期/已终止，用户需要看到历史）。
	ListByUser(ctx context.Context, userID uint64, limit, offset int32) ([]Service, error)
	// ListByUserFiltered 按条件列出某用户的服务实例。
	//
	// 与 ListByUser 并存而不是替换：ListByUser 是「无筛选」的最简路径，
	// 被开放 API 与内部调用复用；筛选版只服务控制台的检索需求。
	// 实现必须与 CountByUserFiltered 使用**同一套 WHERE 条件**，否则分页总数与
	// 实际行数对不上（表现为「共 5 项」但翻到第 2 页仍有一行）。
	ListByUserFiltered(ctx context.Context, f ServiceListFilter) ([]Service, error)
	// CountByUserFiltered 统计满足条件的服务数（供分页元数据）。
	CountByUserFiltered(ctx context.Context, f ServiceListFilter) (int64, error)
	// CountByUser 统计某用户的服务实例总数（供分页元数据）。
	CountByUser(ctx context.Context, userID uint64) (int64, error)
	// CountByProductType 按商品类型分组统计某用户的活跃服务数。
	//
	// 只统计**未终止**的服务（status <> 3）；expiringBefore 是「即将到期」的截止时间，
	// 落在其前的计为 expiring。返回按 total 降序。
	CountByProductType(ctx context.Context, userID uint64, expiringBefore time.Time) ([]ProductTypeCount, error)
	// ListExpiring 列出到期时间落在 (from, to] 区间内的服务。
	//
	// from/to 由服务层从 `before` 与回看窗口派生：`to=before`，`from=before-lookback`。
	// SQL 必须同时满足 `expires_at >= from AND expires_at < to`——两端口分别传参，
	// 传同一个值会让区间恒空（CAT-SERVICE-EXPIRING-EMPTY-WINDOW）。
	// 打开窗口之外的过滤（如终止态）由服务层兜底，适配器不做业务判断。
	ListExpiring(ctx context.Context, from, to time.Time, limit int32) ([]Service, error)
}

// ServicePage 是服务实例列表的分页结果。
//
// 不复用 billing 域的 `Page[T]`：跨域 import 被域隔离硬规则禁止。
type ServicePage struct {
	Items      []Service
	Page       int32
	PageSize   int32
	Total      int64
	TotalPages int32
}

// ServiceListFilter 是控制台服务列表的检索条件。
//
// 零值表示「不过滤」，与 `ListByUser` 的行为一致。四个条件之间是 AND，
// 全部下推到 SQL——包括 keyword 的 LIKE。
//
// # 为什么 keyword 走 SQL 而不是服务层内存过滤
//
// 内存过滤与分页天然冲突：SQL 先分页再过滤，`total` 与当前页行数会对不上
// （「共 20 项」但每页只剩 3 行）。要么把整页取回再过滤（页码失真），
// 要么让数据库过滤。`LIKE '%x%'` 在单用户几十到几百条服务的规模上完全可以接受；
// 若将来单用户实例上万，应改用前缀索引 + `LIKE 'x%'`。
type ServiceListFilter struct {
	UserID uint64
	// Keyword 匹配服务名或域名（不区分大小写）。
	Keyword string
	// Status 限定状态；nil 表示不限。
	Status *ServiceStatus
	// StatusScope 是控制台的「状态范围」快捷筛选（active/expiring/expired）。
	// 优先级低于 Status：两者同时给时以 Status 为准。
	StatusScope string
	// AutoRenew 限定自动续费开关；nil 表示不限。
	AutoRenew *bool
	// ExpiringBefore 是「即将到期」的判定边界，仅 StatusScope=expiring 时使用。
	ExpiringBefore time.Time
	// Now 是「已过期」的判定边界，仅 StatusScope=expired 时使用。
	Now    time.Time
	Limit  int32
	Offset int32
}

// 控制台状态范围取值（`status_scope` 参数）。
const (
	// ServiceScopeActive 只看运行中。
	ServiceScopeActive = "active"
	// ServiceScopeExpiring 只看「运行中且即将到期」。
	ServiceScopeExpiring = "expiring"
	// ServiceScopeExpired 只看已过期（expires_at < now，且未终止）。
	ServiceScopeExpired = "expired"
)

// ValidServiceScope 报告 scope 是否为合法取值（空串合法，表示不限）。
func ValidServiceScope(scope string) bool {
	switch scope {
	case "", ServiceScopeActive, ServiceScopeExpiring, ServiceScopeExpired:
		return true
	}
	return false
}

const (
	// 分页约定同 API-DESIGN §1.2：默认 20、上限 100。
	defaultServicePageSize int32 = 20
	maxServicePageSize     int32 = 100
	// maxServiceTotalPages / maxServiceOffset 是 int32 饱和上限。
	//
	// total 与 offset 都是 int64 运算，直接转 int32 会静默回绕成负数，
	// `LIMIT ? OFFSET ?` 随即报错或从头返回，前端会看到「翻页又回到第一页」。
	maxServiceTotalPages int32 = 1<<31 - 1
	maxServiceOffset     int64 = 1<<31 - 1
)

// maxExpiredLookback 是续费提醒的过期回溯窗口。
//
// 已过期超过 30 天的服务不再提醒：那些是历史数据，反复提醒只会骚扰用户，
// 也掩盖了真正需要续费的近期到期服务。30 天是提醒窗口而非计费宽限期，
// 与 billing 的账期策略无关。
const maxExpiredLookback = 30 * 24 * time.Hour

// ServiceService 是服务实例查询用例层。
// ProductTypeCount 是「某商品类型下有多少服务」的统计行。
type ProductTypeCount struct {
	// Code 是商品类型（cloud_server/game_cloud/vps/…），非闭集，原样透传。
	Code string
	// Total 该类型下的活跃服务数。
	Total int64
	// Expiring 其中 30 天内到期的数量。
	Expiring int64
}

type ServiceService struct {
	repo ServiceRepository
}

// NewServiceService 构造服务。
//
// **fail-closed**：repo 为 nil 直接拒绝构造，而不是等到第一次查询才 panic。
// 漏注入依赖是装配错误，必须在 `cmd/` 启动阶段就暴露。
func NewServiceService(repo ServiceRepository) (*ServiceService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: ServiceRepository 不能为 nil（服务装配缺失）")
	}
	return &ServiceService{repo: repo}, nil
}

// Get 按 ID 读服务实例详情。
//
// **不按状态过滤**：已过期、已终止、异常状态的服务都必须可查。
// 过期服务正是续费引导页的入口，把它报 404 会让用户「自己的服务凭空消失」；
// 终止态则是历史凭证，客服与用户都需要回溯。
//
// 只有不存在才返回 `ErrServiceNotFound`。
func (s *ServiceService) Get(ctx context.Context, id uint64) (*Service, error) {
	if err := validateServiceID(id); err != nil {
		return nil, err
	}
	svc, err := s.repo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	// 适配器契约要求无行时返回哨兵；再兜一次 nil，
	// 否则错误会被推迟到下一跳解引用时 panic。
	if svc == nil {
		return nil, ErrServiceNotFound
	}
	return svc, nil
}

// ListByUser 分页列出某用户的服务实例。
//
// page 从 1 开始；非法分页参数按**归一化**处理（默认 20、上限 100），
// 不返回 422：翻到越界页应看到空列表，而不是参数错误页。
//
// 已过期与已终止的服务同样列入：用户端「我的服务」需要展示历史，
// 是否置灰/隐藏由前端按状态决定，而不是在这里丢数据。
func (s *ServiceService) ListByUser(ctx context.Context, userID uint64, page, pageSize int32) (*ServicePage, error) {
	if err := validateUserID(userID); err != nil {
		return nil, err
	}
	page, pageSize = normalizeServicePaging(page, pageSize)

	total, err := s.countByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	if total == 0 {
		return emptyServicePage(page, pageSize, 0), nil
	}

	offset := int64(page-1) * int64(pageSize)
	// 页码越界，或偏移超出仓储 int32 参数范围：返回空页，
	// 同时保留真实 Total，前端仍能显示「共 N 项」。
	if offset >= total || offset > maxServiceOffset {
		return emptyServicePage(page, pageSize, total), nil
	}

	//nolint:gosec // G115: 上面已用 maxServiceOffset 把 offset 夹在 int32 正区间，转换不会截断
	items, err := s.repo.ListByUser(ctx, userID, pageSize, int32(offset))
	if err != nil {
		return nil, fmt.Errorf("catalog: 查询用户服务实例失败: %w", err)
	}
	if items == nil {
		items = []Service{}
	}

	return &ServicePage{
		Items:      items,
		Page:       page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: serviceTotalPages(total, pageSize),
	}, nil
}

// ListByUserFiltered 按条件列出某用户的服务实例。
//
// 分页、越界与空页语义与 ListByUser 完全一致；差别只在 WHERE。
func (s *ServiceService) ListByUserFiltered(ctx context.Context, f ServiceListFilter) (*ServicePage, error) {
	if err := validateUserID(f.UserID); err != nil {
		return nil, err
	}
	if !ValidServiceScope(f.StatusScope) {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "status_scope 非法: %s", f.StatusScope).
			WithFields(errs.FieldError{Field: "status_scope", Message: "只支持 active / expiring / expired"})
	}
	// 入参是 limit/offset，归一化后再按页推导 offset：与 ListByUser 的分页口径一致。
	pageSize, offset := normalizeServiceLimitOffset(f.Limit, f.Offset)
	page := servicePageFromOffset(offset, pageSize)
	f.Limit, f.Offset = pageSize, offset

	total, err := s.repo.CountByUserFiltered(ctx, f)
	if err != nil {
		return nil, fmt.Errorf("catalog: 统计筛选后服务数失败: %w", err)
	}
	if total == 0 {
		return emptyServicePage(page, pageSize, 0), nil
	}

	offset64 := int64(f.Offset)
	if offset64 >= total || offset64 > maxServiceOffset {
		return emptyServicePage(page, pageSize, total), nil
	}

	items, err := s.repo.ListByUserFiltered(ctx, f)
	if err != nil {
		return nil, fmt.Errorf("catalog: 查询用户服务实例失败: %w", err)
	}
	if items == nil {
		items = []Service{}
	}

	return &ServicePage{
		Items:      items,
		Page:       page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: serviceTotalPages(total, pageSize),
	}, nil
}


//
// `before` 是扫描截止时刻（通常是 now + 提醒提前量）。窗口为
// `(before-30d, before]`：
//   - 已过期超过 30 天的历史数据不再提醒，否则每次扫描都会把陈年旧账
//     重新推给用户，提醒本身失去信号价值；
//   - `ExpiresAt` 为 nil 的是永久有效（旧库遗留），永远不算到期。
//
// 终止态服务同样排除：终止是终态，再提醒续费只会让用户困惑。
// 这些判断在仓储 SQL 与这里各做一次：SQL 保证效率，这里保证正确性
// （适配器漏写条件时宁可少发提醒，也不能骚扰用户）。
// CountByProductType 按商品类型分组统计活跃服务数。
//
// 只统计未终止的服务；调用方传入「即将到期」的截止时间（通常是 now+30d）。
func (s *ServiceService) CountByProductType(ctx context.Context, userID uint64, expiringBefore time.Time) ([]ProductTypeCount, error) {
	if err := validateUserID(userID); err != nil {
		return nil, err
	}
	return s.repo.CountByProductType(ctx, userID, expiringBefore)
}

// ListExpiring 列出即将到期但仍需提醒的服务（供续费提醒任务使用）。
//
// `before` 是扫描截止时刻（通常是 now + 提醒提前量）。窗口为
// [before-lookback, before)，由仓储侧派生两端参数。
func (s *ServiceService) ListExpiring(ctx context.Context, before time.Time, limit int32) ([]Service, error) {
	if before.IsZero() {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"catalog: 到期扫描截止时间不能为零值")
	}
	limit = normalizeExpiringLimit(limit)
	cutoff := before.Add(-maxExpiredLookback)

	items, err := s.repo.ListExpiring(ctx, cutoff, before, limit)
	if err != nil {
		return nil, fmt.Errorf("catalog: 查询即将到期服务失败: %w", err)
	}

	out := make([]Service, 0, len(items))
	for i := range items {
		svc := &items[i]
		if svc.ExpiresAt == nil || svc.Status == ServiceTerminated {
			continue
		}
		// 区间右端含、左端开：恰好过期 30 天的仍算「近期」，超过才丢弃。
		if svc.ExpiresAt.After(before) || !svc.ExpiresAt.After(cutoff) {
			continue
		}
		out = append(out, *svc)
	}
	return out, nil
}

// countByUser 统计用户服务数。
//
// 计数为负说明适配器或数据异常（COUNT 不可能为负）：报内部错误，
// 否则前端会显示「共 -1 项」这类无法解释的脏数据。
func (s *ServiceService) countByUser(ctx context.Context, userID uint64) (int64, error) {
	total, err := s.repo.CountByUser(ctx, userID)
	if err != nil {
		return 0, fmt.Errorf("catalog: 统计用户服务实例失败: %w", err)
	}
	if total < 0 {
		return 0, errs.Newf(errs.CodePLTInternal,
			"用户 %d 的服务实例计数为负：%d，数据或仓储适配器异常", userID, total)
	}
	return total, nil
}

// normalizeServiceLimitOffset 归一化 (limit, offset)：
// limit 归入 [1, maxServicePageSize]，offset 归为非负且对齐到整页。
//
// 与 normalizeServicePaging 的区别：那个吃 (page, pageSize)，这个吃仓储层的
// (limit, offset)。筛选列表的调用方给的是后者，误用前者会让 offset 被当成
// 页码（第 2 页变成 offset=2，第 1 页的前两行被跳过）。
func normalizeServiceLimitOffset(limit, offset int32) (normLimit, normOffset int32) {
	if limit <= 0 {
		limit = defaultServicePageSize
	}
	if limit > maxServicePageSize {
		limit = maxServicePageSize
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

// servicePageFromOffset 由 offset+limit 反推页码（从 1 开始）。
func servicePageFromOffset(offset, limit int32) int32 {
	if limit <= 0 {
		return 1
	}
	page := offset/limit + 1
	if page < 1 {
		return 1
	}
	return page
}

// normalizeServicePaging 归一化分页参数（page 不小于 1，pageSize 归入默认值与上限之间）。
func normalizeServicePaging(page, pageSize int32) (normPage, normSize int32) {
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = defaultServicePageSize
	}
	if pageSize > maxServicePageSize {
		pageSize = maxServicePageSize
	}
	return page, pageSize
}

// normalizeExpiringLimit 归一化单次扫描条数，避免一次拉全表。
func normalizeExpiringLimit(limit int32) int32 {
	if limit <= 0 {
		return defaultServicePageSize
	}
	if limit > maxServicePageSize {
		return maxServicePageSize
	}
	return limit
}

// serviceTotalPages 计算总页数（向上取整，饱和到 int32 上限）。
func serviceTotalPages(total int64, pageSize int32) int32 {
	if total <= 0 || pageSize <= 0 {
		return 0
	}
	pages := total / int64(pageSize)
	if total%int64(pageSize) != 0 {
		pages++
	}
	if pages > int64(maxServiceTotalPages) {
		return maxServiceTotalPages
	}
	//nolint:gosec // G115: 上面已饱和到 maxServiceTotalPages（= MaxInt32），转换不会截断
	return int32(pages)
}

// emptyServicePage 构造空页。
//
// Items 一律非 nil：JSON 里 `[]` 与 `null` 形状不同，`null` 会让前端
// `.map/.length` 崩掉，而空列表本就不是异常状态。
func emptyServicePage(page, pageSize int32, total int64) *ServicePage {
	return &ServicePage{
		Items:      []Service{},
		Page:       page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: serviceTotalPages(total, pageSize),
	}
}
