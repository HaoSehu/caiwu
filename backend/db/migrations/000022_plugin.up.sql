-- plugin 域初始化（插件运行时，高风险域）
--
-- 取证来源（唯一结构真源）：
--   backend/database/schema/mysql-schema.sql
--     · integration_plugin_bindings      :816-845（旧 AUTO_INCREMENT=13）
--     · integration_plugin_configs       :847-863（旧 AUTO_INCREMENT=11）
--     · integration_plugin_runtime_logs  :865-896（旧 AUTO_INCREMENT=1125405）
--     · integration_plugins              :898-927（旧 AUTO_INCREMENT=24）
-- 表名映射：docs/TABLE-MAP.md:80-83，一律加域前缀：
--   integration_plugins              → plugin_integration_plugins
--   integration_plugin_bindings      → plugin_integration_plugin_bindings
--   integration_plugin_configs       → plugin_integration_plugin_configs
--   integration_plugin_runtime_logs  → plugin_integration_plugin_runtime_logs
--
-- 建模裁决（逐条有据）：
--   1. 本域**无金额列**（旧设四表均无余额/单价/金额字段），故不涉及
--      BIGINT 分列；若二期引入插件计费，一律 *_cents BIGINT，禁 DECIMAL/FLOAT。
--   2. 域内 FK 保留，跨域一律只存 ID 不建 FK（SCHEMA-DESIGN §0 原则 9）：
--      installed_by / enabled_by / created_by / updated_by 指向 identity 域
--      admin_users，actor_id 指向通用主体，均不建 FK。
--   3. 加密列：secret_json 沿用旧列名与行内形态（LONGTEXT），列注释标「加密存储」。
--      按 docs/design/p1/ENCRYPTED-SECRETS.md §2.6，二期收敛为 platform_secrets
--      scope=`plugin.<domain>.<slug>.<key>`；本次不改存储形态，避免 ETL 双写。
--      允许 NULL = 未配置凭据；「有行但打不开」由应用层 fail-fast 区分（P0 R-23），
--      禁止把解密失败写成 NULL 或空串（同文档 §1.3 D1）。
--   4. **不写触发器**：本机 DB 用户无 SUPER 权限（mysql error 1419，见
--      000001_init_finance.up.sql 第 9 节注释）。runtime_logs 为 append-only，
--      由 repository 只暴露 Insert + DB 权限撤销两层保证。
--   5. 软删：旧四表**均无 deleted_at**，本域不是软删域；停用/注销用 status，
--      卸载由应用层按引用计数处理，故不新增 deleted_at（SCHEMA-DESIGN §0 原则 7）。
--   6. domain 取值闭集来自 backend/app/Services/Integrations/Plugins/PluginDomain.php:11-27
--      （payment/verification/captcha/mail/sms/upstream/addons，assertValid 强制），
--      以 CHECK 落地；存量出现闭集外值应让 ETL 失败并暴露问题，而非静默放行。

-- 1. 插件注册表
CREATE TABLE plugin_integration_plugins (
  id                 BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  domain             VARCHAR(32) NOT NULL COMMENT '功能域：payment/verification/captcha/mail/sms/upstream/addons',
  slug               VARCHAR(120) NOT NULL COMMENT '插件目录名，域内唯一',
  plugin_key         VARCHAR(120) NOT NULL COMMENT '插件标识 key，域内唯一',
  name               VARCHAR(120) NOT NULL COMMENT '插件展示名称',
  version            VARCHAR(32) NOT NULL DEFAULT '1.0.0' COMMENT '插件版本',
  manifest_hash      VARCHAR(64) NULL COMMENT '旧 manifest sha256 指纹；新架构由编译期注册表取代，保留作历史',
  provider_class     VARCHAR(255) NULL COMMENT '旧 PHP Provider 类名，新架构不再使用，保留作历史',
  entry_class        VARCHAR(255) NOT NULL COMMENT '入口类/注册键；旧表 NOT NULL，且 PluginScanner.php:326 在安装/升级/扫描三条路径强制非空',
  capabilities_json  JSON NULL COMMENT '能力清单（旧 config.php 的 capabilities）',
  config_schema_json JSON NULL COMMENT '配置项 schema（旧 config.php 的 configSchema）',
  status             TINYINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '0=停用 1=启用；单启用域由应用层行锁保证',
  installed_at       DATETIME(3) NULL COMMENT '安装时间',
  enabled_at         DATETIME(3) NULL COMMENT '最近启用时间',
  disabled_at        DATETIME(3) NULL COMMENT '最近停用时间',
  installed_by       BIGINT UNSIGNED NULL COMMENT '安装人 admin id（identity 域，不建 FK）',
  enabled_by         BIGINT UNSIGNED NULL COMMENT '启用人 admin id（identity 域，不建 FK）',
  source_hash        VARCHAR(128) NULL COMMENT '安装包源码摘要',
  created_at         DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at         DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 旧索引名：integration_plugins_domain_slug_unique
  UNIQUE KEY uk_domain_slug (domain, slug),
  -- 旧索引名：integration_plugins_domain_key_unique
  UNIQUE KEY uk_domain_key (domain, plugin_key),
  -- 旧索引名：integration_plugins_domain_status_index
  KEY idx_domain_status (domain, status) COMMENT '管理端按域筛插件',
  CONSTRAINT ck_plugin_status CHECK (status IN (0, 1)),
  CONSTRAINT ck_plugin_domain CHECK (
    domain IN ('payment', 'verification', 'captcha', 'mail', 'sms', 'upstream', 'addons')
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='插件注册表：标识、版本、能力清单与安装启用状态';

-- 2. 插件级配置（与插件 1:1）
CREATE TABLE plugin_integration_plugin_configs (
  id              BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  plugin_id       BIGINT UNSIGNED NOT NULL COMMENT '所属插件；域内 FK',
  config_json     JSON NULL COMMENT '非敏感配置项',
  -- 加密存储：整块 JSON 密文（旧系统 Laravel Crypt 信封；新系统写 cw1 信封）。
  -- 内容含支付/短信/存储凭据，禁止明文落库。
  -- 允许 NULL = 尚未配置凭据；「已配置但打不开」必须 fail-fast，禁止回写 NULL（ENCRYPTED-SECRETS §1.3 D1）。
  secret_json     LONGTEXT NULL COMMENT '加密存储：凭据 JSON 密文，禁止明文',
  has_secret_json JSON NULL COMMENT '派生投影：各密钥键是否存在（仅布尔，不含密文）',
  updated_by      BIGINT UNSIGNED NULL COMMENT '最后修改人 admin id（identity 域，不建 FK）',
  created_at      DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at      DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 旧索引名：integration_plugin_configs_plugin_unique（一个插件只有一行配置）
  UNIQUE KEY uk_plugin (plugin_id) COMMENT '一个插件只有一行配置',
  -- 旧约束名：integration_plugin_configs_plugin_id_foreign
  CONSTRAINT fk_plugin_configs_plugin FOREIGN KEY (plugin_id)
    REFERENCES plugin_integration_plugins (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='插件配置：非敏感配置 + 加密凭据 + 凭据存在性投影';

-- 3. 插件业务绑定（插件实例 → 供应商 / 商品 / 服务 / 设置等对象）
CREATE TABLE plugin_integration_plugin_bindings (
  id                 BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  domain             VARCHAR(32) NOT NULL COMMENT '功能域，与所属插件一致',
  plugin_id          BIGINT UNSIGNED NOT NULL COMMENT '所属插件；域内 FK（ON DELETE RESTRICT，卸载前需先解绑）',
  binding_type       VARCHAR(50) NOT NULL
                     COMMENT '绑定类型：global/supplier/product/service/payment/notification/custom；开放取值，不设 CHECK',
  -- 旧表 DDL 默认 'global'，但 PluginInstaller.php:705 写入的是 'setting'；
  -- 两者并存，故默认值取结构真源 'global'，'setting' 作为合法取值由应用层写入。
  bindable_type      VARCHAR(120) NOT NULL DEFAULT 'global' COMMENT '多态对象类型；全局绑定为 global，设置级绑定为 setting',
  bindable_id        BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '多态对象 ID；全局/设置级为 0，不建 FK',
  binding_key        VARCHAR(120) NOT NULL COMMENT '同一对象下的绑定名',
  provider_key       VARCHAR(120) NULL COMMENT '外部协议标识快照',
  priority           INT NOT NULL DEFAULT 0 COMMENT '选择优先级，数值大优先',
  status             TINYINT UNSIGNED NOT NULL DEFAULT 1 COMMENT '0=停用 1=启用；插件停用会级联置 0',
  config_json        JSON NULL COMMENT '非敏感绑定配置',
  -- 加密存储：旧库实测本列无解密方（ENCRYPTED-SECRETS §1.1 补充），属休眠列；
  -- ETL 原样搬运并标记 dormant，新系统不新增读口。
  secret_json         LONGTEXT NULL COMMENT '加密存储：绑定级凭据 JSON 密文，禁止明文',
  has_secret_json     JSON NULL COMMENT '派生投影：各密钥键是否存在（仅布尔，不含密文）',
  runtime_policy_json JSON NULL COMMENT '运行时策略（超时/重试/熔断等）',
  created_by          BIGINT UNSIGNED NULL COMMENT '创建人 admin id（identity 域，不建 FK）',
  updated_by          BIGINT UNSIGNED NULL COMMENT '最后修改人 admin id（identity 域，不建 FK）',
  created_at         DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at         DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 旧索引名：plugin_bindings_unique
  UNIQUE KEY uk_binding (domain, binding_type, bindable_type, bindable_id, binding_key),
  -- 旧索引名：plugin_bindings_plugin_status_idx
  KEY idx_plugin_status (plugin_id, status) COMMENT '按插件反查可用绑定',
  -- 旧索引名：plugin_bindings_domain_provider_status_idx
  KEY idx_domain_provider_status (domain, provider_key, status) COMMENT '按域+provider 选绑定',
  -- 旧索引名：plugin_bindings_bindable_idx
  KEY idx_bindable (bindable_type, bindable_id, domain) COMMENT '按业务对象反查绑定',
  -- 旧约束名：integration_plugin_bindings_plugin_id_foreign
  CONSTRAINT fk_bindings_plugin FOREIGN KEY (plugin_id)
    REFERENCES plugin_integration_plugins (id) ON DELETE RESTRICT,
  -- 名称必须带 plugin 前缀：MySQL 的 CHECK 约束名是**schema 级**命名空间，
  -- 不是表级；旧草稿的 ck_binding_status 与 00013_upstream.up.sql:80 同名，
  -- 实测 migrate up 报 error 3822 Duplicate check constraint name。
  CONSTRAINT ck_plugin_binding_status CHECK (status IN (0, 1)),
  CONSTRAINT ck_plugin_binding_domain CHECK (
    domain IN ('payment', 'verification', 'captcha', 'mail', 'sms', 'upstream', 'addons')
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='插件业务绑定：把插件实例绑定到供应商、商品、服务等业务对象';

-- 4. 插件运行时日志（append-only，按保留期归档）
CREATE TABLE plugin_integration_plugin_runtime_logs (
  id                 BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  trace_id           VARCHAR(64) NULL COMMENT '链路追踪 ID',
  domain             VARCHAR(32) NOT NULL COMMENT '功能域',
  plugin_id          BIGINT UNSIGNED NULL COMMENT '插件 id 快照；插件删除后置 NULL（日志保留）',
  plugin_key         VARCHAR(120) NOT NULL COMMENT '插件 key 快照，不随插件删除失效',
  slug               VARCHAR(120) NOT NULL COMMENT '插件 slug 快照',
  action             VARCHAR(120) NOT NULL COMMENT '被调用的动作名',
  binding_id         BIGINT UNSIGNED NULL COMMENT '绑定 id 快照（不建 FK，绑定可能已删除）',
  bindable_type      VARCHAR(120) NULL COMMENT '多态对象类型快照',
  bindable_id        BIGINT UNSIGNED NULL COMMENT '多态对象 ID 快照',
  actor_type         VARCHAR(50) NULL COMMENT '操作者类型：admin/user/system',
  actor_id           BIGINT UNSIGNED NULL COMMENT '操作者 id（跨域只存 ID，不建 FK）',
  status             VARCHAR(30) NOT NULL DEFAULT 'success' COMMENT '调用结果：success/failed',
  duration_ms        INT UNSIGNED NULL COMMENT '耗时（毫秒）',
  error_code         VARCHAR(80) NULL COMMENT '异常码',
  error_message      VARCHAR(500) NULL COMMENT '异常摘要；不得含凭据（写入前须脱敏）',
  request_meta_json  JSON NULL COMMENT '入参摘要（凭据字段须经脱敏后写入）',
  response_meta_json JSON NULL COMMENT '响应摘要',
  created_at         DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 旧索引名：plugin_runtime_trace_idx
  KEY idx_trace (trace_id) COMMENT '按 trace 串联调用',
  -- 旧索引名：plugin_runtime_plugin_created_idx
  KEY idx_plugin_created (plugin_id, created_at) COMMENT '插件维度按时间倒序',
  -- 旧索引名：plugin_runtime_domain_action_created_idx
  KEY idx_domain_action_created (domain, action, created_at) COMMENT '域+动作维度统计',
  -- 旧索引名：plugin_runtime_status_created_idx
  KEY idx_status_created (status, created_at) COMMENT '失败率统计',
  -- 旧索引名：plugin_runtime_bindable_idx
  KEY idx_bindable_created (bindable_type, bindable_id, created_at) COMMENT '业务对象维度排障',
  -- 新增（旧库无）：保留期清理扫描入口，对应 MIGRATION-MAP.md:220「超期归档冷存储」
  KEY idx_created (created_at) COMMENT '保留期清理扫描',
  -- 旧约束名：integration_plugin_runtime_logs_plugin_id_foreign
  CONSTRAINT fk_runtime_logs_plugin FOREIGN KEY (plugin_id)
    REFERENCES plugin_integration_plugins (id) ON DELETE SET NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='插件运行时日志：append-only，记录调用入参摘要、耗时与结果状态';
