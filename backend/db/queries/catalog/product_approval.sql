-- catalog 域：商品发布审批决策 + 营销组（读/写）
--
-- # 对应端点
--
--   POST /api/v1/admin/product_approvals/{id}/approve → adminApproveProductRelease
--   POST /api/v1/admin/product_approvals/{id}/reject  → adminRejectProductRelease
--   GET  /api/v1/admin/marketing_groups               → adminListMarketingGroups
--   POST /api/v1/admin/marketing_groups               → adminCreateMarketingGroup
--
-- # 对应 Go 实现
--
--   `cmd/adapter/catalog_product_approval.go`（`CatalogProductApprovalRepo`）
--   `cmd/adapter/catalog_marketing_group.go` （`CatalogMarketingGroupRepo`）
--
-- 两个文件目前**手写 SQL**（与 `catalog_write.go` / `catalog_release_write.go`
-- 同一先例：本批硬约束不允许执行 `sqlc generate`，适配器引用未生成的函数会
-- 直接编译失败）。本文件登记语句供协调者统一生成；生成后适配器可逐条迁到
-- 生成函数，迁移时**列集与参数顺序不得变化**。
--
-- # 表的选择（重要）
--
-- 营销组本体是 `catalog_product_groups`（000011 建，旧库 `marketing_product_groups`
-- 按 TABLE-MAP.md 一对一改名带域前缀），逐字段一致：
--   id / name VARCHAR(50) / sort_order / created_at / updated_at，
--   唯一键 uk_name、索引 idx_sort_id 也一一对应。
-- 成员表是 `catalog_product_group_items`（旧库 `marketing_product_group_items`）。
--
-- **000037 又建了一张 `marketing_product_groups`，与 `catalog_product_groups`
-- 结构几乎相同**（只多了 updated_at 的 NOT NULL 与索引名差异），并且
-- 000041 建了第三张 `marketing_product_group_items`。这三张「营销组」表里，
-- 只有 `catalog_product_groups` + `catalog_product_group_items` 有域内外键
-- （fk_mpgi_group / fk_mpgi_product），即**引用完整性由它承担**。
-- 本文件按它写；另外两张的取舍见 coordinatorTodo（需要一次迁移裁决，
-- 不属于本批的文件边界）。
--
-- # 不变量
--
--   · 审批表 append-only：本文件没有任何改 subject_type / subject_id / action /
--     payload_hash / requested_by 的语句。允许的写只有 pending → approved/rejected
--     的状态推进 + decided_by / decided_at / reason 三列；
--   · **只能决策一次**：状态推进的 WHERE 带 `status = 'pending'`，靠
--     affected rows == 1 来保证「并发两次点击只有一个生效」；
--   · **审批人与发布包都行锁**：先锁审批、再锁发布包（固定顺序，避免与发布
--     写路径的加锁顺序相反而死锁）；发布路径的加锁顺序是「发布包 → 商品」，
--     本文件的顺序是「审批 → 发布包」，两组不共享首把锁时可并发、
--     共享时也不会成环；
--   · 营销组创建的商品圈品与建组同事务：只建组不圈品会让运营在界面上看到
--     「创建成功」但组是空的。

-- ─────────────────────────────────────────────────────────────
-- 审批决策
-- ─────────────────────────────────────────────────────────────

-- name: LockApprovalRequestByID :one
-- 行锁读一条审批请求。决策路径的第一步。
--
-- 取全部决策需要的列：对象与动作（校验是否是发布审批）、状态（是否已处理）、
-- requested_by（禁止自审）、payload_hash（校验内容未篡改）。
-- 必须在事务内调用——锁立即释放会让「并发两次决策」都读到 pending，
-- 而状态推进的 WHERE 兜底只能挡住第二次写入，挡不住第二次的副作用
-- （发布包被标两次 approved 会刷新 approved_by，让审计看到最后一个人）。
SELECT id, subject_type, subject_id, action, risk_level, payload_hash, status,
       requested_by, decided_by, reason, decided_at, created_at
FROM catalog_approval_requests
WHERE id = ?
FOR UPDATE;

-- name: DecideApprovalRequest :execresult
-- 推进审批状态（pending → approved/rejected），写决策三列。
--
-- WHERE 里的 `status = 'pending'` 是**幂等的第二道闸**：调用方已持有行锁并
-- 校验过状态，这里是防「锁被绕过 / 跨连接写入」。affected rows 必须为 1，
-- 否则返回 ErrApprovalAlreadyDecided——不能静默成功，否则并发两次点击会
-- 覆盖第一决策人的 decided_by。
--
-- reason 列 VARCHAR(255)：调用方必须按列宽截断后再传入（域层已按 255 校验）。
UPDATE catalog_approval_requests
SET status = ?, decided_by = ?, decided_at = ?, reason = ?
WHERE id = ? AND status = 'pending';

-- name: GetApprovalRequestByID :one
-- 事务外回读决策后的审批行（响应 204 不返回 body，但服务层需要返回决策结果
-- 供将来扩展；同时它是「写后读」的一致性检查：决策行确实被改成了目标状态）。
SELECT id, subject_type, subject_id, action, risk_level, payload_hash, status,
       requested_by, decided_by, reason, decided_at, created_at
FROM catalog_approval_requests
WHERE id = ?;

-- name: LockProductReleaseForApproval :one
-- 行锁读审批指向的发布包（决策路径的第二步）。
--
-- 只取决策需要的四列：checksum（与 payload_hash 比对）、status（必须 reviewing）、
-- product_id（写发布事件用）、id（确认命中）。
-- 与 `release_write.go` 的 `LockProductReleaseByID` 刻意分开：那一条取全列
-- （含 manifest_json），审批路径不需要读 manifest 正文——读它会白白把一份
-- 可能数百 KiB 的 JSON 搬进内存，而审批只校验哈希。
SELECT id, product_id, checksum, status
FROM catalog_product_releases
WHERE id = ?
FOR UPDATE;

-- name: ApproveProductRelease :execresult
-- 审批通过：发布包 reviewing → approved，记审批人。
--
-- WHERE 带 `status = 'reviewing'`：即使行锁被绕过也不会把已发布/已下线的
-- 版本改回 approved（那会让一个线上生效的版本重新出现在「待发布」队列里）。
UPDATE catalog_product_releases
SET status = 'approved', approved_by = ?
WHERE id = ? AND status = 'reviewing';

-- name: RejectProductRelease :execresult
-- 审批驳回：发布包 reviewing → draft（退回可编辑）。
--
-- 退回 draft 而不是 offline：驳回的目的是让提交人改完重新提交，
-- 而 offline 会让版本从「可编辑」变成「已下线」，改完还得先恢复。
-- 与旧实现 `ProductReleaseService::reject` 一致。
UPDATE catalog_product_releases
SET status = 'draft'
WHERE id = ? AND status = 'reviewing';

-- ─────────────────────────────────────────────────────────────
-- 营销组（读）
-- ─────────────────────────────────────────────────────────────

-- name: ListMarketingGroups :many
-- 全部营销组，按 (sort_order, id) 升序——与旧实现 `MarketingProductGroup::ordered()`
-- 一致，也是 `idx_sort_id` 的列序。
--
-- **不分页**：契约的响应是 `{data: [...]}` 而非分页信封，与
-- `adminListMemberLevels` / `adminListProductTypes` 同类。营销组是低频配置数据，
-- 全量返回比让前端猜 page_size 更实际。
SELECT id, name, sort_order, created_at, updated_at
FROM catalog_product_groups
ORDER BY sort_order, id;

-- name: ListMarketingGroupItemsByGroupIDs :many
-- 批量取多个营销组的成员商品 ID，避免「一个组查一次」的 N+1。
--
-- 用 `IN (sqlc.slice('group_ids'))` 而不是逐组查询：组数量不定，
-- 而列表端点必须一次返回全部组的 product_ids。
-- 调用方注意：group_ids 为空时**不要调用**（sqlc.slice 展开成 `IN ()` 是语法错误）；
-- 适配器在列表为空时直接跳过本条查询。
SELECT marketing_product_group_id, product_id
FROM catalog_product_group_items
WHERE marketing_product_group_id IN (sqlc.slice('group_ids'))
ORDER BY marketing_product_group_id, product_id;

-- ─────────────────────────────────────────────────────────────
-- 营销组（写）
-- ─────────────────────────────────────────────────────────────

-- name: InsertMarketingGroup :execresult
-- 新建营销组。sort_order 缺省 0（列默认值），由调用方显式传 0。
--
-- 撞 `uk_name` 时返回 1062：调用方翻译成「名称已存在」409。不先 SELECT 查重——
-- 先查后插在并发下仍会撞唯一键，多一次往返只会让「查到了但插不进去」
-- 成为另一条需要解释的路径。
INSERT INTO catalog_product_groups (name, sort_order)
VALUES (?, ?);

-- name: InsertMarketingGroupItem :exec
-- 往营销组里圈一个商品。
--
-- 撞 `uk_group_product` 说明同一个商品在请求里出现了两次——域层已去重，
-- 走到这里说明适配器被绕过。调用方逐条插入而不是批量 INSERT：批量插入
-- 无法定位「哪一个商品不存在」，而外键 1452 的错误信息只给约束名。
INSERT INTO catalog_product_group_items (marketing_product_group_id, product_id)
VALUES (?, ?);

-- name: CountExistingProducts :one
-- 校验请求里的商品 ID 是否都存在（含已软删：软删商品仍可保留在历史营销组里，
-- 但**新圈品**只允许未删除商品——圈一个已删商品等于给一个买不到的东西打折）。
--
-- 返回命中数；调用方与去重后的 ID 数比对，不等即拒绝并列出缺失的 ID。
-- 用 IN (sqlc.slice('product_ids')) 一次查完，不做逐 ID 往返。
SELECT COUNT(*) AS matched
FROM catalog_products
WHERE deleted_at IS NULL AND id IN (sqlc.slice('product_ids'));

-- name: ListMarketingGroupProducts :many
-- 回读一个营销组的全部商品 ID（创建响应要回显 product_ids）。
--
-- 与 `ListMarketingGroupItemsByGroupIDs` 的差别：那条批量服务列表，
-- 这条单组回读，列集相同但**不带 GROUP BY**——单组的排序稳定
-- （product_id 升序），批量那条按 (group, product) 排序便于调用方归组。
SELECT product_id
FROM catalog_product_group_items
WHERE marketing_product_group_id = ?
ORDER BY product_id;
