package adapter

// catalog 域发布包写路径适配器（`catalog.ReleaseWriter`）。
//
// # 对应端点
//
//	POST /api/v1/admin/product_releases               → CreateDraft
//	POST /api/v1/admin/product_releases/{id}/publish  → Publish
//	POST /api/v1/admin/product_releases/{id}/rollback → Rollback
//
// # 事务边界
//
// 三个方法各是**一个事务**：
//
//   - CreateDraft：商品行锁读 → 取下一版本号 → INSERT draft → 回读；
//   - Publish / Rollback：发布包行锁读 → 商品行锁读 → 标 published →
//     标其它 published 为 superseded → 切 active_release_id →
//     替换灰度规则 → 追加发布事件 → 回读。
//
// 为什么发布/回滚必须一个事务：读路径以 `catalog_products.active_release_id`
// 为**唯一真源**。若「标 published」成功而「切指针」失败，商品会同时存在
// 新旧两个 published 行，`ReleaseService.GetCurrent` 会报「多个当前发布包」
// （500）——那是它刻意的防线，但代价是商品读路径整体不可用。反过来若只切
// 指针不标状态，历史里会出现两条 published，同样触发该防线。所以三步同事务
// 没有讨论空间。
//
// # 跨域写（marketing 表）
//
// `marketing_release_rollouts` 与 `marketing_release_events` 属 marketing 域，
// 但灰度规则与事件账本是「发布」这件事的一部分：规则落空等于发布了却没有
// 灰度，事件落空等于这次发布无据可查。运行时跨域调用（marketing 的服务）
// 会把这两步从本事务里拆出去，因此本适配器在同一事务内直接写这两张表。
// 这是 `cmd/adapter` 层的跨域桥接职责（域包之间仍互不 import）。
//
// # 手写 SQL 与 sqlc
//
// 与 `catalog_write.go` / `catalog_admin_extra.go` 同一先例：本批硬约束不允许
// 执行 `sqlc generate`。SQL 在本文件内以常量形式手写，与
// `db/queries/catalog/release_write.sql` 逐字等价（空白归一后）。

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/catalog"
	"caiwu/reconstruction/internal/platform/errs"
)

// errCatalogReleaseWriteNotReady 表示零值适配器被调用。
var errCatalogReleaseWriteNotReady = errors.New(
	"adapter: catalog 发布包写路径适配器未初始化（请用 NewCatalogReleaseWriteRepo 构造）")

// CatalogReleaseWriteRepo 实现 `catalog.ReleaseWriter`。
type CatalogReleaseWriteRepo struct {
	db *sql.DB
}

// NewCatalogReleaseWriteRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewCatalogReleaseWriteRepo(db *sql.DB) (*CatalogReleaseWriteRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（CatalogReleaseWriteRepo）")
	}
	return &CatalogReleaseWriteRepo{db: db}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var _ catalog.ReleaseWriter = (*CatalogReleaseWriteRepo)(nil)

// ready 报告适配器是否已构造。
func (r *CatalogReleaseWriteRepo) ready() error {
	if r == nil || r.db == nil {
		return errCatalogReleaseWriteNotReady
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// CreateDraft
// ─────────────────────────────────────────────────────────────

// CreateDraft 追加一条 draft 发布包并回读完整行。
//
// 步骤：
//  1. 商品行锁读（含已软删），不存在 → ErrProductNotFound，已软删 → 不生成；
//  2. 取下一版本号（锁内，并发创建被串行化）；
//  3. INSERT draft（status 硬编码 'draft'，不经调用方）；
//  4. 回读完整行（created_at 只在提交后可见）。
func (r *CatalogReleaseWriteRepo) CreateDraft(ctx context.Context, actorID uint64, in catalog.ReleaseCreateInput) (*catalog.ProductReleaseSummary, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	var releaseID uint64
	err := r.runInTx(ctx, func(tx *sql.Tx) error {
		var (
			productID uint64
			deletedAt sql.NullTime
			activeID  sql.NullInt64
		)
		if scanErr := tx.QueryRowContext(ctx, lockProductForReleaseSQL, in.ProductID).
			Scan(&productID, &deletedAt, &activeID); scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return catalog.ErrProductNotFound
			}
			return fmt.Errorf("adapter: 锁定发布包所属商品 %d 失败: %w", in.ProductID, scanErr)
		}
		if deletedAt.Valid {
			// 软删商品不再生成新版本：它已从售卖与站点路径消失，
			// 新版本没有任何读路径会用到，却会永久留在版本历史里。
			return catalog.ErrProductNotFound
		}

		version, verr := nextReleaseVersion(ctx, tx, in.ProductID)
		if verr != nil {
			return verr
		}

		checksum := catalog.ComputeReleaseChecksum(in.Snapshot)
		res, execErr := tx.ExecContext(ctx, insertDraftProductReleaseSQL,
			in.ProductID, version, []byte(in.Snapshot), checksum, nullActorID(actorID), in.Note)
		if execErr != nil {
			return translateReleaseWriteError(execErr, "创建发布包")
		}
		newID, idErr := res.LastInsertId()
		if idErr != nil {
			return fmt.Errorf("adapter: 读取新建发布包主键失败: %w", idErr)
		}
		releaseID = uint64(newID)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return r.getRelease(ctx, releaseID)
}

// ─────────────────────────────────────────────────────────────
// Publish
// ─────────────────────────────────────────────────────────────

// Publish 把已审批的发布包切为生效版本。
func (r *CatalogReleaseWriteRepo) Publish(ctx context.Context, actorID, releaseID uint64, in catalog.ReleasePublishInput) (*catalog.ProductReleaseSummary, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	err := r.runInTx(ctx, func(tx *sql.Tx) error {
		row, err := lockRelease(ctx, tx, releaseID)
		if err != nil {
			return err
		}
		status, err := catalog.ProductReleaseStatusFromDB(row.status)
		if err != nil {
			return err
		}
		if !catalog.CanPublish(status) {
			return catalog.ErrReleaseNotPublishable
		}
		return r.switchActiveRelease(ctx, tx, actorID, row, releaseEventPublished,
			"发布", in.Rollout, "")
	})
	if err != nil {
		return nil, err
	}
	return r.getRelease(ctx, releaseID)
}

// ─────────────────────────────────────────────────────────────
// Rollback
// ─────────────────────────────────────────────────────────────

// Rollback 把指定历史版本重新切为生效版本。
//
// 与 Publish 的差异只有两处：
//   - 不要求目标处于 approved（回滚的目的就是复活已 superseded/offline
//     的版本），但**要求曾经生效过**（`catalog.CanRollback`）——
//     见下方状态判定处的说明；
//   - 回滚原因写进目标版本的 reason 列，并额外写一条 rolled_back 事件。
func (r *CatalogReleaseWriteRepo) Rollback(ctx context.Context, actorID, releaseID uint64, reason string) (*catalog.ProductReleaseSummary, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	err := r.runInTx(ctx, func(tx *sql.Tx) error {
		row, err := lockRelease(ctx, tx, releaseID)
		if err != nil {
			return err
		}
		status, err := catalog.ProductReleaseStatusFromDB(row.status)
		if err != nil {
			return err
		}
		// 回滚不要求 approved，但**必须要求曾经生效过**：否则一条 draft
		// 快照能经 rollback 直接切成线上配置，绕过「编辑与发布分权」。
		// 判定放在任何 UPDATE 之前，理由与 Publish 相同。
		if !catalog.CanRollback(status) {
			return catalog.ErrReleaseNotRollbackable
		}
		// 回滚不配置灰度：切换版本的目的是「回到已知good状态」，
		// 顺带保留一份只对部分用户生效的灰度规则会让「已回滚」变成
		// 「一部分用户还在新版本上」。旧实现同样不传 rollout。
		if err := r.switchActiveRelease(ctx, tx, actorID, row, releaseEventRolledBack,
			"回滚", nil, reason); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, recordReleaseRollbackReasonSQL, reason, releaseID); err != nil {
			return fmt.Errorf("adapter: 记录回滚原因失败: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return r.getRelease(ctx, releaseID)
}

// releaseEventPublished / releaseEventRolledBack 是事件账本的 event 取值
// （表 CHECK 约束的白名单：submitted/approved/rejected/published/
// rollout_changed/rolled_back/offline）。
const (
	releaseEventPublished  = "published"
	releaseEventRolledBack = "rolled_back"
)

// switchActiveRelease 是发布与回滚共用的切换流程。
//
// 前置：调用方已在事务内持有 `row` 的行锁。
// 步骤（缺一不可，顺序有意义）：
//  1. 商品行锁读（不存在或已软删 → ErrReleaseProductNotFound）；
//  2. 目标已是当前生效版本 → ErrReleaseAlreadyCurrent（在标状态**之前**判，
//     否则会把一条已生效的版本先改成 published 再报错，白白刷新 published_at）；
//  3. 目标标 published + 写 published_at；
//  4. 同商品其它 published 标 superseded（superseded_by = 目标 ID）；
//  5. 切 active_release_id；
//  6. 替换灰度规则（rollout 为 nil 时只删不插，即「无灰度 = 全量」）；
//  7. 追加发布事件。
func (r *CatalogReleaseWriteRepo) switchActiveRelease(
	ctx context.Context, tx *sql.Tx, actorID uint64,
	row *releaseRow, event, action string,
	rollout *catalog.ReleaseRollout, reason string,
) error {
	var (
		productID uint64
		deletedAt sql.NullTime
		activeID  sql.NullInt64
	)
	if scanErr := tx.QueryRowContext(ctx, lockProductForReleaseSQL, row.productID).
		Scan(&productID, &deletedAt, &activeID); scanErr != nil {
		if errors.Is(scanErr, sql.ErrNoRows) {
			return catalog.ErrReleaseProductNotFound
		}
		return fmt.Errorf("adapter: 锁定发布包所属商品 %d 失败: %w", row.productID, scanErr)
	}
	if deletedAt.Valid {
		return catalog.ErrReleaseProductNotFound
	}
	if activeID.Valid && uint64(activeID.Int64) > 0 && uint64(activeID.Int64) == row.id {
		return catalog.ErrReleaseAlreadyCurrent
	}

	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, markProductReleasePublishedSQL, now, row.id); err != nil {
		return fmt.Errorf("adapter: 标记发布包 %d 为 published 失败: %w", row.id, err)
	}
	if _, err := tx.ExecContext(ctx, supersedeOtherPublishedReleasesSQL, row.id, row.productID, row.id); err != nil {
		return fmt.Errorf("adapter: 标记旧发布包为 superseded 失败: %w", err)
	}
	if _, err := tx.ExecContext(ctx, setActiveReleaseForProductSQL, row.id, row.productID); err != nil {
		return fmt.Errorf("adapter: 切换商品生效发布包失败: %w", err)
	}
	if err := replaceRollout(ctx, tx, row.id, rollout); err != nil {
		return err
	}
	return insertReleaseEvent(ctx, tx, releaseEventInput{
		releaseID: row.id,
		productID: row.productID,
		event:     event,
		actorID:   actorID,
		before: map[string]any{
			"active_release_id": nullU64(activeID),
		},
		after: map[string]any{
			"release_id": row.id,
			"version":    row.version,
			"status":     catalog.ReleaseStatusPublished,
			"action":     action,
		},
		reason: reason,
		at:     now,
	})
}

// replaceRollout 替换发布包的灰度规则（先删后插）。
//
// rollout 为 nil：只删不插——「没有灰度规则」的语义就是全量，
// 而残留一条百分比规则会让刚回滚的版本仍只对部分用户生效。
func replaceRollout(ctx context.Context, tx *sql.Tx, releaseID uint64, rollout *catalog.ReleaseRollout) error {
	if _, err := tx.ExecContext(ctx, deleteReleaseRolloutsSQL, releaseID); err != nil {
		return fmt.Errorf("adapter: 清理旧灰度规则失败: %w", err)
	}
	if rollout == nil {
		return nil
	}
	scopeType := rollout.Strategy.DBScopeType()
	if scopeType == "" {
		// 域层已保证策略合法；走到这里说明适配器被绕过，直接拒绝而不是
		// 兜底成 all（兜底会让「灰度 5%」变成全量）。
		return fmt.Errorf("adapter: 灰度策略 %q 无法映射到落库 scope_type", string(rollout.Strategy))
	}
	var scopeValue any
	switch rollout.Strategy {
	case catalog.RolloutWhitelist:
		raw, err := json.Marshal(rollout.WhitelistUserIDs)
		if err != nil {
			return fmt.Errorf("adapter: 序列化灰度白名单失败: %w", err)
		}
		scopeValue = raw
	default:
		// all / percentage 不需要名单：`scope_value` 留 NULL。
		scopeValue = nil
	}
	if _, err := tx.ExecContext(ctx, insertReleaseRolloutSQL,
		releaseID, scopeType, scopeValue, rollout.Percentage); err != nil {
		return fmt.Errorf("adapter: 写入灰度规则失败: %w", err)
	}
	return nil
}

// releaseEventInput 是写发布事件所需的全部字段。
type releaseEventInput struct {
	releaseID uint64
	productID uint64
	event     string
	actorID   uint64
	before    map[string]any
	after     map[string]any
	reason    string
	at        time.Time
}

// insertReleaseEvent 追加一条发布事件（append-only）。
//
// checksum 覆盖 before/after 的完整载荷：事件账本是「这次发布到底做了什么」
// 的唯一举证材料，校验和让「事后有人改了 before_json」可被发现。
// 取不到操作人昵称不阻断操作（账本用空名 + ID 仍可追溯）。
func insertReleaseEvent(ctx context.Context, tx *sql.Tx, in releaseEventInput) error {
	actorName, nameErr := adminDisplayName(ctx, tx, in.actorID)
	if nameErr != nil {
		return nameErr
	}
	beforeRaw, err := marshalOptionalJSON(in.before)
	if err != nil {
		return err
	}
	afterRaw, err := marshalOptionalJSON(in.after)
	if err != nil {
		return err
	}
	checksum := releaseEventChecksum(in.releaseID, in.productID, in.event, in.actorID,
		beforeRaw, afterRaw, in.reason)
	traceID := catalogReleaseTraceID(ctx)
	if _, err := tx.ExecContext(ctx, insertReleaseEventSQL,
		in.releaseID, in.productID, in.event, nullActorID(in.actorID), actorName,
		beforeRaw, afterRaw, checksum, truncateRunes(in.reason, releaseEventReasonMaxLen),
		traceID, in.at); err != nil {
		return fmt.Errorf("adapter: 写入发布事件失败: %w", err)
	}
	return nil
}

// releaseEventReasonMaxLen 是 `marketing_release_events.reason VARCHAR(255)` 的列宽。
const releaseEventReasonMaxLen = 255

// releaseEventActorNameMaxLen 是 `marketing_release_events.actor_name VARCHAR(100)`
// 的列宽。管理员昵称列只有 50，理论上不会超；常量仍显式声明，防止将来
// 有人把更大的字段（如邮箱）塞进来时溢出成 1406。
const releaseEventActorNameMaxLen = 100

// catalogReleaseTraceID 取当前请求的 request_id 作为事件账本的 trace_id。
//
// 复用 `errs.RequestIDFromContext`：它读的是 `httpx.RequestID` 中间件注入的
// 同一个值，因此发布事件与访问日志、problem+json 的 request_id 能对上。
// 后台任务（无 HTTP 上下文）返回空串——账本的 trace_id 列有 DEFAULT ”，
// 空串合法。
//
// **必须按列宽截断**：`trace_id VARCHAR(64)`，而 `httpx.RequestID` 接受客户端
// 传入的最长 128 字符 request_id。不截断会让一次超长 request_id 的发布请求
// 在写事件时以 1406 失败——而且是整个事务回滚，表现为「发布偶尔失败」。
func catalogReleaseTraceID(ctx context.Context) string {
	const traceIDMaxLen = 64
	id := errs.RequestIDFromContext(ctx)
	if len(id) > traceIDMaxLen {
		return id[:traceIDMaxLen]
	}
	return id
}

// adminDisplayName 读取管理员昵称（空则退化为账号名）。
//
// 查不到（管理员被物理删除）返回空串而不是错误：事件账本仍要记下这次操作，
// actor_id 已足够追溯。错误只来自 SQL 故障。
func adminDisplayName(ctx context.Context, tx *sql.Tx, actorID uint64) (string, error) {
	if actorID == 0 {
		return "", nil
	}
	var (
		username string
		nickname sql.NullString
	)
	if err := tx.QueryRowContext(ctx, getAdminIdentityForReleaseEventSQL, actorID).
		Scan(&username, &nickname); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("adapter: 读取管理员 %d 的显示名失败: %w", actorID, err)
	}
	// 昵称为空串或 NULL 时退化为登录名：账本至少要能指认到「哪个账号」。
	if nickname.Valid && nickname.String != "" {
		return truncateRunes(nickname.String, releaseEventActorNameMaxLen), nil
	}
	return truncateRunes(username, releaseEventActorNameMaxLen), nil
}

// releaseEventChecksum 计算事件载荷的 sha256。
//
// 口径与旧实现 `ReleaseEvent::record` 一致：对「参与举证的字段」求 sha256。
// 这里用 `fmt.Sprintf` 拼接而不是 json.Marshal 一个 map：map 的遍历顺序在
// Go 里不保证，用它算校验和会让同一条事件在两次计算间得到不同结果。
func releaseEventChecksum(releaseID, productID uint64, event string, actorID uint64,
	before, after json.RawMessage, reason string) string {
	h := sha256.New()
	fmt.Fprintf(h, "release=%d|product=%d|event=%s|actor=%d|before=%s|after=%s|reason=%s",
		releaseID, productID, event, actorID, string(before), string(after), reason)
	return hex.EncodeToString(h.Sum(nil))
}

// marshalOptionalJSON 把可空 map 序列化成 JSON（nil → NULL）。
func marshalOptionalJSON(m map[string]any) (json.RawMessage, error) {
	if len(m) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("adapter: 序列化发布事件载荷失败: %w", err)
	}
	return raw, nil
}

// ─────────────────────────────────────────────────────────────
// 读回
// ─────────────────────────────────────────────────────────────

// releaseRow 是发布包一行的内部表示（含不便直接暴露给域层的列）。
type releaseRow struct {
	id           uint64
	productID    uint64
	version      uint32
	manifestJSON []byte
	checksum     string
	status       string
	requestedBy  sql.NullInt64
	approvedBy   sql.NullInt64
	publishedAt  sql.NullTime
	supersededBy sql.NullInt64
	reason       string
	createdAt    sql.NullTime
}

// scanReleaseRow 按 releaseColumns 的列序扫描一行。
//
// 发布/回滚的行锁读与回读共用它：两次实现同一列序必然漂移，
// 而漂移的表现是「字段被读进邻居」这类静默错乱。
func scanReleaseRow(s interface{ Scan(dest ...any) error }) (*releaseRow, error) {
	var (
		row             releaseRow
		publishAt       sql.NullTime
		updatedAt       sql.NullTime
		requestedByScan sql.NullInt64
		approvedByScan  sql.NullInt64
	)
	if err := s.Scan(&row.id, &row.productID, &row.version, &row.manifestJSON, &row.checksum,
		&row.status, &requestedByScan, &approvedByScan, &publishAt, &row.publishedAt,
		&row.supersededBy, &row.reason, &row.createdAt, &updatedAt); err != nil {
		return nil, err
	}
	row.requestedBy = requestedByScan
	row.approvedBy = approvedByScan
	return &row, nil
}

// lockRelease 在事务内行锁读一个发布包。
func lockRelease(ctx context.Context, tx *sql.Tx, releaseID uint64) (*releaseRow, error) {
	row, err := scanReleaseRow(tx.QueryRowContext(ctx, lockProductReleaseByIDSQL, releaseID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, catalog.ErrReleaseRecordNotFound
		}
		return nil, fmt.Errorf("adapter: 锁定发布包 %d 失败: %w", releaseID, err)
	}
	return row, nil
}

// getRelease 在事务外回读完整行并映射成域视图。
func (r *CatalogReleaseWriteRepo) getRelease(ctx context.Context, releaseID uint64) (*catalog.ProductReleaseSummary, error) {
	row, err := scanReleaseRow(r.db.QueryRowContext(ctx, getProductReleaseByIDSQL, releaseID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, catalog.ErrReleaseRecordNotFound
		}
		return nil, fmt.Errorf("adapter: 回读发布包 %d 失败: %w", releaseID, err)
	}
	status, err := catalog.ProductReleaseStatusFromDB(row.status)
	if err != nil {
		return nil, fmt.Errorf("adapter: 发布包 %d: %w", releaseID, err)
	}
	summary := &catalog.ProductReleaseSummary{
		ID:          row.id,
		ProductID:   row.productID,
		Version:     row.version,
		Status:      status,
		Snapshot:    row.manifestJSON,
		PublishedAt: adminNullTime(row.publishedAt),
		CreatedAt:   adminNullTime(row.createdAt),
		Reason:      row.reason,
		Checksum:    row.checksum,
	}
	// 与 ListAdminReleases 同一口径：`approved_by` 非空即视为已进入审批链。
	if row.approvedBy.Valid && row.approvedBy.Int64 > 0 {
		summary.ApprovalID = safePositiveToUint64(row.approvedBy.Int64)
	}
	return summary, nil
}

// nextReleaseVersion 取商品的下一个发布包版本号。
//
// 必须在持有商品行锁之后调用（见 CreateDraft 的步骤 1）。
// 超出 uint32 说明数据被绕过写入过：直接拒绝而不是截断——截断会让新版本号
// 与历史版本撞 uk_product_version，或更糟，静默回绕成一个旧版本号。
func nextReleaseVersion(ctx context.Context, tx *sql.Tx, productID uint64) (uint32, error) {
	var maxVersion int64
	if err := tx.QueryRowContext(ctx, nextProductReleaseVersionSQL, productID).Scan(&maxVersion); err != nil {
		return 0, fmt.Errorf("adapter: 读取商品 %d 的发布包版本号失败: %w", productID, err)
	}
	if maxVersion < 0 || maxVersion >= math.MaxUint32 {
		return 0, fmt.Errorf("adapter: 商品 %d 的发布包版本号异常（%d），数据需人工核查",
			productID, maxVersion)
	}
	return uint32(maxVersion) + 1, nil
}

// ─────────────────────────────────────────────────────────────
// 事务与辅助
// ─────────────────────────────────────────────────────────────

// runInTx 在一个事务内执行 fn。
//
// 提交/回滚策略与 `CatalogWriteRepo.runInTx` 完全一致：fn 出错 → 回滚
// （回滚失败并入错误）；提交失败 → 直接返回；提交后再 Rollback 清理
// （ErrTxDone 属正常）。
func (r *CatalogReleaseWriteRepo) runInTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adapter: 开启 catalog 发布包写事务失败: %w", err)
	}
	fnErr := fn(tx)
	if fnErr != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return errors.Join(fnErr, fmt.Errorf("adapter: 回滚 catalog 发布包写事务失败: %w", rbErr))
		}
		return fnErr
	}
	if cerr := tx.Commit(); cerr != nil {
		return fmt.Errorf("adapter: 提交 catalog 发布包写事务失败: %w", cerr)
	}
	return nil
}

// translateReleaseWriteError 把 MySQL 具体错误翻译成域哨兵，其余原样包装。
//
//   - 1062：撞 `uk_product_version(product_id, version)`——并发创建时行锁理论上
//     应已串行化，走到这里说明锁被绕过或存在跨连接写入，翻译成域哨兵让上层
//     给出 409 而不是 500；
//   - 1452：发布包外键指向不存在的商品——理论上 CreateDraft 已先锁读校验，
//     并发删除商品会走到这里，翻译成商品不存在。
func translateReleaseWriteError(err error, action string) error {
	var myErr *mysql.MySQLError
	if errors.As(err, &myErr) {
		switch myErr.Number {
		case 1062:
			return fmt.Errorf("%w: %s时撞唯一键（%s）", catalog.ErrReleaseVersionConflict,
				action, myErr.Message)
		case 1452:
			return catalog.ErrProductNotFound
		}
	}
	return fmt.Errorf("adapter: %s失败: %w", action, err)
}

// nullActorID 把 0 转成 SQL NULL（账本里 0 的含义是「系统发起」，不可混用）。
func nullActorID(id uint64) sql.NullInt64 {
	if id == 0 {
		return sql.NullInt64{}
	}
	if id > math.MaxInt64 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(id), Valid: true}
}

// nullU64 把可空 ID 转成对外可序列化的值（NULL → nil）。
func nullU64(v sql.NullInt64) any {
	if !v.Valid || v.Int64 <= 0 {
		return nil
	}
	return uint64(v.Int64)
}

// ─────────────────────────────────────────────────────────────
// SQL（与 db/queries/catalog/release_write.sql 逐字等价）
// ─────────────────────────────────────────────────────────────

const lockProductForReleaseSQL = `
SELECT id, deleted_at, active_release_id
FROM catalog_products
WHERE id = ?
FOR UPDATE`

const nextProductReleaseVersionSQL = `
SELECT CAST(COALESCE(MAX(version), 0) AS SIGNED) AS max_version
FROM catalog_product_releases
WHERE product_id = ?`

const insertDraftProductReleaseSQL = `
INSERT INTO catalog_product_releases (
  product_id, version, manifest_json, checksum, status,
  requested_by, approved_by, published_at, reason
) VALUES (?, ?, ?, ?, 'draft', ?, NULL, NULL, ?)`

// releaseWriteColumns 是发布包行读的列集；scanReleaseRow 的扫描顺序必须与它一一对应。
//
// 与 `catalog_admin_extra.go` 的 `releaseColumns` **逐字相同**但不同名：那个服务于
// 列表分页查询，这个服务于写路径的行锁读与回读。合并成一个常量会让「列表想看
// 哪些列」与「写路径需要哪些列」被迫一致，而两者本就可能分化。
const releaseWriteColumns = `id, product_id, version, manifest_json, checksum, status,
       requested_by, approved_by, publish_at, published_at,
       superseded_by, reason, created_at, updated_at`

const getProductReleaseByIDSQL = `
SELECT ` + releaseWriteColumns + `
FROM catalog_product_releases
WHERE id = ?`

const lockProductReleaseByIDSQL = `
SELECT ` + releaseWriteColumns + `
FROM catalog_product_releases
WHERE id = ?
FOR UPDATE`

// markProductReleasePublishedSQL 把目标版本切为 published。
//
// `superseded_by = NULL` 是**必须**的：回滚的目标通常是一个 previously
// superseded 的版本，它的 `superseded_by` 还指着「当时替换它的那一版」。
// 回滚后这一版重新生效，若不清空，版本链里会出现「11 被 17 替代」与
// 「17 被 11 替代」并存的环——审计与「上一版是谁」的推导都会失效。
const markProductReleasePublishedSQL = `
UPDATE catalog_product_releases
SET status = 'published',
    published_at = ?,
    superseded_by = NULL,
    updated_at = CURRENT_TIMESTAMP(3)
WHERE id = ?`

const supersedeOtherPublishedReleasesSQL = `
UPDATE catalog_product_releases
SET status = 'superseded',
    superseded_by = ?,
    updated_at = CURRENT_TIMESTAMP(3)
WHERE product_id = ? AND id <> ? AND status = 'published'`

const setActiveReleaseForProductSQL = `
UPDATE catalog_products
SET active_release_id = ?
WHERE id = ?`

const recordReleaseRollbackReasonSQL = `
UPDATE catalog_product_releases
SET reason = ?,
    updated_at = CURRENT_TIMESTAMP(3)
WHERE id = ?`

const deleteReleaseRolloutsSQL = `
DELETE FROM marketing_release_rollouts WHERE release_id = ?`

const insertReleaseRolloutSQL = `
INSERT INTO marketing_release_rollouts (
  release_id, scope_type, scope_value, percentage, is_enabled
) VALUES (?, ?, ?, ?, 1)`

const insertReleaseEventSQL = `
INSERT INTO marketing_release_events (
  release_id, product_id, event, actor_id, actor_name,
  before_json, after_json, checksum, reason, trace_id, occurred_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

const getAdminIdentityForReleaseEventSQL = `
SELECT username, nickname
FROM identity_admin_users
WHERE id = ?`
