-- 平台告警与 CPU 型号目录
--
-- 两张表都是「配置/记录型」，结构可以从契约直接推导：
--   - `Alert`：告警生命周期（open → acknowledged → resolved）
--   - `CpuModel`：CPU 型号目录（商品配置时选择）
--
-- 旧库都没有这两张表：
--   - 告警在旧系统里完全不存在（`automation_logs` 只记执行痕迹，不是告警）；
--   - CPU 型号在旧库是商品配置里的自由文本。
-- 因此这是**新设计域**，DDL 以 openapi 的 schema 为准。

-- ── 1. 平台告警 ──────────────────────────────────────────────────────
CREATE TABLE platform_alerts (
  id              BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  kind            VARCHAR(48) NOT NULL
                  COMMENT '告警类型，见 openapi Alert.kind 枚举',
  severity        VARCHAR(16) NOT NULL DEFAULT 'warning'
                  COMMENT '严重度：info / warning / critical',
  status          VARCHAR(16) NOT NULL DEFAULT 'open'
                  COMMENT '状态：open 未处理 / acknowledged 已确认 / resolved 已解决',
  message         VARCHAR(500) NOT NULL COMMENT '人类可读的告警内容',
  -- 关联对象：如 resource_type='invoice', resource_id='12345'
  -- 跨域只存 ID 与类型名，不建外键（告警可能指向任意域的对象）
  resource_type   VARCHAR(48) NULL,
  resource_id     VARCHAR(64) NULL COMMENT '字符串而非整数：资源 ID 可能是复合键',
  -- **去重键**：同类告警针对同一资源只应有一条 open 记录。
  -- 例如「账单 123 对账不平」不应当每次巡检都新增一条。
  -- 用生成列把 status 折叠进来，只在 open/acknowledged 时参与唯一约束。
  dedupe_key      VARCHAR(191) NOT NULL COMMENT '如 reconciliation_diffs_open:invoice:123',
  dedupe_active   VARCHAR(200)
                  GENERATED ALWAYS AS (
                    CASE WHEN status IN ('open','acknowledged') THEN dedupe_key ELSE NULL END
                  ) STORED COMMENT '未闭环时非 NULL，用于唯一约束',
  acknowledged_by BIGINT UNSIGNED NULL COMMENT '已确认的管理员（跨域只存 ID）',
  acknowledged_at DATETIME(3) NULL,
  resolved_by     BIGINT UNSIGNED NULL,
  resolved_at     DATETIME(3) NULL,
  resolution      VARCHAR(500) NULL COMMENT '解决说明',
  created_at      DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at      DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_dedupe_active (dedupe_active),
  -- 告警列表：按状态 + 严重度 + 时间（运营优先看 critical 的 open）
  KEY idx_status_severity_created (status, severity, created_at),
  KEY idx_kind_created (kind, created_at),
  KEY idx_resource (resource_type, resource_id),
  CONSTRAINT ck_alert_severity CHECK (severity IN ('info','warning','critical')),
  CONSTRAINT ck_alert_status CHECK (status IN ('open','acknowledged','resolved')),
  -- 状态与确认/解决字段必须一致，否则「已解决但没有解决时间」这类脏数据会出现
  CONSTRAINT ck_alert_ack_consistency
    CHECK ((status IN ('acknowledged','resolved')) = (acknowledged_at IS NOT NULL)),
  CONSTRAINT ck_alert_resolve_consistency
    CHECK ((status = 'resolved') = (resolved_at IS NOT NULL))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='平台告警：巡检发现的问题，带确认与解决闭环';

-- ── 2. CPU 型号目录 ──────────────────────────────────────────────────
CREATE TABLE catalog_cpu_models (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  code          VARCHAR(64) NOT NULL COMMENT '型号编码（唯一可读标识，如 epyc-9654）',
  vendor        VARCHAR(32) NOT NULL COMMENT '厂商：AMD / Intel / 其它',
  model_name    VARCHAR(128) NOT NULL COMMENT '型号名（如 EPYC 9654）',
  cores         SMALLINT UNSIGNED NOT NULL COMMENT '物理核心数',
  threads       SMALLINT UNSIGNED NOT NULL COMMENT '逻辑线程数',
  base_clock_mhz SMALLINT UNSIGNED NULL,
  boost_clock_mhz SMALLINT UNSIGNED NULL,
  -- 是否在售：下架的型号不能被新商品选择，但历史商品仍要能显示它
  is_enabled    TINYINT(1) NOT NULL DEFAULT 1,
  sort_order    INT NOT NULL DEFAULT 0,
  remark        VARCHAR(255) NOT NULL DEFAULT '',
  created_at    DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at    DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_code (code),
  KEY idx_enabled_sort (is_enabled, sort_order),
  KEY idx_vendor (vendor),
  -- 线程数不可能少于核心数（超线程是「一核两线程」）
  CONSTRAINT ck_cpu_threads CHECK (threads >= cores),
  CONSTRAINT ck_cpu_cores CHECK (cores > 0),
  CONSTRAINT ck_cpu_threads_positive CHECK (threads > 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='CPU 型号目录：商品配置时选择，下架型号保留供历史商品显示';
