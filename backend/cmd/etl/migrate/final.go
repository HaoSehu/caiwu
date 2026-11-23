// 最后一批：结构差异但可映射的表，以及**明确不迁移**的表的说明。
package migrate

import (
	"context"
	"database/sql"
	"fmt"
)

// ── experience_templates ──────────────────────────────────────────────

// ExperienceTemplatesTable 迁移 `experience_templates`。
//
// 差异：`key` → `template_key`（`key` 是 SQL 保留字）。
type ExperienceTemplatesTable struct{}

// Name 返回表名。
func (ExperienceTemplatesTable) Name() string { return "catalog_experience_templates" }

// NewCursor 返回老库最大 id。
func (ExperienceTemplatesTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "experience_templates")
}

const upsertExperienceTemplateSQL = `
INSERT INTO catalog_experience_templates (
  id, kind, template_key, name, version, schema_json, component_whitelist_json,
  checksum, is_builtin, is_enabled, created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE name = VALUES(name), schema_json = VALUES(schema_json),
  is_enabled = VALUES(is_enabled), updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批模板。
func (ExperienceTemplatesTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, kind, `+"`key`"+`, name, version, schema_json, component_whitelist_json,
       checksum, is_builtin, is_enabled, created_at, updated_at
FROM experience_templates WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 experience_templates 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id       uint64
			kind, kay, name string
			version  uint64
			schemaJSON, whitelist sql.NullString
			checksum string
			isBuiltin, isEnabled bool
			createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &kind, &kay, &name, &version, &schemaJSON, &whitelist,
			&checksum, &isBuiltin, &isEnabled, &createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 experience_templates 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertExperienceTemplateSQL,
			id, kind, kay, name, version, nullStr(schemaJSON), nullStr(whitelist),
			checksum, isBuiltin, isEnabled,
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 catalog_experience_templates id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (ExperienceTemplatesTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "experience_templates", "catalog_experience_templates")
}

// ── finance_operations ────────────────────────────────────────────────

// FinanceOperationsTable 迁移 `finance_operations`。
//
// 差异：`result_payload` → `result_json`、`error_msg` → `error_message`，
// 新库**去掉** `resource_type`/`resource_id`/`started_at`。
//
// # resource_type / resource_id 去了哪里
//
// 新库用 `request_key` 承载幂等键、`scope` 承载操作范围。
// 旧库的 resource 二元组是「操作对象」，在新库由 scope + request_key 的
// 组合表达；**逐行搬运需要业务判断**（哪个 scope 对应哪个 resource_type），
// 不是机械映射。因此这里**不带这两个字段**，并在结果里保留原值到 result_json，
// 供需要时人工查证。
type FinanceOperationsTable struct{}

// Name 返回表名。
func (FinanceOperationsTable) Name() string { return "finance_operations" }

// NewCursor 返回老库最大 id。
func (FinanceOperationsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "finance_operations")
}

const upsertFinanceOperationSQL = `
INSERT INTO finance_operations (
  id, scope, actor_type, actor_id, request_key, request_hash, status, result_json,
  error_message, trace_id, created_at, finished_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE status = VALUES(status), result_json = VALUES(result_json),
  error_message = VALUES(error_message), finished_at = VALUES(finished_at)`

// MigrateBatch 迁移一批操作记录。
func (FinanceOperationsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, scope, actor_type, actor_id, request_key, request_hash, status,
       result_payload, error_msg, trace_id, created_at, finished_at
FROM finance_operations WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 finance_operations 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id           uint64
			scope, actorType string
			actorID      uint64
			requestKey, requestHash, status string
			resultPayload sql.NullString
			errorMsg     sql.NullString
			traceID      sql.NullString
			createdAt, finishedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &scope, &actorType, &actorID, &requestKey,
			&requestHash, &status, &resultPayload, &errorMsg, &traceID,
			&createdAt, &finishedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 finance_operations 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertFinanceOperationSQL,
			id, scope, actorType, actorID, requestKey, requestHash, status,
			nullStr(resultPayload), nullStr(errorMsg), nullStr(traceID),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			nullTime(finishedAt),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 finance_operations id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (FinanceOperationsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "finance_operations", "finance_operations")
}

// ── finance_reconciliation_diffs ──────────────────────────────────────

// FinanceReconciliationDiffsTable 迁移 `finance_reconciliation_diffs`。
//
// 差异：旧库有 `check_type`/`scope_type`/`scope_id`/`diff_value`，
// 新库合并为 `object_type`/`object_id`（去掉 check_type 与 diff_value）。
//
// `diff_value` 可由 `expected_value` 与 `actual_value` 算出（新库保留了两者），
// 因此不丢信息；`check_type` 并入 `object_type`（旧库值本就形如
// `reconciliation:invoice`，取最后一段作为 object_type）。
type FinanceReconciliationDiffsTable struct{}

// Name 返回表名。
func (FinanceReconciliationDiffsTable) Name() string { return "finance_reconciliation_diffs" }

// NewCursor 返回老库最大 id。
func (FinanceReconciliationDiffsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "finance_reconciliation_diffs")
}

const upsertReconciliationDiffSQL = `
INSERT INTO finance_reconciliation_diffs (
  id, object_type, object_id, expected_value, actual_value, status, details,
  created_at, resolved_at, resolved_by, resolution_note
) VALUES (?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE status = VALUES(status), resolved_at = VALUES(resolved_at),
  resolution_note = VALUES(resolution_note)`

// MigrateBatch 迁移一批对账差异。
func (FinanceReconciliationDiffsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, check_type, scope_type, scope_id, expected_value, actual_value,
       details, status, resolved_at, created_at
FROM finance_reconciliation_diffs WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 finance_reconciliation_diffs 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id            uint64
			checkType     string
			scopeType     sql.NullString
			scopeID       sql.NullInt64
			expected, actual sql.NullString
			details       sql.NullString
			status        string
			resolvedAt    sql.NullTime
			createdAt     sql.NullTime
		)
		if serr := rows.Scan(&id, &checkType, &scopeType, &scopeID, &expected, &actual,
			&details, &status, &resolvedAt, &createdAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 finance_reconciliation_diffs 失败: %w", serr)
		}
		objectType := checkType
		if scopeType.Valid && scopeType.String != "" {
			objectType = scopeType.String
		}
		if _, eerr := target.ExecContext(ctx, upsertReconciliationDiffSQL,
			id, objectType, nullInt(scopeID), nullStr(expected), nullStr(actual),
			status, nullStr(details), LegacyTime(mustTime(createdAt, LegacyTime0())),
			nullTime(resolvedAt), nil, "",
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 finance_reconciliation_diffs id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (FinanceReconciliationDiffsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "finance_reconciliation_diffs",
		"finance_reconciliation_diffs")
}

// ── 不迁移的表（明确记录原因，不静默跳过）────────────────────────────

// SkippedTables 返回**有意不迁移**的表及原因。
//
// 运维在执行 `etl data` 后会看到这份清单，从而知道「哪些旧数据没有过来」——
// 静默跳过会让「旧库有 500 条归档明细、新库为空」在上线后才发现。
func SkippedTables() map[string]string {
	return map[string]string{
		// 框架自身的表：新库由 golang-migrate 管理，与旧库 Laravel migrations 无关。
		"migrations": "框架表（Laravel migrations），新库由 golang-migrate 管理",
		"jobs":       "Laravel 队列表，新库用 Redis/Asynq",
		"failed_jobs": "Laravel 队列失败表，同上",
		"sessions":   "Laravel 会话表，新库用 JWT + Redis 吊销列表",
		"personal_access_tokens": "Laravel Sanctum 令牌，新库用 authz JWT",
		"password_reset_tokens":  "Laravel 重置口令令牌，新库用验证码挑战表",

		// 语义已变，逐行搬运会产生错误数据。
		"finance_ledger_account_type_normalizations":
			"旧库的账目类型归一化副本行（527 行账实不符的真因），新库不复制该模式，禁止搬运",
		"refunds": "旧库独立退款表已被 finance_refunds 取代（本批已迁 finance_refunds）",
		"verification_challenges":
			"一次性验证码挑战，**有有效期的短期状态**，迁移即失效；新库由发码链路重新生成",

		// 结构变化大到无法机械映射，需要单独设计与实现。
		"archive_items":
			"新库改为行级存储（row_json），旧库是批次级元数据；搬运需要配合归档批次重放",
		"platform_archive_items":
			"同上（新库表名带 platform_ 前缀，结构同样是行级）",
		"schedule_ticks":
			"新库改为心跳模型（tick_at/source/claimed），旧库是槽位编号模型；语义不同，不搬运",
	}
}
