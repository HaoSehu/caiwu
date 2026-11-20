-- ticket 域初始化：工单主表 + 工单回复表
-- 结构真源：backend/database/schema/mysql-schema.sql:2708-2754（tickets 83 行 / ticket_replies 212 行）
-- 表名按 docs/TABLE-MAP.md 加域前缀：tickets → tickets，ticket_replies → ticket_replies
-- 原则（docs/SCHEMA-DESIGN.md §0）：
--   金额一律 BIGINT 分（本域无金额列）；时间 DATETIME(3)；ID BIGINT UNSIGNED AUTO_INCREMENT；
--   外键仅限域内——user_id / service_id / assignee_id 属 identity / catalog 域，
--   只存 ID 不建 FK（域隔离硬规则，原则 9）。
-- 不写触发器：本机 DB 用户无 SUPER 权限，触发器会导致 migrate up 失败（见 000001 同类说明）。
-- 旧状态位按原样保留为 TINYINT 编码，避免 ETL 语义变更；取值语义见列注释与 CHECK。

-- 1. 工单主表
CREATE TABLE tickets (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id       BIGINT UNSIGNED NOT NULL COMMENT '提交会员（identity 域，跨域只存 ID 不建 FK）',
  department    VARCHAR(30) NOT NULL DEFAULT 'support' COMMENT '受理部门',
  subject       VARCHAR(200) NOT NULL COMMENT '工单标题',
  priority      TINYINT NOT NULL DEFAULT 1 COMMENT '优先级：1=低 2=中 3=高 4=紧急',
  status        TINYINT NOT NULL DEFAULT 0 COMMENT '状态：0=开启 1=客户回复 2=员工回复 3=已关闭',
  service_id    BIGINT UNSIGNED NULL COMMENT '关联服务（catalog 域，跨域只存 ID 不建 FK）',
  assignee_id   BIGINT UNSIGNED NULL COMMENT '指派客服（identity 域管理员，跨域只存 ID 不建 FK）',
  -- 旧库两列均可空（mysql-schema.sql:2741-2742）；历史行若为 NULL 必须原样带入，
  -- 不得在 ETL 中伪造时间。新写入由应用层保证非空。
  created_at    DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at    DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  close_reason  VARCHAR(20) NULL COMMENT '关闭来源：admin / client / auto',
  PRIMARY KEY (id),
  KEY idx_user_status_updated (user_id, status, updated_at) COMMENT '会员端列表：我的工单按状态',
  KEY idx_status_updated (status, updated_at) COMMENT '管理端列表与自动闭单扫描',
  KEY idx_user_updated_id (user_id, updated_at, id) COMMENT '会员端游标分页',
  KEY idx_service (service_id),
  KEY idx_assignee (assignee_id) COMMENT '客服工作台：按指派人',
  CONSTRAINT ck_ticket_priority CHECK (priority BETWEEN 1 AND 4),
  CONSTRAINT ck_ticket_status CHECK (status BETWEEN 0 AND 3),
  CONSTRAINT ck_ticket_close_reason CHECK (
    close_reason IS NULL OR close_reason IN ('admin', 'client', 'auto')
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='工单表：会员提交的问题、优先级、处理状态与关闭来源';

-- 2. 工单回复表
CREATE TABLE ticket_replies (
  id             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  ticket_id      BIGINT UNSIGNED NOT NULL,
  user_id        BIGINT UNSIGNED NOT NULL COMMENT '回复人（会员或管理员，跨域只存 ID 不建 FK）',
  content        TEXT NOT NULL COMMENT '回复正文',
  is_staff       TINYINT NOT NULL DEFAULT 0 COMMENT '1=员工回复 0=客户回复',
  attachments    JSON NULL COMMENT '附件列表（图片等元数据）',
  quote_reply_id BIGINT UNSIGNED NULL COMMENT '引用的回复（同域自引用）',
  recalled_at    DATETIME(3) NULL COMMENT '召回时间；非空即已召回，正文不再对客户展示',
  created_at     DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_ticket_created_id (ticket_id, created_at, id) COMMENT '会话流按工单顺序读取',
  KEY idx_quote_reply (quote_reply_id),
  CONSTRAINT fk_ticket_replies_ticket FOREIGN KEY (ticket_id)
    REFERENCES tickets (id) ON DELETE CASCADE,
  CONSTRAINT fk_ticket_replies_quote FOREIGN KEY (quote_reply_id)
    REFERENCES ticket_replies (id) ON DELETE SET NULL,
  CONSTRAINT ck_reply_is_staff CHECK (is_staff IN (0, 1))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='工单回复表：回复正文、附件、员工标记、引用回复与召回';

-- 说明（应用层约束，不入 DB）：
--   ① 召回仅限本人回复，且旧系统允许客户召回自己的回复（C-TKT-002 / C-TKT-006）——
--      recalled_at 只做标记，不物理删除，保证审计可追溯。
--   ② 闭单/重开的状态迁移（0..3 与 close_reason 组合）由 ticket 域状态机负责；
--      旧库存在 status=3 但 close_reason 为空的历史行，故未加「已关闭必须有原因」的 CHECK，
--      以免 ETL 失败。
