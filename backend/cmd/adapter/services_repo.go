package adapter

// services 域的适配器：持久化（读/写 catalog_services）、运行态桥接
// （provisioning 快照）、商品定价（catalog）、下单（billing）。
//
// # 分文件而不是一个巨型文件
//
// 本域需要跨 4 个域取数，每块的数据源、失败语义与事务要求都不同：
//
//	services_repo.go     catalog_services 的读与窄口子 UPDATE
//	services_runtime.go  provisioning 的三张快照表（运行态/连接/指标）
//	services_place.go    billing 的订单+账单同事务落库
//
// 合成一个文件会让「谁在写哪张表」看不出来，而这是本包唯一需要 review 的地方。
//
// # 共同约束
//
//   - 只做形状转换与事务边界；状态判断、金额计算、归属校验全在域层；
//   - 跨域 ID 超过 int64 上限时**报错**而不是截断（截断会指向别人的行）；
//   - 密文原样搬运：不解码、不 trim、不拼日志、不序列化进响应；
//   - 时间列由驱动按 UTC 解析，本层不做时区换算。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/services"
)

// ── 服务实例仓储 ───────────────────────────────────────────────────────

// ServicesRepo 实现 services.ServiceRepository 与 services.ServiceWriter。
type ServicesRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewServicesRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewServicesRepo(db *sql.DB) (*ServicesRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &ServicesRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var (
	_ services.ServiceRepository = (*ServicesRepo)(nil)
	_ services.ServiceWriter     = (*ServicesRepo)(nil)
)

// queries 返回「当前应当使用的 Queries」：ctx 上挂了事务作用域就用事务的。
//
// services 域本身不开启事务（批量主机名是逐条提交，见域层注释），
// 但装配层可能把本仓储放进别的域的事务里，因此沿用全包统一的 txScope 约定。
func (r *ServicesRepo) queries(ctx context.Context) (*dbgen.Queries, error) {
	if s := scopeFrom(ctx); s != nil {
		return s.q, nil
	}
	if r.db == nil || r.q == nil {
		return nil, errors.New("adapter: services 仓储未初始化（请用 NewServicesRepo 构造）")
	}
	return r.q, nil
}

// Get 按 ID 读服务实例。
func (r *ServicesRepo) Get(ctx context.Context, id uint64) (*services.Service, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := q.GetServiceByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, services.ErrServiceNotFound
		}
		return nil, fmt.Errorf("adapter: 查询服务实例失败: %w", err)
	}
	return servicesFromCatalogRow(&row)
}

// GetMany 批量读。
//
// 空输入返回空切片（不发 SQL）：`IN ()` 是语法错误，而「批量维护 0 条」
// 在域层已被拒绝，这里兜住的是防御性场景（测试与将来的调用方）。
func (r *ServicesRepo) GetMany(ctx context.Context, ids []uint64) ([]services.Service, error) {
	if len(ids) == 0 {
		return []services.Service{}, nil
	}
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := q.GetServicesByIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("adapter: 批量查询服务实例失败: %w", err)
	}
	out := make([]services.Service, 0, len(rows))
	for i := range rows {
		svc, cerr := servicesFromCatalogRow(&rows[i])
		if cerr != nil {
			return nil, cerr
		}
		out = append(out, *svc)
	}
	return out, nil
}

// UpdateBasic 改名称与备注。
func (r *ServicesRepo) UpdateBasic(ctx context.Context, id uint64, name string, remark *string, at time.Time) error {
	q, err := r.queries(ctx)
	if err != nil {
		return err
	}
	_, err = q.UpdateServiceBasic(ctx, dbgen.UpdateServiceBasicParams{
		Name:      name,
		Remark:    provStringPtrToNull(remark),
		UpdatedAt: sql.NullTime{Time: at.UTC(), Valid: true},
		ID:        id,
	})
	if err != nil {
		return fmt.Errorf("adapter: 更新服务名称/备注失败: %w", err)
	}
	return nil
}

// UpdateAutoRenew 开关自动续费。
func (r *ServicesRepo) UpdateAutoRenew(ctx context.Context, id uint64, enabled bool, at time.Time) error {
	q, err := r.queries(ctx)
	if err != nil {
		return err
	}
	flag := int8(0)
	if enabled {
		flag = 1
	}
	_, err = q.UpdateServiceAutoRenew(ctx, dbgen.UpdateServiceAutoRenewParams{
		AutoRenew: flag,
		UpdatedAt: sql.NullTime{Time: at.UTC(), Valid: true},
		ID:        id,
	})
	if err != nil {
		return fmt.Errorf("adapter: 更新自动续费失败: %w", err)
	}
	return nil
}

// SetCustomHostname 写自定义主机名。
//
// `hostname` 的空串会由域层拦截（清空走 ClearCustomHostname），这里再兜一次：
// 空串写进 JSON_SET 会产生「键存在但为空」的中间态，与删除语义冲突。
func (r *ServicesRepo) SetCustomHostname(
	ctx context.Context, id uint64, hostname string, adminID uint64, adminName string, at time.Time,
) error {
	if hostname == "" {
		return errors.New("adapter: SetCustomHostname 不接受空主机名（清空请用 ClearCustomHostname）")
	}
	adminIDArg, err := provUint64PtrToNull(&adminID)
	if err != nil {
		return err
	}
	q, err := r.queries(ctx)
	if err != nil {
		return err
	}
	_, err = q.SetServiceCustomHostname(ctx, dbgen.SetServiceCustomHostnameParams{
		Hostname:          hostname,
		HostnameUpdatedAt: at.UTC().Format(hostnameTimestampLayout),
		AdminID:           adminIDArg.Int64,
		AdminName:         adminName,
		UpdatedAt:         sql.NullTime{Time: at.UTC(), Valid: true},
		ID:                id,
	})
	if err != nil {
		return fmt.Errorf("adapter: 写入自定义主机名失败: %w", err)
	}
	return nil
}

// hostnameTimestampLayout 是写进 provision_data 的时间格式。
//
// 与旧系统 `now()->format('Y-m-d H:i:s')` 逐字一致：旧排障脚本与前端会读
// 这个键，换格式会让它们解析失败。用 UTC 而不是本地时间——旧系统写的是
// 应用时区，新系统统一 UTC（这条差异已写入交付回执）。
const hostnameTimestampLayout = "2006-01-02 15:04:05"

// ClearCustomHostname 删除自定义主机名相关键。
func (r *ServicesRepo) ClearCustomHostname(ctx context.Context, id uint64, at time.Time) error {
	q, err := r.queries(ctx)
	if err != nil {
		return err
	}
	_, err = q.DeleteServiceCustomHostname(ctx, dbgen.DeleteServiceCustomHostnameParams{
		UpdatedAt: sql.NullTime{Time: at.UTC(), Valid: true},
		ID:        id,
	})
	if err != nil {
		return fmt.Errorf("adapter: 清空自定义主机名失败: %w", err)
	}
	return nil
}

// ── 行 → 域模型 ────────────────────────────────────────────────────────

// servicesFromCatalogRow 把 `catalog_services` 行转成域模型。
//
// **provision_data 原样搬运**：域层只读其中的 custom_hostname，
// 其余键（加密凭据引用、上游实例 id）本层不解析也不裁剪——裁剪需要知道
// 全部键的业务含义，而那份知识在本域之外。
func servicesFromCatalogRow(row *dbgen.CatalogService) (*services.Service, error) {
	status, err := services.StatusFromDB(row.Status)
	if err != nil {
		return nil, fmt.Errorf("adapter: 服务 %d 的状态无法映射: %w", row.ID, err)
	}
	svc := &services.Service{
		ID:              row.ID,
		UserID:          row.UserID,
		ProductID:       row.ProductID,
		OrderID:         provNullToUint64Ptr(row.OrderID),
		InvoiceID:       provNullToUint64Ptr(row.InvoiceID),
		Name:            row.Name,
		Domain:          row.Domain,
		BillingCycle:    row.BillingCycle,
		AmountCents:     row.AmountCents,
		LockedPricing:   jsonOrEmptyRaw(row.LockedPricing),
		Status:          status,
		ExpiresAt:       provNullToTimePtr(row.ExpiresAt),
		AutoRenew:       row.AutoRenew != 0,
		SuspendedReason: provNullToStringPtr(row.SuspendedReason),
		ProvisionData:   jsonOrEmptyRaw(row.ProvisionData),
		CreatedAt:       provNullToTimePtr(row.CreatedAt),
		UpdatedAt:       provNullToTimePtr(row.UpdatedAt),
		Remark:          provNullToStringPtr(row.Remark),
	}
	return svc, nil
}

// ── 审计 ───────────────────────────────────────────────────────────────

// ServicesAuditRepo 实现 services.AuditWriter（写 platform_activity_logs）。
type ServicesAuditRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewServicesAuditRepo 构造；nil DB 直接拒绝。
func NewServicesAuditRepo(db *sql.DB) (*ServicesAuditRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &ServicesAuditRepo{db: db, q: dbgen.New(db)}, nil
}

var _ services.AuditWriter = (*ServicesAuditRepo)(nil)

// RecordBatchHostnameChange 写一条批量主机名审计。
//
// `subject_id` 取首个变更服务（表里只有单值列），全量清单进 `context` JSON。
// `description` **不含主机名本身**：主机名可能内嵌客户业务信息，
// 审计表一旦落库就改不回来，只记录「改了几条」比记录「改成了什么」安全。
func (a *ServicesAuditRepo) RecordBatchHostnameChange(
	ctx context.Context, actorID uint64, actorName string,
	accepted, rejected int, changedServiceIDs []uint64,
) error {
	if len(changedServiceIDs) == 0 {
		return nil
	}
	q, err := a.queries(ctx)
	if err != nil {
		return err
	}

	subjectID, err := provUint64PtrToNull(&changedServiceIDs[0])
	if err != nil {
		return err
	}

	ctxJSON, err := json.Marshal(map[string]any{
		"accepted":            accepted,
		"rejected":            rejected,
		"changed_service_ids": changedServiceIDs,
	})
	if err != nil {
		return fmt.Errorf("adapter: 序列化审计上下文失败: %w", err)
	}

	actorIDArg, err := provUint64PtrToNull(&actorID)
	if err != nil {
		return err
	}

	_, err = q.InsertPlatformActivityLog(ctx, dbgen.InsertPlatformActivityLogParams{
		ActorType:   "admin",
		ActorID:     actorIDArg,
		ActorName:   actorName,
		Module:      "services",
		Action:      "service.custom_hostname.batch_update",
		Description: fmt.Sprintf("批量维护自定义主机名：成功 %d 条，失败 %d 条，实际变更 %d 条", accepted, rejected, len(changedServiceIDs)),
		SubjectType: sql.NullString{String: "catalog_service", Valid: true},
		SubjectID:   subjectID,
		Context:     rawPtrFromBytes(ctxJSON),
		CreatedAt:   time.Now().UTC(),
	})
	if err != nil {
		return fmt.Errorf("adapter: 写入批量主机名审计失败: %w", err)
	}
	return nil
}

// queries 返回当前应使用的 Queries（支持事务作用域）。
func (a *ServicesAuditRepo) queries(ctx context.Context) (*dbgen.Queries, error) {
	if s := scopeFrom(ctx); s != nil {
		return s.q, nil
	}
	if a.db == nil || a.q == nil {
		return nil, errors.New("adapter: services 审计仓储未初始化（请用 NewServicesAuditRepo 构造）")
	}
	return a.q, nil
}

// rawPtrFromBytes 把字节转成 *json.RawMessage（nil 保持 nil）。
func rawPtrFromBytes(b []byte) *json.RawMessage {
	if len(b) == 0 {
		return nil
	}
	m := json.RawMessage(b)
	return &m
}

// ── 小工具（services 前缀，避免与同包其它域 helper 重名） ──────────────

// servicesUint64ToInt64 把跨域 ID 安全转成 int64 列参数。
//
// 超过 int64 上限的 ID 用 int64 传下去会被截断成**另一个** ID（可能是别人的行）。
// 这属于装配/入参错误，必须报错而不是静默写错行。
func servicesUint64ToInt64(v uint64) (int64, error) {
	if v > math.MaxInt64 {
		return 0, fmt.Errorf("adapter: ID %d 超出 int64 上限，无法安全传给驱动", v)
	}
	return int64(v), nil
}
