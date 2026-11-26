package adapter

// upstream 域仓储适配器：供应商主数据（读）与「供应商 × 插件 × 环境」绑定。
//
// # 域接口是什么
//
//   - `upstream.SupplierRepository`（internal/upstream/supplier.go:34）**只读**：
//     GetByID / GetByCode / List / Count。供应商的写路径（新建/改名/停用）由管理端
//     批次实现（同文件 :5-13 的注释），本批**没有** Insert 可适配。
//   - `upstream.BindingRepository`（internal/upstream/binding.go:38）：GetByID /
//     ListBySupplier / FindByTriple / Insert / UpdateStatus / RecordCheck。
//   - 另实现 `upstream.SupplierLookup`（binding.go:58）：绑定服务只需要「按 ID 取
//     一个」，适配器用同一个 dbgen 对象实现两个接口即可（binding.go:53-57）。
//   - 额外暴露 `ListEnabledBindingsBySupplier`：运行时选路只认 status=1 的绑定
//     （db/queries/upstream/upstream.sql:104-118），它不属于域接口——选路策略归
//     消费方；但把它留在这里，消费方不必自己摸 `db/gen`。
//
// # 为什么有手写 SQL
//
// 本批硬约束不允许改 `db/queries` 与 `db/gen`（生成物），而域契约要求的东西 sqlc
// 查询覆盖不全：
//
//  1. `SupplierFilter.Keyword`（supplier.go:49-53）要匹配名称/编码/联系人，
//     `ListSuppliers` / `CountSuppliers` 只支持 status 过滤。且域契约要求 List 与
//     Count **使用同一套过滤条件**（supplier.go:31-33），所以两者共用
//     `upstreamSupplierWhere` 生成的同一段 WHERE，避免「分页最后一页为空」。
//  2. `FindByTriple`（binding.go:44）没有对应 sqlc 查询。
//  3. `UpdateStatus`（binding.go:48）要持久化 `updated_by`，而
//     `UpdateBindingStatus`（db/gen/upstream.sql.go:522-542）只写 status/updated_at，
//     直接用它会把操作人静默丢掉。
//  4. `RecordCheck`（binding.go:49）契约要求「无行返回 ErrBindingNotFound」，
//     而 `RecordBindingCheck` 是 `:exec`（db/gen/upstream.sql.go:512-520），拿不到
//     受影响行数。
//
// 手写 SQL 只出现在上述缺口；其余一律走 sqlc 生成函数（函数名/参数名照抄）。
// 项目允许 sqlc + 手写 SQL，禁止的是 ORM（docs/ENGINEERING.md §2）。
//
// # 关于 code 唯一键与 ErrSupplierCodeTaken
//
// `upstream_suppliers.code` 是唯一键（迁移 000013 `uk_code`）。任务要求把 Insert 的
// 1062 翻译成 `ErrSupplierCodeTaken` 之类的域错误——但本域**目前没有 Insert 仓储
// 方法**，域内也**没有登记**该哨兵（supplier.go:158-161 明确写着「域内目前没有
// 登记 UPS_SUPPLIER_CODE_TAKEN，登记后应替换这里」），且本批不允许改 `internal/`。
// 在适配器里另造一个同名的包级错误只会制造「两个 ErrSupplierCodeTaken」，调用方
// 用 `errors.Is` 永远匹配不上域哨兵——比不做更糟。因此本批**不提供** InsertSupplier，
// 等域补上写契约与哨兵后一并实现；届时应复用本文件已有的 `isDuplicateKey`。
//
// # 金额 / 时间 / 密文
//
//   - 本域**没有金额列**（model.go:19-21），无可搬运。
//   - 时间列 DATETIME(3) 由 sqlc 生成 `sql.NullTime`；这里只做 NULL ↔ `*time.Time`，
//     **不做任何时区换算**（驱动按 UTC 解析），也不把 NULL 伪造成零值时间。
//   - `secret_json` 是整块密文。读取查询（GetBindingByID / List*）**有意不选它**
//     （upstream.sql:80-87），因此回读得到的 `SecretEncrypted` 恒为 nil——这是设计，
//     不是遗漏；「配没配」看 `HasSecretJSON`。写入时原样搬运，不 trim、不解码。
//
// # 关于事务
//
// 两个仓储接口都**没有 InTx**。适配器仍实现 `queries` / `executor` 的 txScope
// 查询：若消费方已在同一 ctx 上开启事务（例如另一个域通过 finance 的 InTx
// 建立的作用域），本域的读写会走同一事务，不会在别人事务中途另开连接提交。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/upstream"
)

// errUpstreamAdapterNotReady 是零值适配器（绕过构造函数）调用任何方法时的错误。
//
// 把「装配错误」报成普通 error 而不是让 nil 指针 panic：panic 在 HTTP
// handler 里会被兜底成 500，把装配问题伪装成「服务端 bug」。
var errUpstreamAdapterNotReady = errors.New(
	"adapter: upstream 仓储适配器未初始化（请用 NewUpstreamSupplierRepo / NewUpstreamBindingRepo 构造）")

// upstreamStore 是两个适配器共用的连接与 Queries。
type upstreamStore struct {
	db *sql.DB
	q  *dbgen.Queries
}

// newUpstreamStore 构造共用存储；nil DB 必须在这里拒绝（fail-closed）。
func newUpstreamStore(db *sql.DB) (*upstreamStore, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &upstreamStore{db: db, q: dbgen.New(db)}, nil
}

// queries 返回「当前应当使用的 Queries」：ctx 上挂了事务作用域就用事务的。
func (s *upstreamStore) queries(ctx context.Context) *dbgen.Queries {
	if sc := scopeFrom(ctx); sc != nil && sc.q != nil {
		return sc.q
	}
	return s.q
}

// upstreamExecer 是手写 SQL 需要的最小执行面，`*sql.DB` 与 `*sql.Tx` 都满足。
type upstreamExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// executor 返回手写 SQL 应使用的执行器：事务作用域优先，否则用 DB。
func (s *upstreamStore) executor(ctx context.Context) upstreamExecer {
	if sc := scopeFrom(ctx); sc != nil && sc.tx != nil {
		return sc.tx
	}
	return s.db
}

// UpstreamSupplierRepo 把 `dbgen.Queries` 的供应商查询适配成
// `upstream.SupplierRepository` 与 `upstream.SupplierLookup`。
type UpstreamSupplierRepo struct {
	store upstreamStore
}

// NewUpstreamSupplierRepo 构造供应商读仓储。
func NewUpstreamSupplierRepo(db *sql.DB) (*UpstreamSupplierRepo, error) {
	store, err := newUpstreamStore(db)
	if err != nil {
		return nil, err
	}
	return &UpstreamSupplierRepo{store: *store}, nil
}

// 编译期断言：适配器必须真的满足域仓储契约（签名漂移在编译期暴露）。
var _ upstream.SupplierRepository = (*UpstreamSupplierRepo)(nil)

// 编译期断言：同一个适配器也要能被注入 BindingService 作为 SupplierLookup，
// 否则装配层还得再写一个只做「按 ID 取一个」的转发对象（binding.go:53-57）。
var _ upstream.SupplierLookup = (*UpstreamSupplierRepo)(nil)

// ready 报告适配器是否已经过构造函数装配。
func (r *UpstreamSupplierRepo) ready() bool {
	return r != nil && r.store.db != nil && r.store.q != nil
}

// GetByID 按主键读供应商（含停用；详情页必须能看到停用供应商）。
func (r *UpstreamSupplierRepo) GetByID(ctx context.Context, id uint64) (*upstream.Supplier, error) {
	if !r.ready() {
		return nil, errUpstreamAdapterNotReady
	}
	row, err := r.store.queries(ctx).GetSupplierByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 域哨兵，不是 (nil, nil)：服务层要在下一跳解引用前区分「没有这一行」。
			return nil, upstream.ErrSupplierNotFound
		}
		return nil, fmt.Errorf("adapter: 读取供应商 %d 失败: %w", id, err)
	}
	return upSupplierFromRow(&row)
}

// LookupSupplier 是 `upstream.SupplierLookup` 的实现，语义与 GetByID 一致
// （binding.go:58-61 明确「无行返回 ErrSupplierNotFound」）。
func (r *UpstreamSupplierRepo) LookupSupplier(ctx context.Context, id uint64) (*upstream.Supplier, error) {
	return r.GetByID(ctx, id)
}

// GetByCode 按编码读供应商（编码全局唯一，uk_code）。
func (r *UpstreamSupplierRepo) GetByCode(ctx context.Context, code string) (*upstream.Supplier, error) {
	if !r.ready() {
		return nil, errUpstreamAdapterNotReady
	}
	row, err := r.store.queries(ctx).GetSupplierByCode(ctx, code)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, upstream.ErrSupplierNotFound
		}
		return nil, fmt.Errorf("adapter: 按编码 %q 读取供应商失败: %w", code, err)
	}
	return upSupplierFromRow(&row)
}

// List 按过滤条件分页列出供应商（sort_order ASC, id ASC；与 idx_status_sort 一致）。
//
// 不走 sqlc `ListSuppliers`：它不支持 keyword（见文件头 §手写 SQL）。列表行不含
// notes（与 sqlc 查询一致，upstream.sql:32-47），详情走 GetByID。
func (r *UpstreamSupplierRepo) List(ctx context.Context, filter upstream.SupplierFilter, limit, offset int32) ([]upstream.Supplier, error) {
	if !r.ready() {
		return nil, errUpstreamAdapterNotReady
	}
	whereSQL, wargs := upstreamSupplierWhere(filter)
	query := upstreamSelectSupplierSQL + whereSQL + upstreamSupplierOrderLimitSQL
	args := make([]any, 0, len(wargs)+2)
	args = append(args, wargs...)
	args = append(args, limit, offset)

	rows, err := r.store.executor(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询供应商列表失败: %w", err)
	}
	defer rows.Close()

	items := make([]upstream.Supplier, 0, 8)
	for rows.Next() {
		var (
			id                                      uint64
			name, code                              string
			contactName, contactPhone, contactEmail sql.NullString
			website                                 sql.NullString
			status                                  int8
			sortOrder                               int32
			createdAt, updatedAt                    sql.NullTime
		)
		if err := rows.Scan(
			&id, &name, &code,
			&contactName, &contactPhone, &contactEmail, &website,
			&status, &sortOrder, &createdAt, &updatedAt,
		); err != nil {
			return nil, fmt.Errorf("adapter: 扫描供应商行失败: %w", err)
		}
		domainStatus, err := upstream.SupplierStatusFromDB(status)
		if err != nil {
			return nil, fmt.Errorf("adapter: 供应商 %d 状态无法映射: %w", id, err)
		}
		items = append(items, upstream.Supplier{
			ID:           id,
			Name:         name,
			Code:         code,
			ContactName:  upNullToStringPtr(contactName),
			ContactPhone: upNullToStringPtr(contactPhone),
			ContactEmail: upNullToStringPtr(contactEmail),
			Website:      upNullToStringPtr(website),
			Status:       domainStatus,
			SortOrder:    sortOrder,
			// 列表查询有意不选 notes（长文本），由详情补齐。
			Notes:     nil,
			CreatedAt: upNullToTimePtr(createdAt),
			UpdatedAt: upNullToTimePtr(updatedAt),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历供应商结果集失败: %w", err)
	}
	return items, nil
}

// Count 统计符合过滤条件的供应商总数。
//
// WHERE 与 List 由同一个 `upstreamSupplierWhere` 生成——域契约要求两者逐字一致
// （supplier.go:31-33），否则分页元数据与实际条数不符。
func (r *UpstreamSupplierRepo) Count(ctx context.Context, filter upstream.SupplierFilter) (int64, error) {
	if !r.ready() {
		return 0, errUpstreamAdapterNotReady
	}
	whereSQL, args := upstreamSupplierWhere(filter)
	var total int64
	if err := r.store.executor(ctx).QueryRowContext(ctx, upstreamCountSupplierSQL+whereSQL, args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("adapter: 统计供应商失败: %w", err)
	}
	return total, nil
}

// UpstreamBindingRepo 把 `dbgen.Queries` 的绑定查询适配成
// `upstream.BindingRepository`。
type UpstreamBindingRepo struct {
	store upstreamStore
}

// NewUpstreamBindingRepo 构造绑定仓储。
func NewUpstreamBindingRepo(db *sql.DB) (*UpstreamBindingRepo, error) {
	store, err := newUpstreamStore(db)
	if err != nil {
		return nil, err
	}
	return &UpstreamBindingRepo{store: *store}, nil
}

// 编译期断言：适配器必须真的满足域仓储契约。
var _ upstream.BindingRepository = (*UpstreamBindingRepo)(nil)

// ready 报告适配器是否已经过构造函数装配。
func (r *UpstreamBindingRepo) ready() bool {
	return r != nil && r.store.db != nil && r.store.q != nil
}

// GetByID 按主键读绑定（含停用）。
func (r *UpstreamBindingRepo) GetByID(ctx context.Context, id uint64) (*upstream.SupplierPluginBinding, error) {
	if !r.ready() {
		return nil, errUpstreamAdapterNotReady
	}
	row, err := r.store.queries(ctx).GetBindingByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, upstream.ErrBindingNotFound
		}
		return nil, fmt.Errorf("adapter: 读取供应商插件绑定 %d 失败: %w", id, err)
	}
	return upBindingFromDetailRow(&row)
}

// ListBySupplier 列出某供应商的全部绑定（含停用），仓储已按
// (priority DESC, id ASC) 排序（upstream.sql:89-102）。
func (r *UpstreamBindingRepo) ListBySupplier(ctx context.Context, supplierID uint64) ([]upstream.SupplierPluginBinding, error) {
	if !r.ready() {
		return nil, errUpstreamAdapterNotReady
	}
	rows, err := r.store.queries(ctx).ListBindingsBySupplier(ctx, supplierID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询供应商 %d 的绑定失败: %w", supplierID, err)
	}
	items := make([]upstream.SupplierPluginBinding, 0, len(rows))
	for i := range rows {
		item, err := upBindingFromListRow(&rows[i])
		if err != nil {
			return nil, err
		}
		items = append(items, *item)
	}
	return items, nil
}

// ListEnabledBindingsBySupplier 只返回 status=1 的绑定（priority DESC, id ASC）。
//
// **不在域接口里**：域明确把「挑哪一条」留给消费方（binding.go:14-18），本方法
// 只是把 db/gen 的 `ListEnabledBindingsBySupplier` 暴露给装配层，避免消费方直接
// 依赖生成物。返回空集 = 该供应商无可调通道，**不得**回落到停用绑定。
func (r *UpstreamBindingRepo) ListEnabledBindingsBySupplier(ctx context.Context, supplierID uint64) ([]upstream.SupplierPluginBinding, error) {
	if !r.ready() {
		return nil, errUpstreamAdapterNotReady
	}
	rows, err := r.store.queries(ctx).ListEnabledBindingsBySupplier(ctx, supplierID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询供应商 %d 的启用绑定失败: %w", supplierID, err)
	}
	items := make([]upstream.SupplierPluginBinding, 0, len(rows))
	for i := range rows {
		item, err := upBindingFromEnabledRow(&rows[i])
		if err != nil {
			return nil, err
		}
		items = append(items, *item)
	}
	return items, nil
}

// FindByTriple 按唯一键三元组查绑定；无行返回 ErrBindingNotFound。
//
// sqlc 没有对应查询（见文件头 §手写 SQL），列清单与 `GetBindingByID` 逐字一致，
// 扫描目标复用生成行类型，转换函数与详情路径共用。
func (r *UpstreamBindingRepo) FindByTriple(ctx context.Context, supplierID, pluginID uint64, environment string) (*upstream.SupplierPluginBinding, error) {
	if !r.ready() {
		return nil, errUpstreamAdapterNotReady
	}
	var row dbgen.GetBindingByIDRow
	err := r.store.executor(ctx).QueryRowContext(ctx, upstreamSelectBindingByTripleSQL,
		supplierID, pluginID, environment,
	).Scan(
		&row.ID,
		&row.SupplierID,
		&row.PluginID,
		&row.ProviderKey,
		&row.Environment,
		&row.Status,
		&row.Priority,
		&row.BaseUrl,
		&row.AccountName,
		&row.ConfigJson,
		&row.HasSecretJson,
		&row.LastCheckedAt,
		&row.LastCheckStatus,
		&row.LastCheckError,
		&row.CreatedBy,
		&row.UpdatedBy,
		&row.CreatedAt,
		&row.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, upstream.ErrBindingNotFound
		}
		return nil, fmt.Errorf("adapter: 按唯一键查询供应商 %d 的绑定失败: %w", supplierID, err)
	}
	return upBindingFromDetailRow(&row)
}

// Insert 写入一条新绑定并回填 ID。
//
// # 唯一键冲突 → ErrBindingExists，FK 失败 → ErrSupplierNotFound
//
//   - `uk_supplier_plugin_env` 冲突抛 MySQL 1062，必须翻译成 `ErrBindingExists`，
//     不能把驱动原始错误透出去（binding.go:34-37）；禁止 ON DUPLICATE KEY UPDATE，
//     那会连带覆盖凭据密文（upstream.sql:120-131）。
//   - `fk_binding_supplier` 失败抛 1452（供应商被并发删除），翻译成
//     `ErrSupplierNotFound`（binding.go:37-39）——本域没有删除用例，但 ETL 与运维
//     脚本会有。
//
// # 回填范围
//
// 只回填 ID：`created_at` / `updated_at` 走列默认值（upstream.sql:131），
// 域服务在调用前已用自身时钟填过这两个字段；再回读一次反而会把有意不返回的
// `SecretEncrypted` 冲成 nil，并让「已插入」与「回读失败」难以区分。
func (r *UpstreamBindingRepo) Insert(ctx context.Context, binding *upstream.SupplierPluginBinding) error {
	if !r.ready() {
		return errUpstreamAdapterNotReady
	}
	if binding == nil {
		return errors.New("adapter: 绑定不能为 nil")
	}
	createdBy, err := upUint64PtrToNull(binding.CreatedBy)
	if err != nil {
		return fmt.Errorf("adapter: 绑定的 created_by 非法: %w", err)
	}
	updatedBy, err := upUint64PtrToNull(binding.UpdatedBy)
	if err != nil {
		return fmt.Errorf("adapter: 绑定的 updated_by 非法: %w", err)
	}
	res, err := r.store.queries(ctx).InsertBinding(ctx, dbgen.InsertBindingParams{
		SupplierID:    binding.SupplierID,
		PluginID:      binding.PluginID,
		ProviderKey:   binding.ProviderKey,
		Environment:   binding.Environment,
		Status:        uint8(binding.Status),
		Priority:      binding.Priority,
		BaseUrl:       upStringPtrToNull(binding.BaseURL),
		AccountName:   upStringPtrToNull(binding.AccountName),
		ConfigJson:    jsonToPtr(binding.ConfigJSON),
		SecretJson:    upStringPtrToNull(binding.SecretEncrypted),
		HasSecretJson: jsonToPtr(binding.HasSecretJSON),
		CreatedBy:     createdBy,
		UpdatedBy:     updatedBy,
	})
	if err != nil {
		switch {
		case isDuplicateKey(err):
			return fmt.Errorf("adapter: 供应商 %d 的绑定唯一键冲突: %w", binding.SupplierID, upstream.ErrBindingExists)
		case isForeignKeyViolation(err):
			return fmt.Errorf("adapter: 供应商 %d 不存在（外键约束失败）: %w", binding.SupplierID, upstream.ErrSupplierNotFound)
		default:
			return fmt.Errorf("adapter: 写入供应商 %d 的绑定失败: %w", binding.SupplierID, err)
		}
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("adapter: 读取绑定自增 ID 失败: %w", err)
	}
	if id <= 0 {
		return fmt.Errorf("adapter: 插入绑定后得到非法自增 ID %d", id)
	}
	binding.ID = uint64(id)
	return nil
}

// UpdateStatus 更新绑定状态；无行返回 ErrBindingNotFound。
//
// 手写 SQL 而不是 `UpdateBindingStatus`：后者不写 `updated_by`
// （db/gen/upstream.sql.go:522-542），直接用它会让域服务传进来的操作人
// 静默丢失，审计链断掉。`updated_at` 始终显式写入非 NULL 值，禁止把时间清空
// （upstream.sql:66-77 的同款约束）。
func (r *UpstreamBindingRepo) UpdateStatus(ctx context.Context, id uint64, status upstream.BindingStatus, updatedBy *uint64, now time.Time) error {
	if !r.ready() {
		return errUpstreamAdapterNotReady
	}
	updatedByNull, err := upUint64PtrToNull(updatedBy)
	if err != nil {
		return fmt.Errorf("adapter: 绑定的 updated_by 非法: %w", err)
	}
	res, err := r.store.executor(ctx).ExecContext(ctx, upstreamUpdateBindingStatusSQL,
		uint8(status),
		sql.NullTime{Time: now, Valid: true},
		updatedByNull,
		id,
	)
	if err != nil {
		return fmt.Errorf("adapter: 更新供应商插件绑定 %d 状态失败: %w", id, err)
	}
	return r.requireAffected(ctx, id, res)
}

// RecordCheck 写入最近检查结果；无行返回 ErrBindingNotFound。
//
// 手写 SQL 而不是 `RecordBindingCheck`：后者是 `:exec`，拿不到受影响行数，
// 无法区分「行不存在」与「已写入」（binding.go:49 要求前者报
// ErrBindingNotFound）。errSummary 为 nil 即写 NULL；`last_checked_at` 始终非 NULL，
// 传 NULL 会清空上次检查时间（upstream.sql:149-160）。
func (r *UpstreamBindingRepo) RecordCheck(ctx context.Context, id uint64, status upstream.CheckStatus, errSummary *string, checkedAt time.Time) error {
	if !r.ready() {
		return errUpstreamAdapterNotReady
	}
	res, err := r.store.executor(ctx).ExecContext(ctx, upstreamRecordBindingCheckSQL,
		sql.NullTime{Time: checkedAt, Valid: true},
		sql.NullString{String: string(status), Valid: true},
		upStringPtrToNull(errSummary),
		id,
	)
	if err != nil {
		return fmt.Errorf("adapter: 记录供应商插件绑定 %d 的检查结果失败: %w", id, err)
	}
	return r.requireAffected(ctx, id, res)
}

// requireAffected 在受影响行数为 0 时区分「行不存在」与「值未变化」。
//
// MySQL 默认返回 **changed rows** 而不是 matched rows（除非 DSN 打开
// clientFoundRows）：对同一状态重放、或检查结果与上次完全相同时，合法写入也会
// 得到 0。此时回查一次主键：行在 → 视为成功（幂等重放），行不在 →
// ErrBindingNotFound。回查只在 0 行时发生，正常路径没有额外往返。
func (r *UpstreamBindingRepo) requireAffected(ctx context.Context, id uint64, res sql.Result) error {
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("adapter: 读取绑定 %d 的受影响行数失败: %w", id, err)
	}
	if affected > 0 {
		return nil
	}
	if _, err := r.GetByID(ctx, id); err != nil {
		if errors.Is(err, upstream.ErrBindingNotFound) {
			return upstream.ErrBindingNotFound
		}
		return err
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// SQL（手写补齐，缺口见文件头）
// ─────────────────────────────────────────────────────────────

// upstreamSelectSupplierSQL 是供应商列表的列清单（**不含 notes**，与
// db/queries/upstream/upstream.sql:42-44 的 ListSuppliers 逐列一致）。
const upstreamSelectSupplierSQL = `
SELECT id, name, code, contact_name, contact_phone, contact_email, website,
       status, sort_order, created_at, updated_at
FROM upstream_suppliers`

// upstreamSupplierOrderLimitSQL 与 sqlc ListSuppliers 的排序/分页逐字一致：
// sort_order 不唯一，必须加 id 兜底，否则翻页会重复或漏行。
const upstreamSupplierOrderLimitSQL = `
ORDER BY sort_order ASC, id ASC
LIMIT ? OFFSET ?`

// upstreamCountSupplierSQL 的 WHERE 由 upstreamSupplierWhere 与 List 共用。
const upstreamCountSupplierSQL = `SELECT COUNT(*) FROM upstream_suppliers`

// upstreamBindingSelectColumns 与 sqlc GetBindingByID 的列清单逐字一致
// （有意不含 secret_json 密文）。
const upstreamBindingSelectColumns = `id, supplier_id, plugin_id, provider_key, environment, status, priority,
       base_url, account_name, config_json, has_secret_json,
       last_checked_at, last_check_status, last_check_error,
       created_by, updated_by, created_at, updated_at`

// upstreamSelectBindingByTripleSQL 是 FindByTriple 的查询（uk_supplier_plugin_env）。
const upstreamSelectBindingByTripleSQL = `
SELECT ` + upstreamBindingSelectColumns + `
FROM upstream_supplier_plugin_bindings
WHERE supplier_id = ? AND plugin_id = ? AND environment = ?`

// upstreamUpdateBindingStatusSQL 比 sqlc 版本多写 updated_by（审计字段）。
const upstreamUpdateBindingStatusSQL = `
UPDATE upstream_supplier_plugin_bindings
SET status = ?, updated_at = ?, updated_by = ?
WHERE id = ?`

// upstreamRecordBindingCheckSQL 与 sqlc RecordBindingCheck 同列，但用
// ExecContext + RowsAffected 以便报 ErrBindingNotFound。
const upstreamRecordBindingCheckSQL = `
UPDATE upstream_supplier_plugin_bindings
SET last_checked_at = ?, last_check_status = ?, last_check_error = ?
WHERE id = ?`

// upstreamLikeEscapeChar 是 LIKE 的显式转义符。
//
// 不用反斜杠：`NO_BACKSLASH_ESCAPES` 模式下反斜杠不是转义符，`ESCAPE '\'` 本身
// 会解析失败。`!` 在两种模式下都是普通字符，行为确定。
const upstreamLikeEscapeChar = "!"

// upstreamSupplierWhere 生成 List 与 Count **共用**的 WHERE 片段与参数。
//
// 条件顺序固定（keyword 在前、status 在后），保证两条 SQL 的占位符与参数顺序
// 完全一致；没有条件时返回空串（不是 " WHERE 1=1"，避免无谓的表达式）。
func upstreamSupplierWhere(filter upstream.SupplierFilter) (whereSQL string, whereArgs []any) {
	conds := make([]string, 0, 2)
	args := make([]any, 0, 4)

	// 域契约（supplier.go:49-53）：Keyword 匹配名称、编码与联系人。
	// 旧实现只匹配 name/code（backend/app/Services/Admin/V2/AdminConfigurationV2QueryService.php:225-231），
	// 域注释把联系人一并纳入，以域契约为准。
	if keyword := strings.TrimSpace(filter.Keyword); keyword != "" {
		pattern := "%" + upstreamEscapeLike(keyword) + "%"
		conds = append(conds, "(name LIKE ? ESCAPE '"+upstreamLikeEscapeChar+"'"+
			" OR code LIKE ? ESCAPE '"+upstreamLikeEscapeChar+"'"+
			" OR contact_name LIKE ? ESCAPE '"+upstreamLikeEscapeChar+"')")
		args = append(args, pattern, pattern, pattern)
	}
	// Status 为 nil = 不筛选；指针非 nil 才加条件，0（停用）不能被当成「不筛选」。
	if filter.Status != nil {
		conds = append(conds, "status = ?")
		args = append(args, int64(*filter.Status))
	}

	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// upstreamEscapeLike 转义 LIKE 通配符，使关键字按字面量匹配。
//
// 顺序要紧：先转义转义符自身，再转义 `%` 与 `_`，否则会产生「二次转义」
// （`!` → `!!` 后再被 `%` 规则命中不会发生，但反过来会）。
func upstreamEscapeLike(s string) string {
	return strings.NewReplacer(
		upstreamLikeEscapeChar, upstreamLikeEscapeChar+upstreamLikeEscapeChar,
		"%", upstreamLikeEscapeChar+"%",
		"_", upstreamLikeEscapeChar+"_",
	).Replace(s)
}

// ─────────────────────────────────────────────────────────────
// 行 → 域模型（只搬运字段，不做业务判断）
// ─────────────────────────────────────────────────────────────

// upSupplierFromRow 把 sqlc 供应商行转成域模型。
func upSupplierFromRow(row *dbgen.UpstreamSupplier) (*upstream.Supplier, error) {
	status, err := upstream.SupplierStatusFromDB(row.Status)
	if err != nil {
		return nil, fmt.Errorf("adapter: 供应商 %d 状态无法映射: %w", row.ID, err)
	}
	return &upstream.Supplier{
		ID:           row.ID,
		Name:         row.Name,
		Code:         row.Code,
		ContactName:  upNullToStringPtr(row.ContactName),
		ContactPhone: upNullToStringPtr(row.ContactPhone),
		ContactEmail: upNullToStringPtr(row.ContactEmail),
		Website:      upNullToStringPtr(row.Website),
		Status:       status,
		SortOrder:    row.SortOrder,
		Notes:        upNullToStringPtr(row.Notes),
		CreatedAt:    upNullToTimePtr(row.CreatedAt),
		UpdatedAt:    upNullToTimePtr(row.UpdatedAt),
	}, nil
}

// upBindingFromDetailRow 转换 GetBindingByID / FindByTriple 的行。
func upBindingFromDetailRow(row *dbgen.GetBindingByIDRow) (*upstream.SupplierPluginBinding, error) {
	return upBindingModel(
		row.ID, row.SupplierID, row.PluginID, row.ProviderKey, row.Environment,
		row.Status, row.Priority,
		upNullToStringPtr(row.BaseUrl), upNullToStringPtr(row.AccountName),
		jsonOrEmpty(row.ConfigJson), jsonOrEmpty(row.HasSecretJson),
		upNullToTimePtr(row.LastCheckedAt),
		upNullToStringPtr(row.LastCheckStatus), upNullToStringPtr(row.LastCheckError),
		row.CreatedBy, row.UpdatedBy,
		upNullToTimePtr(row.CreatedAt), upNullToTimePtr(row.UpdatedAt),
	)
}

// upBindingFromListRow 转换 ListBindingsBySupplier 的行。
func upBindingFromListRow(row *dbgen.ListBindingsBySupplierRow) (*upstream.SupplierPluginBinding, error) {
	return upBindingModel(
		row.ID, row.SupplierID, row.PluginID, row.ProviderKey, row.Environment,
		row.Status, row.Priority,
		upNullToStringPtr(row.BaseUrl), upNullToStringPtr(row.AccountName),
		jsonOrEmpty(row.ConfigJson), jsonOrEmpty(row.HasSecretJson),
		upNullToTimePtr(row.LastCheckedAt),
		upNullToStringPtr(row.LastCheckStatus), upNullToStringPtr(row.LastCheckError),
		row.CreatedBy, row.UpdatedBy,
		upNullToTimePtr(row.CreatedAt), upNullToTimePtr(row.UpdatedAt),
	)
}

// upBindingFromEnabledRow 转换 ListEnabledBindingsBySupplier 的行。
//
// 该查询有意不选 created_by / updated_by（运行时选路不需要审计字段），
// 因此这两个字段为 nil——不是数据缺失。
func upBindingFromEnabledRow(row *dbgen.ListEnabledBindingsBySupplierRow) (*upstream.SupplierPluginBinding, error) {
	return upBindingModel(
		row.ID, row.SupplierID, row.PluginID, row.ProviderKey, row.Environment,
		row.Status, row.Priority,
		upNullToStringPtr(row.BaseUrl), upNullToStringPtr(row.AccountName),
		jsonOrEmpty(row.ConfigJson), jsonOrEmpty(row.HasSecretJson),
		upNullToTimePtr(row.LastCheckedAt),
		upNullToStringPtr(row.LastCheckStatus), upNullToStringPtr(row.LastCheckError),
		sql.NullInt64{}, sql.NullInt64{},
		upNullToTimePtr(row.CreatedAt), upNullToTimePtr(row.UpdatedAt),
	)
}

// upBindingModel 是三种绑定行共用的组装点，只做字段搬运。
//
// `SecretEncrypted` 恒为 nil：读取查询不选 secret_json（见文件头 §密文）。
// JSON 列做深拷贝，避免域模型与 sqlc 行共享底层字节后被调用方原地改写。
func upBindingModel(
	id, supplierID, pluginID uint64,
	providerKey, environment string,
	status uint8,
	priority int32,
	baseURL, accountName *string,
	configJSON, hasSecretJSON json.RawMessage,
	lastCheckedAt *time.Time,
	lastCheckStatus, lastCheckError *string,
	createdBy, updatedBy sql.NullInt64,
	createdAt, updatedAt *time.Time,
) (*upstream.SupplierPluginBinding, error) {
	domainStatus, err := upstream.BindingStatusFromDB(status)
	if err != nil {
		return nil, fmt.Errorf("adapter: 供应商插件绑定 %d 状态无法映射: %w", id, err)
	}
	cb, err := upNullToUint64Ptr(createdBy)
	if err != nil {
		return nil, fmt.Errorf("adapter: 供应商插件绑定 %d 的 created_by 非法: %w", id, err)
	}
	ub, err := upNullToUint64Ptr(updatedBy)
	if err != nil {
		return nil, fmt.Errorf("adapter: 供应商插件绑定 %d 的 updated_by 非法: %w", id, err)
	}
	return &upstream.SupplierPluginBinding{
		ID:              id,
		SupplierID:      supplierID,
		PluginID:        pluginID,
		ProviderKey:     providerKey,
		Environment:     environment,
		Status:          domainStatus,
		Priority:        priority,
		BaseURL:         baseURL,
		AccountName:     accountName,
		ConfigJSON:      upCopyJSON(configJSON),
		SecretEncrypted: nil,
		HasSecretJSON:   upCopyJSON(hasSecretJSON),
		LastCheckedAt:   lastCheckedAt,
		LastCheckStatus: lastCheckStatus,
		LastCheckError:  lastCheckError,
		CreatedBy:       cb,
		UpdatedBy:       ub,
		CreatedAt:       createdAt,
		UpdatedAt:       updatedAt,
	}, nil
}

// ─────────────────────────────────────────────────────────────
// 可空列 / 指针字段互转（前缀 up，避免与同包其它域适配器重名）
// ─────────────────────────────────────────────────────────────

// upNullToStringPtr 把可空字符串转成指针；NULL 与空串保持区分。
func upNullToStringPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

// upStringPtrToNull 把字符串指针转成 sql.NullString。
//
// 不做 trim：凭据密文必须原样落库（model.go:600-618），空串交由域层校验拒绝。
func upStringPtrToNull(v *string) sql.NullString {
	if v == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *v, Valid: true}
}

// upNullToUint64Ptr 把可空整数 ID 转成指针；NULL 保持 nil（不伪造成 0）。
//
// 负值直接报错：`created_by` / `updated_by` 是 BIGINT UNSIGNED，出现负值说明数据
// 被绕过约束改写。用 uint64(int64) 硬转会把 -1 变成 18446744073709551615，
// 让一条审计脏数据看起来像一条合法但指向不存在管理员的记录。
func upNullToUint64Ptr(v sql.NullInt64) (*uint64, error) {
	if !v.Valid {
		return nil, nil
	}
	if v.Int64 < 0 {
		return nil, fmt.Errorf("adapter: 无符号 ID 列出现负值 %d，数据异常", v.Int64)
	}
	n := uint64(v.Int64)
	return &n, nil
}

// upUint64PtrToNull 把可空 ID 指针转成 sql.NullInt64。
//
// 超 int64 上限直接报错：BIGINT UNSIGNED 的最大值无法放进 int64，硬转会变成
// 负数并撞上 0 行的 UPDATE（看起来像「行不存在」）或写入一个假 ID。
func upUint64PtrToNull(v *uint64) (sql.NullInt64, error) {
	if v == nil {
		return sql.NullInt64{}, nil
	}
	if *v > math.MaxInt64 {
		return sql.NullInt64{}, fmt.Errorf("adapter: ID %d 超出 int64 上限，无法安全传给驱动", *v)
	}
	return sql.NullInt64{Int64: int64(*v), Valid: true}, nil
}

// upNullToTimePtr 把可空时间转成指针。
//
// sqlc 已按 DATETIME(3) → time.Time 生成，驱动按 UTC 解析；本层不做时区换算，
// 也不把 NULL 伪造成零值时间（model.go:39-41）。
func upNullToTimePtr(v sql.NullTime) *time.Time {
	if !v.Valid {
		return nil
	}
	t := v.Time
	return &t
}

// upCopyJSON 深拷贝 JSON 列；NULL 保持 nil（不写成空 JSON `{}`）。
func upCopyJSON(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}

// isForeignKeyViolation 报告错误是否为 MySQL 外键约束失败（1452）。
//
// 绑定表上只有 fk_binding_supplier 一个外键（迁移 000013），因此 1452 只可能
// 表示「supplier_id 指向的供应商不存在」。
func isForeignKeyViolation(err error) bool {
	var myErr *mysql.MySQLError
	return errors.As(err, &myErr) && myErr.Number == 1452
}

// ── 供应商写入（SupplierWriter）────────────────────────────────────────

// createSupplierSQL 新建供应商。
//
// **不写 created_at / updated_at**：两列都有 DB 默认值，
// 由库生成比应用层传时间更可靠（多实例时钟偏差会让先后顺序错乱）。
const createSupplierSQL = `
INSERT INTO upstream_suppliers
  (name, code, contact_name, contact_phone, contact_email, website,
   status, sort_order, notes)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`

// Create 新建供应商并回填 ID 与时间戳。
//
// **唯一编码冲突**返回 `upstream.ErrSupplierCodeTaken`（由 handler 映射 409），
// 而不是泛化的数据库错误——调用方需要区分「这次冲突可以改个编码重试」
// 与「数据库挂了」。
func (r *UpstreamSupplierRepo) Create(ctx context.Context, s *upstream.Supplier) (*upstream.Supplier, error) {
	if !r.ready() {
		return nil, errUpstreamAdapterNotReady
	}
	if s == nil {
		return nil, errors.New("adapter: 供应商不能为 nil")
	}
	// 域层负责业务校验；这里只挡住「传了明显非法值」的情况。
	if s.Name == "" || s.Code == "" {
		return nil, errors.New("adapter: 供应商名称与编码不能为空")
	}

	dbStatus, err := upSupplierStatusToDB(s.Status)
	if err != nil {
		return nil, err
	}

	res, err := r.store.executor(ctx).ExecContext(ctx, createSupplierSQL,
		s.Name, s.Code, upStringPtrToNull(s.ContactName), upStringPtrToNull(s.ContactPhone),
		upStringPtrToNull(s.ContactEmail), upStringPtrToNull(s.Website),
		dbStatus, s.SortOrder, upStringPtrToNull(s.Notes))
	if err != nil {
		if isDuplicateKey(err) {
			// 唯一键冲突：调用方可以改编码重试，不该当作 500。
			return nil, upstream.ErrSupplierCodeTaken
		}
		return nil, fmt.Errorf("adapter: 新建供应商 %q 失败: %w", s.Code, err)
	}

	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取新建供应商 ID 失败: %w", err)
	}
	// **回读而不是就地拼装**：created_at/updated_at 由 DB 生成，
	// 就地拼装会返回零值时间，调用方拿到的对象与库里的不一致。
	return r.GetByID(ctx, uint64(id)) //nolint:gosec // LastInsertId > 0 由成功 INSERT 保证
}

// setSupplierStatusSQL 改供应商状态。
//
// **带 status 前置条件**：重复启用一个已启用的供应商应是无害的，
// 但若加上前置条件，返回 0 行就能区分「状态没变」与「ID 不存在」。
// 这里刻意**不加**前置条件：启用/停用是幂等操作，
// 「ID 不存在」由 RowsAffected==0 且回读失败共同判定。
const setSupplierStatusSQL = `
UPDATE upstream_suppliers
SET status = ?
WHERE id = ?`

// SetStatus 启用或停用供应商。
//
// operatorID 仅用于审计：本表没有操作人列，因此不落库——
// 真正的审计由调用方（handler 层）另行记录。这里显式忽略并在注释说明，
// 而不是让调用方以为「传了就会被记录」。
func (r *UpstreamSupplierRepo) SetStatus(ctx context.Context, id uint64, status upstream.SupplierStatus, operatorID *uint64) (*upstream.Supplier, error) {
	if !r.ready() {
		return nil, errUpstreamAdapterNotReady
	}
	if id == 0 {
		return nil, errors.New("adapter: 供应商 ID 不能为 0")
	}
	_ = operatorID // 见函数注释：本表无操作人列

	dbStatus, err := upSupplierStatusToDB(status)
	if err != nil {
		return nil, err
	}

	res, err := r.store.executor(ctx).ExecContext(ctx, setSupplierStatusSQL, dbStatus, id)
	if err != nil {
		return nil, fmt.Errorf("adapter: 修改供应商 %d 状态失败: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取受影响行数失败: %w", err)
	}
	if n == 0 {
		// 可能是「ID 不存在」，也可能是「状态本来就相同」。
		// 回读一次区分：读得到就是幂等成功，读不到才是真的不存在。
		got, gerr := r.GetByID(ctx, id)
		if gerr != nil {
			return nil, gerr
		}
		return got, nil
	}
	return r.GetByID(ctx, id)
}

// upSupplierStatusToDB 把域状态转成库里的 TINYINT。
//
// **先验 Valid() 再转换**：SupplierStatus 是 uint8，列是 TINYINT（int8）。
// 直接 `int8(s)` 对 >127 的值会回绕成负数，写进库就是脏数据。
// 虽然域的取值只有 0/1，但这道闸门挡住了「将来有人扩了枚举却忘了改这里」。
func upSupplierStatusToDB(s upstream.SupplierStatus) (int8, error) {
	if !s.Valid() {
		return 0, fmt.Errorf("adapter: 供应商状态 %d 非法（只允许 0/1）", uint8(s))
	}
	return int8(s), nil //nolint:gosec // Valid() 已保证取值在 0..1，远小于 MaxInt8
}

// ── 供应商概览（adminGetSupplierSummary）────────────────────────────────

// supplierStatsSQL 一次查出三个计数。
//
// 取值真源：000013_upstream.up.sql 的 `upstream_suppliers.status`
// —— TINYINT，0 停用 / 1 启用。`total` 含已停用（管理端要看到全部）。
const supplierStatsSQL = `
SELECT
  COUNT(*) AS total,
  COALESCE(SUM(CASE WHEN status = 1 THEN 1 ELSE 0 END), 0) AS active,
  COALESCE(SUM(CASE WHEN status = 0 THEN 1 ELSE 0 END), 0) AS inactive
FROM upstream_suppliers`

// SupplierStats 实现 upstream.SupplierStatsReader。
func (r *UpstreamSupplierRepo) SupplierStats(ctx context.Context) (upstream.SupplierStats, error) {
	if r == nil || r.store.db == nil {
		return upstream.SupplierStats{}, errors.New("adapter: UpstreamSupplierRepo 未初始化")
	}
	var out upstream.SupplierStats
	err := r.store.db.QueryRowContext(ctx, supplierStatsSQL).Scan(&out.Total, &out.Active, &out.Inactive)
	if err != nil {
		return upstream.SupplierStats{}, fmt.Errorf("adapter: 统计供应商概览失败: %w", err)
	}
	return out, nil
}
