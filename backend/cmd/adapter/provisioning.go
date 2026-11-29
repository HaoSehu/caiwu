package adapter

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/provisioning"
)

// ProvisioningRepo 把 `dbgen.Queries` 的 provisioning 查询转成 `internal/provisioning`
// 的领域模型。
//
// # 为什么没有接口断言
//
// provisioning 域当前**只有模型**（model.go），尚未定义仓储接口，因此本文件不做
// `var _ provisioning.XxxRepository = (*ProvisioningRepo)(nil)` 这类编译期断言——
// 没有接口可断言。等域内补上接口后，必须再补一行断言，否则「方法签名悄悄漂移」
// 只能到运行期由调用方发现。
//
// # 职责边界
//
// 只做两件事：形状转换（sqlc 行 → 域模型）与事务绑定。是否允许写入、
// 状态能否迁移、密文能否解密全部由域/服务层判断，本文件不做业务裁决。
type ProvisioningRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewProvisioningRepo 构造适配器。
//
// 持有 `*sql.DB` 是为了让本仓储能加入调用方已开启的事务（见 queries）。
// nil 必须在这里拒绝：零值适配器要到第一次查询才会 panic，而 panic 在
// HTTP handler 里会变成 500，把装配错误伪装成服务端 bug。
func NewProvisioningRepo(db *sql.DB) (*ProvisioningRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &ProvisioningRepo{db: db, q: dbgen.New(db)}, nil
}

// queries 返回「当前应当使用的 Queries」：ctx 上挂了事务作用域就用事务的，
// 否则用 DB 的。
//
// provisioning 域本身**没有** InTx（本批次也不实现），但适配器包共用
// txScope 机制：若调用方已在同一 ctx 上开启事务（例如 catalog 状态机事务里
// 顺带落一条成功尝试），这里的查询会走同一事务，保证「证据与状态同生共死」。
//
// 零值适配器（&ProvisioningRepo{}）在这里返回错误而不是让 nil 解引用 panic：
// panic 在 HTTP handler 里会变成 500，把装配错误伪装成服务端 bug。
func (r *ProvisioningRepo) queries(ctx context.Context) (*dbgen.Queries, error) {
	if s := scopeFrom(ctx); s != nil {
		return s.q, nil
	}
	if r.db == nil || r.q == nil {
		return nil, errors.New("adapter: DB 未初始化（请用 NewProvisioningRepo 构造）")
	}
	return r.q, nil
}

// InsertAttempt 插入一条开通尝试证据行，返回自增 id。
//
// 调用方要注意：
//   - `created_at` / `updated_at` 走列默认值，这里不传；
//   - 失败尝试要**独立事务**提交，成功尝试才与业务状态同事务（迁移头 §3）；
//   - request/response 摘要禁止含凭据明文（域模型不校验这一点）。
func (r *ProvisioningRepo) InsertAttempt(ctx context.Context, a *provisioning.ProvisionAttempt) (uint64, error) {
	if a == nil {
		return 0, errors.New("adapter: 开通尝试不能为 nil")
	}
	serviceID, err := provUint64PtrToNull(a.ServiceID)
	if err != nil {
		return 0, err
	}
	bindingID, err := provUint64PtrToNull(a.ServiceUpstreamBindingID)
	if err != nil {
		return 0, err
	}
	pluginID, err := provUint64PtrToNull(a.PluginID)
	if err != nil {
		return 0, err
	}
	q, err := r.queries(ctx)
	if err != nil {
		return 0, err
	}
	res, err := q.InsertAttempt(ctx, dbgen.InsertAttemptParams{
		ServiceID:                serviceID,
		ServiceUpstreamBindingID: bindingID,
		PluginID:                 pluginID,
		ProviderKey:              provStringPtrToNull(a.ProviderKey),
		Action:                   string(a.Action),
		AttemptStatus:            string(a.Status),
		TraceID:                  provStringPtrToNull(a.TraceID),
		RequestMetaJson:          jsonToPtr(a.RequestMeta),
		ResponseMetaJson:         jsonToPtr(a.ResponseMeta),
		ErrorCode:                provStringPtrToNull(a.ErrorCode),
		ErrorMessage:             provStringPtrToNull(a.ErrorMessage),
		AttemptedAt:              provTimePtrToNull(a.AttemptedAt),
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: 插入开通尝试失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取开通尝试自增 id 失败: %w", err)
	}
	// MySQL 的自增 id 是 BIGINT UNSIGNED；非负是驱动保证的事实。
	if id < 0 {
		return 0, fmt.Errorf("adapter: 开通尝试自增 id 非法: %d", id)
	}
	return uint64(id), nil
}

// GetAttemptByID 按 id 取完整证据行（含 request/response 摘要）。
//
// 不存在时返回 `provisioning.ErrAttemptNotFound`（配对 PRV_ATTEMPT_NOT_FOUND →
// 404），调用方用 errors.Is 区分「确实没有」与「查询失败」。
//
// **不得**把 RequestMeta / ResponseMeta 原样序列化进用户可见的 API 响应。
func (r *ProvisioningRepo) GetAttemptByID(ctx context.Context, id uint64) (*provisioning.ProvisionAttempt, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := q.GetAttemptByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, provisioning.ErrAttemptNotFound
		}
		return nil, fmt.Errorf("adapter: 查询开通尝试失败: %w", err)
	}
	return provAttemptFromRow(&row), nil
}

// ListAttemptsByService 按服务分页回放开通历史（created_at DESC, id DESC）。
//
// 列表行**不含** request/response 摘要（查询有意不选）；要看完整证据按 id
// 调 GetAttemptByID。
func (r *ProvisioningRepo) ListAttemptsByService(ctx context.Context, serviceID uint64, limit, offset int32) ([]provisioning.ProvisionAttempt, error) {
	// service_id 列是 BIGINT UNSIGNED；跨域 ID 超过 int64 上限时按「不可能存在」
	// 处理（返回空列表），而不是把高位截断后去查一个**别的**服务的证据。
	if serviceID > math.MaxInt64 {
		return []provisioning.ProvisionAttempt{}, nil
	}
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListAttemptsByService(ctx, dbgen.ListAttemptsByServiceParams{
		ServiceID: sql.NullInt64{Int64: int64(serviceID), Valid: true},
		Limit:     limit,
		Offset:    offset,
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询开通历史失败: %w", err)
	}
	items := make([]provisioning.ProvisionAttempt, 0, len(rows))
	for i := range rows {
		items = append(items, *provAttemptFromListRow(&rows[i]))
	}
	return items, nil
}

// AttemptStatusUpdate 是一次 CAS 落定的入参。
//
// 用结构体而不是长参数列表：`MarkAttemptStatus` 的 SET 段是整包替换，
// 参数语义（尤其是「成功必须把 error 清成 NULL」）靠字段名才写得清。
type AttemptStatusUpdate struct {
	// ID 目标尝试行 id。
	ID uint64
	// FromStatus CAS 前置状态；DB 中不相等时受影响行数为 0。
	FromStatus provisioning.AttemptStatus
	// ToStatus 本次落定后的状态（单向前进：recorded → success/failed）。
	ToStatus provisioning.AttemptStatus
	// ResponseMeta 本次落定后的完整响应摘要；nil 写回 NULL。
	ResponseMeta json.RawMessage
	// ErrorCode / ErrorMessage 落成 success 时必须传 nil，清掉旧错误。
	ErrorCode    *string
	ErrorMessage *string
	// AttemptedAt 尝试发生时间；nil 写回 NULL。
	AttemptedAt *time.Time
}

// MarkAttemptStatus 以 CAS 把一条尝试落成终态，返回受影响行数。
//
// 契约（迁移头 §3，仓储唯一窄口子）：
//   - **必须在事务内调用**；
//   - 返回 0 表示前置状态已被别人改掉或 id 不存在——调用方必须用
//     GetAttemptByID 重读后决定是否放弃，**不要**盲目重试成覆盖写；
//   - SET 是整包替换，调用方要传本次落定后的完整结论。
func (r *ProvisioningRepo) MarkAttemptStatus(ctx context.Context, u *AttemptStatusUpdate) (int64, error) {
	if u == nil {
		return 0, errors.New("adapter: 状态落定入参不能为 nil")
	}
	q, err := r.queries(ctx)
	if err != nil {
		return 0, err
	}
	res, err := q.MarkAttemptStatus(ctx, dbgen.MarkAttemptStatusParams{
		ToStatus:         string(u.ToStatus),
		ResponseMetaJson: jsonToPtr(u.ResponseMeta),
		ErrorCode:        provStringPtrToNull(u.ErrorCode),
		ErrorMessage:     provStringPtrToNull(u.ErrorMessage),
		AttemptedAt:      provTimePtrToNull(u.AttemptedAt),
		ID:               u.ID,
		FromStatus:       string(u.FromStatus),
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: CAS 更新开通尝试状态失败: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取受影响行数失败: %w", err)
	}
	return affected, nil
}

// GetConnectionSnapshot 取某个服务某连接类型的连接快照。
//
// 必须同时给 serviceID 与 connectionType：唯一键是
// `(service_id, connection_type)`，只按 service_id 无法在多连接扩展位下定行。
//
// 不存在时返回包装了 `sql.ErrNoRows` 的错误（域内暂无对应哨兵）；
// 调用方用 `errors.Is(err, sql.ErrNoRows)` 判断「尚未同步过」。
//
// 返回的 SecretEncrypted 是 cw1 信封**密文**，禁止写日志/拼接/直接下发。
// CountAttemptsByService 返回某服务的履约尝试总数（供分页元数据）。
//
// 与 ListAttemptsByService 使用同一 WHERE 条件；跨域 ID 超过 int64 上限时
// 按「不可能存在」返回 0，与列表的截断口径保持一致。
func (r *ProvisioningRepo) CountAttemptsByService(ctx context.Context, serviceID uint64) (int64, error) {
	if serviceID > math.MaxInt64 {
		return 0, nil
	}
	q, err := r.queries(ctx)
	if err != nil {
		return 0, err
	}
	return q.CountAttemptsByService(ctx, sql.NullInt64{Int64: int64(serviceID), Valid: true})
}

// GetRuntimeSnapshot 读某服务的最新运行态快照。
//
// **无行时返回 (nil, nil)**，不是错误：新开通服务在第一次同步前本来就没有快照，
// 这是正常状态。调用方据此渲染 unknown，而不是报 404 或 500。
func (r *ProvisioningRepo) GetRuntimeSnapshot(ctx context.Context, serviceID uint64) (*provisioning.RuntimeSnapshot, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := q.GetRuntimeSnapshotByService(ctx, serviceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询运行态快照失败: %w", err)
	}
	return provRuntimeSnapshotFromRow(&row), nil
}

// GetConnectionSnapshot 读某服务的连接快照。
func (r *ProvisioningRepo) GetConnectionSnapshot(ctx context.Context, serviceID uint64, connectionType string) (*provisioning.ConnectionSnapshot, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := q.GetConnectionSnapshotByService(ctx, dbgen.GetConnectionSnapshotByServiceParams{
		ServiceID:      serviceID,
		ConnectionType: connectionType,
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询连接快照失败: %w", err)
	}
	return provConnectionSnapshotFromRow(&row), nil
}

// UpsertConnectionSnapshot 以 `(service_id, connection_type)` 唯一键幂等写入连接快照。
//
// 调用方要注意：
//   - **必须在事务内调用**，且不要在持锁期间调上游 HTTP；
//   - 除 `secret_encrypted` 外所有列整包替换，必须传当前完整状态；
//   - `SecretEncrypted == nil` 走 SQL 的 COALESCE，表示「本次不同步凭据」，
//     保留库里已有密文；要清空凭据不能走本方法（需单独审批的显式语句）；
//   - 密文原样搬运，**不做任何解码、trim、大小写或编码转换**：空串/过短
//     会由 DB CHECK（OCTET_LENGTH >= 40）拒绝，本层不填充也不截断。nil 与
//     「空串」保持两种不同语义，不能互相归一。
func (r *ProvisioningRepo) UpsertConnectionSnapshot(ctx context.Context, s *provisioning.ConnectionSnapshot) error {
	if s == nil {
		return errors.New("adapter: 连接快照不能为 nil")
	}
	bindingID, err := provUint64PtrToNull(s.ServiceUpstreamBindingID)
	if err != nil {
		return err
	}
	pluginID, err := provUint64PtrToNull(s.PluginID)
	if err != nil {
		return err
	}
	port, err := provUint32PtrToNull(s.Port)
	if err != nil {
		return err
	}
	q, err := r.queries(ctx)
	if err != nil {
		return err
	}
	_, err = q.UpsertConnectionSnapshot(ctx, dbgen.UpsertConnectionSnapshotParams{
		ServiceID:                s.ServiceID,
		ServiceUpstreamBindingID: bindingID,
		PluginID:                 pluginID,
		ProviderKey:              provStringPtrToNull(s.ProviderKey),
		ConnectionType:           s.ConnectionType,
		Hostname:                 provStringPtrToNull(s.Hostname),
		IpAddress:                provStringPtrToNull(s.IPAddress),
		Port:                     port,
		ConnectionJson:           jsonToPtr(s.ConnectionJSON),
		SecretEncrypted:          provSecretToDB(s.SecretEncrypted),
		HasSecretJson:            jsonToPtr(s.HasSecretJSON),
		CheckedAt:                provTimePtrToNull(s.CheckedAt),
	})
	if err != nil {
		return fmt.Errorf("adapter: 写入连接快照失败: %w", err)
	}
	return nil
}

// UpsertRuntimeSnapshot 以 `service_id` 唯一键幂等写入运行态快照。
//
// 与连接快照同口径：
//   - 必须在事务内调用，且**不要**在事务里做上游 HTTP（先取数据、再短事务落库）；
//   - 除主键外所有列整包替换，调用方必须传当前完整状态（漏传归属列会把
//     service_upstream_binding_id / plugin_id 抹成 NULL，后续按 plugin 同步就捞不到）；
//   - 同步失败时不要调用本方法：`synced_at` 语义是「本次同步成功的时间」，
//     写失败时刻会掩盖真实超期。
func (r *ProvisioningRepo) UpsertRuntimeSnapshot(ctx context.Context, s *provisioning.RuntimeSnapshot) error {
	if s == nil {
		return errors.New("adapter: 运行态快照不能为 nil")
	}
	if err := s.Validate(); err != nil {
		return err
	}
	bindingID, err := provUint64PtrToNull(s.ServiceUpstreamBindingID)
	if err != nil {
		return err
	}
	pluginID, err := provUint64PtrToNull(s.PluginID)
	if err != nil {
		return err
	}
	q, err := r.queries(ctx)
	if err != nil {
		return err
	}
	_, err = q.UpsertRuntimeSnapshot(ctx, dbgen.UpsertRuntimeSnapshotParams{
		ServiceID:                s.ServiceID,
		ServiceUpstreamBindingID: bindingID,
		PluginID:                 pluginID,
		ProviderKey:              provStringPtrToNull(s.ProviderKey),
		StatusKey:                provStringPtrToNull(s.StatusKey),
		StatusText:               provStringPtrToNull(s.StatusText),
		ResourceJson:             jsonToPtr(s.ResourceJSON),
		MetricsJson:              jsonToPtr(s.MetricsJSON),
		SnapshotJson:             jsonToPtr(s.SnapshotJSON),
		SyncedAt:                 provTimePtrToNull(s.SyncedAt),
	})
	if err != nil {
		return fmt.Errorf("adapter: 写入运行态快照失败: %w", err)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 行 → 域模型
// ─────────────────────────────────────────────────────────────

// provAttemptFromRow 转换完整证据行。
func provAttemptFromRow(row *dbgen.ProvisioningServiceProvisionAttempt) *provisioning.ProvisionAttempt {
	return &provisioning.ProvisionAttempt{
		ID:                       row.ID,
		ServiceID:                provNullToUint64Ptr(row.ServiceID),
		ServiceUpstreamBindingID: provNullToUint64Ptr(row.ServiceUpstreamBindingID),
		PluginID:                 provNullToUint64Ptr(row.PluginID),
		ProviderKey:              provNullToStringPtr(row.ProviderKey),
		Action:                   provisioning.AttemptAction(row.Action),
		Status:                   provisioning.AttemptStatus(row.AttemptStatus),
		TraceID:                  provNullToStringPtr(row.TraceID),
		RequestMeta:              jsonOrEmpty(row.RequestMetaJson),
		ResponseMeta:             jsonOrEmpty(row.ResponseMetaJson),
		ErrorCode:                provNullToStringPtr(row.ErrorCode),
		ErrorMessage:             provNullToStringPtr(row.ErrorMessage),
		AttemptedAt:              provNullToTimePtr(row.AttemptedAt),
		CreatedAt:                provNullToTimePtr(row.CreatedAt),
		UpdatedAt:                provNullToTimePtr(row.UpdatedAt),
		// AttemptNo 不是库列：真源在 catalog，回读恒为 0（模型注释）。
	}
}

// provAttemptFromListRow 转换列表行（无 request/response 摘要）。
func provAttemptFromListRow(row *dbgen.ListAttemptsByServiceRow) *provisioning.ProvisionAttempt {
	return &provisioning.ProvisionAttempt{
		ID:                       row.ID,
		ServiceID:                provNullToUint64Ptr(row.ServiceID),
		ServiceUpstreamBindingID: provNullToUint64Ptr(row.ServiceUpstreamBindingID),
		PluginID:                 provNullToUint64Ptr(row.PluginID),
		ProviderKey:              provNullToStringPtr(row.ProviderKey),
		Action:                   provisioning.AttemptAction(row.Action),
		Status:                   provisioning.AttemptStatus(row.AttemptStatus),
		TraceID:                  provNullToStringPtr(row.TraceID),
		ErrorCode:                provNullToStringPtr(row.ErrorCode),
		ErrorMessage:             provNullToStringPtr(row.ErrorMessage),
		AttemptedAt:              provNullToTimePtr(row.AttemptedAt),
		CreatedAt:                provNullToTimePtr(row.CreatedAt),
	}
}

// provConnectionSnapshotFromRow 转换连接快照行。
func provRuntimeSnapshotFromRow(row *dbgen.ProvisioningServiceRuntimeSnapshot) *provisioning.RuntimeSnapshot {
	return &provisioning.RuntimeSnapshot{
		ID:                       row.ID,
		ServiceID:                row.ServiceID,
		ServiceUpstreamBindingID: provNullToUint64Ptr(row.ServiceUpstreamBindingID),
		PluginID:                 provNullToUint64Ptr(row.PluginID),
		ProviderKey:              provNullToStringPtr(row.ProviderKey),
		StatusKey:                provNullToStringPtr(row.StatusKey),
		StatusText:               provNullToStringPtr(row.StatusText),
		ResourceJSON:             jsonOrEmptyRaw(row.ResourceJson),
		MetricsJSON:              jsonOrEmptyRaw(row.MetricsJson),
		SnapshotJSON:             jsonOrEmptyRaw(row.SnapshotJson),
		SyncedAt:                 provNullToTimePtr(row.SyncedAt),
		CreatedAt:                provNullToTimePtr(row.CreatedAt),
		UpdatedAt:                provNullToTimePtr(row.UpdatedAt),
	}
}

// jsonOrEmptyRaw 把可空 JSON 列转成 RawMessage；NULL 保持 nil（不是 "null" 字面量）。
func jsonOrEmptyRaw(v *json.RawMessage) json.RawMessage {
	if v == nil {
		return nil
	}
	return *v
}

func provConnectionSnapshotFromRow(row *dbgen.ProvisioningServiceConnectionSnapshot) *provisioning.ConnectionSnapshot {
	return &provisioning.ConnectionSnapshot{
		ID:                       row.ID,
		ServiceID:                row.ServiceID,
		ServiceUpstreamBindingID: provNullToUint64Ptr(row.ServiceUpstreamBindingID),
		PluginID:                 provNullToUint64Ptr(row.PluginID),
		ProviderKey:              provNullToStringPtr(row.ProviderKey),
		ConnectionType:           row.ConnectionType,
		Hostname:                 provNullToStringPtr(row.Hostname),
		IPAddress:                provNullToStringPtr(row.IpAddress),
		Port:                     provNullInt32ToUint32Ptr(row.Port),
		ConnectionJSON:           jsonOrEmpty(row.ConnectionJson),
		SecretEncrypted:          provSecretFromDB(row.SecretEncrypted),
		HasSecretJSON:            jsonOrEmpty(row.HasSecretJson),
		CheckedAt:                provNullToTimePtr(row.CheckedAt),
		CreatedAt:                provNullToTimePtr(row.CreatedAt),
		UpdatedAt:                provNullToTimePtr(row.UpdatedAt),
	}
}

// ─────────────────────────────────────────────────────────────
// 可空列 / 指针字段互转（前缀 prov 避免与同包其它域适配器重名）
// ─────────────────────────────────────────────────────────────

// provNullToUint64Ptr 把可空无符号 ID 转成指针；NULL 保持 nil。
//
// 不做「NULL → 0」：模型注释明确 0 是非法的假引用，会让后续按 ID 关联
// 永远查不到（`validateOptionalID` 也会拒绝）。
func provNullToUint64Ptr(v sql.NullInt64) *uint64 {
	if !v.Valid || v.Int64 < 0 {
		// 负值不属于 UNSIGNED 列的值域；回绕成巨大 ID 只会指向不存在的行。
		// 回读路径不报错（证据链要能读出来），按「无归属」处理。
		return nil
	}
	n := uint64(v.Int64)
	return &n
}

// provUint64PtrToNull 把可空 ID 指针转成 sql.NullInt64。
//
// 列是 BIGINT UNSIGNED 而驱动参数是 int64：超过 int64 上限的 ID 用 int64
// 传下去会被截断成**另一个** ID（可能是别人的行）。这属于装配/入参错误，
// 必须报错而不是静默写错行。
func provUint64PtrToNull(v *uint64) (sql.NullInt64, error) {
	if v == nil {
		return sql.NullInt64{}, nil
	}
	if *v > math.MaxInt64 {
		return sql.NullInt64{}, fmt.Errorf("adapter: ID %d 超出 int64 上限，无法安全传给驱动", *v)
	}
	return sql.NullInt64{Int64: int64(*v), Valid: true}, nil
}

// provNullToStringPtr 把可空字符串转成指针；NULL 与空串保持区分。
func provNullToStringPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

// provStringPtrToNull 把可空字符串指针转成 sql.NullString。
func provStringPtrToNull(v *string) sql.NullString {
	if v == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *v, Valid: true}
}

// provNullToTimePtr 把可空时间转成指针。
//
// sqlc 已按 DATETIME(3) → time.Time 生成，驱动按 UTC 解析，本层**不做时区换算**，
// 也不把 NULL 伪造成零值时间。
func provNullToTimePtr(v sql.NullTime) *time.Time {
	if !v.Valid {
		return nil
	}
	t := v.Time
	return &t
}

// provTimePtrToNull 把时间指针转成 sql.NullTime。
func provTimePtrToNull(v *time.Time) sql.NullTime {
	if v == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: *v, Valid: true}
}

// provNullInt32ToUint32Ptr 转换端口列（INT UNSIGNED，sqlc 映射成 NullInt32）。
//
// 列是无符号的，驱动不会给出负值；这里按位宽搬运，不做范围裁剪——
// 合法范围 1..65535 由域模型的 Validate 把关，适配器不擅自定义。
// 万一读到负值（驱动/列类型漂移），按 nil 处理并让 Validate 兜底，
// 不要把它回绕成一个巨大端口。
func provNullInt32ToUint32Ptr(v sql.NullInt32) *uint32 {
	if !v.Valid || v.Int32 < 0 {
		return nil
	}
	p := uint32(v.Int32)
	return &p
}

// provUint32PtrToNull 转换端口指针；nil 保持 NULL。
//
// 端口列是 INT UNSIGNED，uint32 全宽都能装进 int64 参数空间，但驱动参数是
// int32：超过 int32 上限的值同样必须报错，不能截断成另一个端口。
func provUint32PtrToNull(v *uint32) (sql.NullInt32, error) {
	if v == nil {
		return sql.NullInt32{}, nil
	}
	if *v > math.MaxInt32 {
		return sql.NullInt32{}, fmt.Errorf("adapter: 端口 %d 超出 int32 上限，无法安全传给驱动", *v)
	}
	return sql.NullInt32{Int32: int32(*v), Valid: true}, nil
}

// provSecretFromDB 原样取出密文。
//
// `string` 在 Go 里只是字节容器，[]byte ↔ string 无损；这里**没有**任何
// 解码/trim/编码转换。NULL → nil（尚未配置凭据），非 NULL 即使为空串也
// 保持「有值但损坏」的语义，交给上层/DB CHECK 处理。
func provSecretFromDB(v sql.NullString) []byte {
	if !v.Valid {
		return nil
	}
	return []byte(v.String)
}

// provSecretToDB 原样写回密文。
//
// nil → SQL NULL（COALESCE 会保留库里已有密文）；非 nil（含空串）→ 原样字节。
// 禁止在这里 trim、补长度或当文本处理。
func provSecretToDB(secret []byte) sql.NullString {
	if secret == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: string(secret), Valid: true}
}
