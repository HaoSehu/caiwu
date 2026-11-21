package adapter

// catalog 域体验模板适配器（`catalog.ExperienceTemplateRepository`）。
//
// # 对应端点
//
//	GET  /api/v1/admin/catalog/console_templates → ListByKind(console)
//	POST /api/v1/admin/catalog/console_templates → Insert
//
// # 表的选择
//
// 落到 `catalog_experience_templates`（000011:438），不是 spec 假想的
// `catalog_console_templates`（库里不存在，见 internal/catalog/template.go 文件头）。
// kind 闭集由 CHECK ck_template_kind 约束，本适配器只透传不校验——校验在域层，
// 且 CHECK 是最后一道防线，撞它说明域层漏了判定。
//
// # 唯一键冲突
//
// uk_kind_key(kind, template_key) 撞 1062 → 域哨兵 ErrExperienceTemplateExists。
// 上层据此返回「模板已存在」而不是 500。**不要**用 `INSERT ... ON DUPLICATE KEY
// UPDATE` 静默覆盖：模板内容被静默改写会让线上控制台在无人知晓时换掉渲染逻辑，
// 而 checksum 变了却没有审计记录。
//
// # is_builtin 固定 0
//
// 内置模板只能来自迁移种子（旧库 5 行：purchase:compute/package、
// console:compute/port_mapping/package）。管理端注册的模板若可标记 builtin，
// 任何人都能造一个「不可删除」的行——内置语义必须由数据来源保证，不是请求参数。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/catalog"
)

// errCatalogTemplateNotReady 表示零值适配器被调用。
var errCatalogTemplateNotReady = errors.New(
	"adapter: catalog 体验模板适配器未初始化（请用 NewCatalogTemplateRepo 构造）")

// CatalogTemplateRepo 实现 `catalog.ExperienceTemplateRepository`。
type CatalogTemplateRepo struct {
	db *sql.DB
}

// NewCatalogTemplateRepo 构造适配器；nil DB 直接拒绝。
func NewCatalogTemplateRepo(db *sql.DB) (*CatalogTemplateRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &CatalogTemplateRepo{db: db}, nil
}

// 编译期断言。
var _ catalog.ExperienceTemplateRepository = (*CatalogTemplateRepo)(nil)

// ready 报告适配器是否已构造。
func (r *CatalogTemplateRepo) ready() error {
	if r == nil || r.db == nil {
		return errCatalogTemplateNotReady
	}
	return nil
}

// ListByKind 返回该 kind 的全部模板（含停用项），按 id 升序。
func (r *CatalogTemplateRepo) ListByKind(ctx context.Context, kind catalog.TemplateKind) ([]catalog.ExperienceTemplate, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	// TODO(sqlc): 生成后改调 q.ListExperienceTemplatesByKind。
	rows, err := r.db.QueryContext(ctx, listExperienceTemplatesByKindSQL, string(kind))
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询体验模板失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]catalog.ExperienceTemplate, 0, 8)
	for rows.Next() {
		tpl, scanErr := scanExperienceTemplate(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, *tpl)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历体验模板结果集失败: %w", err)
	}
	return out, nil
}

// Insert 插入一行模板并回读。
//
// 回读而不是「把入参原样返回」：created_at / updated_at 由 DB 默认值生成，
// 直接返回入参会让 201 响应里时间为零值，客户端拿它做「最近更新」排序就全错。
func (r *CatalogTemplateRepo) Insert(ctx context.Context, tpl catalog.ExperienceTemplate) (*catalog.ExperienceTemplate, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	// TODO(sqlc): 生成后改调 q.InsertExperienceTemplate。
	res, err := r.db.ExecContext(ctx, insertExperienceTemplateSQL,
		string(tpl.Kind), tpl.TemplateKey, tpl.Name, tpl.Version,
		nullRawJSONArg(tpl.Schema), nullRawJSONArg(tpl.ComponentWhitelist),
		tpl.Checksum, boolToUint8(tpl.IsEnabled))
	if err != nil {
		var myErr *mysql.MySQLError
		if errors.As(err, &myErr) && myErr.Number == 1062 {
			return nil, fmt.Errorf("%w: %s", catalog.ErrExperienceTemplateExists, myErr.Message)
		}
		return nil, fmt.Errorf("adapter: 写入体验模板失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取新建体验模板主键失败: %w", err)
	}
	if id <= 0 {
		return nil, fmt.Errorf("adapter: 新建体验模板未返回有效主键（%d）", id)
	}
	return r.getByID(ctx, uint64(id))
}

// getByID 回读模板行。
func (r *CatalogTemplateRepo) getByID(ctx context.Context, id uint64) (*catalog.ExperienceTemplate, error) {
	// TODO(sqlc): 生成后改调 q.GetExperienceTemplateByID（需在 attribute.sql 补登记）。
	row := r.db.QueryRowContext(ctx, getExperienceTemplateByIDSQL, id)
	return scanExperienceTemplate(row)
}

// experienceTemplateScanner 是 *sql.Row 与 *sql.Rows 的公共扫描面。
type experienceTemplateScanner interface {
	Scan(dest ...any) error
}

// scanExperienceTemplate 按 listExperienceTemplatesByKindSQL 的列序扫描一行。
func scanExperienceTemplate(s experienceTemplateScanner) (*catalog.ExperienceTemplate, error) {
	var (
		id           uint64
		kind         string
		templateKey  string
		name         string
		version      uint32
		schemaRaw    []byte
		whitelistRaw []byte
		checksum     string
		isBuiltin    bool
		isEnabled    bool
		createdAt    sql.NullTime
		updatedAt    sql.NullTime
	)
	if err := s.Scan(&id, &kind, &templateKey, &name, &version, &schemaRaw,
		&whitelistRaw, &checksum, &isBuiltin, &isEnabled, &createdAt, &updatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		return nil, fmt.Errorf("adapter: 扫描体验模板行失败: %w", err)
	}
	return &catalog.ExperienceTemplate{
		ID:                 id,
		Kind:               catalog.TemplateKind(kind),
		TemplateKey:        templateKey,
		Name:               name,
		Version:            version,
		Schema:             rawJSONPtrOrNil(schemaRaw),
		ComponentWhitelist: rawJSONPtrOrNil(whitelistRaw),
		Checksum:           checksum,
		IsBuiltin:          isBuiltin,
		IsEnabled:          isEnabled,
		CreatedAt:          adminNullTime(createdAt),
		UpdatedAt:          adminNullTime(updatedAt),
	}, nil
}

// rawJSONPtrOrNil 把可空 JSON 列转成 *json.RawMessage（NULL → nil）。
func rawJSONPtrOrNil(raw []byte) *json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	v := json.RawMessage(raw)
	return &v
}

// nullRawJSONArg 把 *json.RawMessage 转成 INSERT 参数（nil → SQL NULL）。
func nullRawJSONArg(v *json.RawMessage) any {
	if v == nil || len(*v) == 0 {
		return nil
	}
	return []byte(*v)
}

// ─────────────────────────────────────────────────────────────
// SQL（与 db/queries/catalog/attribute.sql 逐字等价）
// ─────────────────────────────────────────────────────────────

const listExperienceTemplatesByKindSQL = `
SELECT id, kind, template_key, name, version, schema_json,
       component_whitelist_json, checksum, is_builtin, is_enabled,
       created_at, updated_at
FROM catalog_experience_templates
WHERE kind = ?
ORDER BY id`

const insertExperienceTemplateSQL = `
INSERT INTO catalog_experience_templates (
  kind, template_key, name, version, schema_json,
  component_whitelist_json, checksum, is_builtin, is_enabled
) VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?)`

const getExperienceTemplateByIDSQL = `
SELECT id, kind, template_key, name, version, schema_json,
       component_whitelist_json, checksum, is_builtin, is_enabled,
       created_at, updated_at
FROM catalog_experience_templates
WHERE id = ?`
