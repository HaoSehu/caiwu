-- provisioning 域初始化：开通尝试证据链 / 连接快照 / 运行态快照
--
-- 结构真源（唯一）：backend/database/schema/mysql-schema.sql
--   service_connection_snapshots :1982-2006
--   service_provision_attempts   :2012-2036
--   service_runtime_snapshots    :2042-2064
-- 表名映射：docs/TABLE-MAP.md:31-33（一律加域前缀）
--   service_provision_attempts    → provisioning_service_provision_attempts
--   service_connection_snapshots  → provisioning_service_connection_snapshots
--   service_runtime_snapshots     → provisioning_service_runtime_snapshots
--
-- 设计依据：
--   docs/SCHEMA-DESIGN.md §0（10 条原则）、§4.3（本域两条要点）
--   docs/DOMAIN-MODEL.md §3.2（开通 = 跨域长事务：状态机 + 租约 + 幂等键，
--     旧表只作证据链，不得承载业务状态机）
--   docs/design/p1/ENCRYPTED-SECRETS.md §2.3/§2.6/W11/O-10（加密列形态与列宽）
--   backend/database/migrations/2026_10_10_000005_*.php:17
--     attempt_status 值域 {success,failed,recorded}，旧列无默认值
--
-- 建模裁决（逐条给出证据，避免"照抄旧结构"）：
--   1. 金额：本域三张表在旧库与新库**都没有金额列**（仅端口/状态/JSON）。
--      若二期引入计费相关快照，一律 `*_cents BIGINT`，禁 DECIMAL/FLOAT。
--   2. 跨域外键一律不建（SCHEMA-DESIGN §0 原则 1/9）。三张表的 service_id
--      指向 catalog 域 `catalog_services`（TABLE-MAP.md:28 已裁决 services 归 catalog），
--      service_upstream_binding_id 指向 catalog 域
--      `catalog_service_upstream_bindings`，plugin_id 指向 plugin 域。
--      因此**本迁移内没有任何 FK**——域内没有可引用的表；旧库这 9 个 FK
--      全部是跨域的（service_connection_snapshots_plugin_id_foreign 等）。
--      域隔离硬规则优先，孤儿行由应用层与 ETL 校验。
--   3. 加密列：旧 `secret_json`（LONGTEXT，Laravel Crypt 整块密文）→
--      `secret_encrypted` MEDIUMBLOB（cw1 信封，重加密后）。
--      · 旧密文依赖旧 APP_KEY，无法原样保留，ETL 必须"解密 → 用新密钥重加密"
--        （P0 R-23 ⑨/W11）；空串必须被 CHECK 物理拒绝（ENCRYPTED-SECRETS §2.1 S1）。
--      · 列宽按 ENCRYPTED-SECRETS O-10 的字面裁决：「改为 VARBINARY(8192)；
--        **JSON 汇总类用 MEDIUMBLOB**」。本列正是 JSON 汇总类——旧 `secret_json`
--        一个密文里打包 connection_secret + password 多个键，单键 `P=4000`
--        时 cw1 信封约 5.4KB，两键叠加会超过 8192，故取 MEDIUMBLOB。
--        SCHEMA-DESIGN §4.3 的 VARBINARY(2048) 已被 O-10 判定不足。
--        cw1 头部自带 kid，不另设 key_id 冗余列。
--      · 凭据的长期归宿是 platform_secrets（ENCRYPTED-SECRETS §2.6，scope=
--        provisioning.snapshot.<id>.<key>）；该表在 000030 横切迁移中，本批尚不存在。
--        届时可迁走并保留本列为空，无需破坏性改表，故本批先落行内密文（形态 B）。
--      · `connection_json` 是业务明细（hostname/ip/port/assigned_ips 等）。旧代码
--        ServiceTransformService.php:647 已显式剔除明文凭据，但 ETL 仍须逐行确认
--        其中不存在 password/connection_secret 明文旁路（ENCRYPTED-SECRETS D4）。
--   4. 软删：三张表旧结构均无 deleted_at，且都不属于需要软删的实体
--      （SCHEMA-DESIGN §0-7），故新表不设 deleted_at。开通尝试是证据链，
--      只增不改不删（见第 3 张表的说明）。
--   5. 时间：旧列全是 `timestamp NULL DEFAULT NULL`。新列统一 DATETIME(3) 且保持
--      可空 + DEFAULT CURRENT_TIMESTAMP(3)，避免把历史 NULL 伪造成迁移时刻
--      （与 000001 / 00011 的处理一致）。
--   6. 不写触发器：本机 DB 用户无 SUPER 权限（MySQL error 1419），触发器会让
--      migrate up 失败。append-only 用「repository 只暴露 Insert + DB 权限撤销」
--      两层保证，见 000001_init_finance.up.sql 第 9 节。

-- ─────────────────────────────────────────────────────────────
-- 1. 服务连接快照（每个服务的连接端点 + 加密凭据 + 探测时间）
-- ─────────────────────────────────────────────────────────────
-- 旧唯一键 `service_connection_service_type_unique (service_id, connection_type)`
-- 是写入路径的核心契约：ServiceUpstreamBindingWriter 用
-- `updateOrInsert(['service_id'=>, 'connection_type'=>'default'])` 幂等落库
-- （ServiceUpstreamBindingWriter.php:220-221）。缺此唯一键并发同步会写出重复行。
CREATE TABLE provisioning_service_connection_snapshots (
  id                        BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  service_id                BIGINT UNSIGNED NOT NULL
                            COMMENT 'catalog 域 catalog_services.id；跨域只存 ID 不建 FK',
  service_upstream_binding_id BIGINT UNSIGNED NULL
                            COMMENT 'catalog 域 catalog_service_upstream_bindings.id；不建 FK',
  plugin_id                 BIGINT UNSIGNED NULL
                            COMMENT 'plugin 域 plugin_integration_plugins.id；不建 FK',
  provider_key              VARCHAR(120) NULL COMMENT '上游 provider 标识，如 mcloud/zjmf',
  connection_type           VARCHAR(60) NOT NULL DEFAULT 'default'
                            COMMENT '连接类型；写入路径固定 default，保留多连接扩展位',
  hostname                  VARCHAR(255) NULL COMMENT '连接主机名（非密钥，可明文）',
  ip_address                VARCHAR(120) NULL COMMENT '连接 IP（含 IPv6 文本，故 120 宽）',
  port                      INT UNSIGNED NULL COMMENT '连接端口',
  connection_json           JSON NULL
                            COMMENT '业务连接明细 JSON（assigned_ips/nat_* 等）；禁止出现明文凭据',
  -- 加密存储：连接凭据（connection_secret / password 等）的 cw1 信封。
  -- NULL = 该服务尚未配置连接凭据；与「已配置但打不开」结构可分（ENCRYPTED-SECRETS §2.1 S5）。
  secret_encrypted          MEDIUMBLOB NULL
                            COMMENT '加密存储：连接凭据 cw1 信封（禁止明文/空串）',
  has_secret_json           JSON NULL
                            COMMENT '派生投影：各凭据键是否存在（仅布尔，不含密文）',
  checked_at                DATETIME(3) NULL COMMENT '最近一次连接探测时间',
  created_at                DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at                DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3)
                            ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_service_connection_type (service_id, connection_type)
    COMMENT '写入路径 updateOrInsert 的幂等锚点',
  KEY idx_binding (service_upstream_binding_id),
  KEY idx_plugin_checked (plugin_id, checked_at)
    COMMENT '上游同步：按插件筛选超期未探测的连接',
  KEY idx_provider_type (provider_key, connection_type),
  -- 空串密文是损坏态而非未配置态，物理拒绝（ENCRYPTED-SECRETS §2.1 S1）。
  CONSTRAINT ck_conn_secret_not_empty CHECK (
    secret_encrypted IS NULL OR OCTET_LENGTH(secret_encrypted) >= 40
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='服务连接快照：连接端点、加密凭据与探测时间';

-- ─────────────────────────────────────────────────────────────
-- 2. 服务运行态快照（每个服务一行，上游同步覆盖）
-- ─────────────────────────────────────────────────────────────
-- 旧唯一键 `service_runtime_service_unique (service_id)` 同样是写入契约：
-- syncRuntimeSnapshot 以 service_id 为条件 updateOrInsert
-- （ServiceUpstreamBindingWriter.php:268-280）。缺唯一键会写出多行。
CREATE TABLE provisioning_service_runtime_snapshots (
  id                        BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  service_id                BIGINT UNSIGNED NOT NULL
                            COMMENT 'catalog 域 catalog_services.id；跨域只存 ID 不建 FK',
  service_upstream_binding_id BIGINT UNSIGNED NULL
                            COMMENT 'catalog 域 catalog_service_upstream_bindings.id；不建 FK',
  plugin_id                 BIGINT UNSIGNED NULL
                            COMMENT 'plugin 域 plugin_integration_plugins.id；不建 FK',
  provider_key              VARCHAR(120) NULL COMMENT '上游 provider 标识',
  status_key                VARCHAR(60) NULL
                            COMMENT '上游状态键（如 running/suspended），非枚举列：上游自定义',
  status_text               VARCHAR(120) NULL COMMENT '上游状态原文摘要，仅展示',
  resource_json             JSON NULL COMMENT '资源规格快照（CPU/内存/磁盘等）',
  metrics_json              JSON NULL COMMENT '指标快照（带宽/流量等）',
  snapshot_json             JSON NULL COMMENT '上游返回的完整运行态快照',
  synced_at                 DATETIME(3) NULL COMMENT '最近同步时间',
  created_at                DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at                DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3)
                            ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_service (service_id)
    COMMENT '写入路径 updateOrInsert 的幂等锚点：每服务仅一行运行态',
  KEY idx_binding (service_upstream_binding_id),
  KEY idx_plugin_synced (plugin_id, synced_at)
    COMMENT '状态同步：按插件筛选超期未同步的服务',
  KEY idx_provider_status (provider_key, status_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='服务运行态快照：上游同步的状态、资源与指标';

-- ─────────────────────────────────────────────────────────────
-- 3. 开通尝试（证据链，append-only）
-- ─────────────────────────────────────────────────────────────
-- 使用方式（DOMAIN-MODEL §3.2）：每次开通/续费/升配/流量包调用上游写一行，
-- 记录请求应答摘要与错误，用于 retryFailedProvision 与人工排查。
-- 业务状态机**不**由本表承载——新系统用状态机 + 租约 + 幂等键（catalog_services
-- 的 provision_lease_* 列），本表只作证据。
--
-- append-only：repository 只暴露 Insert，不提供 Update/Delete（000001 第 9 节方案①）。
-- 列可空性沿用旧库：service_id / plugin_id / binding_id 均可为空，因为
--   · 旧 FK 为 ON DELETE SET NULL，历史行可能已失去归属；
--   · 解析不到 provider/plugin 时写入路径也允许落空（ServiceUpstreamBindingWriter.php:110-152）。
-- 若改为 NOT NULL，4180 行存量迁移必失败，故保持 NULL。
--
-- attempt_status：值域 {success, failed, recorded}（2026_10_10_000005:17）。
-- **有意不加 CHECK**：该值域只有一条迁移注释作为证据，旧列本身无 CHECK 也无默认值；
-- 未知历史值（或二期新增状态）不应让 ETL / 上线迁移直接失败。写入端恒显式赋值。
CREATE TABLE provisioning_service_provision_attempts (
  id                        BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  service_id                BIGINT UNSIGNED NULL
                            COMMENT 'catalog 域 catalog_services.id；可空（旧 FK 为 SET NULL）',
  service_upstream_binding_id BIGINT UNSIGNED NULL
                            COMMENT 'catalog 域 catalog_service_upstream_bindings.id；可空',
  plugin_id                 BIGINT UNSIGNED NULL
                            COMMENT 'plugin 域 plugin_integration_plugins.id；可空',
  provider_key              VARCHAR(120) NULL COMMENT '上游 provider 标识',
  action                    VARCHAR(80) NOT NULL
                            COMMENT '动作：provision/renew/upgrade/traffic_package/...（非枚举，写入端显式传）',
  attempt_status            VARCHAR(30) NOT NULL
                            COMMENT '结果：success/failed/recorded；见文件头说明（不加 CHECK）',
  trace_id                  VARCHAR(64) NULL COMMENT '链路追踪号，与日志/账单可关联',
  request_meta_json         JSON NULL COMMENT '请求摘要（订单号、目标规格键等；不含凭据）',
  response_meta_json        JSON NULL COMMENT '响应摘要（上游实例/账单标识等；不含凭据）',
  error_code                VARCHAR(80) NULL COMMENT '错误码，如 provision_failed',
  error_message             VARCHAR(500) NULL COMMENT '错误摘要；不得含凭据明文',
  attempted_at              DATETIME(3) NULL COMMENT '尝试时间',
  created_at                DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at                DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3)
                            ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_binding (service_upstream_binding_id),
  KEY idx_service_action_time (service_id, action, attempted_at)
    COMMENT '按服务回放开通历史',
  KEY idx_plugin_status_time (plugin_id, attempt_status, attempted_at)
    COMMENT '运营筛选失败尝试 / 失败率统计',
  KEY idx_trace (trace_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='开通尝试证据链：append-only，记录请求应答摘要与错误';
