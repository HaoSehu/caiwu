package catalog

// 营销组的读/写用例——`admin/marketing_groups`（2 条端点）。
//
// # 为什么在 catalog 域
//
// 营销组是**商品的集合**（「为会员等级折扣等营销规则提供商品分组」），
// 它圈的是 `catalog_products`，成员关系自带域内外键
// （`fk_mpgi_group` → `catalog_product_groups.id`、`fk_mpgi_product` →
// `catalog_products.id`）。按「外键只限域内」的原则，它属于 catalog。
// 未来的 marketing 域消费的是「某会员等级在某营销组上的折扣」
// （`identity_member_level_group_discounts`），那是另一张表、另一个域。
//
// # 表的选择（重要，与 SQL 文件同一结论）
//
// 本体 `catalog_product_groups`（000011，旧库 `marketing_product_groups`
// 按 TABLE-MAP.md 一对一改名带域前缀），成员 `catalog_product_group_items`。
// 000037 的 `marketing_product_groups` 与 000041 的
// `marketing_product_group_items` 是**第三/第二种同义表**，结构相近但
// 没有域内外键。本域只读写有外键的那一组——引用完整性不能靠两张表都写来
// 保证。表格取舍见 coordinatorTodo。
//
// # 三条写入不变量
//
//  1. **名称唯一**：撞 `uk_name` → 409（不是 500，也不是静默覆盖）；
//  2. **圈品必须存在**：请求里的每个 product_id 都必须是未软删商品。
//     圈一个不存在的 ID 会留下孤儿成员行（外键能挡，但错误信息只有约束名），
//     圈一个已软删商品等于给一个买不到的东西打折——两者都在落库前拒绝；
//  3. **建组与圈品同事务**：只建组不圈品会让运营在界面上看到「创建成功」
//     但组是空的，而重试会因为名称已存在变成 409。
//
// # 与旧实现的差异（显式记录，不静默改）
//
//   - 旧实现 `MarketingProductGroupService::create` **只建组不圈品**，
//     `product_ids` 走单独的 `syncProducts`（`PUT {group}/products`）。
//     契约 `adminCreateMarketingGroup` 的请求体带了 `product_ids`，本文件
//     按契约在同一次调用里建组 + 圈品；
//   - 旧的 `syncProducts` 用 `whereIn` 校验商品存在但**不排除软删**；
//     本文件排除软删（见不变量 2）；
//   - 旧的 `list()` 带 `withCount('items')` 返回 `items_count`，契约的
//     `MarketingGroup` 没有这个字段，本文件不返回（多返回一个字段会让
//     前端误以为它是契约的一部分）。

import (
	"context"
	"errors"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// 营销组相关的哨兵错误。
var (
	// ErrMarketingGroupNameConflict 表示名称已被占用（对外 409）。
	ErrMarketingGroupNameConflict = errors.New("catalog: 营销组名称已存在")
	// ErrMarketingGroupProductMissing 表示请求里有商品 ID 不存在或已软删（对外 409）。
	//
	// 409 而不是 422：成员缺失看似是「请求体里某个 product_id 无效」，但真正
	// 原因是**服务端数据变了**（商品在运营圈选后被删），客户端的处置与 409
	// 一致——刷新列表、换一个 ID 重试。
	ErrMarketingGroupProductMissing = errors.New("catalog: 请求中有商品不存在或已删除")
)

// 营销组字段的列宽 / 契约限制。
const (
	// marketingGroupNameMaxRunes 取 `catalog_product_groups.name VARCHAR(50)`
	// 与契约 `maxLength: 64` 的**较小者**。
	//
	// 与 `ApprovalCommentMaxRunes` 同一裁决：按列宽收紧，因为超长会在 SQL 层
	// 以 1406 变成 500，而运营只会看到「服务器错误」。契约的 64 比列宽宽，
	// 说明契约是后写的、没对齐表——登记进 coordinatorTodo 由协调者裁决
	// 是加宽列还是收紧契约。
	marketingGroupNameMaxRunes = 50
	// marketingGroupProductsMax 是单次创建最多圈的商品数。
	//
	// 契约没有声明上限。设 1000 的理由：建组与圈品同事务，一次插入上万行会
	// 让这个事务变成秒级长事务并持有大量行锁，期间任何并发建组都被阻塞；
	// 而正常运营一次圈品在几十个量级。超出的运营诉求应当用「先建组、
	// 再分批圈品」的路径解决（那需要另一条端点，登记进 coordinatorTodo）。
	marketingGroupProductsMax = 1000
)

// MarketingGroup 是营销组的领域视图。
type MarketingGroup struct {
	ID        uint64
	Name      string
	SortOrder uint32
	// ProductIDs 是成员商品 ID，升序。空切片（不是 nil）表示空组——
	// JSON 要输出 `[]` 而不是 `null`，否则前端 `for...of` 会炸。
	ProductIDs []uint64
	CreatedAt  *time.Time
}

// MarketingGroupCreateInput 是新建营销组的输入。
type MarketingGroupCreateInput struct {
	Name string
	// ProductIDs 可空；非空时每个 ID 必须是未软删商品。
	//
	// 允许重复（域层去重，保留首次出现顺序后排序）：调用方从多选框回传时
	// 重复 ID 很常见，把它们判成 422 属于无谓的严格。
	ProductIDs []uint64
}

// MarketingGroupReader 是营销组的读取能力。
type MarketingGroupReader interface {
	// ListMarketingGroups 返回全部营销组（含成员商品 ID），按 (sort_order, id) 升序。
	ListMarketingGroups(ctx context.Context) ([]MarketingGroup, error)
}

// MarketingGroupWriter 是营销组的写入能力。
//
// `Create` 是**一个事务**：建组 + 校验商品存在 + 圈品 + 回读成员，
// 四步同事务的理由见文件头不变量 3。
type MarketingGroupWriter interface {
	// CreateMarketingGroup 新建营销组并圈品，返回含成员的回读结果。
	//
	// 错误契约：
	//   - 名称冲突 → ErrMarketingGroupNameConflict
	//   - 商品不存在/已软删 → ErrMarketingGroupProductMissing
	//   - 其余原样返回（带内部原因），由 HTTP 层归一成 500
	CreateMarketingGroup(ctx context.Context, in MarketingGroupCreateInput) (*MarketingGroup, error)
}

// MarketingGroupService 是营销组用例层。
type MarketingGroupService struct {
	reader MarketingGroupReader
	writer MarketingGroupWriter
}

// NewMarketingGroupService 构造服务；两个依赖都必填（fail-closed）。
//
// 读与写拆成两个接口而不是合并：列表端点只需要 `reader`，装配层给小权限
// 的部署（只读运营账号）时可以只注入读实现。合并成一个接口会让「只读」
// 也必须实现一个永远返回「不支持」的写方法。
func NewMarketingGroupService(reader MarketingGroupReader, writer MarketingGroupWriter) (*MarketingGroupService, error) {
	switch {
	case reader == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: MarketingGroupReader 不能为 nil（服务装配缺失）")
	case writer == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: MarketingGroupWriter 不能为 nil（服务装配缺失）")
	}
	return &MarketingGroupService{reader: reader, writer: writer}, nil
}

// List 返回全部营销组。
//
// 不做分页、不做过滤：契约的响应是纯数组（`{data: [...]}`），加 `?page=` 会
// 让客户端以为支持翻页而实际被忽略。营销组是低频配置数据。
func (s *MarketingGroupService) List(ctx context.Context) ([]MarketingGroup, error) {
	if s == nil || s.reader == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: MarketingGroupService 未初始化（必须用 NewMarketingGroupService 构造）")
	}
	groups, err := s.reader.ListMarketingGroups(ctx)
	if err != nil {
		return nil, errs.Newf(errs.CodePLTInternal, "读取营销组失败（内部错误，已记录原因）").
			WithCause(err)
	}
	// 兜底把 nil 归一成空切片：适配器已保证，但这一层的调用方（HTTP）
	// 直接序列化，nil 会变成 `"data": null`。防线放在唯一出口。
	if groups == nil {
		groups = []MarketingGroup{}
	}
	for i := range groups {
		if groups[i].ProductIDs == nil {
			groups[i].ProductIDs = []uint64{}
		}
	}
	return groups, nil
}

// Create 新建营销组。
func (s *MarketingGroupService) Create(ctx context.Context, in MarketingGroupCreateInput) (*MarketingGroup, error) {
	if s == nil || s.writer == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: MarketingGroupService 未初始化（必须用 NewMarketingGroupService 构造）")
	}
	normalized, err := normalizeMarketingGroupCreateInput(in)
	if err != nil {
		return nil, err
	}
	group, err := s.writer.CreateMarketingGroup(ctx, normalized)
	if err != nil {
		return nil, classifyMarketingGroupError(err)
	}
	if group == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: 新建营销组后未返回营销组行（适配器实现缺陷）")
	}
	if group.ProductIDs == nil {
		group.ProductIDs = []uint64{}
	}
	return group, nil
}

// normalizeMarketingGroupCreateInput 归一化并校验创建输入。
func normalizeMarketingGroupCreateInput(in MarketingGroupCreateInput) (MarketingGroupCreateInput, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return in, errs.New(errs.CodePLTValidationFailed, "营销组名称不能为空").
			WithFields(errs.FieldError{Field: "name", Message: "必填"})
	}
	if length := len([]rune(name)); length > marketingGroupNameMaxRunes {
		return in, errs.Newf(errs.CodePLTValidationFailed,
			"name 不得超过 %d 个字符（当前 %d）", marketingGroupNameMaxRunes, length).
			WithFields(errs.FieldError{Field: "name", Message: "超过长度上限"})
	}
	in.Name = name

	ids, err := normalizeMarketingGroupProductIDs(in.ProductIDs)
	if err != nil {
		return in, err
	}
	in.ProductIDs = ids
	return in, nil
}

// normalizeMarketingGroupProductIDs 去重并校验商品 ID 列表。
//
// 顺序**不保留调用方顺序**：成员关系的语义是集合，回显顺序以 `product_id`
// 升序为准（与查询的 ORDER BY 一致）。保留调用方顺序会让「响应里的
// product_ids 与下次列表查询的顺序不同」，前端做数组比较时会误判成变更。
func normalizeMarketingGroupProductIDs(ids []uint64) ([]uint64, error) {
	if len(ids) == 0 {
		return []uint64{}, nil
	}
	seen := make(map[uint64]struct{}, len(ids))
	out := make([]uint64, 0, len(ids))
	for _, id := range ids {
		if id == 0 {
			return nil, errs.New(errs.CodePLTValidationFailed,
				"product_ids 含非法值 0").
				WithFields(errs.FieldError{Field: "product_ids", Message: "含非法值 0"})
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(out) > marketingGroupProductsMax {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"product_ids 最多 %d 个（当前 %d）", marketingGroupProductsMax, len(out)).
			WithFields(errs.FieldError{Field: "product_ids", Message: "超过数量上限"})
	}
	return out, nil
}

// classifyMarketingGroupError 把哨兵错误翻译成对外业务码。
func classifyMarketingGroupError(err error) error {
	switch {
	case errors.Is(err, ErrMarketingGroupNameConflict):
		return errs.New(errs.CodeIDNConflict, "营销组名称已存在，请换一个名称")
	case errors.Is(err, ErrMarketingGroupProductMissing):
		// 409 而不是 422：成员缺失看似是「请求体里某个 product_id 无效」，
		// 但真正原因是**服务端数据变了**（商品在运营圈选后被删），客户端的
		// 处置与 409 一致——刷新列表、换一个 ID 重试，而不是「改参数格式」。
		// 复用 `CodeIDNConflict`（标题「当前状态不允许该操作」）与
		// `release_write.go` / `group_write.go` 同一先例；协调者补 CAT 域的
		// 冲突码后只需改这一处。已登记进 coordinatorTodo。
		return errs.New(errs.CodeIDNConflict,
			"请求中有商品不存在或已删除，请刷新商品列表后重试")
	default:
		return errs.Newf(errs.CodePLTInternal, "营销组写路径失败（内部错误，已记录原因）").
			WithCause(err)
	}
}
