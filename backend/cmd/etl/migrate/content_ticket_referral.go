// content / ticket / referral 三域的表迁移。
//
// # 同构度
//
//   - `content_articles` / `content_categories` / `tickets` / `ticket_replies`：
//     **列完全同构**，只做时间与 NULL 归一。
//   - `referral_rewards`：金额改名 + **费率口径变更**（见下）。
//   - `referral_withdrawals` / `referral_account_logs`：金额改名。
//
// # 费率口径（000021 注释已定）
//
// 旧 `reward_rate DECIMAL(5,2)` 是**百分数**（0-100），新 `reward_rate_bps`
// 是**基点**（1 bps = 0.01%，10000 = 100%）：`bps = ROUND(old.reward_rate * 100)`
// （12.50 → 1250）。**不能用 ParseDecimalCents**——那是「元→分」（×100），
// 恰好数值相同但语义不同，用错函数会让后人以为费率是金额。
package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// ── content_articles ──────────────────────────────────────────────────

// ContentArticlesTable 迁移 `content_articles`（列完全同构）。
type ContentArticlesTable struct{}

// Name 返回表名。
func (ContentArticlesTable) Name() string { return "content_articles" }

// NewCursor 返回老库最大 id。
func (ContentArticlesTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "content_articles")
}

const upsertContentArticleSQL = `
INSERT INTO content_articles (
  id, content_type, category_id, title, slug, summary, excerpt, content, category_name,
  keywords, cover_image, status, is_pinned, is_recommended, sort_order, view_count,
  require_reread_at, publish_at, last_published_at, created_by, updated_by, operator,
  remark, trace_id, created_at, updated_at, deleted_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE
  title = VALUES(title), content = VALUES(content), status = VALUES(status),
  view_count = VALUES(view_count), deleted_at = VALUES(deleted_at),
  updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批文章。
func (ContentArticlesTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, content_type, category_id, title, slug, summary, excerpt, content, category_name,
       keywords, cover_image, status, is_pinned, is_recommended, sort_order, view_count,
       require_reread_at, publish_at, last_published_at, created_by, updated_by, operator,
       remark, trace_id, created_at, updated_at, deleted_at
FROM content_articles WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 content_articles 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id, contentType  uint64
			categoryID       sql.NullInt64
			title, slug      string
			summary, excerpt, content, categoryName, keywords, coverImage sql.NullString
			status           int8
			isPinned, isRecommended bool
			sortOrder, viewCount sql.NullInt64
			requireRereadAt, publishAt, lastPublishedAt sql.NullTime
			createdBy, updatedBy sql.NullInt64
			operator, remark, traceID sql.NullString
			createdAt, updatedAt, deletedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &contentType, &categoryID, &title, &slug, &summary,
			&excerpt, &content, &categoryName, &keywords, &coverImage, &status, &isPinned,
			&isRecommended, &sortOrder, &viewCount, &requireRereadAt, &publishAt,
			&lastPublishedAt, &createdBy, &updatedBy, &operator, &remark, &traceID,
			&createdAt, &updatedAt, &deletedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 content_articles 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertContentArticleSQL,
			id, contentType, nullInt(categoryID), title, slug, nullStr(summary),
			nullStr(excerpt), nullStr(content), nullStr(categoryName), nullStr(keywords),
			nullStr(coverImage), status, isPinned, isRecommended, nullInt(sortOrder),
			nullInt(viewCount), nullTime(requireRereadAt), nullTime(publishAt),
			nullTime(lastPublishedAt), nullInt(createdBy), nullInt(updatedBy),
			nullStr(operator), nullStr(remark), nullStr(traceID),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
			nullTime(deletedAt),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 content_articles id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (ContentArticlesTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "content_articles", "content_articles")
}

// ── content_categories ────────────────────────────────────────────────

// ContentCategoriesTable 迁移 `content_categories`（列完全同构）。
type ContentCategoriesTable struct{}

// Name 返回表名。
func (ContentCategoriesTable) Name() string { return "content_categories" }

// NewCursor 返回老库最大 id。
func (ContentCategoriesTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "content_categories")
}

const upsertContentCategorySQL = `
INSERT INTO content_categories (
  id, content_type, name, slug, description, status, sort_order, created_by, updated_by,
  created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE name = VALUES(name), slug = VALUES(slug),
  status = VALUES(status), sort_order = VALUES(sort_order), updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批分类。
func (ContentCategoriesTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, content_type, name, slug, description, status, sort_order, created_by,
       updated_by, created_at, updated_at
FROM content_categories WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 content_categories 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id, contentType uint64
			name, slug       string
			description      sql.NullString
			status           int8
			sortOrder        sql.NullInt64
			createdBy, updatedBy sql.NullInt64
			createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &contentType, &name, &slug, &description, &status,
			&sortOrder, &createdBy, &updatedBy, &createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 content_categories 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertContentCategorySQL,
			id, contentType, name, slug, nullStr(description), status, nullInt(sortOrder),
			nullInt(createdBy), nullInt(updatedBy),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 content_categories id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (ContentCategoriesTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "content_categories", "content_categories")
}

// ── tickets ───────────────────────────────────────────────────────────

// TicketsTable 迁移 `tickets`（列完全同构）。
type TicketsTable struct{}

// Name 返回表名。
func (TicketsTable) Name() string { return "tickets" }

// NewCursor 返回老库最大 id。
func (TicketsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "tickets")
}

const upsertTicketSQL = `
INSERT INTO tickets (
  id, user_id, department, subject, priority, status, service_id, assignee_id,
  created_at, updated_at, close_reason
) VALUES (?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE status = VALUES(status), assignee_id = VALUES(assignee_id),
  close_reason = VALUES(close_reason), updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批工单。
func (TicketsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, user_id, department, subject, priority, status, service_id, assignee_id,
       created_at, updated_at, close_reason
FROM tickets WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 tickets 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id, userID uint64
			department, subject, priority, status string
			serviceID, assigneeID sql.NullInt64
			createdAt, updatedAt sql.NullTime
			closeReason sql.NullString
		)
		if serr := rows.Scan(&id, &userID, &department, &subject, &priority, &status,
			&serviceID, &assigneeID, &createdAt, &updatedAt, &closeReason); serr != nil {
			return maxID, count, fmt.Errorf("扫描 tickets 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertTicketSQL,
			id, userID, department, subject, priority, status, nullInt(serviceID),
			nullInt(assigneeID), LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
			nullStr(closeReason),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 tickets id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (TicketsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "tickets", "tickets")
}

// ── ticket_replies ────────────────────────────────────────────────────

// TicketRepliesTable 迁移 `ticket_replies`（列完全同构）。
type TicketRepliesTable struct{}

// Name 返回表名。
func (TicketRepliesTable) Name() string { return "ticket_replies" }

// NewCursor 返回老库最大 id。
func (TicketRepliesTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "ticket_replies")
}

const upsertTicketReplySQL = `
INSERT INTO ticket_replies (
  id, ticket_id, user_id, content, is_staff, attachments, quote_reply_id, recalled_at, created_at
) VALUES (?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE content = VALUES(content), recalled_at = VALUES(recalled_at)`

// MigrateBatch 迁移一批回复。
func (TicketRepliesTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, ticket_id, user_id, content, is_staff, attachments, quote_reply_id, recalled_at, created_at
FROM ticket_replies WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 ticket_replies 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id, ticketID, userID uint64
			content              string
			isStaff              bool
			attachments          sql.NullString
			quoteReplyID         sql.NullInt64
			recalledAt           sql.NullTime
			createdAt            sql.NullTime
		)
		if serr := rows.Scan(&id, &ticketID, &userID, &content, &isStaff, &attachments,
			&quoteReplyID, &recalledAt, &createdAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 ticket_replies 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertTicketReplySQL,
			id, ticketID, userID, content, isStaff, nullStr(attachments),
			nullInt(quoteReplyID), nullTime(recalledAt),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 ticket_replies id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (TicketRepliesTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "ticket_replies", "ticket_replies")
}

// ── referral_rewards ──────────────────────────────────────────────────

// ReferralRewardsTable 迁移 `referral_rewards`。
//
// 金额列改名 + **费率口径从百分数改为基点**（见文件头）。
type ReferralRewardsTable struct{}

// Name 返回表名。
func (ReferralRewardsTable) Name() string { return "referral_referral_rewards" }

// NewCursor 返回老库最大 id。
func (ReferralRewardsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "referral_rewards")
}

const upsertReferralRewardSQL = `
INSERT INTO referral_referral_rewards (
  id, referrer_user_id, referred_user_id, order_id, invoice_id, product_id,
  order_amount_cents, reward_rate_bps, reward_amount_cents, available_at, released_at,
  status, operator, remark, trace_id, rewarded_at, created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE status = VALUES(status), released_at = VALUES(released_at),
  reward_amount_cents = VALUES(reward_amount_cents), updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批返利记录。
func (ReferralRewardsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, referrer_user_id, referred_user_id, order_id, invoice_id, product_id,
       order_amount, reward_rate, reward_amount, available_at, released_at, status,
       operator, remark, trace_id, rewarded_at, created_at, updated_at
FROM referral_rewards WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 referral_rewards 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id, referrerID, referredID uint64
			orderID, invoiceID, productID sql.NullInt64
			orderAmount, rewardRate, rewardAmount string
			availableAt, releasedAt sql.NullTime
			status                  string
			operator, remark, traceID sql.NullString
			rewardedAt, createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &referrerID, &referredID, &orderID, &invoiceID, &productID,
			&orderAmount, &rewardRate, &rewardAmount, &availableAt, &releasedAt, &status,
			&operator, &remark, &traceID, &rewardedAt, &createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 referral_rewards 失败: %w", serr)
		}
		orderCents, err := ParseDecimalCents(orderAmount)
		if err != nil {
			return maxID, count, fmt.Errorf("返利 %d order_amount 解析失败: %w", id, err)
		}
		rewardCents, err := ParseDecimalCents(rewardAmount)
		if err != nil {
			return maxID, count, fmt.Errorf("返利 %d reward_amount 解析失败: %w", id, err)
		}
		bps, err := percentToBps(rewardRate)
		if err != nil {
			return maxID, count, fmt.Errorf("返利 %d reward_rate 解析失败: %w", id, err)
		}
		if _, eerr := target.ExecContext(ctx, upsertReferralRewardSQL,
			id, referrerID, referredID, nullInt(orderID), nullInt(invoiceID), nullInt(productID),
			orderCents, bps, rewardCents, nullTime(availableAt), nullTime(releasedAt),
			status, nullStr(operator), nullStr(remark), nullStr(traceID),
			nullTime(rewardedAt),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 referral_referral_rewards id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账：行数 + 订单金额合计 + 奖励金额合计。
func (ReferralRewardsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	if err := compareCount(ctx, legacy, target, "referral_rewards", "referral_referral_rewards"); err != nil {
		return err
	}
	if err := compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(order_amount * 100)), 0) FROM `referral_rewards`",
		"SELECT COALESCE(SUM(order_amount_cents), 0) FROM referral_referral_rewards",
		"返利订单金额合计"); err != nil {
		return err
	}
	return compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(reward_amount * 100)), 0) FROM `referral_rewards`",
		"SELECT COALESCE(SUM(reward_amount_cents), 0) FROM referral_referral_rewards",
		"返利奖励金额合计")
}

// ── referral_withdrawals ──────────────────────────────────────────────

// ReferralWithdrawalsTable 迁移 `referral_withdrawals`。
type ReferralWithdrawalsTable struct{}

// Name 返回表名。
func (ReferralWithdrawalsTable) Name() string { return "referral_referral_withdrawals" }

// NewCursor 返回老库最大 id。
func (ReferralWithdrawalsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "referral_withdrawals")
}

const upsertReferralWithdrawalSQL = `
INSERT INTO referral_referral_withdrawals (
  id, user_id, amount_cents, method, account_name, account_no, status, payment_no,
  remark, operator, paid_at, trace_id, processed_at, created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE status = VALUES(status), paid_at = VALUES(paid_at),
  processed_at = VALUES(processed_at), payment_no = VALUES(payment_no),
  updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批提现单。
func (ReferralWithdrawalsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, user_id, amount, method, account_name, account_no, status, payment_no,
       remark, operator, paid_at, trace_id, processed_at, created_at, updated_at
FROM referral_withdrawals WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 referral_withdrawals 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id, userID  uint64
			amount      string
			method, accountName, accountNo sql.NullString
			status      string
			paymentNo   sql.NullString
			remark, operator sql.NullString
			paidAt      sql.NullTime
			traceID     sql.NullString
			processedAt, createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &userID, &amount, &method, &accountName, &accountNo,
			&status, &paymentNo, &remark, &operator, &paidAt, &traceID, &processedAt,
			&createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 referral_withdrawals 失败: %w", serr)
		}
		amountCents, err := ParseDecimalCents(amount)
		if err != nil {
			return maxID, count, fmt.Errorf("提现 %d amount 解析失败: %w", id, err)
		}
		if _, eerr := target.ExecContext(ctx, upsertReferralWithdrawalSQL,
			id, userID, amountCents, nullStr(method), nullStr(accountName), nullStr(accountNo),
			status, nullStr(paymentNo), nullStr(remark), nullStr(operator),
			nullTime(paidAt), nullStr(traceID), nullTime(processedAt),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 referral_referral_withdrawals id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账：行数 + 提现金额合计。
func (ReferralWithdrawalsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	if err := compareCount(ctx, legacy, target, "referral_withdrawals", "referral_referral_withdrawals"); err != nil {
		return err
	}
	return compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(amount * 100)), 0) FROM `referral_withdrawals`",
		"SELECT COALESCE(SUM(amount_cents), 0) FROM referral_referral_withdrawals",
		"提现金额合计")
}

// ── referral_account_logs ─────────────────────────────────────────────

// ReferralAccountLogsTable 迁移 `referral_account_logs`（五列余额改名）。
type ReferralAccountLogsTable struct{}

// Name 返回表名。
func (ReferralAccountLogsTable) Name() string { return "referral_referral_account_logs" }

// NewCursor 返回老库最大 id。
func (ReferralAccountLogsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "referral_account_logs")
}

const upsertReferralAccountLogSQL = `
INSERT INTO referral_referral_account_logs (
  id, user_id, event_type, change_cents, frozen_cents, available_cents,
  pending_withdrawal_cents, withdrawn_cents, remark, reference_id, reference_type,
  operator, trace_id, created_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE change_cents = VALUES(change_cents)`

// MigrateBatch 迁移一批账户日志。
func (ReferralAccountLogsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, user_id, event_type, change_amount, frozen_balance, available_balance,
       pending_withdrawal_balance, withdrawn_balance, remark, reference_id,
       reference_type, operator, trace_id, created_at
FROM referral_account_logs WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 referral_account_logs 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id, userID   uint64
			eventType    string
			change, frozen, available, pending, withdrawn string
			remark       sql.NullString
			referenceID  sql.NullInt64
			referenceType, operator, traceID sql.NullString
			createdAt    sql.NullTime
		)
		if serr := rows.Scan(&id, &userID, &eventType, &change, &frozen, &available,
			&pending, &withdrawn, &remark, &referenceID, &referenceType, &operator,
			&traceID, &createdAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 referral_account_logs 失败: %w", serr)
		}
		changeCents, err := ParseDecimalCents(change)
		if err != nil {
			return maxID, count, fmt.Errorf("日志 %d change_amount 解析失败: %w", id, err)
		}
		frozenCents, err := ParseDecimalCents(frozen)
		if err != nil {
			return maxID, count, fmt.Errorf("日志 %d frozen_balance 解析失败: %w", id, err)
		}
		availableCents, err := ParseDecimalCents(available)
		if err != nil {
			return maxID, count, fmt.Errorf("日志 %d available_balance 解析失败: %w", id, err)
		}
		pendingCents, err := ParseDecimalCents(pending)
		if err != nil {
			return maxID, count, fmt.Errorf("日志 %d pending_withdrawal_balance 解析失败: %w", id, err)
		}
		withdrawnCents, err := ParseDecimalCents(withdrawn)
		if err != nil {
			return maxID, count, fmt.Errorf("日志 %d withdrawn_balance 解析失败: %w", id, err)
		}
		if _, eerr := target.ExecContext(ctx, upsertReferralAccountLogSQL,
			id, userID, eventType, changeCents, frozenCents, availableCents,
			pendingCents, withdrawnCents, nullStr(remark), nullInt(referenceID),
			nullStr(referenceType), nullStr(operator), nullStr(traceID),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 referral_referral_account_logs id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账：行数 + 变动额合计。
func (ReferralAccountLogsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	if err := compareCount(ctx, legacy, target, "referral_account_logs", "referral_referral_account_logs"); err != nil {
		return err
	}
	return compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(change_amount * 100)), 0) FROM `referral_account_logs`",
		"SELECT COALESCE(SUM(change_cents), 0) FROM referral_referral_account_logs",
		"账户日志变动额合计")
}

// percentToBps 把「百分数」转成「基点」：12.50% → 1250 bps。
//
// **不复用 ParseDecimalCents**：那个函数把「元」转「分」，恰好也是 ×100，
// 但语义完全不同。用错函数会让后人以为费率是金额，也会让将来某天
// 「元的定义变化」时连带改错费率。
func percentToBps(s string) (uint32, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.EqualFold(s, "NULL") {
		return 0, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("费率不是数字: %q", s)
	}
	if f < 0 || f > 100 {
		return 0, fmt.Errorf("费率超出 0-100%%: %q", s)
	}
	return uint32(math.Round(f * 100)), nil
}
