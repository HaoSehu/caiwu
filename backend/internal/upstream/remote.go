package upstream

// 供应商**远端实时数据**（余额 / 上游商品目录）的用例层。
//
// # 为什么这里不落库
//
// 本域**没有任何金额列**（model.go 包注释）：供应商余额由上游实时返回（C-UPS-003），
// 落库快照很快过期，运营据此做决策反而更危险。上游商品目录同理——它是对方系统的
// 真源，本地留副本只会制造「哪份是真的」的争论。因此两个端点都是**实时取数**，
// 不写任何表，也不需要迁移。
//
// # 为什么把「调用上游」做成注入的接口
//
// Go 侧目前**没有任何上游插件客户端**（services 域同样卡在这里，见 QUEUE 的
// 「services 剩余 18 个端点」）：真正的调用需要 provider 插件、凭据解密与
// 各家的响应适配，都不是本域能单方面决定的。把调用抽象成
// `SupplierRemoteReader` 后：
//
//   - HTTP 层、领域校验、分页与错误映射现在就能做完并测完（用内存替身驱动）；
//   - 具备客户端的环境注入真实实现即可上线，装配层不必再改本域代码；
//   - 没有客户端的环境注入 `UnavailableRemoteReader`，端点以 **502 + 明确原因**
//     拒绝——而不是伪造一个 `balance: "0.00"`。伪造零余额会让运营以为「上游欠费」，
//     进而做出错误的充值决定。
//
// 这与 sms 域 `UnavailableProviderClient` 的先例一致（internal/sms/provider.go）。
//
// # 为什么凭据不在本层
//
// `SupplierPluginBinding.SecretEncrypted` 读路径**永远为 nil**（读取查询有意不选
// secret_json，见 cmd/adapter/upstream.go 文件头）。真正的调用方需要凭据时，
// 必须经凭据层（`platform/apauth`）解密，这属于 reader 实现的职责；
// 本层只把「供应商 + 绑定」交给它，**既不解析也不记录**任何凭据。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// 远端取数的哨兵错误。
//
// 三者都映射到 HTTP 502（`UPS_REMOTE_UNAVAILABLE`），但 cause 不同，日志与
// detail 能直接指向该找谁：部署没接客户端 / 上游不可达 / 上游响应不合约定。
var (
	// ErrRemoteUnavailable 表示本部署没有接上游客户端（或上游不可达）。
	ErrRemoteUnavailable = errors.New("upstream: 供应商上游客户端未接入或不可达")
	// ErrRemoteBadPayload 表示上游响应不符合最小约定（缺字段、负价格等）。
	//
	// 与 ErrRemoteUnavailable 分开：前者要运维去接客户端/查网络，后者要
	// 对方修接口或我方修适配器，处置方向完全不同。
	ErrRemoteBadPayload = errors.New("upstream: 上游响应不符合约定")
)

// RemoteBalance 是供应商在上游的实时余额。
//
// `Available` 保留上游原文：不同 provider 的余额单位与精度各不相同（有的返回
// 「123.45 元」，有的返回「12345 分」，还有预付/后付两套语义），在本层统一换算
// 成「分」需要 understanding 对方的口径，属于 reader 实现的职责。
// `AvailableCents` 因此是**可空**的：reader 能给出整数分时才填，不能时留 nil，
// 本层绝不猜（猜错的分等于猜错的余额）。
type RemoteBalance struct {
	// Currency 币种（ISO 4217，如 CNY）。空串视为上游响应不合约定。
	Currency string
	// Available 上游返回的余额原文（可含货币单位之外的任意格式）。
	Available string
	// AvailableCents 可用余额（分）；nil 表示上游未给出或 reader 无法换算。
	AvailableCents *int64
	// CreditLimitCents 授信额度（分）；nil 表示上游未给出。
	CreditLimitCents *int64
	// UpdatedAt 上游给出的数据时刻；零值表示上游未给出，由本层补成取数时刻。
	UpdatedAt time.Time
}

// RemoteProduct 是上游商品目录里的一条商品。
//
// 只保留契约 `UpstreamProduct` 的五个字段：上游响应里的其它内容（配置项、
// 库存明细、价格梯度）既不在契约里，也可能含凭据形态的字段，一律不带出。
type RemoteProduct struct {
	// RemoteID 是上游侧商品标识（下单时必须原样带上）。
	RemoteID string
	// Name 是上游展示名。
	Name string
	// PriceCents 是上游售价（分）；nil 表示未给出。
	PriceCents *int64
	// Stock 是库存；nil 表示上游未给出（与「库存 0」严格区分）。
	Stock *int32
	// Region 是区域标识；nil 表示未给出。
	Region *string
}

// SupplierRemoteReader 是上游读取能力的**驱动契约**（由装配层注入实现）。
//
// 实现方必须保证：
//   - 方法返回的错误**不得**包含凭据、上游账号名、完整响应体（会进 problem 的
//     cause 与日志）；用 `ErrRemoteUnavailable` / `ErrRemoteBadPayload` 表达类别，
//     细节用 `fmt.Errorf("%w: ...", ...)` 附在 cause 上即可；
//   - **不得**把「上游没有商品」报成错误：返回空切片表示「拉到了但没有」，
//     与「拉不到」（error）严格区分——前者是正常空态，后者是 502；
//   - `Products` 返回的切片可以是 nil（本层按空处理），但不得返回半截结果。
type SupplierRemoteReader interface {
	// Balance 查询供应商在上游的实时余额。
	Balance(ctx context.Context, supplier Supplier, binding SupplierPluginBinding) (*RemoteBalance, error)
	// Products 拉取供应商在上游的**全量**商品目录快照（分页由本层做，理由见
	// SupplierRemoteService.Products）。
	Products(ctx context.Context, supplier Supplier, binding SupplierPluginBinding) ([]RemoteProduct, error)
}

// UnavailableRemoteReader 是**显式拒绝桩**。
//
// 所有能力都返回 `ErrRemoteUnavailable`。存在的意义是让「本部署没有上游客户端」
// 在类型系统里可见，而不是靠一个 nil 字段让读者猜；装配层既可以显式注入它，
// 也可以依赖构造器的 fail-closed 拒绝。
type UnavailableRemoteReader struct {
	// Reason 追加到 detail 后面的部署说明（如「UPSTREAM_CLIENT 未配置」）。
	Reason string
}

// Balance 显式拒绝。
func (r UnavailableRemoteReader) Balance(context.Context, Supplier, SupplierPluginBinding) (*RemoteBalance, error) {
	return nil, r.reject()
}

// Products 显式拒绝。
func (r UnavailableRemoteReader) Products(context.Context, Supplier, SupplierPluginBinding) ([]RemoteProduct, error) {
	return nil, r.reject()
}

func (r UnavailableRemoteReader) reject() error {
	if r.Reason == "" {
		return ErrRemoteUnavailable
	}
	return fmt.Errorf("%w（%s）", ErrRemoteUnavailable, r.Reason)
}

// SupplierRemotePage 是上游商品目录的分页结果。
//
// 不复用其它域的 Page 类型：跨域 import 被域隔离硬规则禁止；本域自己的
// `SupplierPage` 声明的是另一组字段，混用会让两处分页口径悄悄分叉。
type SupplierRemotePage struct {
	Items      []RemoteProduct
	Page       int32
	PageSize   int32
	Total      int64
	TotalPages int32
}

// SupplierRemoteService 是远端取数的用例层。
type SupplierRemoteService struct {
	suppliers *SupplierService
	bindings  *BindingService
	remote    SupplierRemoteReader
	// now 可注入时钟：上游未给出数据时刻时用它兜底，单测无需真实等待。
	now func() time.Time
}

// NewSupplierRemoteService 构造服务。
//
// **fail-closed**：任一依赖为 nil 直接拒绝构造。特别地 remote 为 nil 时不
// 「当成未配置」——那会让装配遗漏看起来像部署特性（502），而真正的缺口
// （忘了注入）永远不会在启动日志里出现。要表达「本部署没有客户端」，
// 显式注入 `UnavailableRemoteReader{}`。
func NewSupplierRemoteService(
	suppliers *SupplierService,
	bindings *BindingService,
	remote SupplierRemoteReader,
) (*SupplierRemoteService, error) {
	switch {
	case suppliers == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"upstream: SupplierService 不能为 nil（远端取数需要校验供应商存在性）")
	case bindings == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"upstream: BindingService 不能为 nil（远端取数需要选定路由绑定）")
	case remote == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"upstream: SupplierRemoteReader 不能为 nil（无客户端时请注入 UnavailableRemoteReader{}）")
	}
	return &SupplierRemoteService{
		suppliers: suppliers, bindings: bindings, remote: remote, now: time.Now,
	}, nil
}

// Balance 查询供应商的上游余额。
//
// 步骤：供应商存在（404）→ 有启用的绑定（422）→ 调上游（502）→ 结果校验。
// 停用的供应商**也允许**查询：运营排查「为什么把它停用」时正需要看上游现状；
// 但绑定必须是启用的——停用绑定代表已下线的关系，拿它去调用会让故障离原因更远。
func (s *SupplierRemoteService) Balance(ctx context.Context, supplierID uint64) (*RemoteBalance, error) {
	supplier, binding, err := s.resolve(ctx, supplierID)
	if err != nil {
		return nil, err
	}

	balance, err := s.remote.Balance(ctx, *supplier, *binding)
	if err != nil {
		return nil, remoteError(err)
	}
	if balance == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"upstream: 上游客户端返回空余额且无错误（适配器违约）")
	}
	if err := validateRemoteBalance(balance); err != nil {
		return nil, err
	}
	// **复制再改**，不原地改 reader 返回的对象：reader 可能返回共享指针
	// （例如进程内缓存），原地写会让并发请求之间互相覆盖时间戳，
	// race detector 也会在这里报错。
	out := *balance
	if out.UpdatedAt.IsZero() {
		// 契约 SupplierBalance.updated_at 必填。上游没给就用取数时刻：
		// 它诚实表达「这个数字是我们在这一刻拿到的」，而不是伪造上游时刻。
		out.UpdatedAt = s.now().UTC()
	} else {
		out.UpdatedAt = out.UpdatedAt.UTC()
	}
	return &out, nil
}

// Products 分页列出供应商的上游商品目录。
//
// # 为什么在本地分页
//
// 契约要求 `page` / `page_size` 分页，而上游接口没有（也不该有）我方语义的
// 分页：各家 provider 的分页参数、页大小上限、排序规则都不同，把它们硬映射
// 成我方契约会让「第 2 页」的边界随 provider 变化。因此 reader 一次取全量，
// 本层按稳定顺序（保持上游返回顺序）切页；`total` 是本次快照的真实条数。
//
// 对账口径：同一个请求内的 total 与当前页 items 来自**同一次**上游调用，
// 不会出现「列表 3 页、总数 1 页」的抖动。
func (s *SupplierRemoteService) Products(ctx context.Context, supplierID uint64, page, pageSize int32) (*SupplierRemotePage, error) {
	supplier, binding, err := s.resolve(ctx, supplierID)
	if err != nil {
		return nil, err
	}

	all, err := s.remote.Products(ctx, *supplier, *binding)
	if err != nil {
		return nil, remoteError(err)
	}
	if err := validateRemoteProducts(all); err != nil {
		return nil, err
	}

	page, pageSize = normalizeSupplierPaging(page, pageSize)
	total := int64(len(all))
	offset := int64(page-1) * int64(pageSize)
	if offset >= total {
		return &SupplierRemotePage{
			Items:      []RemoteProduct{},
			Page:       page,
			PageSize:   pageSize,
			Total:      total,
			TotalPages: supplierTotalPages(total, pageSize),
		}, nil
	}
	end := offset + int64(pageSize)
	if end > total {
		end = total
	}
	// pageSize 已归一化到 1..100（normalizeSupplierPaging），因此 end-offset 必在
	// int 区间内；转换只是给 make 的 cap 参数，不影响切片边界（索引仍是 int64）。
	items := make([]RemoteProduct, 0, int(end-offset))
	items = append(items, all[offset:end]...)
	return &SupplierRemotePage{
		Items:      items,
		Page:       page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: supplierTotalPages(total, pageSize),
	}, nil
}

// resolve 读取供应商并选定用于远端调用的绑定。
//
// 选路规则：启用绑定按 (priority DESC, id ASC) 取第一条——这是
// `ListBySupplier` 的既定排序，也是本域对外的唯一约定（binding.go：
// 「给出全部可用绑定 + 明确排序规则，让消费方自己决策」）。读操作不写任何
// 东西，因此「按优先级取第一条」不存在写错账号的风险，比 422 要求运营
// 人工消除歧义更实用。
func (s *SupplierRemoteService) resolve(ctx context.Context, supplierID uint64) (*Supplier, *SupplierPluginBinding, error) {
	// now 同样在检查之列：绕过构造函数手工拼 `&SupplierRemoteService{...}` 时
	// 它是 nil 函数，Balance 在上游未给时刻那一步会 `s.now()` panic——而且只在
	// 部分响应下 panic（reader 给了 updated_at 就没事），是比必然 panic 更难查的形态。
	if s == nil || s.suppliers == nil || s.bindings == nil || s.remote == nil || s.now == nil {
		return nil, nil, errs.New(errs.CodePLTInternal,
			"upstream: SupplierRemoteService 未初始化（必须用 NewSupplierRemoteService 构造）")
	}

	supplier, err := s.suppliers.Get(ctx, supplierID)
	if err != nil {
		return nil, nil, err
	}

	enabled, err := s.enabledBindings(ctx, supplierID)
	if err != nil {
		return nil, nil, err
	}
	if len(enabled) == 0 {
		// 422 而不是 502：这不是「上游不可达」，是**运营漏配**。
		// 报 502 会让运维去查网络，而真正要做的是去配置一个启用的绑定。
		return nil, nil, errs.Newf(errs.CodePLTValidationFailed,
			"供应商 %d（%s）没有启用的插件绑定，无法查询上游数据：请先在 /admin/upstream/bindings 配置并启用一条绑定",
			supplier.ID, supplier.Name)
	}
	// **必须优先选 production**：一个插件可按环境（production/sandbox）多绑，
	// 若只按 priority 取首条，生产请求可能落到 sandbox 账号（UPS-REBIND-ENV-ROUTE）。
	// 同环境内仍保持仓储的 (priority DESC, id ASC) 次序。
	pick := enabled[0]
	for i := range enabled {
		if enabled[i].Environment == EnvironmentProduction {
			pick = enabled[i]
			break
		}
	}
	return supplier, &pick, nil
}

// enabledBindings 取供应商的启用绑定，保持仓储的 (priority DESC, id ASC) 次序。
//
// 复用 `ListBySupplier` 而不是新增一条仓储方法：两者语义的差别只有
// 「是否过滤 status」，在内存里过滤能让排序规则只有一处真源
// （仓储保证顺序，本层不改动）。供应商的绑定数以个位数计，代价可忽略。
//
// 这里**再过滤一次** `Enabled()`：适配器契约要求只返回启用行，但漏写过滤
// 条件时宁可报「没配」也不能拿停用绑定去调用上游。
func (s *SupplierRemoteService) enabledBindings(ctx context.Context, supplierID uint64) ([]SupplierPluginBinding, error) {
	all, err := s.bindings.ListBySupplier(ctx, supplierID)
	if err != nil {
		return nil, err
	}
	enabled := make([]SupplierPluginBinding, 0, len(all))
	for i := range all {
		if all[i].Enabled() {
			enabled = append(enabled, all[i])
		}
	}
	return enabled, nil
}

// validateRemoteBalance 校验上游余额响应的最小约定。
//
// 币种与原文都为空说明读错了东西（例如拿到的是一段错误页的 HTML），
// 此时下发会让前端显示「余额 」——空白比 502 更难排查。
func validateRemoteBalance(b *RemoteBalance) error {
	if b.Currency == "" {
		return errs.New(errs.CodePLTInternal,
			"上游余额缺少币种（currency），拒绝下发：无法解释的数字不允许展示给运营").
			WithCause(ErrRemoteBadPayload)
	}
	if b.Available == "" {
		return errs.New(errs.CodePLTInternal,
			"上游余额缺少余额原文（available），拒绝下发").
			WithCause(ErrRemoteBadPayload)
	}
	return nil
}

// validateRemoteProducts 校验上游商品目录的最小约定。
//
// 逐条校验 RemoteID / Name 非空、金额与库存非负：这些字段是下游「按上游商品
// 下单」的输入，缺一项就会让开通落到错误的商品上，或让价格出现负数。
// 任意一条不合约定即整批拒绝——部分下发会让运营以为目录只有前面几条。
func validateRemoteProducts(items []RemoteProduct) error {
	for i := range items {
		it := &items[i]
		if it.RemoteID == "" {
			return errs.Newf(errs.CodePLTInternal,
				"上游商品第 %d 条缺少 remote_id，拒绝下发整批目录", i+1).WithCause(ErrRemoteBadPayload)
		}
		if it.Name == "" {
			return errs.Newf(errs.CodePLTInternal,
				"上游商品 %q 缺少名称，拒绝下发整批目录", it.RemoteID).WithCause(ErrRemoteBadPayload)
		}
		if it.PriceCents != nil && *it.PriceCents < 0 {
			return errs.Newf(errs.CodePLTInternal,
				"上游商品 %q 的价格为负数（%d 分），拒绝下发整批目录", it.RemoteID, *it.PriceCents).
				WithCause(ErrRemoteBadPayload)
		}
		if it.Stock != nil && *it.Stock < 0 {
			return errs.Newf(errs.CodePLTInternal,
				"上游商品 %q 的库存为负数（%d），拒绝下发整批目录", it.RemoteID, *it.Stock).
				WithCause(ErrRemoteBadPayload)
		}
	}
	return nil
}

// remoteError 给 reader 的错误补上上下文，**保留哨兵可判定性**。
//
// 用 `%w` 包装而不是转成 `*errs.Error`：`platform/errs` 没有 502 条目
// （本批不得改 platform/），把「上游不可达」硬塞成 PLT_INTERNAL 会让
// errs.WriteProblem 输出 500，把网关故障伪装成服务端 bug。HTTP 层据此用
// `errors.Is` 判出两个哨兵，统一以 502 + `UPS_REMOTE_UNAVAILABLE` 输出
// （与同域 `UPS_SUPPLIER_CODE_TAKEN` 的 409 做法一致，见 http.go）。
//
// 其余错误（真正的实现缺陷）原样向上，由 `errs.From` 归一为 500。
func remoteError(err error) error {
	return fmt.Errorf("upstream: 调用供应商上游失败: %w", err)
}
