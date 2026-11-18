-- ticket 域：工单与工单回复
--
-- 表结构真源：db/migrations/000016_ticket.up.sql
-- 关键语义（迁移文件注释 + 域模型）：
--   - tickets.status：0=开启 1=客户回复 2=员工回复 3=已关闭（TINYINT，非枚举表）
--   - tickets.close_reason：admin / client / auto；历史行允许 NULL
--   - tickets.priority：1..4
--   - ticket_replies 无 deleted_at；召回用 recalled_at 软标记，**不物理删除**
--     （旧系统允许客户召回自己的回复，审计必须可追溯）
--   - 两张表都**没有** deleted_at 列，因此所有查询都不加 `deleted_at IS NULL`
--   - 域隔离：user_id / service_id / assignee_id 是跨域 ID，只存不 JOIN
--
-- 并发约定：
--   - 任何「读 → 校验 → 改状态」必须在同一事务内完成，先 GetTicketForUpdate 取行锁
--   - 状态迁移一律用 CAS（WHERE id = ? AND status = 期望旧值），以受影响行数判断成败：
--     0 行 = 别人先改了，调用方必须重新读取并决定是否重试，禁止盲重试覆盖别人结果
--   - 时间列由 DB 默认值/DATETIME(3) 产生，不做时区换算

-- name: GetTicketByID :one
-- 读工单详情（会员端/管理端共用）。**不加锁**，只用于展示；
-- 若接下来要改状态或改指派人，必须改用 GetTicketForUpdate，否则读到的 status 不能作为 CAS 期望值。
SELECT id, user_id, department, subject, priority, status, service_id, assignee_id,
       created_at, updated_at, close_reason
FROM tickets
WHERE id = ?;

-- name: GetTicketForUpdate :one
-- 状态流转前的行锁读（决策表：资金/状态写必须行锁或 CAS 保护）。
-- 调用方必须在同一事务内完成「GetTicketForUpdate → 校验 → AdvanceTicketStatus/CloseTicket」，
-- 事务提交前锁不释放；跨事务调用等于没加锁。
-- 返回的 status 就是后续 CAS 的期望旧值。
SELECT id, user_id, department, subject, priority, status, service_id, assignee_id,
       created_at, updated_at, close_reason
FROM tickets
WHERE id = ?
FOR UPDATE;

-- name: ListTicketsByUser :many
-- 会员端「我的工单」列表，最新更新在前。
-- status 传 NULL 表示不过滤（COALESCE 写法避免为「无过滤」再造一条查询）。
-- 分页用 LIMIT/OFFSET；总数必须用 CountTicketsByUser 单独查，且两者的 status 参数必须一致，
-- 否则会出现「列表有 3 页、总数只有 1 页」的分页错位。
-- 这里不含回复内容，进详情页再调 ListRepliesByTicket，避免列表页 N+1 拉全量回复。
SELECT id, user_id, department, subject, priority, status, service_id, assignee_id,
       created_at, updated_at, close_reason
FROM tickets
WHERE user_id = ?
  AND status = COALESCE(sqlc.narg('status'), status)
ORDER BY updated_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountTicketsByUser :one
-- 与 ListTicketsByUser 使用同一个 status 过滤语义（NULL=全部），供分页组件算总页数。
-- 调用方注意：user_id 与 status 必须与列表查询完全一致。
SELECT COUNT(*)
FROM tickets
WHERE user_id = ?
  AND status = COALESCE(sqlc.narg('status'), status);

-- name: ListTicketsForAdmin :many
-- 管理端/客服工作台列表，可跨用户。故意不强制 user_id：
--   user_id 传 NULL = 全站；传值 = 只看该会员的工单（客服按会员排查时用）。
-- status 传 NULL = 全部状态。assignee_id 不在此过滤，按指派人筛走 idx_assignee 的单独查询。
-- 不过滤「已关闭」——管理员需要能看到历史已关闭工单。
-- 分页 LIMIT/OFFSET；列表页只需摘要列，正文在详情页读。
SELECT id, user_id, department, subject, priority, status, service_id, assignee_id,
       created_at, updated_at, close_reason
FROM tickets
WHERE user_id = COALESCE(sqlc.narg('user_id'), user_id)
  AND status = COALESCE(sqlc.narg('status'), status)
ORDER BY updated_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountTicketsForAdmin :one
-- 与 ListTicketsForAdmin 使用完全相同的过滤语义（NULL=不过滤），供管理端分页算总页数。
-- 单独一条语句而不是复用 CountTicketsByUser：后者强制 user_id 相等，
-- 而管理端的 user_id 是可选条件，语义不同，复用它会让「全站工单」总数退化成 0。
SELECT COUNT(*)
FROM tickets
WHERE user_id = COALESCE(sqlc.narg('user_id'), user_id)
  AND status = COALESCE(sqlc.narg('status'), status);

-- name: InsertTicket :execresult
-- 新建工单。status 不写入，由列默认值 0（开启）决定，避免调用方漏传或传错初始状态；
-- close_reason 同理保持 NULL（未关闭的工单不应有关闭来源）。
-- service_id / assignee_id 可为 NULL（非服务相关工单、尚未指派）。
-- 返回 sql.Result：调用方用 LastInsertId() 拿新工单 ID 后再落首条回复/写事件。
INSERT INTO tickets (user_id, department, subject, priority, service_id, assignee_id)
VALUES (?, ?, ?, ?, ?, ?);

-- name: InsertReply :execresult
-- 追加一条回复。is_staff 由服务层根据操作者身份决定（1=员工 0=客户），不要从请求体直接取。
-- attachments 为 NULL 表示无附件；quote_reply_id 为 NULL 表示非引用回复。
-- 调用方注意：写回复与推进 tickets.status（0→1 客户回复 / 0|1→2 员工回复）应在同一事务内，
-- 否则会出现「回复已落库但工单状态没变」的半更新。
INSERT INTO ticket_replies (ticket_id, user_id, content, is_staff, attachments, quote_reply_id)
VALUES (?, ?, ?, ?, ?, ?);

-- name: AdvanceTicketStatus :execresult
-- CAS 推进状态：仅当当前 status 等于调用方读到的旧值时才更新。
-- 返回受影响行数：1=成功；0=状态已被他人改变（或工单不存在），调用方必须重新读取后再决定，
-- **禁止**不回读直接重试，否则会覆盖别人的状态迁移。
-- 显式写 updated_at：status 未变但其它列变化时 ON UPDATE 才触发，显式赋值保证列表排序稳定。
-- 目标状态合法性（0/1/2，以及 3 只能走 CloseTicket）由调用方状态机校验，本语句不拦。
UPDATE tickets
SET status     = ?,
    updated_at = CURRENT_TIMESTAMP(3)
WHERE id = ? AND status = ?;

-- name: CloseTicket :execresult
-- CAS 闭单：只有当前状态等于期望旧值、且尚未关闭时才写入。
-- close_reason 必填（admin/client/auto），由服务层按触发来源传入；DB 有 CHECK 约束兜底。
-- 返回受影响行数：1=成功；0=已被他人关闭或状态已变，调用方按「幂等成功」处理即可
-- （重复闭单不是错误），但不要继续覆盖 close_reason。
UPDATE tickets
SET status       = 3,
    close_reason = ?,
    updated_at   = CURRENT_TIMESTAMP(3)
WHERE id = ? AND status = ? AND status <> 3;

-- name: ListRepliesByTicket :many
-- 工单会话流，按写入顺序（created_at 升序）读取；id 作为同毫秒写入的次级排序键，
-- 保证翻页/重放时顺序稳定。
-- 已召回的回复**照样返回**（recalled_at 非空），由前端/服务层决定是否只展示「已撤回」占位 ——
-- SQL 层过滤会让总数变化、历史位置错乱，且审计需要看到撤回痕迹。
SELECT id, ticket_id, user_id, content, is_staff, attachments, quote_reply_id,
       recalled_at, created_at
FROM ticket_replies
WHERE ticket_id = ?
ORDER BY created_at ASC, id ASC;

-- name: RecallReply :execresult
-- 软撤回本人回复：recalled_at 非空即视为已召回，正文保留供审计。
-- 双重校验 id + user_id：防止越权撤回他人回复（管理端也不应借这条语句代客撤回）。
-- `recalled_at IS NULL` 让重复撤回变成 0 行而非刷新时间戳，保证幂等。
-- 返回受影响行数：0=不是本人回复 / 已撤回 / 不存在；服务层统一按「不可撤回」返回即可。
UPDATE ticket_replies
SET recalled_at = CURRENT_TIMESTAMP(3)
WHERE id = ? AND user_id = ? AND recalled_at IS NULL;
