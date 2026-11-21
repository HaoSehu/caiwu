-- 通用后台任务表
--
-- 契约 `BackgroundTask` 被 5 处引用（plugin_scan / plugin_upgrade /
-- db_backup / log_cleanup / media_migration），但此前没有落点——所有
-- 「异步任务」类端点只能返回 202 却没有可查询的任务状态。
--
-- # 为什么是通用表而不是每个域各建一张
--
-- 后台任务的**生命周期完全一样**：创建 → 排队 → 运行 → 完成/失败。
-- 各域各建一张会得到 N 份几乎相同的 DDL、N 个几乎相同的仓储、
-- 以及 N 个「任务状态怎么查」的答案。而任务本身并不需要跨表 JOIN——
-- `kind` + `payload_json` 足以表达各域的差异。
--
-- # 为什么不在 platform_settings 之类的通用表里
--
-- 后台任务需要：按 status 建索引（worker 轮询）、按 kind 统计、进度更新、
-- 并发认领（`FOR UPDATE SKIP LOCKED` 需要行级锁）。这些都不是键值表能做的。
--
-- # 与旧系统的差异
--
-- 旧系统把数据库备份任务状态放在 Redis（`system:database:backup:{taskId}`，
-- TTL 2 小时），没有持久化。后果是：进程重启后任务状态丢失，无法回答
-- 「昨天的备份到底成功了没有」。本表持久化，TTL 由 `retention` 运维策略决定。
--
-- 幂等：`dedupe_key` 可选，同一 key 的未完成任务不会重复创建
-- （例如「正在扫描中」时再点一次扫描，应复用同一任务）。

CREATE TABLE platform_background_tasks (
  id               BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  kind             VARCHAR(64) NOT NULL COMMENT '任务类型：plugin_scan / plugin_upgrade / db_backup / log_cleanup / media_migration',
  status           VARCHAR(20) NOT NULL DEFAULT 'pending'
                   COMMENT 'pending 排队 / running 运行中 / completed 完成 / failed 失败',
  progress_percent TINYINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '进度 0-100',
  -- payload 是任务的输入参数（如备份范围、扫描目标），JSON 便于各域自由扩展
  payload_json     JSON NULL COMMENT '任务输入参数（各域自定义结构）',
  -- result 是任务的输出（如备份文件名与大小、扫描发现的不一致项）
  result_json      JSON NULL COMMENT '任务输出结果（各域自定义结构）',
  error            VARCHAR(500) NULL COMMENT '失败原因（成功时 NULL）',
  -- dedupe_key 用于「同一操作不应重复创建任务」：如「扫描插件 3」在
  -- 已有 pending/running 任务时应复用而不是再建一条。
  -- 用生成列把 status 折叠进来，让唯一键只在「未完成」时生效——
  -- 已完成的同 key 任务应当允许再次创建（用户可能想重新扫描）。
  dedupe_key       VARCHAR(191) NULL COMMENT '去重键；NULL 表示不去重',
  dedupe_active    VARCHAR(220)
                   GENERATED ALWAYS AS (
                     -- **空去重键必须产出 NULL，不能用 COALESCE 折成 ''**：
                     -- 折成空串会让 CONCAT 得到 ":kind"，于是「不传去重键」
                     -- 变成「同 kind 只能有一条未完成任务」——与 dedupe_key
                     -- 列注释的「NULL 表示不去重」正好相反。
                     -- 唯一键对 NULL 不做约束，因此 NULL 才是「不去重」。
                     CASE WHEN status IN ('pending','running') AND dedupe_key IS NOT NULL
                          THEN CONCAT(dedupe_key, ':', kind)
                          ELSE NULL END
                   ) STORED
                   COMMENT '仅在「未完成且带去重键」时非 NULL；NULL 不参与唯一约束',
  -- 谁发起的（跨域只存 ID）。审计与「我的任务」列表需要。
  created_by_type  VARCHAR(20) NOT NULL DEFAULT 'system'
                   COMMENT 'admin / client / system / scheduler',
  created_by_id    BIGINT UNSIGNED NULL,
  started_at       DATETIME(3) NULL COMMENT 'worker 认领时刻',
  finished_at      DATETIME(3) NULL COMMENT '进入 completed/failed 的时刻',
  created_at       DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at       DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 未完成的同 kind+dedupe_key 只能有一条
  UNIQUE KEY uk_dedupe_active (dedupe_active),
  -- worker 轮询：按状态 + 创建时间取最早的任务
  KEY idx_status_created (status, created_at),
  -- 「我的任务」列表
  KEY idx_creator (created_by_type, created_by_id, created_at),
  -- 按类型统计与清理
  KEY idx_kind_created (kind, created_at),
  -- 卡死检测：running 但 started_at 很久没动
  KEY idx_running_started (status, started_at),
  CONSTRAINT ck_bg_status
    CHECK (status IN ('pending','running','completed','failed')),
  CONSTRAINT ck_bg_progress CHECK (progress_percent <= 100),
  CONSTRAINT ck_bg_creator_type
    CHECK (created_by_type IN ('admin','client','system','scheduler')),
  -- 完成态必须有 finished_at，未完成态必须没有——
  -- 否则「查最近完成的任务」会漏掉或包含不该有的行
  CONSTRAINT ck_bg_finished_consistency
    CHECK ((status IN ('completed','failed')) = (finished_at IS NOT NULL))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='通用后台任务：异步操作的持久化状态与进度';
