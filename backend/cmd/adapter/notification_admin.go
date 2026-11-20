package adapter

// notification 域管理端只读能力 + 人工重试的适配器。
//
// # 这一层为什么存在
//
// `internal/notification/http.go` 为了保持「handler 不持有仓储」，在 HTTP 层
// 定义了四个窄接口：TemplateLister / DeliveryLister / DeliveryRetrier /
// NoticeReadLister（同一先例见 finance 的 LedgerQueryReader）。本文件在装配层
// 把它们落到 sqlc 查询上，域实现不需要为此改动。
//
// 四个接口放在**同一个结构体**上：它们的依赖完全相同（一个 `*sql.DB` 与
// `dbgen.Queries`），且 `NewHandler` 要求四项同时非 nil——拆成四个构造器只会
// 让装配层多三次 nil 判断，没有任何隔离收益。
//
// # 密文边界（本文件最容易出错的地方）
//
// `ListDeliveries` 按契约**必须**返回 `PayloadEncrypted`：人工重试要把任务原样
// 放回队列，worker 领取后仍靠这份密文投递。因此适配器照常搬运该列。
// 但它的唯一出口是域对象，handler 的 DTO 刻意不含该字段——**本文件不打印、
// 不拼接、不进错误信息**，否则密文会经日志或 problem+json 泄漏。
//
// # 人工重试的幂等与状态闸门
//
// `RetryDelivery` 的写操作是一条 CAS：
//
//	UPDATE … SET status='pending', … WHERE id=? AND status='failed'
//
// 只有 failed 能离开终态；0 行受影响时再读一次区分三种情况：
//   - 行不存在            → ErrDeliveryNotFound（handler 映射 404）；
//   - 已是 pending        → 返回快照（重复点击的幂等命中，**不**报错，
//     也不产生第二条投递——这里没有任何插入动作）；
//   - 其它状态            → 域错误（422），文案说明只有 failed 可重试。
//
// 先查后改被明确禁止：并发下一条刚被 worker 领取（processing）的任务会被
// 查成 failed 再改回 pending，同一条消息就会发送两次。
//
// attempts 预算**不重置**，原因写在 queries 文件里（attempt_no 的唯一键会撞历史
// 尝试行，删历史行等于篡改审计事实）。效果是「人工重试 = 追加一次尝试」：
// 这一次仍会真实发送，成功后正常落 accepted/delivered；再失败则直接回到 failed。
//
// # 分页参数
//
// handler 已用 clampPage 保证 `(page-1)*page_size` 不溢出 int32，但这里是
// 一个独立可被装配层直接调用的适配器，因此仍做一次显式范围检查：把越界值
// 交给 MySQL 只会得到一条带 SQL 语句的 1406/1264 报错，排查成本远高于在
// 边界处直接拒绝。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/notification"
	"caiwu/reconstruction/internal/platform/errs"
)

// errNotificationAdminNotReady 表示适配器未初始化（绕过构造函数）。
//
// 与 notification.go 里的 errNotificationAdapterNotReady 分开：那条文案指向
// 投递/模板构造器，复用会让排障者去查一个与本次故障无关的构造函数。
var errNotificationAdminNotReady = errors.New(
	"adapter: notification 管理端适配器未初始化（请用 NewNotificationAdminRepo 构造）")

// NotificationAdminRepo 实现 notification HTTP 层要求的四个能力接口。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewNotificationAdminRepo 构造。
type NotificationAdminRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewNotificationAdminRepo 构造管理端适配器；nil DB 直接拒绝（fail-closed）。
//
// 需要 `*sql.DB` 而不只是 Queries：重试路径的「CAS 之后读回快照」与其它
// 适配器一样要经过 sqlExecer，既能在自动提交连接上跑，也能复用外部事务作用域。
func NewNotificationAdminRepo(db *sql.DB) (*NotificationAdminRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &NotificationAdminRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：四个接口任何一个签名漂移，本包直接编译失败。
//
// 这四个 var 不是冗余：接口定义在 internal/notification/http.go，而实现与
// 定义分属不同目录，没有这层断言就只能等 cmd/api 装配时才发现不匹配。
var (
	_ notification.TemplateLister   = (*NotificationAdminRepo)(nil)
	_ notification.DeliveryLister   = (*NotificationAdminRepo)(nil)
	_ notification.DeliveryRetrier  = (*NotificationAdminRepo)(nil)
	_ notification.NoticeReadLister = (*NotificationAdminRepo)(nil)
)

// ─────────────────────────────────────────────────────────────
// 模板列表
// ─────────────────────────────────────────────────────────────

// ListTemplates 分页列出模板（**含停用**）。
//
// 管理端要维护全集，因此不过滤 is_enabled；`Enabled` 只是可选过滤条件。
// 过滤器与计数共用 newTemplateFilter，保证两个 SQL 的 WHERE 逐字一致——
// 一旦漂移，表现是「最后一页之后还显示有数据」这种极难复现的分页错乱。
func (r *NotificationAdminRepo) ListTemplates(
	ctx context.Context, q *notification.TemplateQuery,
) ([]notification.Template, int64, error) {
	if q == nil {
		return nil, 0, errors.New("adapter: 模板查询条件不能为 nil")
	}
	filter, err := newTemplateFilter(q)
	if err != nil {
		return nil, 0, err
	}
	limit, offset, err := pageArgs(q.Limit, q.Offset)
	if err != nil {
		return nil, 0, err
	}
	queries, err := r.queries(ctx)
	if err != nil {
		return nil, 0, err
	}

	total, err := queries.CountTemplatesByChannel(ctx, filter.countParams())
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计通知模板失败: %w", err)
	}
	rows, err := queries.ListTemplatesByChannel(ctx, filter.listParams(limit, offset))
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 列出通知模板失败: %w", err)
	}

	// 用**值**切片返回（接口约定）：handler 逐项取地址做 DTO 映射，
	// 指针切片反而要求调用方关心元素生命周期。
	out := make([]notification.Template, 0, len(rows))
	for i := range rows {
		tpl, terr := newNotificationTemplate(
			rows[i].ID, rows[i].Channel, rows[i].Code, rows[i].Name, rows[i].Description,
			rows[i].Audience,
			nullStringPtr(rows[i].SceneCode), nullStringPtr(rows[i].Subject), rows[i].Content,
			jsonOrEmpty(rows[i].VariablesJson), jsonOrEmpty(rows[i].ProviderVariablesJson),
			nullStringPtr(rows[i].ProviderTemplateID),
			rows[i].IsEnabled != 0, rows[i].IsCustom != 0, rows[i].SortOrder,
		)
		if terr != nil {
			return nil, 0, fmt.Errorf("adapter: 通知模板 %d 无法映射为域模型: %w", rows[i].ID, terr)
		}
		out = append(out, *tpl)
	}
	return out, total, nil
}

// templateFilter 是模板列表的规范化过滤条件（list 与 count 共用）。
type templateFilter struct {
	channel   sql.NullString
	audience  sql.NullString
	sceneCode sql.NullString
	enabled   sql.NullInt16
}

// newTemplateFilter 把域查询条件转成 SQL 参数，并拒绝非法枚举值。
//
// handler 已在解析阶段校验过枚举，这里的检查针对「装配层另有调用方」的情况：
// 把 "mail" 之类的值直接发给 MySQL 不会报错，只会静默返回空列表，
// 而「筛选没生效」比一个 422 难查得多。
func newTemplateFilter(q *notification.TemplateQuery) (templateFilter, error) {
	var f templateFilter
	if q.Channel != nil {
		if !q.Channel.Valid() {
			return f, errs.Newf(errs.CodePLTValidationFailed, "模板渠道非法：%q", *q.Channel)
		}
		f.channel = sql.NullString{String: string(*q.Channel), Valid: true}
	}
	if q.Audience != nil {
		if !q.Audience.Valid() {
			return f, errs.Newf(errs.CodePLTValidationFailed, "模板受众非法：%q", *q.Audience)
		}
		f.audience = sql.NullString{String: string(*q.Audience), Valid: true}
	}
	if q.SceneCode != "" {
		f.sceneCode = sql.NullString{String: q.SceneCode, Valid: true}
	}
	if q.Enabled != nil {
		// TINYINT 列：显式写 0/1，避免把 bool 交给驱动做隐式转换。
		var v int16
		if *q.Enabled {
			v = 1
		}
		f.enabled = sql.NullInt16{Int16: v, Valid: true}
	}
	return f, nil
}

// listParams 构造分页查询参数。
//
// 用指针接收者：templateFilter 含四个 sql.NullXxx（约 80 字节），按值传递会
// 让每次列表调用多一次整块拷贝；指针还能让 gocritic 的 hugeParam 满意。
func (f *templateFilter) listParams(limit, offset int32) dbgen.ListTemplatesByChannelParams {
	return dbgen.ListTemplatesByChannelParams{
		Channel:   f.channel,
		Audience:  f.audience,
		SceneCode: f.sceneCode,
		Enabled:   f.enabled,
		Limit:     limit,
		Offset:    offset,
	}
}

// countParams 构造计数参数（**必须**与 listParams 使用同一份 filter）。
func (f *templateFilter) countParams() dbgen.CountTemplatesByChannelParams {
	return dbgen.CountTemplatesByChannelParams{
		Channel:   f.channel,
		Audience:  f.audience,
		SceneCode: f.sceneCode,
		Enabled:   f.enabled,
	}
}

// ─────────────────────────────────────────────────────────────
// 投递列表
// ─────────────────────────────────────────────────────────────

// ListDeliveries 分页列出投递任务（管理端排障）。
//
// 返回的 `Delivery.PayloadEncrypted` 有值（见文件头「密文边界」）：重试路径要
// 原样回放。handler 的 DTO 不含该字段，因此这里填它不构成泄漏面。
//
// status / channel 都可空；SQL 侧固定 `created_at DESC, id DESC`（先看最新），
// 适配器不做二次排序——分页顺序必须由数据库唯一确定，Go 侧重排会与 OFFSET 脱节。
func (r *NotificationAdminRepo) ListDeliveries(
	ctx context.Context, q *notification.DeliveryQuery,
) ([]notification.Delivery, int64, error) {
	if q == nil {
		return nil, 0, errors.New("adapter: 投递查询条件不能为 nil")
	}
	status, channel, err := deliveryFilterStrings(q)
	if err != nil {
		return nil, 0, err
	}
	limit, offset, err := pageArgs(q.Limit, q.Offset)
	if err != nil {
		return nil, 0, err
	}
	queries, err := r.queries(ctx)
	if err != nil {
		return nil, 0, err
	}

	total, err := queries.CountDeliveries(ctx, dbgen.CountDeliveriesParams{
		Status:  status,
		Channel: channel,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计投递任务失败: %w", err)
	}
	rows, err := queries.ListDeliveries(ctx, dbgen.ListDeliveriesParams{
		Status:  status,
		Channel: channel,
		Limit:   limit,
		Offset:  offset,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 列出投递任务失败: %w", err)
	}

	out := make([]notification.Delivery, 0, len(rows))
	for i := range rows {
		// 复用 notification.go 的行映射：租约 NULL → nil 指针、列顺序集中在一处，
		// 两条读路径（Load/Claim 与列表）不会因各写一份映射而漂移。
		d := toNotificationDelivery(deliveryRowFromDBGen(&rows[i]))
		if d == nil {
			// toNotificationDelivery 只在入参为 nil 时返回 nil；此处不可能发生，
			// 显式拒绝而不是把 nil 混进切片（handler 会在解引用时 panic）。
			return nil, 0, errors.New("adapter: 投递行映射得到 nil（实现缺陷）")
		}
		out = append(out, *d)
	}
	return out, total, nil
}

// deliveryFilterStrings 校验并转换投递列表的过滤值。
//
// 具名返回值：调用方只需要「两个可空参数 + 错误」，但错误分支要同时返回两个
// 零值，写 `return status, channel, errs.New...` 容易把顺序写反（两者类型相同，
// 编译器不会报错，结果就是 status 过滤变成 channel 过滤）。
func deliveryFilterStrings(q *notification.DeliveryQuery) (status, channel sql.NullString, err error) {
	if q.Status != nil {
		if !q.Status.Valid() {
			return status, channel, errs.Newf(
				errs.CodePLTValidationFailed, "投递状态非法：%q", *q.Status)
		}
		status = sql.NullString{String: string(*q.Status), Valid: true}
	}
	if q.Channel != nil {
		if !q.Channel.Valid() {
			return status, channel, errs.Newf(
				errs.CodePLTValidationFailed, "投递渠道非法：%q", *q.Channel)
		}
		channel = sql.NullString{String: string(*q.Channel), Valid: true}
	}
	return status, channel, nil
}

// deliveryRowFromDBGen 把 sqlc 的整行模型转成 notification.go 的扫描行。
//
// 只做字段搬运：两边列集合相同（同一个 SELECT 定义），转换集中在这里，
// 将来加列时编译器会同时指出两处需要更新。
func deliveryRowFromDBGen(row *dbgen.NotificationMessageDelivery) *notificationDeliveryRow {
	if row == nil {
		return nil
	}
	return &notificationDeliveryRow{
		ID:               row.ID,
		RecipientID:      row.RecipientID,
		RequestKey:       row.RequestKey,
		Channel:          row.Channel,
		ChannelName:      row.ChannelName,
		PayloadEncrypted: row.PayloadEncrypted,
		Status:           row.Status,
		Attempts:         row.Attempts,
		NextAttemptAt:    row.NextAttemptAt,
		QueueAfter:       row.QueueAfter,
		LeaseKey:         row.LeaseKey,
		LeaseUntil:       row.LeaseUntil,
		ErrorCode:        row.ErrorCode,
		CreatedAt:        row.CreatedAt,
		UpdatedAt:        row.UpdatedAt,
	}
}

// ─────────────────────────────────────────────────────────────
// 人工重试
// ─────────────────────────────────────────────────────────────

// RetryDelivery 把一条 failed 投递重置为 pending，并返回重置后的任务快照。
//
// 契约（internal/notification/http.go:DeliveryRetrier）落实方式：
//  1. **幂等**：全程只有一条 CAS 更新，没有任何插入；重复调用要么再次命中
//     failed（正常），要么读到 pending（上一次调用已排入队列）并返回快照。
//  2. **只有 failed 可重试**：闸门就是 SQL 的 `AND status='failed'`。
//     processing / accepted / delivered / unknown 全部落空并被拒绝——
//     unknown 不自动重发是本域核心不变量，人工重试也不能绕过。
//  3. **租约与预算**：SQL 清空 lease_key/lease_until；attempts 保持原值
//     （策略说明见 queries 文件与文件头），再失败一次即回到 failed。
//  4. **错误形态**：不存在 → ErrDeliveryNotFound（handler 404）；
//     不可重试 → errs 业务错误（handler 422，原样输出）。
//
// CAS 成功后的读回失败会作为错误返回而不是伪造快照：更新已提交，调用方重试
// 会走「已是 pending → 返回快照」的幂等分支，不会丢结果。
func (r *NotificationAdminRepo) RetryDelivery(
	ctx context.Context, id uint64,
) (*notification.Delivery, error) {
	if id == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "投递 ID 必须为正整数")
	}
	queries, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	res, err := queries.ResetDeliveryToPending(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("adapter: 重置投递 %d 为 pending 失败: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取投递 %d 重试的影响行数失败: %w", id, err)
	}

	exec, err := r.execer(ctx)
	if err != nil {
		return nil, err
	}
	row, err := queryDeliveryByID(ctx, exec, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notification.ErrDeliveryNotFound
		}
		return nil, fmt.Errorf("adapter: 重试后读取投递 %d 失败: %w", id, err)
	}
	current := notification.DeliveryStatus(row.Status)

	if affected == 0 {
		// CAS 落空：行存在但不是 failed。pending 视为幂等命中（任务已在队列里），
		// 其余状态明确拒绝——静默返回快照会让运营以为「重试生效了」。
		if current == notification.DeliveryPending {
			return toNotificationDelivery(row), nil
		}
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"投递 %d 当前状态为 %q，只有 failed 可人工重试", id, current).
			WithFields(errs.FieldError{Field: "id", Message: "该投递当前不可重试"})
	}
	return toNotificationDelivery(row), nil
}

// ─────────────────────────────────────────────────────────────
// 公告已读
// ─────────────────────────────────────────────────────────────

// ListNoticeReads 分页列出指定用户的公告已读记录。
//
// UserID 必须非零：0 在库里是「不存在的用户」，按 0 查询会静默返回空列表，
// 把「claims 解析漏了」伪装成「该用户没有已读记录」。handler 已保证身份来自
// claims，这里再挡一次是为了防止适配器被其它装配路径直接调用。
func (r *NotificationAdminRepo) ListNoticeReads(
	ctx context.Context, q *notification.NoticeReadQuery,
) ([]notification.NoticeRead, int64, error) {
	if q == nil {
		return nil, 0, errors.New("adapter: 公告已读查询条件不能为 nil")
	}
	if q.UserID == 0 {
		return nil, 0, errs.New(errs.CodePLTValidationFailed,
			"公告已读列表的 user_id 不能为 0（用户身份必须来自访问令牌）")
	}
	limit, offset, err := pageArgs(q.Limit, q.Offset)
	if err != nil {
		return nil, 0, err
	}
	queries, err := r.queries(ctx)
	if err != nil {
		return nil, 0, err
	}

	total, err := queries.CountNoticeReadsByUser(ctx, q.UserID)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计用户 %d 的公告已读失败: %w", q.UserID, err)
	}
	rows, err := queries.ListNoticeReadsByUser(ctx, dbgen.ListNoticeReadsByUserParams{
		UserID: q.UserID,
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 列出用户 %d 的公告已读失败: %w", q.UserID, err)
	}

	out := make([]notification.NoticeRead, 0, len(rows))
	for i := range rows {
		out = append(out, notification.NoticeRead{
			UserID:    rows[i].UserID,
			ArticleID: rows[i].ArticleID,
			ReadAt:    rows[i].ReadAt,
		})
	}
	return out, total, nil
}

// ─────────────────────────────────────────────────────────────
// 连接与参数
// ─────────────────────────────────────────────────────────────

// queries 返回「当前应当使用的 Queries」：有事务作用域就用事务的。
//
// 列表读走事务作用域是为了与其它适配器保持一致：若调用方在事务内调用
// （例如管理端批量操作里先写后读），读必须看到同一事务的未提交结果，
// 另开连接会读到旧快照并让调用方以为写入丢失。
func (r *NotificationAdminRepo) queries(ctx context.Context) (*dbgen.Queries, error) {
	if s := scopeFrom(ctx); s != nil {
		if s.q == nil {
			return nil, errors.New("adapter: 事务作用域里的 Queries 为 nil")
		}
		return s.q, nil
	}
	if r == nil || r.q == nil {
		return nil, errNotificationAdminNotReady
	}
	return r.q, nil
}

// execer 返回「当前应当使用的连接」：有事务作用域就用事务的连接。
func (r *NotificationAdminRepo) execer(ctx context.Context) (sqlExecer, error) {
	if s := scopeFrom(ctx); s != nil {
		if s.tx == nil {
			return nil, errors.New("adapter: 事务作用域里的连接为 nil")
		}
		return s.tx, nil
	}
	if r == nil || r.db == nil {
		return nil, errNotificationAdminNotReady
	}
	return r.db, nil
}

// pageArgs 校验并把 handler 的 int 分页参数收敛为 SQL 的 int32。
//
// 上界取 MaxInt32：MySQL 的 LIMIT/OFFSET 参数是 32 位有符号，越界值会被驱动
// 拒绝或截断；在边界处报错能让「分页参数错」立刻指向调用方，而不是变成一条
// 带 SQL 语句的驱动错误。下界：limit 必须 ≥ 1（LIMIT 0 会让列表永远为空，
// 看起来像数据丢了），offset 不能为负。
//
// 比较直接写成 `limit > math.MaxInt32`（而不是先转 int64）：这正是 gosec G115
// 能识别的守卫形式，转换因此可被静态证明不会截断。
func pageArgs(limit, offset int) (lim, off int32, err error) {
	if limit <= 0 {
		return 0, 0, fmt.Errorf("adapter: 分页 limit 必须为正，实际 %d", limit)
	}
	if offset < 0 {
		return 0, 0, fmt.Errorf("adapter: 分页 offset 不能为负，实际 %d", offset)
	}
	if limit > math.MaxInt32 {
		return 0, 0, fmt.Errorf("adapter: 分页 limit 超出 int32 上限，实际 %d", limit)
	}
	if offset > math.MaxInt32 {
		return 0, 0, fmt.Errorf("adapter: 分页 offset 超出 int32 上限，实际 %d", offset)
	}
	return int32(limit), int32(offset), nil
}
