package adapter

// catalog 域产品类型新建写路径适配器（`catalog.ProductTypeWriter`）。
//
// # 对应端点
//
//	POST /api/v1/admin/product_types → CreateProductType
//
// # 为什么手写 SQL 而不是 sqlc
//
// 与 `catalog_write.go` / `catalog_admin_extra.go` / `catalog_group_write.go` /
// `catalog_release_write.go` 同一先例：本批硬约束不允许执行 `sqlc generate`，
// 而适配器一旦引用尚未生成的函数就直接编译失败。
// `db/queries/catalog/product_type_write.sql` 已登记全部语句（供协调者统一生成），
// 本文件的 SQL 与它逐字等价（空白归一后）；生成后可按 `TODO(sqlc)` 逐条替换，
// 列集与参数顺序不变。
//
// # 为什么 INSERT 与回读不同事务
//
// 回读只是「把刚写入的行读出来给响应」，不参与任何业务判定：即便回读时
// 行被并发删除（本表没有删除端点，理论上不会），最坏结果是 404 而不是
// 半写的类型——类型本身已经完整落库。因此**不**开事务：多一个事务只会
// 多一次 Begin/Commit 与一把不必要的行锁。
//
// 这与 `CatalogCpuModelRepo.Create` 的选择不同（那里开了事务），原因是
// CPU 型号的新建**不接受**跨行前置（没有需要与 INSERT 同事务的校验），
// 开事务是历史写法；本文件按最小必要执行。若将来给类型加上「模板键必须已注册」
// 这类跨行前置校验，必须改成事务（否则校验与 INSERT 之间有竞态）。
//
// # 为什么回读不用 `q.GetProductTypeByID`
//
// 用它也可以（列集完全相同），但本批不允许执行 `sqlc generate`，而现有生成物
// 里已有该方法——**可以直接用**。这里仍写手写 SQL 的唯一理由是保持本文件
// 「零生成物依赖」以便协调者一次性替换；如果协调者决定直接用生成函数，
// 把 `getProductTypeByIDForWriteSQL` 换成 `r.q.GetProductTypeByID(ctx, id)` 即可，
// 扫描目标不变。
//
// # code 唯一性
//
// 由 `uk_code` 保证。适配器把 1062 翻成 `catalog.ErrProductTypeCodeConflict`
// （对称于 `catalog_cpu_model.go` 的 `translateCpuModelWriteError`），
// **不预查**：预查在并发下恒为 TOCTOU，两个请求会同时得到「不存在」然后一个撞键。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/catalog"
)

// errProductTypeWriteNotReady 表示零值适配器被调用。
var errProductTypeWriteNotReady = errors.New(
	"adapter: catalog 产品类型写适配器未初始化（请用 NewCatalogProductTypeWriteRepo 构造）")

// CatalogProductTypeWriteRepo 实现 `catalog.ProductTypeWriter`。
type CatalogProductTypeWriteRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewCatalogProductTypeWriteRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewCatalogProductTypeWriteRepo(db *sql.DB) (*CatalogProductTypeWriteRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（CatalogProductTypeWriteRepo）")
	}
	return &CatalogProductTypeWriteRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var _ catalog.ProductTypeWriter = (*CatalogProductTypeWriteRepo)(nil)

// ready 报告适配器是否已构造。
func (r *CatalogProductTypeWriteRepo) ready() error {
	if r == nil || r.db == nil {
		return errProductTypeWriteNotReady
	}
	return nil
}

// CreateProductType 插入一行并回读完整行。
//
// 输入必须是 `catalog.NormalizeProductTypeCreate` 的输出（Code/Name 非空）。
// 这里再兜一次：空 code 会撞 `uk_code`（空串唯一）或被写出一个无法识别的类型，
// 两者都是不可逆的数据污染。
func (r *CatalogProductTypeWriteRepo) CreateProductType(
	ctx context.Context, in catalog.ProductTypeCreateInput,
) (*catalog.ProductType, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if in.Code == "" {
		return nil, errors.New("adapter: 新建产品类型时 code 未归一化（实现缺陷）")
	}
	if in.Name == "" {
		return nil, errors.New("adapter: 新建产品类型时 name 未归一化（实现缺陷）")
	}

	capabilitiesRaw, err := marshalCapabilities(in.Capabilities)
	if err != nil {
		return nil, err
	}
	billingMode := string(in.BillingMode)
	if billingMode == "" {
		// 零值表示「用列默认」：显式写 recurring 与列默认一致，且避免 NULL
		// （列是 NOT NULL）。写 SQL 默认值需要 `DEFAULT` 关键字，手写参数化
		// INSERT 里做不到；这里在应用层补默认值，语义等价。
		billingMode = string(catalog.BillingRecurring)
	}
	fulfillmentMode := string(in.FulfillmentMode)
	if fulfillmentMode == "" {
		fulfillmentMode = string(catalog.FulfillProvisioning)
	}
	enabled := int8(1)
	if in.Enabled != nil {
		enabled = boolToInt8(*in.Enabled)
	}

	// TODO(sqlc): 生成后改调 q.InsertProductType。
	res, execErr := r.db.ExecContext(ctx, insertProductTypeSQL,
		in.Code,
		in.Name,
		in.Icon,
		nullStringArg(in.PurchaseTemplateKey),
		nullStringArg(in.ConsoleTemplateKey),
		capabilitiesRaw,
		billingMode,
		fulfillmentMode,
		boolToInt8(in.PluginDriven),
		in.SortOrder,
		enabled,
	)
	if execErr != nil {
		return nil, translateProductTypeWriteError(execErr, "新建产品类型")
	}
	newID, idErr := res.LastInsertId()
	if idErr != nil {
		return nil, fmt.Errorf("adapter: 读取新建产品类型主键失败: %w", idErr)
	}
	if newID <= 0 {
		return nil, fmt.Errorf("adapter: 新建产品类型未返回有效主键（%d）", newID)
	}
	return r.getProductType(ctx, uint64(newID))
}

// getProductType 回读一行并映射成域视图。
func (r *CatalogProductTypeWriteRepo) getProductType(ctx context.Context, id uint64) (*catalog.ProductType, error) {
	// TODO(sqlc): 生成后改调 r.q.GetProductTypeByID(ctx, id)（列集相同）。
	row := r.db.QueryRowContext(ctx, getProductTypeByIDForWriteSQL, id)
	t, err := scanProductTypeRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("adapter: 新建产品类型 %d 后回读不到该行（并发删除？）", id)
	}
	if err != nil {
		return nil, err
	}
	return t, nil
}

// scanProductTypeRow 按 `catalogProductTypeColumns` 的列序扫描一行。
//
// 列序与 `catalog.sql` 的 `GetProductTypeByID` 及 `db/gen` 的 `CatalogProductType`
// 一致：扫描目标漂移（billing_mode 读进 fulfillment_mode）不会报错，
// 只会让类型的计费与交付形态静默互换——那会直接影响开通与计费行为。
func scanProductTypeRow(s rowScanner) (*catalog.ProductType, error) {
	var (
		id                  uint64
		code                string
		label               string
		icon                string
		purchaseTemplateKey sql.NullString
		consoleTemplateKey  sql.NullString
		capabilitiesJSON    []byte
		billingMode         string
		fulfillmentMode     string
		pluginDriven        int8
		sortOrder           uint16
		isEnabled           int8
		createdAt           sql.NullTime
		updatedAt           sql.NullTime
	)
	if err := s.Scan(&id, &code, &label, &icon, &purchaseTemplateKey,
		&consoleTemplateKey, &capabilitiesJSON, &billingMode, &fulfillmentMode,
		&pluginDriven, &sortOrder, &isEnabled, &createdAt, &updatedAt); err != nil {
		return nil, fmt.Errorf("adapter: 扫描产品类型行失败: %w", err)
	}
	return &catalog.ProductType{
		ID:                  id,
		Code:                code,
		Label:               label,
		Icon:                icon,
		PurchaseTemplateKey: adminNullString(purchaseTemplateKey),
		ConsoleTemplateKey:  adminNullString(consoleTemplateKey),
		Capabilities:        decodeCapabilities(capabilitiesJSON),
		BillingMode:         catalog.BillingMode(billingMode),
		FulfillmentMode:     catalog.FulfillmentMode(fulfillmentMode),
		PluginDriven:        pluginDriven != 0,
		SortOrder:           sortOrder,
		Enabled:             isEnabled != 0,
		CreatedAt:           adminNullTime(createdAt),
		UpdatedAt:           adminNullTime(updatedAt),
	}, nil
}

// marshalCapabilities 把能力清单序列化成 JSON 参数（空清单 → NULL）。
//
// 不用 `[]byte(nil)` 而是显式 `nil`：`database/sql` 对 `[]byte(nil)` 会写 NULL
// 与空串两种之一（取决于驱动），显式 nil 让「未声明」的语义唯一。
func marshalCapabilities(caps []string) (any, error) {
	if len(caps) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(caps)
	if err != nil {
		return nil, fmt.Errorf("adapter: 序列化能力清单失败: %w", err)
	}
	return raw, nil
}

// translateProductTypeWriteError 把 MySQL 具体错误翻译成域哨兵。
//
//   - 1062（唯一键）：只可能是 `uk_code`。**不透出驱动原文**——它的消息里含
//     `Duplicate entry 'cloud-server' for key 'uk_code'`，把用户提交的值回显进
//     错误文本没有必要。
//   - 3819（CHECK 约束失败）：域内已提前校验 billing_mode / fulfillment_mode，
//     走到这里说明有绕过域层的写；按内部错误上抛（数据需人工核查）。
//   - 其余原样包装，由 HTTP 层归一成 500。
func translateProductTypeWriteError(err error, action string) error {
	if isDuplicateKey(err) {
		return catalog.ErrProductTypeCodeConflict
	}
	return fmt.Errorf("adapter: %s失败: %w", action, err)
}

// ─────────────────────────────────────────────────────────────
// SQL（与 db/queries/catalog/product_type_write.sql 逐字等价）
// ─────────────────────────────────────────────────────────────

const insertProductTypeSQL = `
INSERT INTO catalog_product_types (
  code, label, icon, purchase_template_key, console_template_key,
  capabilities_json, billing_mode, fulfillment_mode, plugin_driven,
  sort_order, is_enabled
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// catalogProductTypeColumns 是产品类型行读的列集；scanProductTypeRow 的
// 扫描顺序必须与它一一对应。
//
// 与 `catalog_admin_extra.go` 里两条列表查询的列集**逐字相同**但不同名：
// 那些服务于列表（将来可能为列表裁列），这个服务于写入后回读（必须完整）。
const catalogProductTypeColumns = `id, code, label, icon, purchase_template_key, console_template_key,
       capabilities_json, billing_mode, fulfillment_mode, plugin_driven,
       sort_order, is_enabled, created_at, updated_at`

const getProductTypeByIDForWriteSQL = `
SELECT ` + catalogProductTypeColumns + `
FROM catalog_product_types
WHERE id = ?`
