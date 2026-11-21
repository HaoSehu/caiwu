package adapter

// plugin 域仓储适配器：插件注册表 / 配置 / 运行时日志。
//
// # 域接口是什么
//
//   - `plugin.Repository`（internal/plugin/service.go）：只读 ——
//     List / GetByID / GetConfig / ListRuntimeLogs / CountRuntimeLogs。
//   - `plugin.Writer`（同文件）：写 ——
//     InTx / LockPlugin / FindEnabledInDomain / UpdateStatus / SaveNonSecretConfig。
//
// # 与本包其它适配器的关系
//
// 全部经 sqlc 生成物（`db/gen/plugin.sql.go`）访问，**没有手写 SQL**：
// upstream 适配器里的手写 SQL 是为补 sqlc 查询缺口，本域的缺口已在
// `db/queries/plugin/plugin.sql` 里补齐，因此不需要旁路。
//
// # 事务
//
// `Writer.InTx` 用 `*sql.Tx` 构造绑定事务的 Queries，并挂到 ctx 的 txScope 上
// （与 finance/upstream 一致），这样 `LockPlugin` 的 `SELECT ... FOR UPDATE`
// 在 fn 期间真实持锁。**所有方法都必须经 `queries(ctx)`**，
// 否则事务内会另开连接，行锁当场失效。
//
// # 已知跨域直连 SQL（不在本批修复）
//
// `cmd/adapter/identity_verification.go` 里有一处直连
// `plugin_integration_plugins LEFT JOIN plugin_integration_plugin_configs`
// 的手写 SQL（当年 plugin 域不存在时绕过 sqlc 写的）。本批不改它
// （属 identity 域文件），登记为「待收敛」：应替换为调用本适配器或
// 在 `db/queries/plugin/` 增加对应查询。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/plugin"
)

// errPluginAdapterNotReady 是零值适配器（绕过构造函数）调用任何方法时的错误。
//
// 把「装配错误」报成普通 error 而不是让 nil 指针 panic：panic 在 HTTP
// handler 里会兜底成 500，把装配问题伪装成「服务端 bug」。
var errPluginAdapterNotReady = errors.New(
	"adapter: plugin 仓储适配器未初始化（请用 NewPluginRepo 构造）")

// PluginRepo 同时实现 plugin.Repository 与 plugin.Writer。
//
// 两个接口放在同一个类型上：它们共享同一份连接与 Queries，
// 拆成两个类型只会让装配层多传一次 *sql.DB。
type PluginRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// 编译期断言：接口漂移必须在这里变红，而不是等到装配层报「未实现」。
var (
	_ plugin.Repository = (*PluginRepo)(nil)
	_ plugin.Writer     = (*PluginRepo)(nil)
)

// NewPluginRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewPluginRepo(db *sql.DB) (*PluginRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（plugin 仓储）")
	}
	return &PluginRepo{db: db, q: dbgen.New(db)}, nil
}

// ready 校验适配器已正确构造。
func (r *PluginRepo) ready() error {
	if r == nil || r.db == nil || r.q == nil {
		return errPluginAdapterNotReady
	}
	return nil
}

// queries 返回「当前应当使用的 Queries」：ctx 上挂了事务作用域就用事务的。
//
// **所有走生成物的方法都必须经过它**，否则事务绑定失效（行锁当场释放）。
func (r *PluginRepo) queries(ctx context.Context) (*dbgen.Queries, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if sc := scopeFrom(ctx); sc != nil && sc.q != nil {
		return sc.q, nil
	}
	return r.q, nil
}

// ── 读 ────────────────────────────────────────────────────────────────

// List 按功能域列出插件（domain 为空串表示不过滤）。
func (r *PluginRepo) List(ctx context.Context, domain string) ([]plugin.Plugin, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListPlugins(ctx, dbgen.ListPluginsParams{Domain: strings.TrimSpace(domain)})
	if err != nil {
		return nil, fmt.Errorf("adapter: 列出插件失败: %w", err)
	}
	out := make([]plugin.Plugin, 0, len(rows))
	for i := range rows {
		out = append(out, pluginFromListRow(&rows[i]))
	}
	return out, nil
}

// GetByID 按主键读插件；无行返回 plugin.ErrNotFound。
func (r *PluginRepo) GetByID(ctx context.Context, id uint64) (*plugin.Plugin, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	// 选中的列与表结构完全一致，sqlc 直接返回 models.go 的
	// PluginIntegrationPlugin（无需单独的 Row 类型）。
	row, err := q.GetPluginByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, plugin.ErrNotFound
		}
		return nil, fmt.Errorf("adapter: 读取插件 %d 失败: %w", id, err)
	}
	p := pluginFromModel(&row)
	return &p, nil
}

// GetConfig 读配置的可展示部分；无行返回 (nil, nil)。
//
// **不读 secret_json**：查询本身就不选它（db/queries/plugin/plugin.sql），
// 因此这里不存在「读了又忘记脱敏」的可能。
func (r *PluginRepo) GetConfig(ctx context.Context, pluginID uint64) (*plugin.Config, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := q.GetPluginConfigByPluginID(ctx, pluginID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 「从未保存过配置」是合法状态，不是错误。
			return nil, nil
		}
		return nil, fmt.Errorf("adapter: 读取插件 %d 配置失败: %w", pluginID, err)
	}
	return configFromRow(&row), nil
}

// ListRuntimeLogs 分页读运行时日志。
func (r *PluginRepo) ListRuntimeLogs(ctx context.Context, query plugin.RuntimeLogQuery, limit, offset int32) ([]plugin.RuntimeLog, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListRuntimeLogsWithRequestMetaByPlugin(ctx,
		dbgen.ListRuntimeLogsWithRequestMetaByPluginParams{
			PluginID:  pluginIDToSQL(query.PluginID),
			StatusCsv: statusCSV(query.Status),
			Limit:     limit,
			Offset:    offset,
		})
	if err != nil {
		return nil, fmt.Errorf("adapter: 列出插件 %d 运行日志失败: %w", query.PluginID, err)
	}
	out := make([]plugin.RuntimeLog, 0, len(rows))
	for i := range rows {
		out = append(out, plugin.RuntimeLog{
			ID:     rows[i].ID,
			Task:   rows[i].Action,
			Status: plugin.MapStoredStatus(rows[i].Status),
			// duration_ms 是 INT UNSIGNED NULL；sql.NullInt32 已在生成层转换。
			DurationMs: nullInt32Ptr(rows[i].DurationMs),
			Error:      nullStringPtr(rows[i].ErrorMessage),
			CreatedAt:  rows[i].CreatedAt,
			// 原文交给服务层派生摘要，服务层消费后立刻清空（不出 DTO）。
			RequestMeta: jsonOrEmpty(rows[i].RequestMetaJson),
		})
	}
	return out, nil
}

// CountRuntimeLogs 统计符合过滤条件的日志总数。
func (r *PluginRepo) CountRuntimeLogs(ctx context.Context, query plugin.RuntimeLogQuery) (int64, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return 0, err
	}
	total, err := q.CountRuntimeLogsByPlugin(ctx, dbgen.CountRuntimeLogsByPluginParams{
		PluginID:  pluginIDToSQL(query.PluginID),
		StatusCsv: statusCSV(query.Status),
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计插件 %d 运行日志失败: %w", query.PluginID, err)
	}
	return total, nil
}

// ── 写 ────────────────────────────────────────────────────────────────

// InTx 在一个事务内执行 fn。
//
// fn 拿到的 ctx 绑定到本事务：`scopeFrom(ctx)` 会返回它，
// 因此 fn 内的 LockPlugin 与 UpdateStatus 走同一事务、同一连接。
//
// # 嵌套调用复用外层事务
//
// 若 ctx 上已经挂了事务作用域（外层 InTx 传下来的），这里**直接执行 fn**，
// 不再 BeginTx。理由不是「省一次事务」而是**避免死锁**：
// 新开的事务会从连接池取另一条连接，`LockPlugin` 的 FOR UPDATE 会去等
// 外层事务持有的行锁，而外层在等内层返回——两边互等，连接池耗尽后
// 整域写路径全部挂死。savepoint 语义当前没有调用方需要，故不建。
func (r *PluginRepo) InTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if err := r.ready(); err != nil {
		return err
	}
	if fn == nil {
		return errors.New("adapter: InTx 的回调不能为 nil")
	}
	// 嵌套调用直接复用外层事务（与 identity_admin_staff.go 的 InTx 同口径）。
	if scopeFrom(ctx) != nil {
		return fn(ctx)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adapter: 开启事务失败: %w", err)
	}
	scope := &txScope{tx: tx, q: dbgen.New(tx)}
	fnErr := fn(withTxScope(ctx, scope))

	if fnErr != nil {
		// 回滚失败并入错误：回滚本身失败说明连接可能已损坏，
		// 这个信息不能让调用方丢掉（主错误仍是 fnErr）。
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return errors.Join(fnErr, fmt.Errorf("adapter: 回滚事务失败: %w", rbErr))
		}
		return fnErr
	}

	if cerr := tx.Commit(); cerr != nil {
		return fmt.Errorf("adapter: 提交事务失败: %w", cerr)
	}
	// 提交后仍需 Rollback：Commit 成功时它返回 ErrTxDone（无害），
	// 但能兜住「Commit 内部出错却没返回」的罕见情形。
	if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
		return fmt.Errorf("adapter: 提交后清理事务失败: %w", rbErr)
	}
	return nil
}

// LockPlugin 在事务内按主键读插件并加行锁；无行返回 plugin.ErrNotFound。
func (r *PluginRepo) LockPlugin(ctx context.Context, id uint64) (*plugin.Plugin, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := q.GetPluginForUpdate(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, plugin.ErrNotFound
		}
		return nil, fmt.Errorf("adapter: 锁定插件 %d 失败: %w", id, err)
	}
	p := pluginFromForUpdateRow(&row)
	return &p, nil
}

// FindEnabledInDomain 取同域内另一条已启用插件；无则返回 (nil, nil)。
func (r *PluginRepo) FindEnabledInDomain(ctx context.Context, domain string, excludeID uint64) (*plugin.Plugin, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := q.GetEnabledPluginInDomain(ctx, dbgen.GetEnabledPluginInDomainParams{
		Domain:    domain,
		ExcludeID: excludeID,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 「同域只有一个（或零个）启用插件」是正常状态。
			return nil, nil
		}
		return nil, fmt.Errorf("adapter: 查询域 %s 的启用插件失败: %w", domain, err)
	}
	p := pluginFromEnabledRow(&row)
	return &p, nil
}

// UpdateStatus 落库启停状态。
//
// enabledAt / disabledAt 传 nil 表示「不改该列」（SQL 用 COALESCE(narg, 原值)），
// 因此停用时 enabled_at 保留历史值，启用时 disabled_at 亦然。
//
// # enabled_by 只在**启用**时写
//
// 迁移 000022 的列注释是「启用人 admin id」——它是「谁把它启用起来的」这一
// 历史事实，不是「最后一次改状态的人」。停用时若照样写 actor_id，
// 这条历史会被停用操作覆盖：下一次排障时看到「启用人」是个从未点过启用的人，
// 比没有记录更难追查。因此停用一律传 NULL，由 SQL 的 COALESCE 保留原值
// （与 enabled_at 的处理完全对称）。
func (r *PluginRepo) UpdateStatus(ctx context.Context, id uint64, status plugin.Status, enabledAt, disabledAt *time.Time, actorID uint64, now time.Time) error {
	q, err := r.queries(ctx)
	if err != nil {
		return err
	}
	var enabledBy sql.NullInt64
	if status == plugin.StatusEnabled && actorID > 0 {
		enabledBy = actorIDToSQL(actorID)
	}
	_, err = q.UpdatePluginStatus(ctx, dbgen.UpdatePluginStatusParams{
		Status:     uint8(status),
		EnabledAt:  nullTimeFromPtr(enabledAt),
		DisabledAt: nullTimeFromPtr(disabledAt),
		ActorID:    enabledBy,
		Now:        now,
		ID:         id,
	})
	if err != nil {
		return fmt.Errorf("adapter: 更新插件 %d 状态失败: %w", id, err)
	}
	return nil
}

// SaveNonSecretConfig 写入非敏感配置。
//
// # has_secret_json 只在 INSERT 分支写入
//
// `secretConfigured` 只用于**新建配置行**（此时库里必然没有密文，写空投影是准确的）。
// UPDATE 分支**不改**该列（见 db/queries/plugin/plugin.sql 的
// UpsertPluginConfigNonSecret 注释）：投影是「密文键存在性」的派生事实，
// 只有写凭据的一方有资格重算。本批既不读也不写密文，
// 顺手覆盖会把旧库 `has_secret_json IS NULL 但 secret_json 非空` 的行
// 永久改成 `{}`，从此没人知道凭据配过。
//
// 本方法**不**读密文、不推导投影。
func (r *PluginRepo) SaveNonSecretConfig(ctx context.Context, pluginID uint64, values map[string]any, secretConfigured map[string]bool, actorID uint64, now time.Time) error {
	q, err := r.queries(ctx)
	if err != nil {
		return err
	}
	configJSON, err := marshalJSONColumn(values)
	if err != nil {
		return fmt.Errorf("adapter: 序列化插件 %d 配置失败: %w", pluginID, err)
	}
	secretJSON, err := marshalJSONColumn(secretConfigured)
	if err != nil {
		return fmt.Errorf("adapter: 序列化插件 %d 凭据投影失败: %w", pluginID, err)
	}
	var updatedBy sql.NullInt64
	if actorID > 0 {
		updatedBy = actorIDToSQL(actorID)
	}
	if err := q.UpsertPluginConfigNonSecret(ctx, dbgen.UpsertPluginConfigNonSecretParams{
		PluginID:      pluginID,
		ConfigJson:    configJSON,
		HasSecretJson: secretJSON,
		UpdatedBy:     updatedBy,
		CreatedAt:     now,
		UpdatedAt:     now,
	}); err != nil {
		return fmt.Errorf("adapter: 保存插件 %d 配置失败: %w", pluginID, err)
	}
	return nil
}

// ── 行映射 ────────────────────────────────────────────────────────────

// pluginFromModel 把 models.go 的整行模型转成域模型。
//
// 适用于「查询选了表里全部列」的 GetPluginByID：此时 sqlc 直接返回
// `PluginIntegrationPlugin`，没有单独的 Row 类型。
func pluginFromModel(row *dbgen.PluginIntegrationPlugin) plugin.Plugin {
	return plugin.Plugin{
		ID:           row.ID,
		Domain:       row.Domain,
		Slug:         row.Slug,
		Code:         row.PluginKey,
		Name:         row.Name,
		Version:      row.Version,
		ManifestHash: nullStringPtr(row.ManifestHash),
		Capabilities: plugin.ParseCapabilities(jsonOrEmpty(row.CapabilitiesJson)),
		ConfigSchema: jsonOrEmpty(row.ConfigSchemaJson),
		Status:       plugin.Status(row.Status),
		InstalledAt:  nullTimePtr(row.InstalledAt),
		EnabledAt:    nullTimePtr(row.EnabledAt),
		DisabledAt:   nullTimePtr(row.DisabledAt),
		CreatedAt:    row.CreatedAt,
		UpdatedAt:    row.UpdatedAt,
	}
}

// pluginFromForUpdateRow 把 GetPluginForUpdate 的行转成域模型。
func pluginFromForUpdateRow(row *dbgen.GetPluginForUpdateRow) plugin.Plugin {
	return plugin.Plugin{
		ID:           row.ID,
		Domain:       row.Domain,
		Slug:         row.Slug,
		Code:         row.PluginKey,
		Name:         row.Name,
		Version:      row.Version,
		ManifestHash: nullStringPtr(row.ManifestHash),
		Capabilities: plugin.ParseCapabilities(jsonOrEmpty(row.CapabilitiesJson)),
		Status:       plugin.Status(row.Status),
		InstalledAt:  nullTimePtr(row.InstalledAt),
		EnabledAt:    nullTimePtr(row.EnabledAt),
		DisabledAt:   nullTimePtr(row.DisabledAt),
		CreatedAt:    row.CreatedAt,
		UpdatedAt:    row.UpdatedAt,
	}
}

// pluginFromEnabledRow 把 GetEnabledPluginInDomain 的行转成域模型。
func pluginFromEnabledRow(row *dbgen.GetEnabledPluginInDomainRow) plugin.Plugin {
	return plugin.Plugin{
		ID:           row.ID,
		Domain:       row.Domain,
		Slug:         row.Slug,
		Code:         row.PluginKey,
		Name:         row.Name,
		Version:      row.Version,
		ManifestHash: nullStringPtr(row.ManifestHash),
		Capabilities: plugin.ParseCapabilities(jsonOrEmpty(row.CapabilitiesJson)),
		Status:       plugin.Status(row.Status),
		InstalledAt:  nullTimePtr(row.InstalledAt),
		EnabledAt:    nullTimePtr(row.EnabledAt),
		DisabledAt:   nullTimePtr(row.DisabledAt),
		CreatedAt:    row.CreatedAt,
		UpdatedAt:    row.UpdatedAt,
	}
}

// pluginFromListRow 把 ListPlugins 的行转成域模型。
func pluginFromListRow(row *dbgen.ListPluginsRow) plugin.Plugin {
	return plugin.Plugin{
		ID:           row.ID,
		Domain:       row.Domain,
		Slug:         row.Slug,
		Code:         row.PluginKey,
		Name:         row.Name,
		Version:      row.Version,
		ManifestHash: nullStringPtr(row.ManifestHash),
		Capabilities: plugin.ParseCapabilities(jsonOrEmpty(row.CapabilitiesJson)),
		Status:       plugin.Status(row.Status),
		InstalledAt:  nullTimePtr(row.InstalledAt),
		EnabledAt:    nullTimePtr(row.EnabledAt),
		DisabledAt:   nullTimePtr(row.DisabledAt),
		CreatedAt:    row.CreatedAt,
		UpdatedAt:    row.UpdatedAt,
	}
}

// configFromRow 把配置行转成域模型（不含密文）。
func configFromRow(row *dbgen.GetPluginConfigByPluginIDRow) *plugin.Config {
	cfg := &plugin.Config{
		PluginID:         row.PluginID,
		Values:           decodeObject(jsonOrEmpty(row.ConfigJson)),
		SecretConfigured: decodeBoolMap(jsonOrEmpty(row.HasSecretJson)),
		UpdatedAt:        &row.UpdatedAt,
	}
	return cfg
}

// ── 小工具 ────────────────────────────────────────────────────────────

// statusCSV 把「契约状态」翻译成「库里可能出现的状态串」（逗号分隔）。
//
// 这一步存在的唯一原因：迁移列是 success/failed，契约枚举是 ok/failed/timeout。
// 按 ok 筛选时必须同时匹配 success，否则 ETL 过来的早期数据永远筛不出来。
// 空（不筛选）返回空串——查询里 `status_csv = ”` 即「不过滤」。
func statusCSV(status *plugin.RuntimeLogStatus) string {
	if status == nil {
		return ""
	}
	return strings.Join(plugin.StoredStatusAliases(*status), ",")
}

// nullStringPtr / nullTimePtr / nullTimeFromPtr / jsonOrEmpty 复用本包已有实现
// （content.go:846-866、finance_ledger.go:229、doc.go:31）：
// 它们是纯形状转换，与域无关，重写一份只会让「NULL 语义」出现两套解释。
// 本文件独有的辅助函数都带 plugin 语义（statusCSV / decodeBoolMap /
// marshalJSONColumn / nullInt32Ptr）。

// pluginIDToSQL 把域内插件 ID 转成可空 BIGINT 参数。
//
// 库列是 `BIGINT UNSIGNED`，而 database/sql 的 `sql.NullInt64` 只能表达到
// MaxInt64。业务上插件 ID 远小于该上限（人工维护量级），但 G115 会正确地
// 提示这是**可能**溢出的转换；因此显式判界：超过 MaxInt64 直接返回
// 一个必然查不到的值（0）而不是回绕成负数——回绕会让 `plugin_id = -1`
// 这类条件在 MySQL 里做隐式类型转换，行为难以预测。
func pluginIDToSQL(id uint64) sql.NullInt64 {
	const maxInt64 = uint64(math.MaxInt64)
	if id == 0 || id > maxInt64 {
		// id=0 时不带 plugin_id 条件会让查询退化成全表；显式传 0 更安全
		// （主键从 1 开始，0 恒查不到），调用方本应在服务层拒绝 id=0。
		return sql.NullInt64{Int64: 0, Valid: true}
	}
	return sql.NullInt64{Int64: int64(id), Valid: true} // #nosec G115 -- 上一行已判界
}

// actorIDToSQL 把管理员 ID 转成可空 BIGINT 参数（同上，判界后转换）。
func actorIDToSQL(id uint64) sql.NullInt64 {
	const maxInt64 = uint64(math.MaxInt64)
	if id > maxInt64 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(id), Valid: true} // #nosec G115 -- 上一行已判界
}

// nullInt32Ptr 把 sql.NullInt32 转成 *int32（nil ↔ NULL）。
//
// INT UNSIGNED 列的耗时在 sqlc 里是 sql.NullInt32；0 与 NULL 语义不同
// （0 = 耗时极短，NULL = 旧行没记录），所以必须保留指针。
func nullInt32Ptr(v sql.NullInt32) *int32 {
	if !v.Valid {
		return nil
	}
	n := v.Int32
	return &n
}

// decodeObject 把 JSON 对象原文解成 map（非法/空 → 空 map）。
func decodeObject(raw json.RawMessage) map[string]any {
	out := map[string]any{}
	if len(raw) == 0 {
		return out
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	// UseNumber：配置里的整数 ID 若走 float64 会被压成 1e+15 丢精度。
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return map[string]any{}
	}
	return out
}

// decodeBoolMap 把 `has_secret_json` 投影解成 键→布尔（非法/空 → 空 map）。
func decodeBoolMap(raw json.RawMessage) map[string]bool {
	out := map[string]bool{}
	if len(raw) == 0 {
		return out
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]bool{}
	}
	return out
}

// marshalJSONColumn 序列化要写进 JSON 列的值。
//
// 空 map 写成 `{}` 而不是 NULL：NULL 与 `{}` 在本域语义不同
// （NULL = 从未配置过；`{}` = 配置过但为空），而「保存了一次空表单」
// 应当留下痕迹。
func marshalJSONColumn(v any) (*json.RawMessage, error) {
	if v == nil {
		empty := json.RawMessage(`{}`)
		return &empty, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	msg := json.RawMessage(raw)
	return &msg, nil
}
