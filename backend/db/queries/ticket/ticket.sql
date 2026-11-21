-- ticket 域：工单与工单回复
--
-- 表结构真源：db/migrations/000016_ticket.up.sql
-- 关键语义（迁移文件注释 + 域模型 internal/ticket/model.go）：
--   - tickets.status 是**生命周期**编码（TINYINT，非枚举表）：
--     0=open 已开启未接手 / 1=in_progress 处理中 / 2=resolved 已解决待关闭 / 3=closed 已关闭
--     **不是**旧库注释里的「客户回复 / 员工回复」——「最后回复方」从 ticket_replies
--     最新一行派生，不占状态位（两者塞进同一列会让「员工已接手但还没说话」与
--     「员工说过话」无法区分，自动闭单按「长时间无员工响应」筛单时会漏单）。
--   - 状态**通用图单向**：open→in_progress→resolved→closed，另允许任意未关闭态直接关闭。
--   - **重开（closed→open）是一条独立的受控回流边**，只由 `ReopenTicket` 一条语句实现：
--     它必须同时清空 close_reason，否则会出现「open 却带关闭来源」的不一致行；
--     通用状态图（AdvanceTicketStatus / CloseTicket）**不得**表达这条边，
--     否则任何走通用流转的调用方都会顺带获得重开能力。
--   - tickets.close_reason：admin / client / auto；历史行允许 NULL
--   - tickets.priority：1..4（对外名称 low/normal/high/urgent，见 api/openapi.yaml）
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

-- name: ReopenTicket :execresult
-- CAS 重开：只有**已关闭**的工单能回到 open（closed→open 的唯一实现）。
--
-- 调用方注意：
--   1. **必须同时清空 close_reason**：域模型 `Ticket.Validate` 拒绝「未关闭却带
--      关闭原因」，而且留着它会让按 close_reason 的统计把一张 open 工单算成已关闭。
--      close_reason 描述的是**最后一次关闭动作**，重开后该动作已被撤销。
--   2. 目标状态固定 0（open），不由调用方传：关闭前的中间状态没有保存，
--      猜一个（例如 resolved）会让「谁在处理」凭空出现。
--   3. `WHERE … AND status = 3` 是 CAS：0 行 = 状态已被并发改过（别人先重开、
--      或工单从未关闭）。调用方必须先读再调，0 行时禁止盲重试。
--   4. 本语句**不**解除指派（assignee_id 保持）：客服是谁仍然有参考价值，
--      是否需要改派由运营在重开后自行决定。
--   5. 本语句不恢复历史附件：新表 ticket_replies 没有「已删除附件」标记
--      （旧库的 attachments[].deleted 在迁移 DTO 层被忽略，见 cmd/adapter/ticket.go），
--      因此没有可恢复的状态。
UPDATE tickets
SET status       = 0,
    close_reason = NULL,
    updated_at   = CURRENT_TIMESTAMP(3)
WHERE id = ? AND status = 3;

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

-- name: GetReplyByID :one
-- 按主键读单条回复（管理端回复成功后回读响应体、召回前的作者校验、
-- 引用回复的归属校验都走这条）。列清单必须与 ListRepliesByTicket /
-- ListRepliesByTicketPage **逐字一致**：同一条回复在三个入口被解读成
-- 三种形状，会让「详情页看到的正文」与「回复接口返回的正文」出现差异。
-- 无行时必须由调用方翻译成 ticket.ErrReplyNotFound（不要返回零值回复：
-- 零值回复的 AuthorID=0 会让「只能召回本人回复」的判定静默变成拒绝，
-- 掩盖「回复不存在」这个真实原因）。
SELECT id, ticket_id, user_id, content, is_staff, attachments, quote_reply_id,
       recalled_at, created_at
FROM ticket_replies
WHERE id = ?;

-- name: ListRepliesByTicketPage :many
-- 会话流的分页版本（`GET /client/tickets/{id}/replies`）。
-- 列清单、过滤条件与排序必须与 ListRepliesByTicket **逐字一致**：
--   - 列清单不一致 → 详情页与回复列表对同一条回复的解读会漂移到两个版本；
--   - 排序不一致 → 翻页会漏行或重行（created_at 同毫秒是常态，id 必须做次级键）；
--   - 过滤条件不一致 → items 与 CountRepliesByTicket 对不上，出现「列表有 3 页、总数 1 页」。
-- 已召回的回复照样返回（理由同上：总数与历史位置必须稳定）。
SELECT id, ticket_id, user_id, content, is_staff, attachments, quote_reply_id,
       recalled_at, created_at
FROM ticket_replies
WHERE ticket_id = ?
ORDER BY created_at ASC, id ASC
LIMIT ? OFFSET ?;

-- name: CountRepliesByTicket :one
-- ListRepliesByTicketPage 的配对数：WHERE 必须**逐字相同**（只按 ticket_id）。
-- 已召回的回复计入总数——正文隐藏是 DTO 层的事，SQL 过滤会让总数随召回动作跳动。
SELECT COUNT(*)
FROM ticket_replies
WHERE ticket_id = ?;

-- name: GetTicketSummary :one
-- 管理端统计摘要（`GET /admin/tickets/summary`），一次取回五个计数。
--
-- 用 `COUNT(CASE WHEN … THEN 1 END)` 而不是 `SUM(cond)`：COUNT 返回 BIGINT，
-- 扫描目标是 int64；SUM 在 MySQL 里是 DECIMAL，必须绕道 CAST AS CHAR 再解析
-- （见 finance 服务流水的先例），多一层解析就多一个出错面。
--
-- unassigned 的口径是**未关闭且未指派**：已关闭的未指派工单不属于待认领队列，
-- 混进来会让「待认领」永远降不下去。
--
-- 只读本域 tickets 表，不跨域 JOIN（域隔离硬规则）。
SELECT
  COUNT(CASE WHEN status = 0 THEN 1 END) AS open,
  COUNT(CASE WHEN status = 1 THEN 1 END) AS in_progress,
  COUNT(CASE WHEN status = 2 THEN 1 END) AS resolved,
  COUNT(CASE WHEN status = 3 THEN 1 END) AS closed,
  COUNT(CASE WHEN status <> 3 AND assignee_id IS NULL THEN 1 END) AS unassigned
FROM tickets;

-- name: RecallReply :execresult
-- 软撤回本人回复：recalled_at 非空即视为已召回，正文保留供审计。
-- 双重校验 id + user_id：防止越权撤回他人回复（管理端也不应借这条语句代客撤回）。
-- `recalled_at IS NULL` 让重复撤回变成 0 行而非刷新时间戳，保证幂等。
-- 返回受影响行数：0=不是本人回复 / 已撤回 / 不存在；服务层统一按「不可撤回」返回即可。
UPDATE ticket_replies
SET recalled_at = CURRENT_TIMESTAMP(3)
WHERE id = ? AND user_id = ? AND recalled_at IS NULL;
