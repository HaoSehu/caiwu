// identity 域剩余表的迁移：管理员、角色、登录日志、API 密钥。
//
// # 依赖顺序
//
//	roles → admin_users → admin_user_roles → admin_login_logs
//	users（已在 users.go） → api_keys
//
// `admin_users.role_id` 与 `admin_user_roles.role_id` 引用 roles；
// `api_keys.user_id` 引用 users。Run 按传入顺序执行，调用方必须给对顺序。
package migrate

import (
	"context"
	"database/sql"
	"fmt"
)

// ── roles ─────────────────────────────────────────────────────────────

// RolesTable 迁移 `roles`（列完全同构）。
type RolesTable struct{}

// Name 返回表名。
func (RolesTable) Name() string { return "identity_roles" }

// NewCursor 返回老库最大 id。
func (RolesTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "roles")
}

const upsertRoleSQL = `
INSERT INTO identity_roles (id, name, label, permissions, created_at, updated_at)
VALUES (?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE name = VALUES(name), label = VALUES(label),
  permissions = VALUES(permissions), updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批角色。
func (RolesTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, name, label, permissions, created_at, updated_at
FROM roles WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 roles 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id               uint64
			name, label, perms string
			createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &name, &label, &perms, &createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 roles 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertRoleSQL, id, name, label, perms,
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0())))); eerr != nil {
			return maxID, count, fmt.Errorf("写入 identity_roles id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (RolesTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "roles", "identity_roles")
}

// ── admin_users ───────────────────────────────────────────────────────

// AdminUsersTable 迁移 `admin_users`。
//
// `mfa_secret` → `mfa_secret_encrypted`：两边都是 Laravel `Crypt` 信封，
// **原样搬运**（新库用同一把 APP_KEY 解密）。若旧值是明文（历史数据），
// 迁移后仍解不开——那需要单独的重加密步骤，不在这里静默转换。
type AdminUsersTable struct{}

// Name 返回表名。
func (AdminUsersTable) Name() string { return "identity_admin_users" }

// NewCursor 返回老库最大 id。
func (AdminUsersTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "admin_users")
}

const upsertAdminUserSQL = `
INSERT INTO identity_admin_users (
  id, username, password_hash, mfa_secret_encrypted, mfa_enabled_at, mfa_recovery_codes,
  role_id, nickname, email, status, last_login_at, last_login_ip, created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE
  username = VALUES(username), password_hash = VALUES(password_hash),
  mfa_secret_encrypted = VALUES(mfa_secret_encrypted), mfa_enabled_at = VALUES(mfa_enabled_at),
  mfa_recovery_codes = VALUES(mfa_recovery_codes), role_id = VALUES(role_id),
  nickname = VALUES(nickname), email = VALUES(email), status = VALUES(status),
  last_login_at = VALUES(last_login_at), last_login_ip = VALUES(last_login_ip),
  updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批管理员。
func (AdminUsersTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, username, password, mfa_secret, mfa_enabled_at, mfa_recovery_codes,
       role_id, nickname, status, last_login_at, last_login_ip, created_at, updated_at, email
FROM admin_users WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 admin_users 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id                uint64
			username, password string
			mfaSecret         sql.NullString
			mfaEnabledAt      sql.NullTime
			mfaRecovery       sql.NullString
			roleID            sql.NullInt64
			nickname          string
			status            int8
			lastLoginAt       sql.NullTime
			lastLoginIP       sql.NullString
			createdAt, updatedAt sql.NullTime
			email             sql.NullString
		)
		if serr := rows.Scan(&id, &username, &password, &mfaSecret, &mfaEnabledAt,
			&mfaRecovery, &roleID, &nickname, &status, &lastLoginAt, &lastLoginIP,
			&createdAt, &updatedAt, &email); serr != nil {
			return maxID, count, fmt.Errorf("扫描 admin_users 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertAdminUserSQL,
			id, username, password, nullStr(mfaSecret), nullTime(mfaEnabledAt),
			nullStr(mfaRecovery), nullInt(roleID), nickname, nullStr(email), status,
			nullTime(lastLoginAt), nullStr(lastLoginIP),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 identity_admin_users id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (AdminUsersTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "admin_users", "identity_admin_users")
}

// ── admin_user_roles ──────────────────────────────────────────────────

// AdminUserRolesTable 迁移 `admin_user_roles`（列完全同构）。
type AdminUserRolesTable struct{}

// Name 返回表名。
func (AdminUserRolesTable) Name() string { return "identity_admin_user_roles" }

// NewCursor 返回老库最大 id。
func (AdminUserRolesTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "admin_user_roles")
}

const upsertAdminUserRoleSQL = `
INSERT INTO identity_admin_user_roles (id, admin_user_id, role_id)
VALUES (?,?,?)
ON DUPLICATE KEY UPDATE admin_user_id = VALUES(admin_user_id), role_id = VALUES(role_id)`

// MigrateBatch 迁移一批关联行。
func (AdminUserRolesTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, admin_user_id, role_id FROM admin_user_roles WHERE id > ? ORDER BY id ASC LIMIT ?`,
		afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 admin_user_roles 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var id, adminUserID, roleID uint64
		if serr := rows.Scan(&id, &adminUserID, &roleID); serr != nil {
			return maxID, count, fmt.Errorf("扫描 admin_user_roles 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertAdminUserRoleSQL,
			id, adminUserID, roleID); eerr != nil {
			return maxID, count, fmt.Errorf("写入 identity_admin_user_roles id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (AdminUserRolesTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "admin_user_roles", "identity_admin_user_roles")
}

// ── admin_login_logs ──────────────────────────────────────────────────

// AdminLoginLogsTable 迁移 `admin_login_logs`（列完全同构）。
type AdminLoginLogsTable struct{}

// Name 返回表名。
func (AdminLoginLogsTable) Name() string { return "identity_admin_login_logs" }

// NewCursor 返回老库最大 id。
func (AdminLoginLogsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "admin_login_logs")
}

const upsertAdminLoginLogSQL = `
INSERT INTO identity_admin_login_logs (
  id, admin_user_id, username, nickname, role_name, status, failure_reason,
  client_ip, browser, operating_system, logged_at, created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE status = VALUES(status), failure_reason = VALUES(failure_reason)`

// MigrateBatch 迁移一批登录日志。
func (AdminLoginLogsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, admin_user_id, username, nickname, role_name, status, failure_reason,
       client_ip, browser, operating_system, logged_at, created_at, updated_at
FROM admin_login_logs WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 admin_login_logs 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id                uint64
			adminUserID       sql.NullInt64
			username, nickname string
			roleName          sql.NullString
			status            int8
			failureReason     sql.NullString
			clientIP          sql.NullString
			browser           sql.NullString
			os                sql.NullString
			loggedAt          sql.NullTime
			createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &adminUserID, &username, &nickname, &roleName, &status,
			&failureReason, &clientIP, &browser, &os, &loggedAt, &createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 admin_login_logs 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertAdminLoginLogSQL,
			id, nullInt(adminUserID), username, nickname, nullStr(roleName), status,
			nullStr(failureReason), nullStr(clientIP), nullStr(browser), nullStr(os),
			nullTime(loggedAt),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 identity_admin_login_logs id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (AdminLoginLogsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "admin_login_logs", "identity_admin_login_logs")
}

// ── api_keys ──────────────────────────────────────────────────────────

// APIKeysTable 迁移 `api_keys`（列完全同构，含密文原样搬运）。
type APIKeysTable struct{}

// Name 返回表名。
func (APIKeysTable) Name() string { return "identity_api_keys" }

// NewCursor 返回老库最大 id。
func (APIKeysTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "api_keys")
}

const upsertAPIKeySQL = `
INSERT INTO identity_api_keys (
  id, user_id, name, api_id, secret_ciphertext, secret_hint, scopes, allowed_ips,
  rate_limit_per_minute, expires_at, last_used_at, last_used_ip, disabled_at,
  created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE
  name = VALUES(name), secret_ciphertext = VALUES(secret_ciphertext),
  secret_hint = VALUES(secret_hint), scopes = VALUES(scopes),
  allowed_ips = VALUES(allowed_ips), rate_limit_per_minute = VALUES(rate_limit_per_minute),
  expires_at = VALUES(expires_at), disabled_at = VALUES(disabled_at),
  updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批密钥。
func (APIKeysTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, user_id, name, api_id, secret_ciphertext, secret_hint, scopes, allowed_ips,
       rate_limit_per_minute, expires_at, last_used_at, last_used_ip, disabled_at,
       created_at, updated_at
FROM api_keys WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 api_keys 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id, userID       uint64
			name, apiID      string
			ciphertext, hint string
			scopes           string
			allowedIPs       sql.NullString
			rateLimit        uint16
			expiresAt, lastUsedAt sql.NullTime
			lastUsedIP       sql.NullString
			disabledAt       sql.NullTime
			createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &userID, &name, &apiID, &ciphertext, &hint, &scopes,
			&allowedIPs, &rateLimit, &expiresAt, &lastUsedAt, &lastUsedIP, &disabledAt,
			&createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 api_keys 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertAPIKeySQL,
			id, userID, name, apiID, ciphertext, hint, scopes, nullStr(allowedIPs),
			rateLimit, nullTime(expiresAt), nullTime(lastUsedAt), nullStr(lastUsedIP),
			nullTime(disabledAt),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 identity_api_keys id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (APIKeysTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "api_keys", "identity_api_keys")
}
