package catalog

// 发布包与版本（C-CAT-007~011），**只读**。
//
// 发布包是「不可变配置快照」，发布/灰度/回滚的唯一单元（C-CAT-007）：
// 已发布版本只允许新增版本，不允许原地修改。因此本文件只实现查询；
// 发布、审批、回滚这些写路径由发布中心单独实现，不得复用这里的读模型。
//
// # 为什么版本比较不用字符串序
//
// `version` 在库里是商品维度递增的整数，但对外展示与审批记录里会出现
// 「1.10.0 / 1.9.0」这类点分版本号。字符串序认为 "1.10.0" < "1.9.0"，
// 语义上却相反；若用它判断「是否有更新版本」，运营会看到新版本排在旧版本
// 后面，甚至自动升级逻辑长期不触发。故提供 IsNewer/CompareVersions，
// 逐段按**数值**比较（见 CompareVersions 的补齐规则）。
//
// # 域边界
//
// 只依赖标准库与 internal/platform/errs；不 import 其它域。仓储接口由
// `cmd/` 用 dbgen 适配注入，单测使用内存替身。

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// Release 是商品的对外发布包视图。
//
// 只暴露管理端与审计需要的字段：版本号、是否当前版本、生效时间、
// 变更说明。manifest 与 checksum 不在读模型里出现——它们只有在
// 「审阅/回放」场景才需要，按需另开窄接口，避免把整份配置快照
// 带进每一次列表查询。
type Release struct {
	// ID 是发布包主键（`catalog_product_releases.id`），回滚时按它定位。
	ID uint64
	// ProductID 是所属商品（域内引用，不建跨域关系）。
	ProductID uint64
	// Version 是点分版本号（如 "1.10.0"）。
	//
	// 适配器把库里的 `version INT UNSIGNED` 以十进制文本填入即可（"10"），
	// IsNewer 对单段与点分多段同样适用。
	Version string
	// IsCurrent 表示该行是该商品的当前生效版本。
	//
	// 由适配器按 `catalog_product_releases.status = 'published'` 派生：
	// 旧系统发布时会把其它 published 行改为 superseded，正常数据恒为 0 或 1 行。
	// 不能拿 `products.active_release_id` 单值指针来派生——指针只有一个值，
	// 永远查不出「两条 published」这种脏数据，而那正是本服务要抓的。
	IsCurrent bool
	// PublishedAt 是实际生效时间；草稿/待审版本为 nil。
	PublishedAt *time.Time
	// Reason 是提交/驳回/回滚原因，即「变更说明」。
	Reason string
}

// ErrReleaseNotFound 表示商品当前没有生效的发布包。
//
// 用哨兵而不是业务码：调用方需要区分「确实没有当前版本（可引导去发布）」
// 与「查询失败（应重试）」，并能用 errors.Is 分支。
var ErrReleaseNotFound = errors.New("catalog: 商品没有当前发布包")

// ErrReleaseCurrentAmbiguous 表示同一商品出现了多个当前发布包（脏数据）。
//
// 发布流程必须在同一事务里把旧版本改为 superseded；出现两个 published
// 说明某次发布事务只完成了一半，或有人绕过发布中心直接改库。
var ErrReleaseCurrentAmbiguous = errors.New("catalog: 商品存在多个当前发布包")

// ReleaseRepository 是发布包读取的持久化契约。
//
// 适配器必须实现的语义（写进接口，而不是留给每个调用方记住）：
//   - 无行时返回空切片（非 nil），不要返回错误；
//   - `ListByProduct` 返回该商品**全部**发布包（含草稿/已替代），
//     按 `version` 降序，供管理端展示历史；
//   - `GetCurrent` 必须返回**所有**满足当前版本条件的行，**不得 LIMIT 1**。
//     服务层要靠行数判断脏数据；适配器用 LIMIT 1 会把「多个当前版本」
//     掩盖成「恰好一个」，让本服务最核心的防线失效。
type ReleaseRepository interface {
	// ListByProduct 列出商品的发布包历史（含草稿与已替代版本）。
	ListByProduct(ctx context.Context, productID uint64) ([]Release, error)
	// GetCurrent 返回商品的当前生效发布包；正常数据为 0 或 1 行。
	GetCurrent(ctx context.Context, productID uint64) ([]Release, error)
}

// ReleaseService 是发布包查询用例层。
type ReleaseService struct {
	repo ReleaseRepository
}

// NewReleaseService 构造服务。
//
// **fail-closed**：repo 为 nil 直接拒绝构造，而不是等第一次查询才 panic。
// 漏注入依赖属于装配错误，必须在 `cmd/` 启动阶段暴露。
func NewReleaseService(repo ReleaseRepository) (*ReleaseService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: ReleaseRepository 不能为 nil（服务装配缺失）")
	}
	return &ReleaseService{repo: repo}, nil
}

// ListByProduct 列出商品的发布包历史。
//
// 跨商品的行一律报错而不是静默过滤：适配器漏写 WHERE（或参数串行）会让
// 商品 A 的页面出现商品 B 的发布包，运营据此回滚会把 B 的配置切到 A 上。
// 这种错位必须立刻暴露，过滤掉只会把问题推迟到一次真实的回滚事故。
func (s *ReleaseService) ListByProduct(ctx context.Context, productID uint64) ([]Release, error) {
	if err := validateProductID(productID); err != nil {
		return nil, err
	}
	items, err := s.repo.ListByProduct(ctx, productID)
	if err != nil {
		return nil, fmt.Errorf("catalog: 查询商品 %d 的发布包失败: %w", productID, err)
	}
	// 空列表必须是 []，不能是 null：前端 .map/.length 对 null 会崩，
	// 而「从未发布过」是商品的正常初始状态。
	out := make([]Release, 0, len(items))
	for i := range items {
		if items[i].ProductID != productID {
			return nil, errs.Newf(errs.CodePLTInternal,
				"商品 %d 的发布包查询返回了商品 %d 的行（release %d），查询条件错位，拒绝返回",
				productID, items[i].ProductID, items[i].ID)
		}
		out = append(out, items[i])
	}
	return out, nil
}

// GetCurrent 返回商品当前的生效发布包。
//
// 核心不变量：**每个商品最多一个当前版本**。出现多个时必须报错，
// 绝不能按「版本最大 / id 最新」随便挑一个：
//   - 挑最新会把一次只完成一半的发布当成成功，读路径拿到一份从未审批的配置；
//   - 挑 id 最小则等于静默回滚，运营的发布操作「看起来成功、实际没生效」；
//   - 无论挑哪个，事后都无法从我方数据自证当时应生效的是哪一版。
//
// 适配器契约要求 GetCurrent 不加 LIMIT，行数即证据；这里再按 IsCurrent
// 二次过滤，防止适配器误把非当前行也返回（宁可报「没有当前版本」，
// 也不能拿一份草稿去服务线上读路径）。
func (s *ReleaseService) GetCurrent(ctx context.Context, productID uint64) (*Release, error) {
	if err := validateProductID(productID); err != nil {
		return nil, err
	}
	raw, err := s.repo.GetCurrent(ctx, productID)
	if err != nil {
		return nil, fmt.Errorf("catalog: 读取商品 %d 的当前发布包失败: %w", productID, err)
	}

	current := make([]Release, 0, len(raw))
	for i := range raw {
		if !raw[i].IsCurrent {
			continue
		}
		if raw[i].ProductID != productID {
			return nil, errs.Newf(errs.CodePLTInternal,
				"商品 %d 的当前发布包查询返回了商品 %d 的行（release %d），查询条件错位，拒绝使用",
				productID, raw[i].ProductID, raw[i].ID)
		}
		current = append(current, raw[i])
	}

	switch len(current) {
	case 0:
		return nil, ErrReleaseNotFound
	case 1:
		r := current[0]
		return &r, nil
	default:
		ids := make([]string, 0, len(current))
		for i := range current {
			ids = append(ids, strconv.FormatUint(current[i].ID, 10))
		}
		// 脏数据按内部错误（500）而非 409：409 意味着客户端可自行解决，
		// 而两个 published 版本只能由运营在库里核查发布事务后手工修复。
		return nil, errs.Newf(errs.CodePLTInternal,
			"商品 %d 有 %d 个当前发布包（ID: %s），数据异常需人工核查",
			productID, len(current), strings.Join(ids, ", ")).
			WithCause(ErrReleaseCurrentAmbiguous)
	}
}

// CompareVersions 按语义比较两个点分版本号。
//
// 规则：
//   - 以 "." 分段，每段按**十进制无符号整数**解析，逐段比较；
//   - 段数不同时，缺失段按 0 补齐，因此 "1.2" 与 "1.2.0" 相等；
//   - 不接受预发布标记（-rc1）与构建元数据（+build），也不接受 "v" 前缀。
//     版本号在进入系统前就应规范化为纯数字点分形式；比较器不做猜测，
//     解析失败一律返回错误，由调用方决定是拒绝展示还是报数据异常。
//
// 返回负数表示 a 旧于 b，0 表示相同，正数表示 a 新于 b。
func CompareVersions(a, b string) (int, error) {
	aSegs, err := parseVersionSegments(a)
	if err != nil {
		return 0, err
	}
	bSegs, err := parseVersionSegments(b)
	if err != nil {
		return 0, err
	}
	// 按较长的一段遍历，短的一侧缺失段补 0："1.2" 与 "1.2.0" 相等。
	for i := 0; i < max(len(aSegs), len(bSegs)); i++ {
		var aVal, bVal uint64
		if i < len(aSegs) {
			aVal = aSegs[i]
		}
		if i < len(bSegs) {
			bVal = bSegs[i]
		}
		switch {
		case aVal < bVal:
			return -1, nil
		case aVal > bVal:
			return 1, nil
		}
	}
	return 0, nil
}

// IsNewer 报告 a 是否比 b 更新。
//
// 版本号无法解析时返回 false（fail-closed）：「无法证明更新」不等于「确实更新」，
// 拿它去触发自动升级或展示「有新版本」可能把用户带到一份未规范化的配置上。
// 需要区分「相等/更旧」与「版本号非法」时，调用 CompareVersions 取错误。
func IsNewer(a, b Release) bool {
	cmp, err := CompareVersions(a.Version, b.Version)
	if err != nil {
		return false
	}
	return cmp > 0
}

// parseVersionSegments 把点分版本号解析为整数段。
//
// 错误一律映射内部错误：版本号来自库或审批快照，解析失败说明数据或适配器
// 有缺陷，不是用户入参问题（不应该是 422）。
func parseVersionSegments(version string) ([]uint64, error) {
	trimmed := strings.TrimSpace(version)
	if trimmed == "" {
		return nil, errs.New(errs.CodePLTInternal, "发布包版本号为空，无法比较")
	}
	parts := strings.Split(trimmed, ".")
	segs := make([]uint64, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			return nil, errs.Newf(errs.CodePLTInternal,
				"发布包版本号 %q 含空段（连续点或首尾点），无法比较", version)
		}
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return nil, errs.Newf(errs.CodePLTInternal,
				"发布包版本号 %q 的段 %q 不是合法非负整数，无法比较", version, part).
				WithCause(err)
		}
		segs = append(segs, n)
	}
	return segs, nil
}
