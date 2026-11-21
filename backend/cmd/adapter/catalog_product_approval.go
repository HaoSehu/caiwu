package adapter

// catalog 域商品发布审批决策的适配器（`catalog.ProductApprovalWriter`）。
//
// # 对应端点
//
//	POST /api/v1/admin/product_approvals/{id}/approve → Decide(DecisionApprove)
//	POST /api/v1/admin/product_approvals/{id}/reject  → Decide(DecisionReject)
//
// # 事务步骤（顺序不可换）
//
//  1. 行锁审批请求（LockApprovalRequestByID）；
//  2. 校验 subject_type = 'product_release' → 否则 ErrApprovalSubjectNotRelease；
//  3. 校验 status = 'pending' → 否则 ErrApprovalAlreadyDecided；
//  4. 校验审批人 ≠ 提交人 → 否则 ErrApprovalSelfDecision；
//  5. 行锁发布包（LockProductReleaseForApproval）；
//  6. 校验发布包 status = 'reviewing' → 否则 ErrApprovalReleaseNotReviewing；
//  7. 校验发布包 checksum = 审批 payload_hash → 否则 ErrApprovalPayloadChanged；
//  8. 推进审批（DecideApprovalRequest，WHERE status='pending'）；
//  9. 推进发布包（Approve → approved / Reject → draft）；
// 10. 追加发布事件（marketing_release_events，approved / rejected）。
//
// 为什么「校验审批人」在「校验发布包」之前：自审是**纯粹的身份冲突**，
// 与发布包内容无关。先判它能让「同一个提交人想自审一个已不存在的发布包」
// 拿到「不得自审」而不是「发布包不存在」——前者是真正的拒绝理由。
//
// 为什么第 8 步还要带 `status = 'pending'`：第 1 步的行锁已保证串行，但
// 锁可以被绕过（例如运维直接连库、或将来有人把这条路径改成非事务）。
// 状态推进的 WHERE 是**幂等的最后一道闸**，affected rows 必须为 1。
//
// # 加锁顺序与发布写路径的关系
//
// 发布/回滚路径（`catalog_release_write.go`）的顺序是「发布包 → 商品」；
// 本文件是「审批 → 发布包」。两条路径的第二把锁不同，共享的只有
// 「发布包」一把：若审批先持有审批行、再等发布包，而发布路径持有发布包、
// 且需要等审批行——**后者不会发生**（发布路径从不碰审批表）。因此不成环。
//
// # 手写 SQL 与 sqlc
//
// 与 `catalog_write.go` / `catalog_release_write.go` 同一先例：本批硬约束
// 不允许执行 `sqlc generate`。SQL 在本文件内以常量形式手写，与
// `db/queries/catalog/product_approval.sql` 逐字等价（空白归一后）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/catalog"
)

// errCatalogApprovalNotReady 表示零值适配器被调用。
var errCatalogApprovalNotReady = errors.New(
	"adapter: catalog 审批决策适配器未初始化（请用 NewCatalogProductApprovalRepo 构造）")

// CatalogProductApprovalRepo 实现 `catalog.ProductApprovalWriter`。
type CatalogProductApprovalRepo struct {
	db *sql.DB
}

// NewCatalogProductApprovalRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewCatalogProductApprovalRepo(db *sql.DB) (*CatalogProductApprovalRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（CatalogProductApprovalRepo）")
	}
	return &CatalogProductApprovalRepo{db: db}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var _ catalog.ProductApprovalWriter = (*CatalogProductApprovalRepo)(nil)

// ready 报告适配器是否已构造。
func (r *CatalogProductApprovalRepo) ready() error {
	if r == nil || r.db == nil {
		return errCatalogApprovalNotReady
	}
	return nil
}

// approvalRow 是审批请求一行的内部表示。
type approvalRow struct {
	id          uint64
	subjectType string
	subjectID   uint64
	action      string
	riskLevel   string
	payloadHash string
	status      string
	requestedBy sql.NullInt64
	decidedBy   sql.NullInt64
	reason      string
	decidedAt   sql.NullTime
	createdAt   time.Time
}

// toDomain 把内部行映射成域视图。
func (row *approvalRow) toDomain() *catalog.ProductApproval {
	out := &catalog.ProductApproval{
		ID:          row.id,
		SubjectType: row.subjectType,
		SubjectID:   row.subjectID,
		Action:      row.action,
		RiskLevel:   row.riskLevel,
		PayloadHash: row.payloadHash,
		Status:      row.status,
		Reason:      row.reason,
		DecidedAt:   adminNullTime(row.decidedAt),
		CreatedAt:   row.createdAt,
	}
	out.RequestedBy = safePositiveToUint64(row.requestedBy.Int64)
	out.DecidedBy = safePositiveToUint64(row.decidedBy.Int64)
	return out
}

// scanApprovalRow 按 approvalColumns 的列序扫描一行。
//
// 行锁读与回读共用它：两次实现同一列序必然漂移，而漂移的表现是
// 「字段被读进邻居」这类静默错乱（例如把 risk_level 读成 payload_hash，
// 自审校验会因此永不命中）。
func scanApprovalRow(s interface{ Scan(dest ...any) error }) (*approvalRow, error) {
	var row approvalRow
	if err := s.Scan(&row.id, &row.subjectType, &row.subjectID, &row.action,
		&row.riskLevel, &row.payloadHash, &row.status, &row.requestedBy,
		&row.decidedBy, &row.reason, &row.decidedAt, &row.createdAt); err != nil {
		return nil, err
	}
	return &row, nil
}

// Decide 执行一次审批决策。
func (r *CatalogProductApprovalRepo) Decide(
	ctx context.Context, decision catalog.ApprovalDecision, in catalog.ApprovalDecideInput,
) (*catalog.ProductApproval, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	// 决策枚举的合法性由域层保证；这里再判一次是为了让「错误枚举落到 SQL」
	// 不可能发生——SQL 的 status 列有 CHECK 约束，写错会是一条难以定位的 500。
	releaseStatus, approve, err := decisionReleaseState(decision)
	if err != nil {
		return nil, err
	}

	err = runApprovalInTx(ctx, r.db, "catalog 审批决策", func(tx *sql.Tx) error {
		// 1. 行锁审批
		approval, lockErr := scanApprovalRow(tx.QueryRowContext(ctx, lockApprovalRequestSQL, in.ApprovalID))
		if lockErr != nil {
			if errors.Is(lockErr, sql.ErrNoRows) {
				return catalog.ErrApprovalNotFound
			}
			return fmt.Errorf("adapter: 锁定审批请求 %d 失败: %w", in.ApprovalID, lockErr)
		}

		// 2. 对象类型
		if approval.subjectType != approvalSubjectRelease {
			return catalog.ErrApprovalSubjectNotRelease
		}
		// 3. 状态
		if approval.status != approvalStatusPending {
			return catalog.ErrApprovalAlreadyDecided
		}
		// 4. 禁止自审（见文件头「与旧实现的差异」）
		if approval.requestedBy.Valid && approval.requestedBy.Int64 > 0 &&
			uint64(approval.requestedBy.Int64) == in.ActorID {
			return catalog.ErrApprovalSelfDecision
		}

		// 5. 行锁发布包
		var (
			releaseID   uint64
			productID   uint64
			releaseHash string
			releaseStat string
		)
		if scanErr := tx.QueryRowContext(ctx, lockProductReleaseForApprovalSQL, approval.subjectID).
			Scan(&releaseID, &productID, &releaseHash, &releaseStat); scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return catalog.ErrApprovalReleaseMissing
			}
			return fmt.Errorf("adapter: 锁定审批关联的发布包 %d 失败: %w", approval.subjectID, scanErr)
		}
		// 6. 发布包必须仍在待审
		if releaseStat != releaseStatusReviewing {
			return catalog.ErrApprovalReleaseNotReviewing
		}
		// 7. 内容未篡改
		if !approvalHashMatches(approval.payloadHash, releaseHash) {
			return catalog.ErrApprovalPayloadChanged
		}

		// 8. 推进审批
		now := time.Now().UTC()
		reason := catalog.TruncateApprovalReason(in.Comment)
		res, execErr := tx.ExecContext(ctx, decideApprovalRequestSQL,
			string(decision), nullActorID(in.ActorID), now, reason, approval.id)
		if execErr != nil {
			return fmt.Errorf("adapter: 推进审批 %d 状态失败: %w", approval.id, execErr)
		}
		affected, rowsErr := res.RowsAffected()
		if rowsErr != nil {
			return fmt.Errorf("adapter: 读取审批影响行数失败: %w", rowsErr)
		}
		if affected != 1 {
			// 行锁已确认 pending，走到这里说明并发写绕过了锁
			// （或另一连接已决策并提交）。仍按「已处理」对外，不是 500。
			return catalog.ErrApprovalAlreadyDecided
		}

		// 9. 推进发布包
		releaseRows, releaseErr := r.advanceRelease(ctx, tx, approve, releaseID, in.ActorID)
		if releaseErr != nil {
			return releaseErr
		}
		if releaseRows != 1 {
			// 行锁已确认 reviewing，走到这里说明状态被并发改成别的值。
			// 整个事务回滚：审批行也回到 pending，不会有「审批通过但发布包没动」。
			return catalog.ErrApprovalReleaseNotReviewing
		}

		// 10. 追加发布事件
		event := catalogReleaseEventApproved
		if !approve {
			event = catalogReleaseEventRejected
		}
		if eventErr := insertReleaseEvent(ctx, tx, releaseEventInput{
			releaseID: releaseID,
			productID: productID,
			event:     event,
			actorID:   in.ActorID,
			before:    map[string]any{"release_status": releaseStat},
			after: map[string]any{
				"release_status": releaseStatus,
				"approval_id":    approval.id,
				"decision":       string(decision),
			},
			reason: reason,
			at:     now,
		}); eventErr != nil {
			return eventErr
		}
		return nil
	})
	if err != nil {
		return nil, translateApprovalError(err, "审批决策")
	}

	// 事务外回读：决策后的审批行（含 decided_by / decided_at / reason）。
	row, err := scanApprovalRow(r.db.QueryRowContext(ctx, getApprovalRequestSQL, in.ApprovalID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, catalog.ErrApprovalNotFound
		}
		return nil, fmt.Errorf("adapter: 回读审批请求 %d 失败: %w", in.ApprovalID, err)
	}
	return row.toDomain(), nil
}

// advanceRelease 推进发布包状态并返回影响行数。
//
// 通过 → approved（记 approved_by）；驳回 → draft（**不**记 approved_by：
// 没通过审批的版本不该有审批人，写进去会让「是否已审批」的判断失效）。
func (r *CatalogProductApprovalRepo) advanceRelease(
	ctx context.Context, tx *sql.Tx, approve bool, releaseID, actorID uint64,
) (int64, error) {
	if approve {
		res, err := tx.ExecContext(ctx, approveProductReleaseSQL, nullActorID(actorID), releaseID)
		if err != nil {
			return 0, fmt.Errorf("adapter: 标记发布包 %d 为 approved 失败: %w", releaseID, err)
		}
		affected, rowsErr := res.RowsAffected()
		if rowsErr != nil {
			return 0, fmt.Errorf("adapter: 读取发布包影响行数失败: %w", rowsErr)
		}
		return affected, nil
	}
	res, err := tx.ExecContext(ctx, rejectProductReleaseSQL, releaseID)
	if err != nil {
		return 0, fmt.Errorf("adapter: 退回发布包 %d 为 draft 失败: %w", releaseID, err)
	}
	affected, rowsErr := res.RowsAffected()
	if rowsErr != nil {
		return 0, fmt.Errorf("adapter: 读取发布包影响行数失败: %w", rowsErr)
	}
	return affected, nil
}

// ── 常量与辅助 ──

const (
	// approvalSubjectRelease 是 `subject_type` 里「发布包」的取值
	// （表注释：product_release/template/product）。
	approvalSubjectRelease = "product_release"
	// approvalStatusPending 是唯一可被决策的状态。
	approvalStatusPending = "pending"
	// releaseStatusReviewing 是发布包「待审」的落库状态。
	releaseStatusReviewing = "reviewing"
	// catalogReleaseEventApproved / Rejected 是发布事件账本的 event 取值
	// （表 CHECK 白名单：submitted/approved/rejected/published/
	// rollout_changed/rolled_back/offline）。
	catalogReleaseEventApproved = "approved"
	catalogReleaseEventRejected = "rejected"
)

// decisionReleaseState 把决策枚举映射成「发布包目标状态 + 是否通过」。
//
// 未知枚举返回内部错误而不是兜底：兜底成 reject 会让一次畸形调用把发布包
// 退回草稿，而调用方看到的仍是「成功」。
func decisionReleaseState(decision catalog.ApprovalDecision) (releaseStatus string, approve bool, err error) {
	switch decision {
	case catalog.DecisionApprove:
		return "approved", true, nil
	case catalog.DecisionReject:
		return "draft", false, nil
	default:
		return "", false, fmt.Errorf("adapter: 未知的审批决策 %q（只允许 approved / rejected）",
			string(decision))
	}
}

// approvalHashMatches 比对审批记录的 payload_hash 与发布包 checksum。
//
// **空 payload_hash 视为「无法举证」而不是「匹配」**：提交审批时一定会
// 写入 checksum，空值说明这条审批是历史脏数据或由绕过的路径写入的。
// 把它当成匹配等于放行一次无法验证内容的审批。
func approvalHashMatches(payloadHash, releaseChecksum string) bool {
	if payloadHash == "" {
		return false
	}
	return payloadHash == releaseChecksum
}

// translateApprovalError 把 MySQL 具体错误与域哨兵翻译成语义化错误。
//
// 已识别的域哨兵原样返回（上层 classifyApprovalError 翻译业务码）；
// 其余包装成带动作的描述。
func translateApprovalError(err error, action string) error {
	var myErr *mysql.MySQLError
	if errors.As(err, &myErr) {
		switch myErr.Number {
		case 1452:
			// 外键指向不存在的行：并发删除审批/发布包。
			return catalog.ErrApprovalReleaseMissing
		case 1062:
			// 审批表没有唯一键，撞 1062 说明表结构被改过。
			return fmt.Errorf("adapter: %s意外撞唯一键: %s", action, myErr.Message)
		}
	}
	switch {
	case errors.Is(err, catalog.ErrApprovalNotFound),
		errors.Is(err, catalog.ErrApprovalAlreadyDecided),
		errors.Is(err, catalog.ErrApprovalSubjectNotRelease),
		errors.Is(err, catalog.ErrApprovalPayloadChanged),
		errors.Is(err, catalog.ErrApprovalSelfDecision),
		errors.Is(err, catalog.ErrApprovalReleaseMissing),
		errors.Is(err, catalog.ErrApprovalReleaseNotReviewing):
		return err
	default:
		return fmt.Errorf("adapter: %s失败: %w", action, err)
	}
}

// runInTx 在一个事务内执行 fn。
//
// 与 `CatalogReleaseWriteRepo.runInTx` 同一策略：fn 出错 → 回滚（回滚失败
// 并入错误）；提交失败 → 直接返回；提交后再 Rollback 清理（ErrTxDone 属正常）。
//
// **刻意不抽成包级自由函数复用**：`catalog_release_write.go` 已有一份同逻辑的
// 方法，抽公共实现要改那个文件；重复这 12 行比跨文件重构的风险低，
// 与 `product_approval_http.go` 里 `requireAdminActor` 的处理同一取舍。
func runApprovalInTx(ctx context.Context, db *sql.DB, action string, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adapter: 开启%s事务失败: %w", action, err)
	}
	fnErr := fn(tx)
	if fnErr != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return errors.Join(fnErr, fmt.Errorf("adapter: 回滚%s事务失败: %w", action, rbErr))
		}
		return fnErr
	}
	if cerr := tx.Commit(); cerr != nil {
		return fmt.Errorf("adapter: 提交%s事务失败: %w", action, cerr)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// SQL（与 db/queries/catalog/product_approval.sql 逐字等价）
// ─────────────────────────────────────────────────────────────

const (
	// lockApprovalRequestSQL 行锁读一条审批请求。
	//
	// 必须在事务内：锁立即释放会让并发两次决策都读到 pending，
	// 状态推进的 WHERE 只能挡住第二次写入，挡不住第二次的副作用。
	lockApprovalRequestSQL = `
SELECT id, subject_type, subject_id, action, risk_level, payload_hash, status,
       requested_by, decided_by, reason, decided_at, created_at
FROM catalog_approval_requests
WHERE id = ?
FOR UPDATE`

	// decideApprovalRequestSQL 推进审批状态。
	//
	// WHERE 带 `status = 'pending'`：调用方已持有行锁并校验过状态，
	// 这里是防锁被绕过的第二道闸；affected rows 必须为 1。
	decideApprovalRequestSQL = `
UPDATE catalog_approval_requests
SET status = ?, decided_by = ?, decided_at = ?, reason = ?
WHERE id = ? AND status = 'pending'`

	// getApprovalRequestSQL 事务外回读决策后的审批行。
	getApprovalRequestSQL = `
SELECT id, subject_type, subject_id, action, risk_level, payload_hash, status,
       requested_by, decided_by, reason, decided_at, created_at
FROM catalog_approval_requests
WHERE id = ?`

	// lockProductReleaseForApprovalSQL 行锁读审批指向的发布包。
	//
	// 只取四列：审批只校验哈希与状态，不需要把 manifest_json 搬进内存。
	lockProductReleaseForApprovalSQL = `
SELECT id, product_id, checksum, status
FROM catalog_product_releases
WHERE id = ?
FOR UPDATE`

	// approveProductReleaseSQL 审批通过：reviewing → approved。
	//
	// WHERE 带 `status = 'reviewing'`：即使锁被绕过也不会把已发布/已下线的
	// 版本改回 approved。
	approveProductReleaseSQL = `
UPDATE catalog_product_releases
SET status = 'approved', approved_by = ?
WHERE id = ? AND status = 'reviewing'`

	// rejectProductReleaseSQL 审批驳回：reviewing → draft（退回可编辑）。
	rejectProductReleaseSQL = `
UPDATE catalog_product_releases
SET status = 'draft'
WHERE id = ? AND status = 'reviewing'`
)
