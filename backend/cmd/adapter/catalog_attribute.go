package adapter

// catalog 域属性 Schema 适配器（`catalog.AttributeSchemaRepository`）。
//
// # 对应端点
//
//	GET  /api/v1/admin/catalog/attribute_schemas → ListByType
//	POST /api/v1/admin/catalog/attribute_schemas → CreateVersion
//
// # 事务与「至多一行 is_active=1」
//
// 表上只有 `uk_type_version` 与普通索引 `idx_type_active`，**没有**
// 「同一 type 至多一行 active」的唯一约束。因此 CreateVersion 必须在一个事务里
// 按固定顺序完成：
//
//	① 取下一版本号（COALESCE(MAX(version),0)+1 单语句）
//	② 插入新行（is_active 按 activate 决定）
//	③ 若 activate：把同类型**其它**行归零
//
// 顺序是「先插后归零」而不是「先归零后插入」：若插入失败（撞 uk_type_version），
// 先归零会让该类型在一段时间内**没有任何生效版本**——上线后一次失败的重试就
// 能让全站商品的下单属性校验全部跳过。先插后归零则要么完全成功，要么完全不变。
//
// 归零条件里带 `id <> 新行id`：新行自身必须保留 is_active=1，否则刚激活就
// 被自己归零，表现为「保存成功但版本没生效」。
//
// # 手写 SQL
//
// 与 `catalog_admin_extra.go` 同一先例（本批不允许执行 sqlc generate），
// SQL 与 `db/queries/catalog/attribute.sql` 逐字等价。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/go-sql-driver/mysql"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/catalog"
)

// errCatalogAttributeNotReady 表示零值适配器被调用。
var errCatalogAttributeNotReady = errors.New(
	"adapter: catalog 属性 Schema 适配器未初始化（请用 NewCatalogAttributeRepo 构造）")

// CatalogAttributeRepo 实现 `catalog.AttributeSchemaRepository`。
type CatalogAttributeRepo struct {
	db *sql.DB
}

// NewCatalogAttributeRepo 构造适配器；nil DB 直接拒绝。
func NewCatalogAttributeRepo(db *sql.DB) (*CatalogAttributeRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &CatalogAttributeRepo{db: db}, nil
}

// 编译期断言。
var _ catalog.AttributeSchemaRepository = (*CatalogAttributeRepo)(nil)

// ready 报告适配器是否已构造。
func (r *CatalogAttributeRepo) ready() error {
	if r == nil || r.db == nil {
		return errCatalogAttributeNotReady
	}
	return nil
}

// ListByType 返回某类型的全部 Schema 版本（version 倒序）。
//
// 解码失败**不跳过该行**：一份坏 Schema 会让该类型此后所有下单失败，
// 静默略过会让管理端看不到它，运营也就无从删改。返回错误让列表整页 500，
// detail 指明是哪一个版本——这是唯一能让人发现坏数据的路径。
func (r *CatalogAttributeRepo) ListByType(ctx context.Context, productTypeCode string) ([]catalog.AttributeSchemaVersion, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	// TODO(sqlc): 生成后改调 q.ListAttributeSchemasByType。
	rows, err := r.db.QueryContext(ctx, listAttributeSchemasByTypeSQL, productTypeCode)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询属性 Schema 版本失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]catalog.AttributeSchemaVersion, 0, 8)
	for rows.Next() {
		var (
			id        uint64
			code      string
			version   uint32
			schemaRaw []byte
			checksum  string
			isActive  int8
			createdAt sql.NullTime
			updatedAt sql.NullTime
		)
		if err := rows.Scan(&id, &code, &version, &schemaRaw, &checksum, &isActive, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("adapter: 扫描属性 Schema 行失败: %w", err)
		}
		fields, decErr := catalog.DecodeAttributeSchemaFields(schemaRaw)
		if decErr != nil {
			return nil, fmt.Errorf("adapter: 属性 Schema %d（%s v%d）解码失败: %w", id, code, version, decErr)
		}
		out = append(out, catalog.AttributeSchemaVersion{
			ID:              id,
			ProductTypeCode: code,
			Version:         version,
			Fields:          fields,
			Checksum:        checksum,
			IsActive:        isActive != 0,
			CreatedAt:       adminNullTime(createdAt),
			UpdatedAt:       adminNullTime(updatedAt),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历属性 Schema 结果集失败: %w", err)
	}
	return out, nil
}

// GetActive 返回该类型当前生效版本。
func (r *CatalogAttributeRepo) GetActive(ctx context.Context, productTypeCode string) (*catalog.AttributeSchemaVersion, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	var (
		id        uint64
		code      string
		version   uint32
		schemaRaw []byte
		checksum  string
		isActive  int8
		createdAt sql.NullTime
		updatedAt sql.NullTime
	)
	// TODO(sqlc): 生成后改调 q.GetActiveAttributeSchema。
	err := r.db.QueryRowContext(ctx, getActiveAttributeSchemaSQL, productTypeCode).Scan(
		&id, &code, &version, &schemaRaw, &checksum, &isActive, &createdAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, catalog.ErrAttributeSchemaNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取生效属性 Schema 失败: %w", err)
	}
	fields, decErr := catalog.DecodeAttributeSchemaFields(schemaRaw)
	if decErr != nil {
		return nil, fmt.Errorf("adapter: 生效属性 Schema %d（%s v%d）解码失败: %w", id, code, version, decErr)
	}
	return &catalog.AttributeSchemaVersion{
		ID:              id,
		ProductTypeCode: code,
		Version:         version,
		Fields:          fields,
		Checksum:        checksum,
		IsActive:        isActive != 0,
		CreatedAt:       adminNullTime(createdAt),
		UpdatedAt:       adminNullTime(updatedAt),
	}, nil
}

// CreateVersion 在一个事务内追加一个版本并（可选）激活它。
//
// 顺序：取版本号 → 插入 → （activate 时）把其它行归零。理由见文件头。
func (r *CatalogAttributeRepo) CreateVersion(
	ctx context.Context, productTypeCode string, fields []catalog.AttributeSchema, activate bool,
) (*catalog.AttributeSchemaVersion, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	schemaJSON, checksum, err := encodeAttributeSchema(fields)
	if err != nil {
		return nil, err
	}
	var newID uint64
	err = r.runInTx(ctx, func(tx *sql.Tx) error {
		var maxVersion int64
		// TODO(sqlc): 生成后改调 q.MaxAttributeSchemaVersion。
		if scanErr := tx.QueryRowContext(ctx, maxAttributeSchemaVersionSQL, productTypeCode).Scan(&maxVersion); scanErr != nil {
			return fmt.Errorf("adapter: 读取属性 Schema 版本号失败: %w", scanErr)
		}
		if maxVersion < 0 || maxVersion >= math.MaxUint32 {
			return fmt.Errorf("adapter: 产品类型 %q 的属性 Schema 版本号异常（%d），数据需人工核查",
				productTypeCode, maxVersion)
		}
		nextVersion := uint32(maxVersion) + 1
		activeFlag := int8(0)
		if activate {
			activeFlag = 1
		}
		// TODO(sqlc): 生成后改调 q.InsertAttributeSchema。
		res, execErr := tx.ExecContext(ctx, insertAttributeSchemaSQL,
			productTypeCode, nextVersion, schemaJSON, checksum, activeFlag)
		if execErr != nil {
			return translateAttributeSchemaError(execErr)
		}
		id, idErr := res.LastInsertId()
		if idErr != nil {
			return fmt.Errorf("adapter: 读取新建属性 Schema 主键失败: %w", idErr)
		}
		newID = uint64(id)
		if !activate {
			return nil
		}
		// 把同类型的**其它**行归零（新行自身必须保持 active）。
		// TODO(sqlc): 生成后改调 q.DeactivateOtherAttributeSchemas（参数：type, id）。
		if _, deactErr := tx.ExecContext(ctx, deactivateOtherAttributeSchemasSQL, productTypeCode, newID); deactErr != nil {
			return fmt.Errorf("adapter: 归零旧属性 Schema 版本失败: %w", deactErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return r.getByID(ctx, newID)
}

// ProductTypeExists 报告产品类型 code 是否已注册。
func (r *CatalogAttributeRepo) ProductTypeExists(ctx context.Context, code string) (bool, error) {
	if err := r.ready(); err != nil {
		return false, err
	}
	var exists bool
	// TODO(sqlc): 生成后改调 q.ExistsProductTypeByCode（与 catalog_write.go 共用）。
	if err := r.db.QueryRowContext(ctx, existsProductTypeByCodeSQL, code).Scan(&exists); err != nil {
		return false, fmt.Errorf("adapter: 校验产品类型存在性失败: %w", err)
	}
	return exists, nil
}

// getByID 回读刚写入的版本行（事务外）。
func (r *CatalogAttributeRepo) getByID(ctx context.Context, id uint64) (*catalog.AttributeSchemaVersion, error) {
	var (
		rowID     uint64
		code      string
		version   uint32
		schemaRaw []byte
		checksum  string
		isActive  int8
		createdAt sql.NullTime
		updatedAt sql.NullTime
	)
	// TODO(sqlc): 生成后改调 q.GetAttributeSchemaByID（需在 attribute.sql 补登记）。
	err := r.db.QueryRowContext(ctx, getAttributeSchemaByIDSQL, id).Scan(
		&rowID, &code, &version, &schemaRaw, &checksum, &isActive, &createdAt, &updatedAt)
	if err != nil {
		return nil, fmt.Errorf("adapter: 回读属性 Schema %d 失败: %w", id, err)
	}
	fields, decErr := catalog.DecodeAttributeSchemaFields(schemaRaw)
	if decErr != nil {
		return nil, fmt.Errorf("adapter: 回读的属性 Schema %d 解码失败: %w", id, decErr)
	}
	return &catalog.AttributeSchemaVersion{
		ID:              rowID,
		ProductTypeCode: code,
		Version:         version,
		Fields:          fields,
		Checksum:        checksum,
		IsActive:        isActive != 0,
		CreatedAt:       adminNullTime(createdAt),
		UpdatedAt:       adminNullTime(updatedAt),
	}, nil
}

// runInTx 在事务内执行 fn。
func (r *CatalogAttributeRepo) runInTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adapter: 开启属性 Schema 事务失败: %w", err)
	}
	fnErr := fn(tx)
	if fnErr != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return errors.Join(fnErr, fmt.Errorf("adapter: 回滚属性 Schema 事务失败: %w", rbErr))
		}
		return fnErr
	}
	if cerr := tx.Commit(); cerr != nil {
		return fmt.Errorf("adapter: 提交属性 Schema 事务失败: %w", cerr)
	}
	return nil
}

// encodeAttributeSchema 把字段定义编码成「落库 JSON + checksum」。
//
// 先算出规范化 JSON，再对它求 checksum：两者必须来自**同一份字节**，
// 否则「checksum 对应的内容」与「实际落库的内容」会在键序/省略值上出现差异。
func encodeAttributeSchema(fields []catalog.AttributeSchema) (json.RawMessage, string, error) {
	raw, err := catalog.MarshalAttributeSchemaFields(fields)
	if err != nil {
		return nil, "", fmt.Errorf("adapter: 序列化属性 Schema 失败: %w", err)
	}
	return raw, catalog.ComputeAttributeSchemaChecksum(fields), nil
}

// translateAttributeSchemaError 翻译 MySQL 错误。
//
// 1062（uk_type_version 冲突）：并发两次创建撞同一版本号 → 域哨兵（上层 409 语义）。
// 其余原样包装。
func translateAttributeSchemaError(err error) error {
	var myErr *mysql.MySQLError
	if errors.As(err, &myErr) && myErr.Number == 1062 {
		return fmt.Errorf("%w: %s", catalog.ErrAttributeSchemaConflict, myErr.Message)
	}
	return fmt.Errorf("adapter: 写入属性 Schema 失败: %w", err)
}

// ─────────────────────────────────────────────────────────────
// SQL（与 db/queries/catalog/attribute.sql 逐字等价）
// ─────────────────────────────────────────────────────────────

const listAttributeSchemasByTypeSQL = `
SELECT id, product_type_code, version, schema_json, checksum, is_active,
       created_at, updated_at
FROM catalog_attribute_schemas
WHERE product_type_code = ?
ORDER BY version DESC, id DESC`

const maxAttributeSchemaVersionSQL = `
SELECT CAST(COALESCE(MAX(version), 0) AS SIGNED) AS max_version
FROM catalog_attribute_schemas
WHERE product_type_code = ?`

const insertAttributeSchemaSQL = `
INSERT INTO catalog_attribute_schemas (
  product_type_code, version, schema_json, checksum, is_active
) VALUES (?, ?, ?, ?, ?)`

// deactivateOtherAttributeSchemasSQL 归零同类型的**其它**生效行。
//
// 与 db/queries 的 `DeactivateAttributeSchemasOfType` 差异：多一个 `id <> ?`。
// 必须先插入再归零，所以归零时不能把新行自己也归零——条件写进 SQL 而不是
// 「归零后再 update 回来」：后者在两次语句之间有一瞬该类型零生效版本。
const deactivateOtherAttributeSchemasSQL = `
UPDATE catalog_attribute_schemas
SET is_active = 0
WHERE product_type_code = ? AND is_active = 1 AND id <> ?`

const getAttributeSchemaByIDSQL = `
SELECT id, product_type_code, version, schema_json, checksum, is_active,
       created_at, updated_at
FROM catalog_attribute_schemas
WHERE id = ?`

// 编译期确保 dbgen 仍被本文件引用（生成后会用到；当前手写 SQL 阶段保留）。
var _ = dbgen.New
