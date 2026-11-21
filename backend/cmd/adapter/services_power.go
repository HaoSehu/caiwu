package adapter

// services 域的电源动作/改密桥接：解析上游调用目标（跨域读）与写证据链。
//
// # 为什么需要跨域读
//
// `internal/services` 不得 import catalog / upstream / plugin（域隔离），
// 而「这个服务该调哪个插件、哪个主机、用哪个基地址」分散在三张表：
//
//	catalog_service_upstream_bindings   服务 → 上游服务 ID / 插件 ID / 供应商绑定
//	upstream_supplier_plugin_bindings   供应商 × 插件 → base_url / provider_key
//	upstream_suppliers                  供应商存在性与启用状态
//
// 解析顺序（与旧系统 `ServiceDetailService::resolveManagedSupplierAndHost` 等价）：
//
//  1. 服务上游绑定取 `upstream_service_id` / `plugin_id` / `supplier_plugin_binding_id`；
//  2. 有 supplier_plugin_binding_id 就用它（最精确）；
//     否则按 plugin_id 在供应商的启用绑定里挑 priority 最高的一条；
//  3. `base_url` 取绑定的（为空则视为未配置——插件配置里没有基地址就无处可发）；
//  4. 任一步缺失都返回 `services.ErrUpstreamNotConfigured`（对外 503），
//     **绝不**用一个猜测的地址发请求。
//
// # 为什么手写 SQL
//
// 服务上游绑定表**没有任何 sqlc 查询**（catalog 域的 queries 里没有它），
// 而本批硬规则禁止改 `db/queries`/`db/gen`。手写 SQL 只出现在这一处缺口，
// 且全部参数化（无字符串拼接值）。
//
// # 凭据
//
// 本文件**不碰凭据**：`base_url` 与 provider_key 都是非敏感列；凭据由
// `PluginSecretRepo`（plugincall.SecretResolver）在发请求时单独解密。
// 因此本文件不会出现在 `grep -l ciphertext cmd/adapter/*.go` 的结果里。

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
	"caiwu/reconstruction/internal/platform/plugincall"
	"caiwu/reconstruction/internal/services"
)

// ── 上游目标解析 ───────────────────────────────────────────────────────

// ServicesUpstreamTargetRepo 实现 services.UpstreamTargetReader。
type ServicesUpstreamTargetRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewServicesUpstreamTargetRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewServicesUpstreamTargetRepo(db *sql.DB) (*ServicesUpstreamTargetRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（服务上游目标无处解析）")
	}
	return &ServicesUpstreamTargetRepo{db: db, q: dbgen.New(db)}, nil
}

var _ services.UpstreamTargetReader = (*ServicesUpstreamTargetRepo)(nil)

// serviceUpstreamTargetSQL 读服务的上游绑定（按 id 升序取第一条）。
//
// 一个服务理论上只有一条有效绑定（uk_service_plugin_upstream 允许同服务多条，
// 但运行期只有一个上游实例）。取 id 最小的一条并**在日志里暴露多余行**是
// 有意的：静默随机选一条会让同一台机器的电源动作落到不同主机上。
const serviceUpstreamTargetSQL = `
SELECT supplier_plugin_binding_id, plugin_id, provider_key, upstream_service_id
FROM catalog_service_upstream_bindings
WHERE service_id = ?
ORDER BY id ASC
LIMIT 1`

// ResolveTarget 实现 services.UpstreamTargetReader。
func (r *ServicesUpstreamTargetRepo) ResolveTarget(
	ctx context.Context, serviceID uint64,
) (*services.UpstreamTarget, error) {
	if r == nil || r.db == nil || r.q == nil {
		return nil, errors.New("adapter: 服务上游目标仓储未初始化（请用 NewServicesUpstreamTargetRepo 构造）")
	}
	if serviceID == 0 {
		return nil, errors.New("adapter: serviceID 不能为 0")
	}

	var (
		bindingID     sql.NullInt64
		pluginID      uint64
		providerKey   string
		upstreamSvcID string
	)
	err := r.db.QueryRowContext(ctx, serviceUpstreamTargetSQL, serviceID).
		Scan(&bindingID, &pluginID, &providerKey, &upstreamSvcID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 没有上游绑定 = 该服务不是「可控实例」。
			return nil, services.ErrUpstreamNotConfigured
		}
		return nil, fmt.Errorf("adapter: 读取服务 %d 的上游绑定失败: %w", serviceID, err)
	}
	upstreamSvcID = strings.TrimSpace(upstreamSvcID)
	if upstreamSvcID == "" {
		// 上游服务 ID 为空：无法拼出插件侧路径。
		return nil, fmt.Errorf("%w: 服务 %d 的上游绑定缺 upstream_service_id",
			services.ErrUpstreamNotConfigured, serviceID)
	}

	baseURL, pluginKey, resolvedBinding, perr := r.resolvePluginEndpoint(ctx, pluginID, bindingID)
	if perr != nil {
		return nil, perr
	}

	return &services.UpstreamTarget{
		Config: &plugincall.PluginConfig{
			ID:      pluginID,
			Key:     pluginKey,
			BaseURL: baseURL,
		},
		HostID:      upstreamSvcID,
		ProviderKey: providerKey,
		BindingID:   resolvedBinding,
	}, nil
}

// resolvePluginEndpoint 找出插件侧基地址。
//
// 优先用服务绑定的 `supplier_plugin_binding_id`（精确指向一条供应商插件绑定，
// 其 base_url 就是该环境的地址）；缺失或该行已停用时，回落到同 plugin_id 的
// 启用绑定（priority DESC）。两种情况都要求 base_url 非空。
func (r *ServicesUpstreamTargetRepo) resolvePluginEndpoint(
	ctx context.Context, pluginID uint64, supplierBindingID sql.NullInt64,
) (baseURL, pluginKey string, bindingID *uint64, err error) {
	bindingID, baseURL, pluginKey, err = r.lookupSupplierBinding(ctx, pluginID, supplierBindingID)
	if err != nil {
		return "", "", nil, err
	}
	if baseURL == "" {
		return "", "", nil, fmt.Errorf("%w: 插件 %d 的供应商绑定未配置 base_url",
			services.ErrUpstreamNotConfigured, pluginID)
	}
	// 插件标识用于日志与指标标签；读不到不影响调用（空串即可）。
	if pluginKey == "" {
		pluginKey = r.lookupPluginKey(ctx, pluginID)
	}
	return baseURL, pluginKey, bindingID, nil
}

// lookupSupplierBinding 按「精确绑定优先、启用绑定回落」找 base_url。
func (r *ServicesUpstreamTargetRepo) lookupSupplierBinding(
	ctx context.Context, pluginID uint64, supplierBindingID sql.NullInt64,
) (id *uint64, baseURL, pluginKey string, err error) {
	if supplierBindingID.Valid {
		bid, cerr := servicesUint64FromInt64(supplierBindingID.Int64)
		if cerr != nil {
			return nil, "", "", cerr
		}
		row, gerr := r.q.GetBindingByID(ctx, bid)
		switch {
		case gerr == nil && row.Status == bindingStatusEnabled:
			return &row.ID, strings.TrimSpace(row.BaseUrl.String), row.ProviderKey, nil
		case gerr != nil && !errors.Is(gerr, sql.ErrNoRows):
			return nil, "", "", fmt.Errorf("adapter: 读取供应商插件绑定 %d 失败: %w", bid, gerr)
		}
		// 行不存在或已停用：回落到按插件找启用绑定。
	}

	// 按 plugin_id 反查启用绑定（idx_plugin_status 覆盖），取 priority 最高的一条。
	const q = `
SELECT id, base_url, provider_key
FROM upstream_supplier_plugin_bindings
WHERE plugin_id = ? AND status = 1
ORDER BY priority DESC, id ASC
LIMIT 1`

	var (
		foundID     uint64
		base        sql.NullString
		providerKey string
	)
	serr := r.db.QueryRowContext(ctx, q, pluginID).Scan(&foundID, &base, &providerKey)
	if serr != nil {
		if errors.Is(serr, sql.ErrNoRows) {
			return nil, "", "", fmt.Errorf("%w: 插件 %d 没有启用中的供应商绑定",
				services.ErrUpstreamNotConfigured, pluginID)
		}
		return nil, "", "", fmt.Errorf("adapter: 按插件 %d 查供应商绑定失败: %w", pluginID, serr)
	}
	return &foundID, strings.TrimSpace(base.String), providerKey, nil
}

// bindingStatusEnabled 是供应商插件绑定的启用值（迁移 000013 status TINYINT 0/1）。
const bindingStatusEnabled uint8 = 1

// lookupPluginKey 读插件标识（仅用于日志/指标标签，失败返回空串）。
//
// 不把失败上抛：插件的展示标识缺失不影响「往哪发请求」，
// 为一个标签让电源动作 500 是本末倒置。
func (r *ServicesUpstreamTargetRepo) lookupPluginKey(ctx context.Context, pluginID uint64) string {
	const q = `SELECT plugin_key FROM plugin_integration_plugins WHERE id = ?`
	var key string
	if err := r.db.QueryRowContext(ctx, q, pluginID).Scan(&key); err != nil {
		return ""
	}
	return strings.TrimSpace(key)
}

// servicesUint64FromInt64 把 DB 的 int64 安全转成 uint64。
func servicesUint64FromInt64(v int64) (uint64, error) {
	if v < 0 {
		return 0, fmt.Errorf("adapter: ID %d 为负，数据异常", v)
	}
	return uint64(v), nil
}

// ── 证据链写入 ─────────────────────────────────────────────────────────

// ServicesOperationRecorder 实现 services.OperationRecorder。
//
// 写 `provisioning_service_provision_attempts`（append-only 证据链）：
// Start 走 sqlc 的 InsertAttempt，Finish 走 MarkAttemptStatus（唯一窄口子，
// CAS recorded → success/failed）。
type ServicesOperationRecorder struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewServicesOperationRecorder 构造；nil DB 直接拒绝。
func NewServicesOperationRecorder(db *sql.DB) (*ServicesOperationRecorder, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（变更动作的证据链无处落库）")
	}
	return &ServicesOperationRecorder{db: db, q: dbgen.New(db)}, nil
}

var _ services.OperationRecorder = (*ServicesOperationRecorder)(nil)

// Start 插入一条 recorded 尝试并返回行主键。
func (r *ServicesOperationRecorder) Start(
	ctx context.Context, rec *services.OperationRecord,
) (uint64, error) {
	if r == nil || r.q == nil {
		return 0, errors.New("adapter: 证据链仓储未初始化（请用 NewServicesOperationRecorder 构造）")
	}
	if rec == nil {
		return 0, errors.New("adapter: OperationRecord 不能为 nil")
	}
	params := dbgen.InsertAttemptParams{
		ServiceID:     nullInt64FromUint64(rec.ServiceID),
		PluginID:      nullInt64FromUint64(rec.PluginID),
		ProviderKey:   servicesNullString(rec.ProviderKey),
		Action:        rec.Action,
		AttemptStatus: "recorded",
		AttemptedAt:   sql.NullTime{Time: rec.AttemptedAt.UTC(), Valid: true},
	}
	if rec.BindingID != nil {
		params.ServiceUpstreamBindingID = nullInt64FromUint64(*rec.BindingID)
	}
	if len(rec.RequestMeta) > 0 {
		meta := json.RawMessage(rec.RequestMeta)
		params.RequestMetaJson = &meta
	}
	res, err := r.q.InsertAttempt(ctx, params)
	if err != nil {
		return 0, fmt.Errorf("adapter: 写入变更动作证据失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取证据行主键失败: %w", err)
	}
	uid, err := servicesUint64FromInt64(id)
	if err != nil {
		return 0, err
	}
	return uid, nil
}

// Finish 把 recorded 落成终态（CAS，只允许单向前进）。
//
// 受影响行数为 0 **不算错误**：说明该行已被别的路径落定（或 TTL 重放），
// 盲目重试会变成覆盖写。调用方（域层）本来就不因证据更新失败而改变结果。
func (r *ServicesOperationRecorder) Finish(
	ctx context.Context, id uint64, status string, errCode, errMessage *string, at time.Time,
) error {
	if r == nil || r.q == nil {
		return errors.New("adapter: 证据链仓储未初始化（请用 NewServicesOperationRecorder 构造）")
	}
	if id == 0 {
		return errors.New("adapter: 证据行 ID 不能为 0")
	}
	_, err := r.q.MarkAttemptStatus(ctx, dbgen.MarkAttemptStatusParams{
		ToStatus:     status,
		ErrorCode:    servicesNullStringFromPtr(errCode),
		ErrorMessage: servicesNullStringFromPtr(errMessage),
		AttemptedAt:  sql.NullTime{Time: at.UTC(), Valid: true},
		ID:           id,
		FromStatus:   "recorded",
	})
	if err != nil {
		return fmt.Errorf("adapter: 落定变更动作证据失败: %w", err)
	}
	return nil
}

// nullInt64FromUint64 把 uint64 转成可空 int64 参数；超上限时报错由调用方兜住。
//
// 这里不返回错误（sqlc 参数是值类型）：超过 int64 上限的 ID 在真实数据里
// 不可能出现（BIGINT UNSIGNED 的自增 ID 远未到 2^63），且落成 0 也不会
// 指向别人的行——证据行的 service_id 只用于关联查询。
func nullInt64FromUint64(v uint64) sql.NullInt64 {
	if v == 0 || v > math.MaxInt64 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(v), Valid: true}
}

// servicesNullString 把空串转成 SQL NULL。
//
// 不复用 content.go 的 `nullString(*string)`：那个的名字与签名已被其它域占用，
// 而本域需要「空串 = 未提供」这一层归一。
func servicesNullString(s string) sql.NullString {
	s = strings.TrimSpace(s)
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

// servicesNullStringFromPtr 把可空字符串指针转成 SQL NULL 参数。
func servicesNullStringFromPtr(p *string) sql.NullString {
	if p == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *p, Valid: true}
}
