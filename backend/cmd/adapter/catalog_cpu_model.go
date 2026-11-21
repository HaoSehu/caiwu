package adapter

// catalog 域 CPU 型号目录适配器（`catalog.CpuModelRepository`）。
//
// # 对应端点
//
//	GET    /api/v1/admin/cpu_models       → List
//	POST   /api/v1/admin/cpu_models       → Create
//	PATCH  /api/v1/admin/cpu_models/{id}  → Update
//	DELETE /api/v1/admin/cpu_models/{id}  → Delete
//
// # 为什么手写 SQL 而不是 sqlc
//
// 与 `catalog_admin_extra.go` / `catalog_write.go` / `catalog_group_write.go`
// 同一先例：本批硬约束不允许执行 `sqlc generate`，而适配器一旦引用尚未生成的
// 函数就直接编译失败。`db/queries/catalog/cpu_model.sql` 已登记**全部**语句
// （供协调者统一生成），本文件的 SQL 与它逐字等价（空白归一后）；生成后可按
// `TODO(sqlc)` 逐条替换，列集与参数顺序不变。
//
// # 为什么 Update 要「行锁 → 合并 → 全字段 UPDATE」
//
// 有两个不变量依赖**合并后的值**而不是本次提交的字段：
//
//  1. `ck_cpu_threads CHECK (threads >= cores)`：只改 cores（100 → 200）会让
//     原有的 threads=128 变成非法。只校验「提交了的字段」是漏检。
//  2. `uk_code`：改名后的 code 是否撞车，只有拿到行内现值之外的全表唯一性
//     才能判定——由数据库的唯一键兜底（1062 翻译），这里不预查（预查在并发下
//     恒为 TOCTOU）。
//
// 因此写路径先 `SELECT ... FOR UPDATE` 拿现值，再调域内
// `catalog.MergeCpuModelUpdate` 合并并校验，最后用一个全字段 UPDATE 落库。
//
// # 删除前置为什么扫 `config_options`（且不用 JSON_SEARCH）
//
// 新库没有 `catalog_products.cpu_model_id` 这类外键列：商品对型号的引用存在
// `config_options` JSON 的选项子项里（`value` 存型号 code，早期数据可能存 id）。
// 没有外键就没有数据库级兜底，删除前必须在**同一事务**里扫一遍，否则删掉
// 一个在售商品正在用的型号，商品配置会在购买页变成空选项——没有任何报错，
// 只有用户看到「CPU：未选择」。
//
// 扫描**取回原文在 Go 里精确比较**，不用 `JSON_SEARCH`：后者的 `_` 与 `%`
// 是 LIKE 通配符（型号 code 允许 `_`，搜 `epyc_9654` 会命中 `epycX9654`），
// 于是没引用的型号被判成「被引用」，删除被无理由拒绝、运营还查不出引用在哪。
// 判定口径只认**字符串精确相等**（code 或 id 的十进制字符串），不认 JSON 数字：
// 配置里 `cpu_count: 7` 这类数字遍地都是，按数字匹配会让大多数型号永远删不掉，
// 而错误理由显示为「仍被商品引用」——误判比漏检更难排查。理由详见
// countProductsReferencingCpuModel。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/catalog"
)

// errCpuModelRepoNotReady 表示零值适配器被调用。
var errCpuModelRepoNotReady = errors.New(
	"adapter: catalog CPU 型号适配器未初始化（请用 NewCatalogCpuModelRepo 构造）")

// CatalogCpuModelRepo 实现 `catalog.CpuModelRepository`。
type CatalogCpuModelRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewCatalogCpuModelRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewCatalogCpuModelRepo(db *sql.DB) (*CatalogCpuModelRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &CatalogCpuModelRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var _ catalog.CpuModelRepository = (*CatalogCpuModelRepo)(nil)

// ready 报告适配器是否已构造。
func (r *CatalogCpuModelRepo) ready() error {
	if r == nil || r.db == nil {
		return errCpuModelRepoNotReady
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 读取
// ─────────────────────────────────────────────────────────────

// List 列出全部型号（含已下架），按 (sort_order, id) 升序。
func (r *CatalogCpuModelRepo) List(ctx context.Context) ([]catalog.CpuModel, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	// TODO(sqlc): 生成后改调 q.ListCpuModels。
	rows, err := r.db.QueryContext(ctx, listCpuModelsSQL)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询 CPU 型号列表失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]catalog.CpuModel, 0, 16)
	for rows.Next() {
		m, scanErr := scanCpuModel(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, *m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历 CPU 型号结果集失败: %w", err)
	}
	return out, nil
}

// Get 读取单个型号；无行返回 ErrCpuModelNotFound。
func (r *CatalogCpuModelRepo) Get(ctx context.Context, id uint64) (*catalog.CpuModel, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	// TODO(sqlc): 生成后改调 q.GetCpuModel。
	m, err := scanCpuModel(r.db.QueryRowContext(ctx, getCpuModelSQL, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, catalog.ErrCpuModelNotFound
	}
	if err != nil {
		return nil, err
	}
	return m, nil
}

// ─────────────────────────────────────────────────────────────
// 新建
// ─────────────────────────────────────────────────────────────

// Create 插入一行并回读。
//
// 输入必须是 `catalog.NormalizeCpuModelCreate` 的输出（Code 非 nil、Threads 非 nil）：
// 这里再兜一次「nil 会导致零值落库」的情况——空 code 会撞 uk_code 或者写出
// 一个无法识别的型号，属于不可逆的数据污染。
func (r *CatalogCpuModelRepo) Create(ctx context.Context, in catalog.CpuModelCreateInput) (*catalog.CpuModel, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if in.Code == nil || *in.Code == "" {
		return nil, errors.New("adapter: 新建 CPU 型号时 code 未归一化（实现缺陷）")
	}
	if in.Threads == nil {
		return nil, errors.New("adapter: 新建 CPU 型号时 threads 未归一化（实现缺陷）")
	}

	enabled := int8(1)
	if in.Enabled != nil {
		enabled = boolToInt8(*in.Enabled)
	}

	var newID uint64
	err := r.runInTx(ctx, func(tx *sql.Tx) error {
		// TODO(sqlc): 生成后改调 q.InsertCpuModel。
		res, execErr := tx.ExecContext(ctx, insertCpuModelSQL,
			*in.Code,
			in.Vendor,
			in.ModelName,
			in.Cores,
			*in.Threads,
			nullInt16Arg(in.BaseClockMhz),
			nullInt16Arg(in.BoostClockMhz),
			enabled,
			in.SortOrder,
			in.Remark,
		)
		if execErr != nil {
			return translateCpuModelWriteError(execErr, "新建 CPU 型号")
		}
		id, idErr := res.LastInsertId()
		if idErr != nil {
			return fmt.Errorf("adapter: 读取新建 CPU 型号主键失败: %w", idErr)
		}
		if id <= 0 {
			return fmt.Errorf("adapter: 新建 CPU 型号未返回有效主键（%d）", id)
		}
		newID = uint64(id)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return r.Get(ctx, newID)
}

// ─────────────────────────────────────────────────────────────
// 修改
// ─────────────────────────────────────────────────────────────

// Update 行锁读 → 合并校验 → 全字段 UPDATE → 回读。
func (r *CatalogCpuModelRepo) Update(ctx context.Context, id uint64, in catalog.CpuModelUpdateInput) (*catalog.CpuModel, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	err := r.runInTx(ctx, func(tx *sql.Tx) error {
		current, lockErr := lockCpuModel(ctx, tx, id)
		if lockErr != nil {
			return lockErr
		}
		next, mergeErr := catalog.MergeCpuModelUpdate(current, in)
		if mergeErr != nil {
			return mergeErr
		}
		// TODO(sqlc): 生成后改调 q.UpdateCpuModel。
		if _, execErr := tx.ExecContext(ctx, updateCpuModelSQL,
			next.Code,
			next.Vendor,
			next.ModelName,
			next.Cores,
			next.Threads,
			nullInt16Arg(next.BaseClockMhz),
			nullInt16Arg(next.BoostClockMhz),
			boolToInt8(next.Enabled),
			next.SortOrder,
			next.Remark,
			id,
		); execErr != nil {
			return translateCpuModelWriteError(execErr, "修改 CPU 型号")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return r.Get(ctx, id)
}

// ─────────────────────────────────────────────────────────────
// 删除
// ─────────────────────────────────────────────────────────────

// Delete 行锁读 → 引用计数 → DELETE。
//
// 引用计数与删除在**同一事务**内：分开做会让「两次查询之间刚好有人把型号
// 加进商品配置」的窗口变成静默的悬空引用。
func (r *CatalogCpuModelRepo) Delete(ctx context.Context, id uint64) error {
	if err := r.ready(); err != nil {
		return err
	}
	return r.runInTx(ctx, func(tx *sql.Tx) error {
		current, lockErr := lockCpuModel(ctx, tx, id)
		if lockErr != nil {
			return lockErr
		}

		// 引用检查：见文件头「删除前置为什么不用 JSON_SEARCH」。
		refs, refErr := countProductsReferencingCpuModel(ctx, tx, current.Code, id)
		if refErr != nil {
			return refErr
		}
		if refs > 0 {
			return catalog.ErrCpuModelInUse
		}

		// TODO(sqlc): 生成后改调 q.DeleteCpuModel。
		res, execErr := tx.ExecContext(ctx, deleteCpuModelSQL, id)
		if execErr != nil {
			return translateCpuModelWriteError(execErr, "删除 CPU 型号")
		}
		affected, affErr := res.RowsAffected()
		if affErr != nil {
			return fmt.Errorf("adapter: 读取 CPU 型号删除影响行数失败: %w", affErr)
		}
		if affected == 0 {
			// 行锁读已确认存在，0 行只可能是并发删除——按不存在处理，
			// 语义比 500 更准确（调用方要的结果「没了」已经成立）。
			return catalog.ErrCpuModelNotFound
		}
		return nil
	})
}

// countProductsReferencingCpuModel 统计引用了该型号的商品数（含已软删）。
//
// # 判定口径（只认字符串，且必须精确相等）
//
// 命中条件：JSON 里任何一个**字符串**值等于型号 `code` 或等于 id 的十进制
// 字符串（API 契约里 ID 一律是字符串，配置 JSON 存的也是字符串）。
//
// # 为什么在 Go 里遍历而不是用 `JSON_SEARCH`
//
// `JSON_SEARCH` 的 `search_str` 是 **LIKE 语义**：`_` 与 `%` 是通配符。
// 型号 code 允许 `_`（如 `epyc_9654`），搜它会一并命中 `epycX9654`——
// 没引用的型号被判成「被引用」，删除被无理由拒绝，而运营按「仍被引用」
// 去查却找不到任何引用它的商品。我们要的是**精确相等**，这恰好是
// `JSON_SEARCH` 表达不了的语义（除非对每个候选值手工转义 `_`/`%`——
// 那还不如直接把值取回来比。
//
// # 为什么不匹配 JSON 数字
//
// 曾经考虑「数字 == id 也算引用」，但配置 JSON 里到处是数字
// （`cpu_count: 7`、`sort_order: 7`、`mem: 7`）。按数字匹配会让**大部分
// 型号永远删不掉**，而运营看到的理由是「仍被商品引用」却找不到引用在哪。
// 误判的代价不对称：漏检产生悬空引用（购买页「CPU：未选择」），但误判
// 产生「删不掉且查不出原因」——前者可以在商品保存时校验，后者无解。
// 因此只认字符串，与 API 契约「ID 对外是字符串」保持一致。
//
// # 这个口径建立在一个假设上（显式记录）
//
// 「商品对型号的引用存在 `config_options` 里」是**本批的推断**，不是 schema
// 的承诺：迁移 000044 只建了型号目录表，没有建「商品 ↔ 型号」关联表或列。
// 当前 schema 下这是引用唯一可能落的位置；若后续补了
// `catalog_products.cpu_model_id` 或独立的关联表，本检查必须改看那里
// （外键能兜底时，这段遍历就该整体删除）。已登记进 coordinatorTodo。
//
// # 残余竞态（显式记录，不假装已解决）
//
// 本检查在删除事务内执行，但没有行锁覆盖「商品配置写入」那条路径：
// 检查通过后、事务提交前，另一个请求仍可能把该 code 写进某商品的配置。
// 新库没有 `catalog_products.cpu_model_id` 这类外键，数据库层无法兜底。
// 关闭窗口需要「型号引用表 + 外键」或商品写路径也锁型号行——两者都超出
// 本批边界，已登记进 coordinatorTodo。
func countProductsReferencingCpuModel(ctx context.Context, tx *sql.Tx, code string, id uint64) (int, error) {
	idText := strconv.FormatUint(id, 10)

	// TODO(sqlc): 生成后改调 q.ListProductsWithConfigOptions。
	rows, err := tx.QueryContext(ctx, listProductsWithConfigOptionsSQL)
	if err != nil {
		return 0, fmt.Errorf("adapter: 查询商品配置项失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	count := 0
	for rows.Next() {
		var (
			productID uint64
			raw       []byte
		)
		if scanErr := rows.Scan(&productID, &raw); scanErr != nil {
			return 0, fmt.Errorf("adapter: 扫描商品配置项失败: %w", scanErr)
		}
		hit, walkErr := jsonReferencesValue(raw, code, idText)
		if walkErr != nil {
			// 单行 JSON 损坏不能当成「没有引用」：跳过它会让删除放行，
			// 而那一行恰恰可能是唯一引用者。按内部错误中止。
			return 0, fmt.Errorf("adapter: 商品 %d 的 config_options 不是合法 JSON: %w", productID, walkErr)
		}
		if hit {
			count++
		}
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("adapter: 遍历商品配置项失败: %w", err)
	}
	return count, nil
}

// jsonReferencesValue 报告 JSON 文档里是否有字符串值精确等于 code 或 idText。
//
// 只认精确相等，不做子串匹配（`epyc-9654` 不应命中 `epyc-9654x`）。
func jsonReferencesValue(raw []byte, code, idText string) (bool, error) {
	if len(raw) == 0 {
		return false, nil
	}
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false, err
	}
	return jsonDocHasValue(doc, code, idText), nil
}

// jsonDocHasValue 递归遍历已解码的 JSON 文档，只看字符串值。
func jsonDocHasValue(v any, code, idText string) bool {
	switch node := v.(type) {
	case string:
		return node == code || node == idText
	case []any:
		for _, item := range node {
			if jsonDocHasValue(item, code, idText) {
				return true
			}
		}
	case map[string]any:
		for _, item := range node {
			if jsonDocHasValue(item, code, idText) {
				return true
			}
		}
	}
	return false
}

// ─────────────────────────────────────────────────────────────
// 事务与扫描
// ─────────────────────────────────────────────────────────────

// runInTx 在一个事务内执行 fn。
//
// 提交/回滚策略与 `catalog_write.go` 的 runInTx 一致：fn 出错 → 回滚
// （回滚失败并入错误）；提交失败 → 直接返回；提交后再 Rollback 清理。
func (r *CatalogCpuModelRepo) runInTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adapter: 开启 CPU 型号写事务失败: %w", err)
	}
	fnErr := fn(tx)
	if fnErr != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return errors.Join(fnErr, fmt.Errorf("adapter: 回滚 CPU 型号写事务失败: %w", rbErr))
		}
		return fnErr
	}
	if cerr := tx.Commit(); cerr != nil {
		return fmt.Errorf("adapter: 提交 CPU 型号写事务失败: %w", cerr)
	}
	return nil
}

// scanCpuModel 按 `cpuModelColumns` 的列序扫描一行。
//
// 列序与 `db/queries/catalog/cpu_model.sql` 及 `db/gen/models.go` 的
// `CatalogCpuModel` 一致：扫描目标漂移（cores 读进 threads）不会报错，
// 只会让数据静默错位。
//
// 复用同包的 `rowScanner`（定义在 catalog_group_write.go）：`*sql.Row` 与
// `*sql.Rows` 的公共读取面只应有一份声明，重复定义会让「加一个可扫描来源」
// 变成两处同改。
func scanCpuModel(row rowScanner) (*catalog.CpuModel, error) {
	var (
		m          catalog.CpuModel
		baseClock  sql.NullInt16
		boostClock sql.NullInt16
		isEnabled  int8
		sortOrder  int32
		createdAt  sql.NullTime
		updatedAt  sql.NullTime
	)
	if err := row.Scan(
		&m.ID, &m.Code, &m.Vendor, &m.ModelName, &m.Cores, &m.Threads,
		&baseClock, &boostClock, &isEnabled, &sortOrder, &m.Remark,
		&createdAt, &updatedAt,
	); err != nil {
		return nil, err
	}
	m.BaseClockMhz = nullInt16Ptr(baseClock)
	m.BoostClockMhz = nullInt16Ptr(boostClock)
	m.Enabled = isEnabled != 0
	m.SortOrder = sortOrder
	if createdAt.Valid {
		m.CreatedAt = createdAt.Time
	}
	if updatedAt.Valid {
		m.UpdatedAt = updatedAt.Time
	}
	return &m, nil
}

// lockCpuModel 在事务内行锁读取目标型号。
func lockCpuModel(ctx context.Context, tx *sql.Tx, id uint64) (*catalog.CpuModel, error) {
	// TODO(sqlc): 生成后改调 q.LockCpuModel。
	m, err := scanCpuModel(tx.QueryRowContext(ctx, lockCpuModelSQL, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, catalog.ErrCpuModelNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 行锁读取 CPU 型号 %d 失败: %w", id, err)
	}
	return m, nil
}

// translateCpuModelWriteError 把 MySQL 具体错误翻译成域哨兵。
//
//   - 1062（唯一键）：只可能是 `uk_code`。**不透出驱动原文**——它的消息里含
//     `Duplicate entry 'amd-9654' for key 'uk_code'`，把用户提交的值回显进
//     错误文本没有必要，也会让日志里出现两份同样的字符串。
//   - 3819（CHECK 约束失败）：域内已提前判过 threads >= cores，走到这里说明
//     有绕过域层的写；按内部错误上抛（数据需人工核查）。
//   - 其余原样包装，由 HTTP 层归一成 500。
func translateCpuModelWriteError(err error, action string) error {
	if isDuplicateKey(err) {
		return catalog.ErrCpuModelCodeConflict
	}
	return fmt.Errorf("adapter: %s失败: %w", action, err)
}

// ─────────────────────────────────────────────────────────────
// 编码辅助
// ─────────────────────────────────────────────────────────────

// nullInt16Arg 把可空 int16 转成 SQL 参数（nil → NULL）。
func nullInt16Arg(v *int16) any {
	if v == nil {
		return nil
	}
	return *v
}

// nullInt16Ptr 把 sql.NullInt16 转成 *int16（NULL → nil）。
func nullInt16Ptr(v sql.NullInt16) *int16 {
	if !v.Valid {
		return nil
	}
	out := v.Int16
	return &out
}

// boolToInt8 把 bool 转成落库 TINYINT。
func boolToInt8(v bool) int8 {
	if v {
		return 1
	}
	return 0
}

// ─────────────────────────────────────────────────────────────
// SQL（与 db/queries/catalog/cpu_model.sql 逐字等价）
// ─────────────────────────────────────────────────────────────

const cpuModelColumns = `id, code, vendor, model_name, cores, threads,
       base_clock_mhz, boost_clock_mhz, is_enabled, sort_order, remark,
       created_at, updated_at`

const listCpuModelsSQL = `SELECT ` + cpuModelColumns + `
FROM catalog_cpu_models
ORDER BY sort_order, id`

const getCpuModelSQL = `SELECT ` + cpuModelColumns + `
FROM catalog_cpu_models
WHERE id = ?`

const lockCpuModelSQL = `SELECT ` + cpuModelColumns + `
FROM catalog_cpu_models
WHERE id = ?
FOR UPDATE`

const insertCpuModelSQL = `
INSERT INTO catalog_cpu_models (
  code, vendor, model_name, cores, threads,
  base_clock_mhz, boost_clock_mhz, is_enabled, sort_order, remark
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

const updateCpuModelSQL = `
UPDATE catalog_cpu_models SET
  code = ?,
  vendor = ?,
  model_name = ?,
  cores = ?,
  threads = ?,
  base_clock_mhz = ?,
  boost_clock_mhz = ?,
  is_enabled = ?,
  sort_order = ?,
  remark = ?
WHERE id = ?`

const deleteCpuModelSQL = `DELETE FROM catalog_cpu_models WHERE id = ?`

// listProductsWithConfigOptionsSQL 取出全部「有配置项」的商品原文。
//
// 只取两列：`id`（错误信息里指认具体商品）与 `config_options` 原文
// （在 Go 里精确遍历，理由见 countProductsReferencingCpuModel 的长注释）。
// 已软删商品也包含：恢复后引用依旧生效。
const listProductsWithConfigOptionsSQL = `
SELECT id, config_options
FROM catalog_products
WHERE config_options IS NOT NULL`
