-- finance 域查询
--
-- 约束（决策表 + 红线）：
--   - 金额一律 BIGINT 分（*_cents），禁止 float
--   - 资金类写操作必须行锁（FOR UPDATE）或乐观锁（version），禁止无锁更新余额
--   - 此处只放读查询与「带锁读」；写业务表的语句必须走 service 层的事务编排
--
-- 命名：`-- name: <GoMethod> :one|:many|:exec`

-- name: GetAccountByUser :one
-- 读账户余额。资金写入前用它做存在性判断，**不加锁**；
-- 需要改余额时必须改用下面的 GetAccountForUpdate。
SELECT id, user_id, currency, available_cents, frozen_cents, version, created_at, updated_at
FROM finance_accounts
WHERE user_id = ? AND currency = ?;

-- name: GetAccountForUpdate :one
-- 资金写入前的行锁读（决策表 §1.6：必须行锁 + version 双层保护）。
-- 调用方必须在同一事务内完成「读 → 校验 → 写」，否则锁无意义。
SELECT id, user_id, currency, available_cents, frozen_cents, version, created_at, updated_at
FROM finance_accounts
WHERE user_id = ? AND currency = ?
FOR UPDATE;

-- name: ListAccountsByUserIDs :many
-- 批量读账户（列表页避免 N+1）。不做分页：调用方传入的 user_id 集有限。
SELECT id, user_id, currency, available_cents, frozen_cents, version, created_at, updated_at
FROM finance_accounts
WHERE user_id IN (sqlc.slice('user_ids'))
ORDER BY user_id;

-- name: UpdateAccountWithVersion :execresult
-- 乐观锁更新余额：仅当 version 等于**期望值**时才写入，并自增 version。
--
-- 参数 sqlc.narg('expected_version') 是「调用方读到的**旧** version」；
-- 域模型里自增后是 new，所以这里传 new-1。
-- 返回受影响行数：0 表示被别人改过，调用方必须整笔重试。
UPDATE finance_accounts
SET available_cents = ?,
    frozen_cents    = ?,
    version         = version + 1
WHERE id = ? AND version = ?;

-- ---------------------------------------------------------------------------
-- 台账流水（finance_ledger_entries，append-only 只读）
-- ---------------------------------------------------------------------------

-- name: ListLedgerEntries :many
-- 流水查询（用户端按 user_id 限定；管理端可跨用户）。
--
-- **只读**：台账是 append-only（迁移文件表注释），本文件不得出现任何
-- UPDATE/DELETE 它的语句。
--
-- 过滤条件全部可空（NULL = 不过滤），由 sqlc.narg 生成 sql.NullXxx：
--   user_id                 —— 用户端由服务层强制覆盖，管理端传 NULL 表示全站
--   account_type            —— cash / referral / referral_frozen / referral_available
--   event_type              —— 冻结口径的已登记类型（写入侧白名单保证）
--   source_type / source_id —— 追溯某笔业务（如 order / invoice）
--   created_from / created_to —— 创建时间**闭区间**
--
-- 排序固定 `id DESC`：台账只追加，自增主键与创建顺序一致；按 created_at 倒序
-- 会在同一毫秒的多笔并发入账之间产生不确定顺序，翻页时出现行漂移/重复。
-- 注意 `? IS NULL OR col = ?` 会让优化器放弃索引（全表扫 + filesort）：
-- 管理端每页 ≤100 行可接受；单表增长到千万级时应拆成「带用户」「不带用户」
-- 两条查询，而不是加索引提示硬扛（与 identity.sql:ListUsers 的处理一致）。
--
-- 分页 LIMIT/OFFSET；总数由 CountLedgerEntries 单独查出，WHERE 必须与这里逐字一致。
SELECT id, entry_no, account_id, user_id, account_type, event_type,
       change_cents, balance_after_cents, currency,
       source_type, source_id, origin_type, origin_id, funding_lot_id,
       operator_type, operator_id, operator_name, remark, trace_id, created_at
FROM finance_ledger_entries
WHERE (sqlc.narg('user_id') IS NULL OR user_id = sqlc.narg('user_id'))
  AND (sqlc.narg('account_type') IS NULL OR account_type = sqlc.narg('account_type'))
  AND (sqlc.narg('event_type') IS NULL OR event_type = sqlc.narg('event_type'))
  AND (sqlc.narg('source_type') IS NULL OR source_type = sqlc.narg('source_type'))
  AND (sqlc.narg('source_id') IS NULL OR source_id = sqlc.narg('source_id'))
  AND (sqlc.narg('created_from') IS NULL OR created_at >= sqlc.narg('created_from'))
  AND (sqlc.narg('created_to') IS NULL OR created_at <= sqlc.narg('created_to'))
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: CountLedgerEntries :one
-- ListLedgerEntries 的配对数。WHERE 必须与列表**逐字一致**：两边一旦漂移，
-- 就会表现成「最后一页之后仍显示有数据」这类只能靠翻页发现的错乱。
SELECT COUNT(*)
FROM finance_ledger_entries
WHERE (sqlc.narg('user_id') IS NULL OR user_id = sqlc.narg('user_id'))
  AND (sqlc.narg('account_type') IS NULL OR account_type = sqlc.narg('account_type'))
  AND (sqlc.narg('event_type') IS NULL OR event_type = sqlc.narg('event_type'))
  AND (sqlc.narg('source_type') IS NULL OR source_type = sqlc.narg('source_type'))
  AND (sqlc.narg('source_id') IS NULL OR source_id = sqlc.narg('source_id'))
  AND (sqlc.narg('created_from') IS NULL OR created_at >= sqlc.narg('created_from'))
  AND (sqlc.narg('created_to') IS NULL OR created_at <= sqlc.narg('created_to'));
