package adapter

// catalog 域商品写路径适配器（`catalog.ProductWriter`）。
//
// # 对应端点
//
//	POST   /api/v1/admin/catalog/products              → Create
//	PATCH  /api/v1/admin/catalog/products/{id}         → Update
//	DELETE /api/v1/admin/catalog/products/{id}         → Delete
//	POST   /api/v1/admin/catalog/products/{id}/restore → Restore
//
// # 事务边界
//
// 每个方法都是**一个事务**（`*sql.Tx` + 事务内 `dbgen.Queries`）：
//
//   - Create：校验分组/类型存在 → INSERT；
//   - Update：行锁读（FOR UPDATE）→ 校验分组/类型 → UPDATE 主表 →
//     取下一版本号 → INSERT release（published）→ 旧 published 标 superseded →
//     切换 active_release_id；
//   - Delete：统计服务实例 → 软删；
//   - Restore：恢复软删 → 回读。
//
// 为什么必须一个事务：Update 的六步任意一步失败都必须整体回滚。若发布包写
// 成功而主表更新失败，读路径（以 active_release_id 为真源）会拿到一份与
// 商品行不一致的快照，且**这份不一致无法从数据自证**（两份都是「合法」的）。
//
// # 手写 SQL 与 sqlc
//
// 与 `catalog_admin_extra.go` 同一先例：本批硬约束不允许执行 `sqlc generate`，
// 因此 SQL 在本文件内以常量形式手写，与 `db/queries/catalog/product_write.sql`
// 逐字等价（空白归一后）。生成后可按 TODO(sqlc) 逐条替换，列集与参数顺序不变。
//
// # C-CAT-007：发布包不可变
//
// 更新商品**只追加** release，绝不 UPDATE 既有 release 的内容。
// 唯一允许的 UPDATE 是把状态从 published 改成 superseded 并记录 superseded_by，
// 那是状态机推进，不是内容篡改。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/catalog"
)

// errCatalogWriteNotReady 表示零值适配器被调用。
var errCatalogWriteNotReady = errors.New(
	"adapter: catalog 写路径适配器未初始化（请用 NewCatalogWriteRepo 构造）")

// CatalogWriteRepo 实现 `catalog.ProductWriter`。
type CatalogWriteRepo struct {
	db *sql.DB
}

// NewCatalogWriteRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewCatalogWriteRepo(db *sql.DB) (*CatalogWriteRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &CatalogWriteRepo{db: db}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var _ catalog.ProductWriter = (*CatalogWriteRepo)(nil)

// ready 报告适配器是否已构造。
func (r *CatalogWriteRepo) ready() error {
	if r == nil || r.db == nil {
		return errCatalogWriteNotReady
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// Create
// ─────────────────────────────────────────────────────────────

// Create 插入商品并回读完整行。
//
// 新建**不生成发布包**：商品刚建立时还没有任何可「发布」的内容；第一版发布包
// 在第一次 Update 时产生（与旧实现 `ProductAdminService::createProduct` 一致——
// 那里也只写主表）。因此新建后 `active_release_id` 为 NULL，
// 读路径见 `GetProductReleaseCurrent` 的注释按「无生效版本」处理。
func (r *CatalogWriteRepo) Create(ctx context.Context, in catalog.ProductWriteInput) (*catalog.Product, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	var productID uint64
	err := r.runInTx(ctx, func(tx *sql.Tx, q *dbgen.Queries) error {
		if err := assertProductReferences(ctx, tx, in); err != nil {
			return err
		}
		consoleTemplate, stock, status := createDefaults(in)
		args, argErr := insertProductArgs(in, consoleTemplate, stock, status)
		if argErr != nil {
			return argErr
		}
		// TODO(sqlc): 生成后改调 q.InsertProduct（见 product_write.sql）。
		res, execErr := tx.ExecContext(ctx, insertProductSQL, args...)
		if execErr != nil {
			return translateProductWriteError(execErr, "新建商品")
		}
		id, idErr := res.LastInsertId()
		if idErr != nil {
			return fmt.Errorf("adapter: 读取新建商品主键失败: %w", idErr)
		}
		if id <= 0 {
			return fmt.Errorf("adapter: 新建商品未返回有效主键（%d）", id)
		}
		productID = uint64(id)
		return nil
	})
	if err != nil {
		return nil, err
	}
	// 回读放在事务外：回读失败不应回滚一次已经成功的创建（那样重试会重复建行）。
	return r.getProductIncludingDeleted(ctx, productID)
}

// defaultConsoleTemplate 是 `catalog_products.console_template` 的列默认值。
//
// 必须由 Go 侧显式补上：INSERT 显式列出该列时 MySQL 的 DEFAULT 不生效。
// 取 'compute'（而不是空串）是因为控制台的 `ConsoleActionPolicy` 对
// 未知模板 fail-closed 成 `console_unavailable`——空串会让新建商品的控制台
// 直接不可用，而运营在创建表单里根本没碰过这个字段。
const defaultConsoleTemplate = "compute"

// createDefaults 给出「Create 语义」下可空字段的落库值。
//
//   - console_template 未传 → 列默认值 'compute'（理由见上方常量）；
//   - stock 未传 → -1（不限，与列默认一致）；
//   - status 未传 → on_sale（与列默认 1 一致）。
func createDefaults(in catalog.ProductWriteInput) (consoleTemplate string, stock int32, status catalog.ProductStatus) {
	consoleTemplate = defaultConsoleTemplate
	if in.ConsoleTemplate != nil {
		consoleTemplate = strings.TrimSpace(*in.ConsoleTemplate)
	}
	stock = -1
	if in.Stock != nil {
		stock = *in.Stock
	}
	status = catalog.ProductOnSale
	if in.Status != nil {
		status = *in.Status
	}
	return consoleTemplate, stock, status
}

// updateDefaults 给出「Update 语义」下可空字段的落库值：未传即保留现值。
//
// 必须保留现值的三个字段都影响**线上行为**：
//   - console_template 为空会让 ConsoleActionPolicy fail-closed 成 console_unavailable；
//   - stock 被重置成 -1 会把「售罄」悄悄变成「无限量」；
//   - status 被重置成 on_sale 会把已下架商品重新上架。
//
// 因此它们的 nil 只能解释成「不改」，绝不能取 Create 的默认值。
func updateDefaults(in catalog.ProductWriteInput, current *catalog.Product) (consoleTemplate string, stock int32, status catalog.ProductStatus) {
	consoleTemplate = current.ConsoleTemplate
	if in.ConsoleTemplate != nil {
		consoleTemplate = strings.TrimSpace(*in.ConsoleTemplate)
	}
	stock = current.Stock
	if in.Stock != nil {
		stock = *in.Stock
	}
	status = current.Status
	if in.Status != nil {
		status = *in.Status
	}
	return consoleTemplate, stock, status
}

// insertProductArgs 把输入转成 INSERT 的参数序列（顺序与 SQL 列集一一对应）。
//
// 价格 JSON 在这里序列化：`map[BillingCycle]int64` → `{"monthly":123,"annually":1200}`。
// 值全是 int64，encoding/json 输出的是整数（不会出现 `123.0`），
// 与「pricing 列金额键必须是整数分」的约束一致。
func insertProductArgs(
	in catalog.ProductWriteInput, consoleTemplate string, stock int32, status catalog.ProductStatus,
) ([]any, error) {
	pricing, err := encodeCatalogPricing(in.PricingCents)
	if err != nil {
		return nil, err
	}
	return []any{
		in.Name,
		nullU64Arg(in.GroupID),
		nullStringArg(in.ServiceTypeCode),
		in.ProductTypeCode,
		consoleTemplate,
		nullStringArg(in.PurchaseTemplateKey),
		nullStringArg(in.CustomDisplayName),
		nullStringArg(in.Remark),
		pricing,
		derefOr(in.SetupFeeCents, 0),
		nullJSONArg(in.ConfigOptions),
		nullJSONArg(in.PurchaseRequires),
		stock,
		int8Status(status),
		derefOr(in.SortOrder, 0),
		boolToUint8(derefOr(in.AutoSetup, false)),
	}, nil
}

// updateProductArgs 把输入转成 UPDATE 的参数序列（末尾是 WHERE id = ?）。
func updateProductArgs(
	in catalog.ProductWriteInput, current *catalog.Product, consoleTemplate string, stock int32, status catalog.ProductStatus,
) ([]any, error) {
	pricing, err := encodeCatalogPricing(in.PricingCents)
	if err != nil {
		return nil, err
	}
	// config_options / purchase_requires 的「未传」= 保留现值。
	// 与其它可空文本不同，这两列是**结构化配置**：置空会让购买页丢掉配置项、
	// 开通流程丢掉默认参数，且没有任何前端提示。
	configOptions := current.ConfigOptions
	if in.ConfigOptions != nil {
		configOptions = in.ConfigOptions
	}
	purchaseRequires := current.PurchaseRequires
	if in.PurchaseRequires != nil {
		purchaseRequires = in.PurchaseRequires
	}
	// setup_fee_cents / sort_order / auto_setup 的「未传」= 保留现值。
	// 这三个字段曾用值类型解码，PATCH 未传时被写成 0/false，静默清零开户费与自动开通
	// （C-9 资损）。指针化后 nil 明确表示「不改」，这里回填 current 现值。
	setupFee := current.SetupFeeCents
	if in.SetupFeeCents != nil {
		setupFee = *in.SetupFeeCents
	}
	sortOrder := current.SortOrder
	if in.SortOrder != nil {
		sortOrder = *in.SortOrder
	}
	autoSetup := current.AutoSetup
	if in.AutoSetup != nil {
		autoSetup = *in.AutoSetup
	}
	return []any{
		in.Name,
		nullU64Arg(in.GroupID),
		nullStringArg(in.ServiceTypeCode),
		in.ProductTypeCode,
		consoleTemplate,
		nullStringArg(in.PurchaseTemplateKey),
		nullStringArg(in.CustomDisplayName),
		nullStringArg(in.Remark),
		pricing,
		setupFee,
		nullJSONArg(configOptions),
		nullJSONArg(purchaseRequires),
		stock,
		int8Status(status),
		sortOrder,
		boolToUint8(autoSetup),
		current.ID,
	}, nil
}

// ─────────────────────────────────────────────────────────────
// Update（含发布包快照）
// ─────────────────────────────────────────────────────────────

// Update 修改商品并在同一事务里追加一个发布包版本。
//
// 步骤（缺一不可，顺序有意义）：
//
//  1. `GetProductForUpdate`：行锁读，含已软删（软删商品的写会在这里被判 404）；
//  2. 校验分组/类型存在（422 而不是外键 1452 的 500）；
//  3. UPDATE 主表（可空字段未传 = 保留现值）；
//  4. `MaxProductReleaseVersion` + 1（行锁已串行化同商品写入）；
//  5. INSERT release：manifest 冻结当前**完整**商品配置，status='published'；
//  6. 旧的 published 标 superseded（superseded_by = 新版本）；
//  7. 切换 `active_release_id`（读路径唯一真源）。
func (r *CatalogWriteRepo) Update(ctx context.Context, id uint64, in catalog.ProductWriteInput) (*catalog.Product, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	err := r.runInTx(ctx, func(tx *sql.Tx, q *dbgen.Queries) error {
		current, err := getProductForUpdate(ctx, tx, id)
		if err != nil {
			return err
		}
		if current.DeletedAt != nil {
			// 软删商品不能再改：它已从售卖与站点路径消失，改它等于给一行
			// 不可见的配置写新版本，运营也无从在界面上验证。
			return catalog.ErrProductNotFound
		}
		if err := assertProductReferences(ctx, tx, in); err != nil {
			return err
		}

		consoleTemplate, stock, status := updateDefaults(in, current)
		args, argErr := updateProductArgs(in, current, consoleTemplate, stock, status)
		if argErr != nil {
			return argErr
		}
		// TODO(sqlc): 生成后改调 q.UpdateProduct。
		if _, execErr := tx.ExecContext(ctx, updateProductSQL, args...); execErr != nil {
			return translateProductWriteError(execErr, "修改商品")
		}

		// 发布包：先取版本号（行锁已持有，读取结果在下一次同商品写入前不会变）。
		var maxVersion int64
		// TODO(sqlc): 生成后改调 q.MaxProductReleaseVersion。
		if scanErr := tx.QueryRowContext(ctx, maxProductReleaseVersionSQL, id).Scan(&maxVersion); scanErr != nil {
			return fmt.Errorf("adapter: 读取商品 %d 的发布包版本号失败: %w", id, scanErr)
		}
		// 版本号列是 INT UNSIGNED；负值或超出 uint32 说明数据被绕过写入过，
		// 直接拒绝而不是截断——截断会让新版本号与历史版本撞 uk_product_version。
		if maxVersion < 0 || maxVersion >= math.MaxUint32 {
			return fmt.Errorf("adapter: 商品 %d 的发布包版本号异常（%d），数据需人工核查", id, maxVersion)
		}
		nextVersion := uint32(maxVersion) + 1

		manifest, checksum, buildErr := buildReleaseManifest(tx, ctx, current, in, consoleTemplate, stock, status, nextVersion)
		if buildErr != nil {
			return buildErr
		}

		// TODO(sqlc): 生成后改调 q.InsertProductRelease。
		res, execErr := tx.ExecContext(ctx, insertProductReleaseSQL,
			id, nextVersion, manifest, checksum, catalog.ReleaseStatusPublished.DBLabels()[0],
			nil, nil, time.Now().UTC(), "save")
		if execErr != nil {
			return translateProductWriteError(execErr, "写入发布包")
		}
		releaseID, idErr := res.LastInsertId()
		if idErr != nil {
			return fmt.Errorf("adapter: 读取新建发布包主键失败: %w", idErr)
		}

		// TODO(sqlc): 生成后改调 q.SupersedePublishedReleases。
		if _, supErr := tx.ExecContext(ctx, supersedePublishedReleasesSQL,
			releaseID, id, releaseID); supErr != nil {
			return fmt.Errorf("adapter: 标记旧发布包为 superseded 失败: %w", supErr)
		}
		// TODO(sqlc): 生成后改调 q.SetProductActiveRelease。
		if _, setErr := tx.ExecContext(ctx, setProductActiveReleaseSQL, releaseID, id); setErr != nil {
			return fmt.Errorf("adapter: 切换商品生效发布包失败: %w", setErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// 事务内已持有行锁读到「更新前」的行；回读放在事务外以获得最终的
	// updated_at 与 active_release_id（DB 默认值/表达式只在提交后可见）。
	return r.getProductIncludingDeleted(ctx, id)
}

// buildReleaseManifest 构造不可变发布包的 manifest 与 checksum。
//
// 字段集对齐旧实现 `ProductReleaseService::buildManifest`，逐项含义：
//
//	schema_version          固定 1（未来结构变更时递增）
//	product_id / name       身份
//	custom_display_name     展示名快照（派生名由前端展示层处理，不进快照）
//	product_type            类型 code
//	purchase_template_key   购买页模板（商品覆盖值；nil 表示跟随类型默认）
//	console_template_key    控制台模板
//	billing_mode            类型声明的计费形态
//	fulfillment_mode        类型声明的交付形态
//	capabilities            类型能力清单
//	pricing                 周期 → 整数分
//	setup_fee_cents         初装费（分）
//	config_options          可选配置项
//	purchase_requires       购买限制
//	stock / auto_setup      库存与开通方式
//	product_group_id        三级分组
//	attribute_schema        生效属性 Schema 的 {version, schema}（无则 null）
//
// 与旧实现的差异（显式记录）：
//   - 旧实现写 `setup_fee`（float，来自 DECIMAL 列）；新库列是
//     `setup_fee_cents BIGINT`，因此 manifest 键改为 `setup_fee_cents` 并恒为整数分。
//     这是迁移硬约束（禁 float）的直接结果，不是随手改名。
//   - 旧实现 `product_group_id` 为 0 表示未分组；这里写 null，
//     与 API 契约「可空」一致。
//
// JSON 用 encoding/json 的默认行为（键序按 struct 声明顺序固定），
// checksum 覆盖同一份字节序列，因此同一份事件永远得到同一个 checksum。
func buildReleaseManifest(
	tx *sql.Tx, ctx context.Context,
	current *catalog.Product, in catalog.ProductWriteInput,
	consoleTemplate string, stock int32, status catalog.ProductStatus, version uint32,
) (manifest []byte, checksum string, err error) {
	pt, err := getProductTypeByCode(ctx, tx, in.ProductTypeCode)
	if err != nil {
		return nil, "", err
	}
	attrSchema, err := activeAttributeSchemaManifest(ctx, tx, in.ProductTypeCode)
	if err != nil {
		return nil, "", err
	}
	payload := releaseManifest{
		SchemaVersion:       1,
		ProductID:           current.ID,
		ReleaseVersion:      version,
		Name:                in.Name,
		CustomDisplayName:   in.CustomDisplayName,
		ProductType:         in.ProductTypeCode,
		PurchaseTemplateKey: in.PurchaseTemplateKey,
		ConsoleTemplateKey:  consoleTemplate,
		BillingMode:         pt.BillingMode,
		FulfillmentMode:     pt.FulfillmentMode,
		Capabilities:        decodeCapabilitiesPtr(pt.CapabilitiesJson),
		Pricing:             stringifyPricing(in.PricingCents),
		SetupFeeCents:       derefOr(in.SetupFeeCents, current.SetupFeeCents),
		ConfigOptions:       rawOrNull(configOrCurrent(in.ConfigOptions, current.ConfigOptions)),
		PurchaseRequires:    rawOrNull(configOrCurrent(in.PurchaseRequires, current.PurchaseRequires)),
		Stock:               stock,
		AutoSetup:           derefOr(in.AutoSetup, current.AutoSetup),
		ProductGroupID:      in.GroupID,
		AttributeSchema:     attrSchema,
	}
	manifest, err = json.Marshal(payload)
	if err != nil {
		return nil, "", fmt.Errorf("adapter: 序列化发布包 manifest 失败: %w", err)
	}
	return manifest, catalog.ComputeReleaseChecksum(manifest), nil
}

// configOrCurrent 返回「本次提交的值，未提交则用现值」。
func configOrCurrent(submitted, current json.RawMessage) json.RawMessage {
	if submitted != nil {
		return submitted
	}
	return current
}

// decodeCapabilitiesPtr 解析可空能力清单列。
//
// 与 `decodeCapabilities([]byte)` 语义一致，但接收生成物的 `*json.RawMessage`
// （sqlc 的 json 列带 pointer override）。NULL / 非法 JSON 一律返回 nil：
// 能力清单只用于展示与 manifest 快照，「未声明」比「猜一个空数组」诚实。
func decodeCapabilitiesPtr(raw *json.RawMessage) []string {
	if raw == nil {
		return nil
	}
	return decodeCapabilities(*raw)
}

// releaseManifest 是发布包 manifest 的 JSON 形状。
//
// 全部金额键带 `_cents` 后缀且为整数（禁 float 的硬约束）；
// 键序即 struct 字段顺序，checksum 依赖它保持稳定。
type releaseManifest struct {
	SchemaVersion       uint32                  `json:"schema_version"`
	ProductID           uint64                  `json:"product_id"`
	ReleaseVersion      uint32                  `json:"release_version"`
	Name                string                  `json:"name"`
	CustomDisplayName   *string                 `json:"custom_display_name"`
	ProductType         string                  `json:"product_type"`
	PurchaseTemplateKey *string                 `json:"purchase_template_key"`
	ConsoleTemplateKey  string                  `json:"console_template_key"`
	BillingMode         string                  `json:"billing_mode"`
	FulfillmentMode     string                  `json:"fulfillment_mode"`
	Capabilities        []string                `json:"capabilities"`
	Pricing             map[string]int64        `json:"pricing"`
	SetupFeeCents       int64                   `json:"setup_fee_cents"`
	ConfigOptions       json.RawMessage         `json:"config_options"`
	PurchaseRequires    json.RawMessage         `json:"purchase_requires"`
	Stock               int32                   `json:"stock"`
	AutoSetup           bool                    `json:"auto_setup"`
	ProductGroupID      *uint64                 `json:"product_group_id"`
	AttributeSchema     *attributeSchemaSection `json:"attribute_schema"`
}

// attributeSchemaSection 是 manifest 里冻结的属性 Schema 引用。
type attributeSchemaSection struct {
	Version uint32          `json:"version"`
	Schema  json.RawMessage `json:"schema"`
}

// activeAttributeSchemaManifest 读取该产品类型当前生效的属性 Schema。
//
// 无生效版本返回 (nil, nil)：manifest 里 `attribute_schema: null` 表示
// 「发布时该类型没有属性 Schema」，与「Schema 为空数组」不同。
func activeAttributeSchemaManifest(ctx context.Context, tx *sql.Tx, code string) (*attributeSchemaSection, error) {
	var (
		version uint32
		schema  []byte
	)
	// TODO(sqlc): 生成后改调 q.GetActiveAttributeSchema。
	err := tx.QueryRowContext(ctx, getActiveAttributeSchemaSQL, code).Scan(
		new(uint64), new(string), &version, &schema, new(string), new(int8),
		new(sql.NullTime), new(sql.NullTime))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取生效属性 Schema 失败: %w", err)
	}
	return &attributeSchemaSection{Version: version, Schema: rawOrNull(schema)}, nil
}

// getProductTypeByCode 读取产品类型（manifest 需要计费/交付形态与能力清单）。
func getProductTypeByCode(ctx context.Context, tx *sql.Tx, code string) (*dbgen.CatalogProductType, error) {
	var row dbgen.CatalogProductType
	// TODO(sqlc): 生成后改调 q.GetProductTypeByCode。
	err := tx.QueryRowContext(ctx, getProductTypeByCodeSQL, code).Scan(
		&row.ID, &row.Code, &row.Label, &row.Icon, &row.PurchaseTemplateKey,
		&row.ConsoleTemplateKey, &row.CapabilitiesJson, &row.BillingMode,
		&row.FulfillmentMode, &row.PluginDriven, &row.SortOrder, &row.IsEnabled,
		&row.CreatedAt, &row.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, catalog.ErrProductTypeNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取产品类型 %q 失败: %w", code, err)
	}
	return &row, nil
}

// ─────────────────────────────────────────────────────────────
// Delete / Restore
// ─────────────────────────────────────────────────────────────

// Delete 软删商品。
//
// 前置：该商品下不得有任何服务实例。检查与写入在同一事务内，但**不加锁**——
// 竞态窗口（检查通过后又有人开通服务）由唯一性更强的路径承担：开通服务本身
// 会读取商品并校验上架状态，软删后新开通会失败；历史服务引用商品快照，
// 不受软删影响。这里不引入额外锁，避免把「删除」变成一条会阻塞下单的长事务。
func (r *CatalogWriteRepo) Delete(ctx context.Context, id uint64) error {
	if err := r.ready(); err != nil {
		return err
	}
	return r.runInTx(ctx, func(tx *sql.Tx, q *dbgen.Queries) error {
		var services int64
		// TODO(sqlc): 生成后改调 q.CountServicesByProduct。
		if err := tx.QueryRowContext(ctx, countServicesByProductSQL, id).Scan(&services); err != nil {
			return fmt.Errorf("adapter: 统计商品服务实例失败: %w", err)
		}
		if services > 0 {
			return catalog.ErrProductHasServices
		}
		// TODO(sqlc): 生成后改调 q.SoftDeleteProduct。
		res, err := tx.ExecContext(ctx, softDeleteProductSQL, time.Now().UTC(), id)
		if err != nil {
			return fmt.Errorf("adapter: 软删商品失败: %w", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("adapter: 读取软删影响行数失败: %w", err)
		}
		if affected == 0 {
			// 0 行有两种可能：商品不存在，或已删除。区分它们要让前端给出
			// 不同的提示（404 vs 409 语义），因此再查一次存在性。
			var exists bool
			if qErr := tx.QueryRowContext(ctx, existsProductSQL, id).Scan(&exists); qErr != nil {
				return fmt.Errorf("adapter: 确认商品存在性失败: %w", qErr)
			}
			if !exists {
				return catalog.ErrProductNotFound
			}
			return catalog.ErrProductAlreadyDeleted
		}
		return nil
	})
}

// Restore 恢复软删商品。
func (r *CatalogWriteRepo) Restore(ctx context.Context, id uint64) (*catalog.Product, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	err := r.runInTx(ctx, func(tx *sql.Tx, q *dbgen.Queries) error {
		// TODO(sqlc): 生成后改调 q.RestoreProduct。
		res, err := tx.ExecContext(ctx, restoreProductSQL, id)
		if err != nil {
			return fmt.Errorf("adapter: 恢复商品失败: %w", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("adapter: 读取恢复影响行数失败: %w", err)
		}
		if affected == 0 {
			var exists bool
			if qErr := tx.QueryRowContext(ctx, existsProductSQL, id).Scan(&exists); qErr != nil {
				return fmt.Errorf("adapter: 确认商品存在性失败: %w", qErr)
			}
			if !exists {
				return catalog.ErrProductNotFound
			}
			return catalog.ErrProductNotDeleted
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return r.getProductIncludingDeleted(ctx, id)
}

// ─────────────────────────────────────────────────────────────
// 读取辅助
// ─────────────────────────────────────────────────────────────

// getProductForUpdate 在事务内以 FOR UPDATE 读取商品（含已软删）。
func getProductForUpdate(ctx context.Context, tx *sql.Tx, id uint64) (*catalog.Product, error) {
	// TODO(sqlc): 生成后改调 q.GetProductForUpdate。
	row := tx.QueryRowContext(ctx, getProductForUpdateSQL, id)
	product, err := scanAdminProductDetail(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, catalog.ErrProductNotFound
	}
	if err != nil {
		return nil, err
	}
	return product, nil
}

// getProductIncludingDeleted 在事务外读取完整商品行（含已软删）。
//
// 复用 `scanAdminProductDetail`（与 admin_extra.go 同一列序）：
// 两次实现同一列序必然漂移，而漂移的表现是「字段被读进邻居」这类静默错乱。
func (r *CatalogWriteRepo) getProductIncludingDeleted(ctx context.Context, id uint64) (*catalog.Product, error) {
	// TODO(sqlc): 生成后改调 q.GetProductForAdmin（与 admin_extra 共用）。
	row := r.db.QueryRowContext(ctx, getProductForAdminSQL, id)
	product, err := scanAdminProductDetail(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, catalog.ErrProductNotFound
	}
	if err != nil {
		return nil, err
	}
	return product, nil
}

// assertProductReferences 校验跨行引用存在（分组必须是三级、类型必须已注册）。
//
// 为什么不用外键兜底：分组外键只覆盖「三级表存在性」，撞 1452 的报错是
// 英文的 SQL 细节且没有字段名；产品类型**没有外键**（逻辑引用），
// 不显式校验会写出一个指向不存在类型的商品，直到下单时才失败。
func assertProductReferences(ctx context.Context, tx *sql.Tx, in catalog.ProductWriteInput) error {
	if in.GroupID != nil {
		var exists bool
		// TODO(sqlc): 生成后改调 q.ExistsThirdProductGroup。
		if err := tx.QueryRowContext(ctx, existsThirdProductGroupSQL, *in.GroupID).Scan(&exists); err != nil {
			return fmt.Errorf("adapter: 校验商品分组存在性失败: %w", err)
		}
		if !exists {
			return catalog.ErrProductGroupNotFound
		}
	}
	var typeExists bool
	// TODO(sqlc): 生成后改调 q.ExistsProductTypeByCode。
	if err := tx.QueryRowContext(ctx, existsProductTypeByCodeSQL, in.ProductTypeCode).Scan(&typeExists); err != nil {
		return fmt.Errorf("adapter: 校验产品类型存在性失败: %w", err)
	}
	if !typeExists {
		return catalog.ErrProductTypeNotFound
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 事务与错误翻译
// ─────────────────────────────────────────────────────────────

// runInTx 在一个事务内执行 fn，并把事务内 Queries 传下去。
//
// 提交/回滚策略与 `BillingTxRunner.RunInTx` 一致：fn 出错 → 回滚（回滚失败
// 并入错误）；提交失败 → 直接返回；提交后再 Rollback 清理（ErrTxDone 属正常）。
func (r *CatalogWriteRepo) runInTx(ctx context.Context, fn func(*sql.Tx, *dbgen.Queries) error) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adapter: 开启 catalog 写事务失败: %w", err)
	}
	q := dbgen.New(tx)
	fnErr := fn(tx, q)
	if fnErr != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return errors.Join(fnErr, fmt.Errorf("adapter: 回滚 catalog 写事务失败: %w", rbErr))
		}
		return fnErr
	}
	if cerr := tx.Commit(); cerr != nil {
		return fmt.Errorf("adapter: 提交 catalog 写事务失败: %w", cerr)
	}
	return nil
}

// translateProductWriteError 把 MySQL 具体错误翻译成域哨兵，其余原样包装。
//
//   - 1452（外键约束失败）：分组 ID 在三级分组表里不存在。理论上
//     assertProductReferences 已经先拦了，但并发删除分组会走到这里，
//     翻译成领域哨兵让上层仍返回 422 而不是 500。
//   - 1062（唯一键）：商品表没有业务唯一键（name 不唯一），出现即数据异常；
//     仍单独翻译，便于日志区分「唯一键」与其它 SQL 错误。
func translateProductWriteError(err error, action string) error {
	var myErr *mysql.MySQLError
	if errors.As(err, &myErr) {
		switch myErr.Number {
		case 1452:
			return catalog.ErrProductGroupNotFound
		case 1062:
			return fmt.Errorf("adapter: %s时违反唯一键（%s），数据需人工核查: %w",
				action, myErr.Message, err)
		}
	}
	return fmt.Errorf("adapter: %s失败: %w", action, err)
}

// ─────────────────────────────────────────────────────────────
// 编码辅助
// ─────────────────────────────────────────────────────────────

// encodeCatalogPricing 把「周期 → 整数分」序列化为 JSON。
//
// 拒绝空 map：没有任何价格档位的商品无法售卖，而 JSON `{}` 会被读路径
// 解码成空价格表，前端渲染成「全部免费」。
func encodeCatalogPricing(pricing map[catalog.BillingCycle]int64) (json.RawMessage, error) {
	if len(pricing) == 0 {
		return nil, fmt.Errorf("adapter: 定价表为空，无法写入商品")
	}
	out := make(map[string]int64, len(pricing))
	for cycle, cents := range pricing {
		out[string(cycle)] = cents
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("adapter: 序列化定价表失败: %w", err)
	}
	return raw, nil
}

// stringifyPricing 把定价表转成 manifest 用的 map（键为字符串）。
func stringifyPricing(pricing map[catalog.BillingCycle]int64) map[string]int64 {
	out := make(map[string]int64, len(pricing))
	for cycle, cents := range pricing {
		out[string(cycle)] = cents
	}
	return out
}

// int8Status 把域状态转成落库 TINYINT。
//
// `sold_out` 已在域内被拒（它是派生状态），这里仍兜一次：
// 静默当成 on_sale 会把「库存 0」写成「有货」，是资损级错误。
func int8Status(s catalog.ProductStatus) int8 {
	if s == catalog.ProductOnSale {
		return 1
	}
	return 0
}

// nullJSONArg 把可空 JSON 转成参数；空（len==0）→ NULL。
//
// **不把 `{}` 折叠成 NULL**：空对象是「配置为空」，与「未配置」不同。
func nullJSONArg(v json.RawMessage) any {
	if len(v) == 0 {
		return nil
	}
	return []byte(v)
}

// rawOrNull 把可能为空的 JSON 原文转成 manifest 字段；空 → JSON null。
func rawOrNull(v json.RawMessage) json.RawMessage {
	if len(v) == 0 {
		return json.RawMessage("null")
	}
	return v
}

// ─────────────────────────────────────────────────────────────
// SQL（与 db/queries/catalog/product_write.sql 逐字等价）
// ─────────────────────────────────────────────────────────────

const existsThirdProductGroupSQL = `
SELECT EXISTS(SELECT 1 FROM catalog_third_product_groups WHERE id = ?)`

const existsProductTypeByCodeSQL = `
SELECT EXISTS(SELECT 1 FROM catalog_product_types WHERE code = ?)`

const existsProductSQL = `
SELECT EXISTS(SELECT 1 FROM catalog_products WHERE id = ?)`

const getProductTypeByCodeSQL = `
SELECT id, code, label, icon, purchase_template_key, console_template_key,
       capabilities_json, billing_mode, fulfillment_mode, plugin_driven,
       sort_order, is_enabled, created_at, updated_at
FROM catalog_product_types
WHERE code = ?`

const getProductForUpdateSQL = `
SELECT id, name, product_group_id, service_type_code, product_type,
       console_template, purchase_template_key, active_release_id,
       custom_display_name, remark, pricing, setup_fee_cents,
       config_options, purchase_requires, stock, status, sort_order,
       auto_setup, created_at, updated_at, deleted_at
FROM catalog_products
WHERE id = ?
FOR UPDATE`

const countServicesByProductSQL = `
SELECT COUNT(*) FROM catalog_services WHERE product_id = ?`

const insertProductSQL = `
INSERT INTO catalog_products (
  name, product_group_id, service_type_code, product_type, console_template,
  purchase_template_key, custom_display_name, remark, pricing, setup_fee_cents,
  config_options, purchase_requires, stock, status, sort_order, auto_setup
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

const updateProductSQL = `
UPDATE catalog_products SET
  name = ?,
  product_group_id = ?,
  service_type_code = ?,
  product_type = ?,
  console_template = ?,
  purchase_template_key = ?,
  custom_display_name = ?,
  remark = ?,
  pricing = ?,
  setup_fee_cents = ?,
  config_options = ?,
  purchase_requires = ?,
  stock = ?,
  status = ?,
  sort_order = ?,
  auto_setup = ?
WHERE id = ?`

const softDeleteProductSQL = `
UPDATE catalog_products
SET deleted_at = ?
WHERE id = ? AND deleted_at IS NULL`

const restoreProductSQL = `
UPDATE catalog_products
SET deleted_at = NULL
WHERE id = ? AND deleted_at IS NOT NULL`

const maxProductReleaseVersionSQL = `
SELECT CAST(COALESCE(MAX(version), 0) AS SIGNED) AS max_version
FROM catalog_product_releases
WHERE product_id = ?`

const insertProductReleaseSQL = `
INSERT INTO catalog_product_releases (
  product_id, version, manifest_json, checksum, status,
  requested_by, approved_by, published_at, reason
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`

const supersedePublishedReleasesSQL = `
UPDATE catalog_product_releases
SET status = 'superseded',
    superseded_by = ?,
    updated_at = CURRENT_TIMESTAMP(3)
WHERE product_id = ? AND id <> ? AND status = 'published'`

const setProductActiveReleaseSQL = `
UPDATE catalog_products
SET active_release_id = ?
WHERE id = ?`

// getActiveAttributeSchemaSQL 与 db/queries/catalog/attribute.sql 的
// `GetActiveAttributeSchema` 逐字等价（列集必须与 activeAttributeSchemaManifest
// 的扫描目标一一对应）。
const getActiveAttributeSchemaSQL = `
SELECT id, product_type_code, version, schema_json, checksum, is_active,
       created_at, updated_at
FROM catalog_attribute_schemas
WHERE product_type_code = ? AND is_active = 1
ORDER BY version DESC
LIMIT 1`

// 编译期保留 strconv 的使用（拼 Location 时由 http 层负责；此处避免 import 抖动）。
var _ = strconv.FormatUint

// derefOr 返回指针值，nil 时回落 fallback。
//
// 用于商品 PATCH 的「未传=保留现值」语义（setup_fee_cents / sort_order /
// auto_setup 三个指针字段）：调用方用 current 的现值作 fallback 即可。
func derefOr[T any](v *T, fallback T) T {
	if v == nil {
		return fallback
	}
	return *v
}
