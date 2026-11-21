package adapter

// 管理端「会员 × 服务」六个补全端点的适配器。
//
// # 实现的消费方契约（见 internal/identity/service_ops.go）
//
//	identity.ServiceOperationLister  服务级操作日志（数据在 provisioning 证据链）
//	identity.FinanceAccountReader    会员现金账户与批次剩余（数据在 finance）
//	identity.ServiceTrackingStore    服务跟踪备注读写（数据在 catalog）
//	identity.ServiceTransferrer      服务归属变更（写 catalog + 审计 + 通知）
//	identity.AdminActionAuditor      管理端操作审计（platform_activity_logs）
//
// # 为什么跨域表在这里读
//
// identity 域**不得 import** catalog / finance / provisioning（`.golangci.yml`
// 的 depguard 硬规则），本层是装配层，按既有先例（`identity_admin_ops.go`
// 读 `catalog_services`、`finance_admin_extra.go` 读 `billing_invoices`）
// 做只读投影与必要的写。**跨域读表**是既有做法，**跨域 import 包**才是红线。
//
// # 不读的列（每一列都是一份泄露或一份耦合）
//
//   - `catalog_services.provision_data`：含加密连接凭据
//   - `catalog_services.locked_pricing` / `renew_coupon_snapshot`：计费内部结构
//   - `catalog_service_upstream_bindings.runtime_snapshot_json`：含上游凭据
//   - `provisioning_service_provision_attempts.request_meta_json` /
//     `response_meta_json`：含上游实例标识与请求摘要，列表页用不上
//
// # 事务边界
//
// 转移服务是本文件唯一的多写路径：锁服务行 → 复核归属 → 复查未结清账单 →
// 改归属 → 写审计 → 写双方通知，**全部在同一事务内**。理由与
// `HandlesAdminUserServices::transferService`（旧库）一致：
//   - 锁外复核会让「校验通过 → 并发建单」的窗口漏放行，新持有人查不到旧账单；
//   - 审计与业务不同事务时，「改了归属但查不到是谁改的」这种状态是可能的，
//     而归属变更是强审计事件，必须整笔回滚。
//
// 事务句柄经 ctx 传递（复用 `txscope.go` 的 `withTxScope`）：`Queries` 与执行器
// 都从 ctx 取，回调里的每个查询才会真正走同一事务、同一把行锁。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/identity"
	"caiwu/reconstruction/internal/platform/audit"
)

// errIdentityServiceOpsNotReady 表示零值适配器被调用。
//
// 用哨兵而不是裸 errors.New：装配错误（cmd/ 忘了构造）必须能与查询失败区分，
// 否则会以 500 的形式伪装成服务端 bug。
var errIdentityServiceOpsNotReady = errors.New(
	"adapter: identity 服务运营仓储未初始化（请用 NewIdentityServiceOpsRepo 构造）")

// 服务转移的审计与通知常量。
const (
	// 审计动作与模块（`domain.verb`，与 platform/audit 的约定一致）。
	serviceOpsModule         = "identity"
	serviceOpsTransferAction = "identity.service.transferred"

	// 站内通知类型（对齐 `identity_user_notifications.type` 的既有命名风格）。
	notificationTypeServiceTransferred = "service_transferred"
)

// IdentityServiceOpsRepo 实现本文件头列出的五个消费方契约。
//
// 无内部可变状态，可并发共享；零值不可用，必须以构造函数装配。
type IdentityServiceOpsRepo struct {
	identityBase
	// clock 决定审计与通知的时间戳；生产为 time.Now。
	clock func() time.Time
}

// NewIdentityServiceOpsRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewIdentityServiceOpsRepo(db *sql.DB) (*IdentityServiceOpsRepo, error) {
	base, err := newIdentityBase(db)
	if err != nil {
		return nil, err
	}
	return &IdentityServiceOpsRepo{identityBase: base, clock: time.Now}, nil
}

// 编译期断言：五个消费方契约都必须真的满足。
var (
	_ identity.ServiceOperationLister = (*IdentityServiceOpsRepo)(nil)
	_ identity.FinanceAccountReader   = (*IdentityServiceOpsRepo)(nil)
	_ identity.ServiceTrackingStore   = (*IdentityServiceOpsRepo)(nil)
	_ identity.ServiceTransferrer     = (*IdentityServiceOpsRepo)(nil)
	_ identity.AdminActionAuditor     = (*IdentityServiceOpsRepo)(nil)
)

// ready 报告适配器是否已构造（零值守卫）。
func (r *IdentityServiceOpsRepo) ready() error {
	if r == nil || r.db == nil || r.q == nil || r.clock == nil {
		return errIdentityServiceOpsNotReady
	}
	return nil
}

// assertServiceOwnedBy 校验「该服务确实属于该会员」，否则返回
// `identity.ErrServiceNotFound`（handler 映射 404）。
//
// 必须两步同查（service_id + user_id），不能只查 service_id 再在 Go 里比对：
// 后者会把「服务存在但属于别人」这条事实带进进程，而路径语义要求它与
// 「服务不存在」完全同形（不得探测他人服务是否存在）。
func (r *IdentityServiceOpsRepo) assertServiceOwnedBy(ctx context.Context,
	userID, serviceID uint64) error {
	q, err := r.queries(ctx)
	if err != nil {
		return err
	}
	if _, err := q.GetServiceOwnershipForAdmin(ctx, dbgen.GetServiceOwnershipForAdminParams{
		ID:     serviceID,
		UserID: userID,
	}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return identity.ErrServiceNotFound
		}
		return fmt.Errorf("adapter: 校验服务归属失败: %w", err)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 服务级操作日志（provisioning 证据链）
// ─────────────────────────────────────────────────────────────

// ListServiceOperations 按服务分页列出履约尝试。
//
// 状态映射与 catalog 控制台**逐字一致**（`mapAttemptStatus` / `actorOf` 的口径）：
// 同一行证据链在客户端控制台与管理端必须显示同一状态，两套映射会让运营
// 与客户对「到底开没开通」得出不同结论。
//
// 未知 action 归 `system`（证据链没有 actor 列，`actorOf` 只能按动作粗分）。
func (r *IdentityServiceOpsRepo) ListServiceOperations(ctx context.Context,
	userID, serviceID uint64, limit, offset int32) ([]identity.ServiceOperationRow, int64, error) {
	if err := r.ready(); err != nil {
		return nil, 0, err
	}
	if err := r.assertServiceOwnedBy(ctx, userID, serviceID); err != nil {
		return nil, 0, err
	}
	lim, off, err := identityListPageArgs(limit, offset)
	if err != nil {
		return nil, 0, err
	}
	q, err := r.queries(ctx)
	if err != nil {
		return nil, 0, err
	}

	svcArg, err := identityServiceIDArg(serviceID)
	if err != nil {
		return nil, 0, err
	}
	total, err := q.CountServiceOperationAttemptsForAdmin(ctx, svcArg)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计服务操作日志失败: %w", err)
	}
	if total == 0 {
		return []identity.ServiceOperationRow{}, 0, nil
	}
	rows, err := q.ListServiceOperationAttemptsForAdmin(ctx, dbgen.ListServiceOperationAttemptsForAdminParams{
		ServiceID: svcArg,
		Limit:     lim,
		Offset:    off,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询服务操作日志失败: %w", err)
	}

	out := make([]identity.ServiceOperationRow, 0, len(rows))
	for i := range rows {
		row := &rows[i]
		var created time.Time
		if row.CreatedAt.Valid {
			created = row.CreatedAt.Time
		}
		// 证据链没有独立的结束时刻列：契约里 `finished_at` 是可选字段，
		// 返回 null 比伪造一个与 started_at 相同的时间更诚实。
		var started *time.Time
		if row.AttemptedAt.Valid {
			t := row.AttemptedAt.Time
			started = &t
		}
		var message *string
		if row.ErrorMessage.Valid && strings.TrimSpace(row.ErrorMessage.String) != "" {
			m := row.ErrorMessage.String
			message = &m
		}
		out = append(out, identity.ServiceOperationRow{
			ID:         row.ID,
			Action:     row.Action,
			Status:     identityAttemptStatus(row.AttemptStatus),
			Actor:      identityAttemptActor(row.Action),
			Message:    message,
			StartedAt:  started,
			FinishedAt: nil,
			CreatedAt:  created,
		})
	}
	return out, total, nil
}

// identityAttemptStatus 把证据链的三态映射到契约枚举。
//
// 与 `cmd/adapter/catalog_runtime_bridge.go` 的 `mapAttemptStatus` **逐字一致**：
// recorded（上游结果未知）在契约里只能落到 pending——显示成 succeeded 会掩盖
// 「其实没开通」，显示成 failed 会引导用户错误地重试。
func identityAttemptStatus(status string) string {
	switch status {
	case "success":
		return "succeeded"
	case "failed":
		return "failed"
	default:
		return "pending"
	}
}

// identityAttemptActor 按动作推断触发者。
//
// 证据链没有 actor 列，只能按动作粗分（与 `catalog_runtime_bridge.go` 的
// `actorOf` 同口径）。**已知偏差**：管理员触发的 renew / upgrade 也会被归为
// client——证据链本身无法区分，如实按动作归类并在任务回执里记录该差异，
// 而不是在这里臆造一个「一定是 admin」的分支。
func identityAttemptActor(action string) string {
	switch action {
	case "renew", "upgrade", "traffic_package":
		return "client"
	default:
		return "system"
	}
}

// identityServiceIDArg 把 serviceID 转成 `sql.NullInt64`。
//
// `provisioning_service_provision_attempts.service_id` 是可空列（旧 FK 为
// SET NULL），sqlc 因此生成 `sql.NullInt64`。超过 int64 上限的 ID 按「不可能
// 存在」处理（返回空结果），而不是把高位截断后去查另一个服务的证据。
func identityServiceIDArg(serviceID uint64) (sql.NullInt64, error) {
	if serviceID > 1<<63-1 {
		return sql.NullInt64{}, fmt.Errorf("adapter: service_id %d 超出 int64 范围", serviceID)
	}
	return sql.NullInt64{Int64: int64(serviceID), Valid: true}, nil
}

// ─────────────────────────────────────────────────────────────
// 会员财务账户（finance 只读投影）
// ─────────────────────────────────────────────────────────────

// GetUserFinanceAccount 读会员的人民币现金账户与批次剩余合计。
//
// 批次剩余必须与账户余额同口径（C-FIN-010）：`SumFundingLotRemainingByAccount`
// 不加 `remaining_cents > 0` 过滤，负数校准批次必须计入，否则带校准的账户
// 恒不相等（FIN-LOT-2）。
func (r *IdentityServiceOpsRepo) GetUserFinanceAccount(ctx context.Context,
	userID uint64) (*identity.FinanceAccountSnapshot, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := q.GetFinanceAccountByUser(ctx, dbgen.GetFinanceAccountByUserParams{
		UserID: userID,
		// 只支持人民币：多币种账户会让「可用余额」失去唯一含义，
		// 而契约的 `currency` 是 `const: CNY`。
		Currency: "CNY",
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, identity.ErrFinanceAccountNotFound
		}
		return nil, fmt.Errorf("adapter: 查询会员财务账户失败: %w", err)
	}

	lotsText, err := q.SumFundingLotRemainingByAccount(ctx, row.ID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 统计资金批次剩余失败: %w", err)
	}
	lots, err := identityParseCentsAggregate(lotsText)
	if err != nil {
		return nil, fmt.Errorf("adapter: 资金批次剩余合计非法: %w", err)
	}
	updated := row.UpdatedAt
	return &identity.FinanceAccountSnapshot{
		UserID:             row.UserID,
		Currency:           row.Currency,
		AvailableCents:     row.AvailableCents,
		FrozenCents:        row.FrozenCents,
		LotsRemainingCents: lots,
		Version:            row.Version,
		UpdatedAt:          &updated,
	}, nil
}

// identityParseCentsAggregate 解析 `CAST(... AS CHAR)` 的金额聚合。
//
// 三种来源都要认：
//   - `[]byte` / `string`：MySQL 驱动对 CHAR 列返回字节串（默认路径）；
//   - `int64`：某些驱动/代理会把整数原样返回。
//
// **显式拒绝 float64**：DECIMAL 经浮点中转会在大额时丢精度，而这是资金数字；
// 拒绝而不是截断，能让驱动配置漂移立刻暴露。负数合法（校准批次可为负）。
func identityParseCentsAggregate(value any) (int64, error) {
	var text string
	switch v := value.(type) {
	case nil:
		// COALESCE(...,0) 保证非空；真出现 nil 说明查询被改过，按 0 会静默掩盖。
		return 0, errors.New("聚合结果为空")
	case []byte:
		text = string(v)
	case string:
		text = v
	case int64:
		return v, nil
	default:
		return 0, fmt.Errorf("不支持的聚合类型 %T（金额不得经 float 中转）", value)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, errors.New("聚合结果为空串")
	}
	if strings.ContainsAny(text, ".eE") {
		return 0, fmt.Errorf("聚合不是整数分：%q", text)
	}
	cents, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("聚合超出 int64 范围：%q", text)
	}
	return cents, nil
}

// ─────────────────────────────────────────────────────────────
// 服务跟踪备注（catalog 读写）
// ─────────────────────────────────────────────────────────────

// ListTrackingRecords 分页列出某服务的跟踪备注。
//
// 排序由 SQL 固定为 `tracked_at DESC, id DESC`：tracked_at 可能相同
// （批量补录），靠 id 兜底稳定分页。
func (r *IdentityServiceOpsRepo) ListTrackingRecords(ctx context.Context,
	userID, serviceID uint64, limit, offset int32) ([]identity.ServiceTrackingRow, int64, error) {
	if err := r.ready(); err != nil {
		return nil, 0, err
	}
	if err := r.assertServiceOwnedBy(ctx, userID, serviceID); err != nil {
		return nil, 0, err
	}
	lim, off, err := identityListPageArgs(limit, offset)
	if err != nil {
		return nil, 0, err
	}
	q, err := r.queries(ctx)
	if err != nil {
		return nil, 0, err
	}
	total, err := q.CountServiceTrackingRecordsForAdmin(ctx, serviceID)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计服务跟踪备注失败: %w", err)
	}
	if total == 0 {
		return []identity.ServiceTrackingRow{}, 0, nil
	}
	rows, err := q.ListServiceTrackingRecordsForAdmin(ctx, dbgen.ListServiceTrackingRecordsForAdminParams{
		ServiceID: serviceID,
		Limit:     lim,
		Offset:    off,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询服务跟踪备注失败: %w", err)
	}

	out := make([]identity.ServiceTrackingRow, 0, len(rows))
	for i := range rows {
		row := &rows[i]
		created := row.TrackedAt
		if row.CreatedAt.Valid {
			created = row.CreatedAt.Time
		}
		atts, aerr := identityDecodeLegacyAttachments(row.Images)
		if aerr != nil {
			return nil, 0, fmt.Errorf("adapter: 跟踪备注 %d 的 images 列损坏: %w", row.ID, aerr)
		}
		out = append(out, identity.ServiceTrackingRow{
			ID:      row.ID,
			Content: row.Content,
			// author 用操作管理员名称快照；空串时回退到占位文案，
			// 而不是空字符串（前端会把空串渲染成「未署名」，看起来像数据丢失）。
			Author:      identityTrackingAuthor(row.OperatorName),
			Attachments: atts,
			CreatedAt:   created,
		})
	}
	return out, total, nil
}

// CreateTrackingRecord 写入一条跟踪备注。
//
// 附件必须**先全部校验存在**再写：任何一个 ID 查不到都返回
// `identity.ErrAttachmentNotFound`（handler 映射 422），不得静默丢弃——
// 静默丢弃会让运营以为图传上去了，而客户什么也看不到。
func (r *IdentityServiceOpsRepo) CreateTrackingRecord(ctx context.Context,
	in identity.CreateTrackingInput) (*identity.ServiceTrackingRow, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if in.ServiceID == 0 || in.UserID == 0 {
		return nil, errors.New("adapter: 跟踪备注缺少 service_id 或 user_id")
	}
	if err := r.assertServiceOwnedBy(ctx, in.UserID, in.ServiceID); err != nil {
		return nil, err
	}
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}

	attachments := make([]identity.ServiceTrackingAttachment, 0, len(in.AttachmentIDs))
	for _, id := range in.AttachmentIDs {
		file, ferr := q.GetMediaFileForAttachment(ctx, id)
		if ferr != nil {
			if errors.Is(ferr, sql.ErrNoRows) {
				return nil, fmt.Errorf("%w：ID %d", identity.ErrAttachmentNotFound, id)
			}
			return nil, fmt.Errorf("adapter: 查询附件 %d 失败: %w", id, ferr)
		}
		contentType := ""
		if file.MimeType.Valid {
			contentType = file.MimeType.String
		}
		size := int64(0)
		if file.SizeBytes <= 1<<63-1 {
			size = int64(file.SizeBytes)
		}
		attachments = append(attachments, identity.ServiceTrackingAttachment{
			ID:          strconv.FormatUint(file.ID, 10),
			URL:         file.Url,
			Filename:    file.Filename,
			SizeBytes:   size,
			ContentType: contentType,
		})
	}

	images, err := identityEncodeAttachments(in.AttachmentIDs)
	if err != nil {
		return nil, err
	}
	// 操作人名称快照：改名/离职后历史备注仍要显示当时的操作者。
	operatorName, err := r.adminNameSnapshot(ctx, in.OperatorID)
	if err != nil {
		return nil, err
	}
	at := in.At
	if at.IsZero() {
		at = r.clock()
	}
	at = at.UTC()

	res, err := q.InsertServiceTrackingRecord(ctx, dbgen.InsertServiceTrackingRecordParams{
		ServiceID:    in.ServiceID,
		UserID:       in.UserID,
		TrackedAt:    at,
		Content:      in.Content,
		Images:       images,
		OperatorID:   in.OperatorID,
		OperatorName: operatorName,
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 写入服务跟踪备注失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取跟踪备注主键失败: %w", err)
	}
	return &identity.ServiceTrackingRow{
		ID:          uint64(id),
		Content:     in.Content,
		Author:      identityTrackingAuthor(operatorName),
		Attachments: attachments,
		CreatedAt:   at,
	}, nil
}

// adminNameSnapshot 读管理员昵称快照。
//
// 读不到（账号已删）时返回空串而不是 error：备注写入不该因为「操作人已离职」
// 失败，作者列会退化成占位文案（见 identityTrackingAuthor）。
func (r *IdentityServiceOpsRepo) adminNameSnapshot(ctx context.Context, adminID uint64) (string, error) {
	if adminID == 0 {
		return "", nil
	}
	q, err := r.queries(ctx)
	if err != nil {
		return "", err
	}
	name, err := q.GetAdminNicknameByID(ctx, adminID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("adapter: 读取管理员昵称失败: %w", err)
	}
	if !name.Valid {
		return "", nil
	}
	return name.String, nil
}

// identityTrackingAuthor 归一作者展示名。
func identityTrackingAuthor(name string) string {
	if strings.TrimSpace(name) == "" {
		return "系统"
	}
	return name
}

// identityEncodeAttachments 把附件 ID 列表编码成 `images` JSON。
//
// 落库格式是**旧库兼容形态** `[{"id":"12","url":"","name":""}]` 吗？不是——
// 这里写的是新形态 `[{"id":"12"}]`：读路径（`identityDecodeLegacyAttachments`）
// **同时兼容**旧库的 `{url,name}` 与新库的 `{id}`，写路径只产生后者。
// 为什么不回写 `{url,name}`：URL 会随存储迁移失效，按 ID 引用才是稳定真源。
func identityEncodeAttachments(ids []uint64) (*json.RawMessage, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	type attachmentRef struct {
		ID string `json:"id"`
	}
	refs := make([]attachmentRef, 0, len(ids))
	for _, id := range ids {
		refs = append(refs, attachmentRef{ID: strconv.FormatUint(id, 10)})
	}
	raw, err := json.Marshal(refs)
	if err != nil {
		return nil, fmt.Errorf("adapter: 编码附件引用失败: %w", err)
	}
	msg := json.RawMessage(raw)
	return &msg, nil
}

// identityDecodeLegacyAttachments 解析跟踪备注的 `images` 列。
//
// 兼容两种形态（同一列里历史数据与新数据并存）：
//
//	旧库：`[{"url":"https://…","name":"截图.png"}]`
//	新库：`[{"id":"12"}]`
//
// **缺失字段一律填零值而不是伪造**：旧行没有 `id` / `size_bytes` /
// `content_type`，`id` 填空串（契约要求字符串，空串表示「无引用」）、
// `size_bytes` 填 0。不编造一个看起来像主键的数字——前端会拿它去请求详情并 404。
func identityDecodeLegacyAttachments(raw *json.RawMessage) ([]identity.ServiceTrackingAttachment, error) {
	if raw == nil || len(*raw) == 0 {
		return []identity.ServiceTrackingAttachment{}, nil
	}
	var items []struct {
		ID          string `json:"id"`
		URL         string `json:"url"`
		Name        string `json:"name"`
		Filename    string `json:"filename"`
		SizeBytes   int64  `json:"size_bytes"`
		ContentType string `json:"content_type"`
	}
	if err := json.Unmarshal(*raw, &items); err != nil {
		return nil, err
	}
	out := make([]identity.ServiceTrackingAttachment, 0, len(items))
	for i := range items {
		it := &items[i]
		name := it.Filename
		if name == "" {
			name = it.Name
		}
		out = append(out, identity.ServiceTrackingAttachment{
			ID:          it.ID,
			URL:         it.URL,
			Filename:    name,
			SizeBytes:   it.SizeBytes,
			ContentType: it.ContentType,
		})
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────
// 服务归属变更（catalog 写 + 审计 + 通知，同一事务）
// ─────────────────────────────────────────────────────────────

// TransferService 改变服务持有人。
//
// 复刻旧库 `HandlesAdminUserServices::transferService` 的语义（逐条对应）：
//
//  1. 事务内 `SELECT … FOR UPDATE` 锁服务行；
//  2. 复核 `user_id` 仍是 FromUserID，否则 `ErrServiceOwnershipChanged`（409）；
//  3. 锁内复查该服务**没有**未结清账单，否则 `ErrServiceUnsettledInvoices`（409）——
//     否则新持有人查不到旧账单，同一份服务会被重复收款；
//  4. `user_id` 改新主，`auto_renew` 置 0（新持有人不该在未同意的情况下被扣费）；
//  5. 审计与双方站内通知在同一事务内写：审计写失败整笔回滚（strong audit），
//     通知写失败同样回滚——「归属改了但对方不知道」在运营上不可接受。
//
// 返回值是 `ServiceOperation`（status=succeeded）：契约要求 202 + 操作对象，
// 而本实现是同步完成。伪造一个「已受理、永远不完成」的任务比同步返回更糟。
func (r *IdentityServiceOpsRepo) TransferService(ctx context.Context,
	in identity.TransferServiceInput) (*identity.ServiceOperationRow, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if in.ServiceID == 0 || in.FromUserID == 0 || in.TargetUserID == 0 {
		return nil, errors.New("adapter: 服务转移缺少 service_id / from_user_id / target_user_id")
	}
	if in.FromUserID == in.TargetUserID {
		return nil, errors.New("adapter: 接收方与当前归属用户相同")
	}
	at := in.At
	if at.IsZero() {
		at = r.clock()
	}
	at = at.UTC()

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("adapter: 开启服务转移事务失败: %w", err)
	}
	txCtx := withTxScope(ctx, &txScope{tx: tx, q: dbgen.New(tx)})

	op, fnErr := r.transferWithinTx(txCtx, in, at)
	if fnErr != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return nil, errors.Join(fnErr, fmt.Errorf("adapter: 回滚服务转移事务失败: %w", rbErr))
		}
		return nil, fnErr
	}
	if cerr := tx.Commit(); cerr != nil {
		return nil, fmt.Errorf("adapter: 提交服务转移事务失败: %w", cerr)
	}
	return op, nil
}

// transferWithinTx 是转移的事务体（拆出来便于「回滚路径只有一处」）。
func (r *IdentityServiceOpsRepo) transferWithinTx(ctx context.Context,
	in identity.TransferServiceInput, at time.Time) (*identity.ServiceOperationRow, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}

	// 1. 行锁读。事务外调用会让行锁在语句结束时立即释放。
	svc, err := q.GetServiceForUpdate(ctx, in.ServiceID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, identity.ErrServiceNotFound
		}
		return nil, fmt.Errorf("adapter: 锁定服务实例失败: %w", err)
	}
	// 2. 复核归属：并发双提交时后到者必须失败，不能把服务从第三个人手里改走。
	if svc.UserID != in.FromUserID {
		return nil, identity.ErrServiceOwnershipChanged
	}
	// 3. 锁内复查未结清账单。
	svcArg, err := identityServiceIDArg(in.ServiceID)
	if err != nil {
		return nil, err
	}
	unsettled, err := q.CountUnsettledInvoicesByService(ctx, svcArg)
	if err != nil {
		return nil, fmt.Errorf("adapter: 复查未结清账单失败: %w", err)
	}
	if unsettled > 0 {
		return nil, identity.ErrServiceUnsettledInvoices
	}
	// 4. 改归属 + 清自动续费。0 行受影响 = 归属已被并发变更（第二道闸）。
	rows, err := q.TransferServiceOwner(ctx, dbgen.TransferServiceOwnerParams{
		NewOwnerID: in.TargetUserID,
		ServiceID:  in.ServiceID,
		OwnerID:    in.FromUserID,
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 变更服务归属失败: %w", err)
	}
	if rows == 0 {
		return nil, identity.ErrServiceOwnershipChanged
	}

	// 5a. 审计（strong：失败即回滚整笔）。
	operatorName, err := r.adminNameSnapshot(ctx, in.OperatorID)
	if err != nil {
		return nil, err
	}
	detail := fmt.Sprintf("服务 %s（ID %d）归属从会员 %d 转移给会员 %d；原因：%s",
		identityTruncate(svc.Name, 100), in.ServiceID, in.FromUserID, in.TargetUserID, in.Reason)
	if err := r.appendActivity(ctx, q, &identity.AdminActionEvent{
		Action:     serviceOpsTransferAction,
		ActorID:    in.OperatorID,
		TargetType: "catalog_service",
		TargetID:   in.ServiceID,
		Detail:     detail,
		At:         at,
	}, operatorName); err != nil {
		return nil, err
	}

	// 5b. 双方站内通知。
	link := "/console/services/" + strconv.FormatUint(in.ServiceID, 10)
	if err := r.insertNotification(ctx, q, in.FromUserID,
		"服务已转出", fmt.Sprintf("%s 的归属已转移给其他会员，自动续费已关闭", svc.Name), link, in.ServiceID); err != nil {
		return nil, err
	}
	if err := r.insertNotification(ctx, q, in.TargetUserID,
		"收到转入的服务", fmt.Sprintf("服务 %s 已转移至您的账户，自动续费默认关闭", svc.Name), link, in.ServiceID); err != nil {
		return nil, err
	}

	return &identity.ServiceOperationRow{
		ID:         in.ServiceID,
		Action:     "transfer",
		Status:     "succeeded",
		Actor:      "admin",
		Message:    nil,
		StartedAt:  &at,
		FinishedAt: &at,
		CreatedAt:  at,
	}, nil
}

// identityTruncate 按 rune 截断到 n 个字符（审计文案列宽有限）。
func identityTruncate(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}

// insertNotification 写一条站内通知。
//
// `data` 只放服务 ID：通知正文会展示在客户端，任何不必要的字段都是泄露面。
func (r *IdentityServiceOpsRepo) insertNotification(ctx context.Context, q *dbgen.Queries,
	userID uint64, title, content, link string, serviceID uint64) error {
	data, err := json.Marshal(map[string]string{"service_id": strconv.FormatUint(serviceID, 10)})
	if err != nil {
		return fmt.Errorf("adapter: 编码通知附加数据失败: %w", err)
	}
	raw := json.RawMessage(data)
	_, err = q.InsertUserNotification(ctx, dbgen.InsertUserNotificationParams{
		UserID:  userID,
		Type:    notificationTypeServiceTransferred,
		Title:   title,
		Content: sql.NullString{String: content, Valid: content != ""},
		Link:    sql.NullString{String: link, Valid: link != ""},
		Data:    &raw,
	})
	if err != nil {
		return fmt.Errorf("adapter: 写入站内通知失败: %w", err)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 管理端操作审计
// ─────────────────────────────────────────────────────────────

// RecordAdminAction 写一条管理端操作审计（platform_activity_logs）。
//
// 两个硬约束：
//   - **append-only**：本方法只 Insert，没有任何 Update/Delete 通道；
//   - **PII 必须脱敏**：`Detail` 在写库前过 `platform/audit.Redact`。
//     审计表一旦落库就改不回来，明文手机号/邮箱会在那里长期留存。
func (r *IdentityServiceOpsRepo) RecordAdminAction(ctx context.Context,
	e *identity.AdminActionEvent) error {
	if err := r.ready(); err != nil {
		return err
	}
	if e == nil {
		return errors.New("adapter: 审计事件不能为 nil")
	}
	q, err := r.queries(ctx)
	if err != nil {
		return err
	}
	name, err := r.adminNameSnapshot(ctx, e.ActorID)
	if err != nil {
		return err
	}
	return r.appendActivity(ctx, q, e, name)
}

// appendActivity 是审计写入的公共实现（事务内外共用）。
//
// `actor_type` 恒为 admin：本适配器只承载管理端动作。非 admin 的写入方
// （system 定时任务等）应走各自的适配器，不要在这里加分支。
func (r *IdentityServiceOpsRepo) appendActivity(ctx context.Context, q *dbgen.Queries,
	e *identity.AdminActionEvent, actorName string) error {
	at := e.At
	if at.IsZero() {
		at = r.clock()
	}
	_, err := q.InsertPlatformActivityLog(ctx, dbgen.InsertPlatformActivityLogParams{
		ActorType: audit.ActorAdmin,
		ActorID:   sql.NullInt64{Int64: int64(e.ActorID), Valid: e.ActorID > 0},
		ActorName: identityTruncate(actorName, 100),
		Module:    serviceOpsModule,
		Action:    identityTruncate(e.Action, 100),
		// Redact 的口径与 platform/audit 一致：手机号/邮箱/证件号/银行卡全部掩码。
		Description: audit.Redact(e.Detail),
		SubjectType: sql.NullString{String: e.TargetType, Valid: e.TargetType != ""},
		SubjectID:   sql.NullInt64{Int64: int64(e.TargetID), Valid: e.TargetID > 0},
		Context:     nil,
		CreatedAt:   at.UTC(),
	})
	if err != nil {
		return fmt.Errorf("adapter: 写入操作审计失败: %w", err)
	}
	return nil
}
