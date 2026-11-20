-- catalog 域初始化：产品类型 / 属性 Schema / 三级分组 / 商品 / 发布包 /
--                    营销组 / 商品上游绑定 / 服务实例 / 服务上游绑定 / 服务跟踪
--
-- 结构真源：backend/database/schema/mysql-schema.sql（111 表，唯一结构真源）
--   catalog_attribute_schemas      :291   first_product_groups   :760
--   marketing_product_group_items  :1040  marketing_product_groups :1057
--   product_releases               :1523  product_types          :1548
--   product_upstream_bindings      :1572  products               :1603
--   second_product_groups          :1961  service_tracking_records :2070
--   service_upstream_bindings      :2090  services               :2122
--   third_product_groups           :2691
--
-- 表名映射：docs/TABLE-MAP.md（旧名 → 新名一律加域前缀），共 13 张：
--   catalog_attribute_schemas     → catalog_attribute_schemas
--   first_product_groups          → catalog_first_product_groups
--   second_product_groups         → catalog_second_product_groups
--   third_product_groups          → catalog_third_product_groups
--   marketing_product_groups      → catalog_product_groups
--   marketing_product_group_items → catalog_product_group_items
--   product_releases              → catalog_product_releases
--   product_types                 → catalog_product_types
--   product_upstream_bindings     → catalog_product_upstream_bindings
--   products                      → catalog_products
--   services                      → catalog_services
--   service_tracking_records      → catalog_service_tracking_records
--   service_upstream_bindings     → catalog_service_upstream_bindings
--
-- 设计原则（docs/SCHEMA-DESIGN.md §0）：
--   1. 金额一律 BIGINT 分，字段名 *_cents；**禁 DECIMAL / FLOAT 金额列**
--      - products.setup_fee DECIMAL(12,2) → setup_fee_cents BIGINT
--      - services.amount     DECIMAL(12,2) → amount_cents    BIGINT
--      - pricing / locked_pricing / renew_coupon_snapshot 仍是 JSON，
--        但 JSON 内的金额键在 ETL 中必须先转整数分（MIGRATION-MAP §3「价格 → 分」），
--        新代码读写这些 JSON 时不得产生小数金额。
--   2. 时间统一 DATETIME(3)，UTC 存储；旧列原本可空，故新列保持 NULL 可空
--      （DEFAULT CURRENT_TIMESTAMP(3) 只对新插入生效），避免 ETL 把历史 NULL
--      伪造为迁移时刻。
--   3. 外键仅限域内（原则 1/9）：
--      - 域内 FK：分组层级、products↔third_product_groups、product_releases、
--        marketing_product_group_items、product_upstream_bindings、
--        catalog_services→catalog_products、service_upstream_bindings、
--        service_tracking_records。
--      - 跨域只存 ID 不建 FK：user_id / admin 操作人（identity）；
--        order_id / invoice_id / renew_coupon_id（billing）；
--        plugin_id / supplier_plugin_binding_id（upstream / plugin）。
--        **有意删除旧库的跨域 FK**（旧 FK 名见各表注释），域隔离硬规则优先。
--   4. 软删：仅 catalog_products 保留 deleted_at（SCHEMA-DESIGN §0-7、
--      MIGRATION-MAP §15：历史订单/账单引用商品快照，不得复活已删商品）。
--      catalog_services 属交易四表，旧系统 2026-10-25 已移除软删，新表同样不设。
--   5. 不写触发器：实测本机 DB 用户无 SUPER 权限（MySQL error 1419），
--      触发器会导致 migrate up 失败（见 000001_init_finance.up.sql 分层方案）。
--
-- 与 docs/MIGRATION-MAP.md §3 的差异（以 TABLE-MAP.md 为准，任务裁决）：
--   MIGRATION-MAP 曾设想三级分组合并为单表 catalog_product_groups + level 列；
--   但 TABLE-MAP.md 已裁决按旧表一对一改名，故本迁移建三张分组表。
--   `first_product_groups.code` 必须保留（P0 R-15/R-16：用户端「已开通产品」
--   按一级菜单 code 分组，不得按 product_type 合并）。

-- ─────────────────────────────────────────────────────────────
-- 1. 产品类型注册表（业务类型即能力契约）
-- ─────────────────────────────────────────────────────────────
CREATE TABLE catalog_product_types (
  id                     BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  code                   VARCHAR(50) NOT NULL COMMENT '稳定业务类型编码，如 cloud_server',
  label                  VARCHAR(50) NOT NULL COMMENT '展示名称',
  icon                   VARCHAR(50) NOT NULL DEFAULT '' COMMENT '前端图标键',
  purchase_template_key  VARCHAR(64) NULL COMMENT '默认购买页模板 key；NULL=不可在线购买',
  console_template_key   VARCHAR(64) NULL COMMENT '默认控制台模板 key；NULL=无控制台',
  capabilities_json      JSON NULL COMMENT '能力清单，如 provisioning/entitlement_grant/manual',
  billing_mode           VARCHAR(16) NOT NULL DEFAULT 'recurring' COMMENT '计费形态：recurring/one_time/usage',
  fulfillment_mode       VARCHAR(16) NOT NULL DEFAULT 'provisioning' COMMENT '交付形态：provisioning/entitlement_grant/manual',
  plugin_driven          TINYINT NOT NULL DEFAULT 0 COMMENT '是否由上游插件声明购买/控制台能力：0/1',
  sort_order             SMALLINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '排序值',
  is_enabled             TINYINT NOT NULL DEFAULT 1 COMMENT '是否启用：0/1',
  created_at             DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at             DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_code (code),
  KEY idx_enabled_sort (is_enabled, sort_order) COMMENT '启用类型列表',
  CONSTRAINT ck_pt_billing_mode CHECK (billing_mode IN ('recurring', 'one_time', 'usage')),
  CONSTRAINT ck_pt_fulfillment_mode CHECK (fulfillment_mode IN ('provisioning', 'entitlement_grant', 'manual')),
  CONSTRAINT ck_pt_plugin_driven CHECK (plugin_driven IN (0, 1)),
  CONSTRAINT ck_pt_enabled CHECK (is_enabled IN (0, 1))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='产品类型注册表：业务类型即能力契约，替代旧 8 值 PHP 常量作为运行时真源';

-- ─────────────────────────────────────────────────────────────
-- 2. 品类属性 Schema（按产品类型版本化的字段字典）
-- ─────────────────────────────────────────────────────────────
CREATE TABLE catalog_attribute_schemas (
  id                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  product_type_code VARCHAR(50) NOT NULL COMMENT '所属产品类型 code（逻辑引用 catalog_product_types.code，不建 FK）',
  version           INT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Schema 版本',
  schema_json       JSON NOT NULL COMMENT '字段定义数组',
  checksum          VARCHAR(64) NOT NULL DEFAULT '' COMMENT '内容校验和（sha256）',
  is_active         TINYINT NOT NULL DEFAULT 0 COMMENT '是否为该类型当前生效版本：0/1',
  created_at        DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at        DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_type_version (product_type_code, version),
  KEY idx_type_active (product_type_code, is_active),
  CONSTRAINT ck_cas_active CHECK (is_active IN (0, 1))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='品类属性 Schema：按产品类型版本化的字段字典，驱动服务端配置校验';

-- ─────────────────────────────────────────────────────────────
-- 3. 一级商品分组（顶层分类与展示配置；code 为用户端分组键）
-- ─────────────────────────────────────────────────────────────
CREATE TABLE catalog_first_product_groups (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  code          VARCHAR(50) NULL COMMENT '一级菜单 code（P0 R-15/R-16：用户端已开通产品按它分组）',
  product_type  VARCHAR(50) NULL COMMENT '关联产品类型 code（逻辑引用，不建 FK）',
  name          VARCHAR(100) NOT NULL,
  slug          VARCHAR(100) NULL,
  description   VARCHAR(255) NULL,
  icon          VARCHAR(100) NULL,
  banner_image  VARCHAR(255) NULL,
  sort_order    INT NOT NULL DEFAULT 0,
  is_visible    TINYINT UNSIGNED NOT NULL DEFAULT 1 COMMENT '是否前台可见：0/1',
  is_system     TINYINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '是否系统内置：0/1',
  created_at    DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at    DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_slug (slug),
  UNIQUE KEY uk_code (code),
  CONSTRAINT ck_fpg_visible CHECK (is_visible IN (0, 1)),
  CONSTRAINT ck_fpg_system CHECK (is_system IN (0, 1))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='一级商品分组表，承载商品目录的顶层分类与展示配置';

-- ─────────────────────────────────────────────────────────────
-- 4. 二级商品分组
-- ─────────────────────────────────────────────────────────────
CREATE TABLE catalog_second_product_groups (
  id                    BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  first_product_group_id BIGINT UNSIGNED NOT NULL,
  name                  VARCHAR(100) NOT NULL,
  slug                  VARCHAR(100) NULL,
  description           VARCHAR(255) NULL,
  banner_image          VARCHAR(255) NULL,
  sort_order            INT NOT NULL DEFAULT 0,
  is_visible            TINYINT UNSIGNED NOT NULL DEFAULT 1 COMMENT '是否前台可见：0/1',
  created_at            DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at            DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_first_slug (first_product_group_id, slug),
  KEY idx_first_visible_sort (first_product_group_id, is_visible, sort_order),
  CONSTRAINT fk_spg_first FOREIGN KEY (first_product_group_id)
    REFERENCES catalog_first_product_groups (id) ON DELETE RESTRICT,
  CONSTRAINT ck_spg_visible CHECK (is_visible IN (0, 1))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='二级商品分组表，挂在一级分组下并承载展示配置';

-- ─────────────────────────────────────────────────────────────
-- 5. 三级商品分组（catalog_products 直接挂载层级）
-- ─────────────────────────────────────────────────────────────
CREATE TABLE catalog_third_product_groups (
  id                     BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  second_product_group_id BIGINT UNSIGNED NOT NULL,
  name                   VARCHAR(100) NOT NULL,
  slug                   VARCHAR(100) NULL,
  description            VARCHAR(255) NULL,
  sort_order             INT NOT NULL DEFAULT 0,
  is_visible             TINYINT UNSIGNED NOT NULL DEFAULT 1 COMMENT '是否前台可见：0/1',
  created_at             DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at             DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_second_slug (second_product_group_id, slug),
  KEY idx_second_visible_sort (second_product_group_id, is_visible, sort_order),
  CONSTRAINT fk_tpg_second FOREIGN KEY (second_product_group_id)
    REFERENCES catalog_second_product_groups (id) ON DELETE RESTRICT,
  CONSTRAINT ck_tpg_visible CHECK (is_visible IN (0, 1))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='三级商品分组表，挂在二级分组下并承载展示配置';

-- ─────────────────────────────────────────────────────────────
-- 6. 商品表
-- ─────────────────────────────────────────────────────────────
-- 旧 products 有 4 个外键：product_group → third_product_groups（域内，保留）；
-- users/orders/invoices 相关引用不存在于此表，但 pricing 快照被历史订单引用，
-- 故保留 deleted_at 软删（MIGRATION-MAP §15）。
-- active_release_id 指向 catalog_product_releases，而 releases 又引用 products，
-- 形成环；按 MIGRATION-MAP 拓扑序处理：products 先建、active_release_id 只存 ID
-- 不建 FK（旧库同样没有该 FK，见 mysql-schema.sql:1638 索引 products_active_release_idx）。
CREATE TABLE catalog_products (
  id                    BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT '商品自增主键',
  name                  VARCHAR(190) NOT NULL DEFAULT '' COMMENT '稳定商品名，发布与审计的标识',
  product_group_id      BIGINT UNSIGNED NULL COMMENT '当前所属三级商品分组 ID',
  service_type_code     VARCHAR(50) NULL COMMENT '服务类型代码，用于前后端能力分流',
  product_type          VARCHAR(30) NOT NULL COMMENT '商品类型：cloud_server/game_cloud/... legacy vps/dedicated/hosting/domain/other',
  console_template      VARCHAR(32) NOT NULL DEFAULT 'compute' COMMENT '用户控制台模板：compute / port_mapping',
  purchase_template_key VARCHAR(64) NULL,
  active_release_id     BIGINT UNSIGNED NULL COMMENT '当前生效的发布包 ID（读路径以它为准）；不建 FK（products↔releases 环）',
  custom_display_name   VARCHAR(190) NULL COMMENT '自定义展示名称',
  remark                VARCHAR(255) NULL COMMENT '商品备注',
  pricing               JSON NOT NULL COMMENT '周期价格 JSON（monthly/quarterly/annually）；金额键必须为整数分',
  setup_fee_cents       BIGINT NOT NULL DEFAULT 0 COMMENT '初装费（分）；旧 setup_fee DECIMAL(12,2) → 分',
  config_options        JSON NULL COMMENT '可选配置项 JSON',
  purchase_requires     JSON NULL COMMENT '购买限制 JSON，如实名认证、手机号要求',
  stock                 INT NOT NULL DEFAULT -1 COMMENT '库存数量，-1 表示不限',
  status                TINYINT NOT NULL DEFAULT 1 COMMENT '商品状态：0 下架 1 上架',
  sort_order            INT NOT NULL DEFAULT 0 COMMENT '排序值，越小越靠前',
  auto_setup            TINYINT NOT NULL DEFAULT 0 COMMENT '是否自动开通：0 手动 1 自动',
  created_at            DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) COMMENT '创建时间',
  updated_at            DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3) COMMENT '更新时间',
  deleted_at            DATETIME(3) NULL COMMENT '软删除时间；历史订单/账单引用其快照，查询默认过滤',
  PRIMARY KEY (id),
  KEY idx_type_status (product_type, status),
  KEY idx_group_status_sort (product_group_id, status, sort_order, id),
  KEY idx_deleted_at (deleted_at),
  KEY idx_active_release (active_release_id),
  CONSTRAINT fk_products_group FOREIGN KEY (product_group_id)
    REFERENCES catalog_third_product_groups (id) ON DELETE RESTRICT,
  CONSTRAINT ck_products_status CHECK (status IN (0, 1)),
  CONSTRAINT ck_products_auto_setup CHECK (auto_setup IN (0, 1)),
  CONSTRAINT ck_products_setup_fee CHECK (setup_fee_cents >= 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='商品表，记录可售卖产品的分类、定价、库存、上游绑定和开通策略';

-- ─────────────────────────────────────────────────────────────
-- 7. 商品发布包（不可变配置快照，发布/灰度/回滚的唯一单元）
-- ─────────────────────────────────────────────────────────────
CREATE TABLE catalog_product_releases (
  id             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  product_id     BIGINT UNSIGNED NOT NULL COMMENT '所属商品',
  version        INT UNSIGNED NOT NULL COMMENT '商品维度递增版本号',
  manifest_json  JSON NOT NULL COMMENT '冻结的发布内容：类型、模板、价格、配置、购买限制、能力；金额键为整数分',
  checksum       VARCHAR(64) NOT NULL COMMENT 'manifest 内容校验和（sha256）',
  status         VARCHAR(16) NOT NULL DEFAULT 'draft'
                 COMMENT 'draft/reviewing/approved/scheduled/published/offline/superseded',
  requested_by   BIGINT UNSIGNED NULL COMMENT '提交人 admin_users.id（identity 域，跨域只存 ID 不建 FK）',
  approved_by    BIGINT UNSIGNED NULL COMMENT '审批人 admin_users.id（identity 域，跨域只存 ID 不建 FK）',
  publish_at     DATETIME(3) NULL COMMENT '定时生效时间',
  published_at   DATETIME(3) NULL COMMENT '实际生效时间',
  superseded_by  BIGINT UNSIGNED NULL COMMENT '被哪个版本（同表 release.id）替换；不建 FK 以避免自引用删除顺序问题',
  reason         VARCHAR(255) NOT NULL DEFAULT '' COMMENT '提交/驳回/回滚原因',
  created_at     DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at     DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_product_version (product_id, version),
  KEY idx_product_status (product_id, status),
  KEY idx_status_publish (status, publish_at),
  CONSTRAINT fk_releases_product FOREIGN KEY (product_id)
    REFERENCES catalog_products (id) ON DELETE RESTRICT,
  CONSTRAINT ck_releases_status CHECK (
    status IN ('draft', 'reviewing', 'approved', 'scheduled', 'published', 'offline', 'superseded')
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='商品发布包：不可变配置快照，发布/灰度/回滚的唯一单元';

-- ─────────────────────────────────────────────────────────────
-- 8. 营销产品组
-- ─────────────────────────────────────────────────────────────
CREATE TABLE catalog_product_groups (
  id         BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  name       VARCHAR(50) NOT NULL COMMENT '营销组名称',
  sort_order INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '排序值，越小越靠前',
  created_at DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_name (name),
  KEY idx_sort_id (sort_order, id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='营销产品组表，为会员等级折扣等营销规则提供商品分组';

-- ─────────────────────────────────────────────────────────────
-- 9. 营销产品组成员
-- ─────────────────────────────────────────────────────────────
CREATE TABLE catalog_product_group_items (
  id                         BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  marketing_product_group_id BIGINT UNSIGNED NOT NULL,
  product_id                 BIGINT UNSIGNED NOT NULL,
  created_at                 DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at                 DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_group_product (marketing_product_group_id, product_id),
  KEY idx_product (product_id),
  CONSTRAINT fk_mpgi_group FOREIGN KEY (marketing_product_group_id)
    REFERENCES catalog_product_groups (id) ON DELETE RESTRICT,
  CONSTRAINT fk_mpgi_product FOREIGN KEY (product_id)
    REFERENCES catalog_products (id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='营销产品组成员表，记录营销组包含的商品';

-- ─────────────────────────────────────────────────────────────
-- 10. 商品上游绑定
-- ─────────────────────────────────────────────────────────────
-- 旧 3 个跨域 FK（plugin_id → integration_plugins、
-- supplier_plugin_binding_id → supplier_plugin_bindings）按域隔离规则**不建 FK**，
-- 只存 ID；product_id 是域内外键，保留。
CREATE TABLE catalog_product_upstream_bindings (
  id                             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  product_id                     BIGINT UNSIGNED NOT NULL,
  supplier_plugin_binding_id     BIGINT UNSIGNED NOT NULL COMMENT '上游供应方插件绑定 ID（upstream 域，跨域只存 ID 不建 FK）',
  plugin_id                      BIGINT UNSIGNED NOT NULL COMMENT '插件 ID（plugin 域，跨域只存 ID 不建 FK）',
  provider_key                   VARCHAR(120) NOT NULL,
  upstream_product_id            VARCHAR(120) NOT NULL,
  upstream_product_snapshot_json JSON NULL,
  option_schema_json             JSON NULL,
  provision_policy_json          JSON NULL COMMENT '开通策略（含上游凭据引用时按上游加密规范处理）',
  auto_setup                     TINYINT NOT NULL DEFAULT 0 COMMENT '是否自动开通：0/1',
  status                         TINYINT UNSIGNED NOT NULL DEFAULT 1 COMMENT '绑定状态（旧值原样保留：1=启用）',
  last_synced_at                 DATETIME(3) NULL,
  last_sync_error                VARCHAR(500) NULL,
  created_at                     DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at                     DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_product_binding_upstream (product_id, supplier_plugin_binding_id, upstream_product_id),
  KEY idx_supplier_binding (supplier_plugin_binding_id),
  KEY idx_product_status (product_id, status),
  KEY idx_provider_status (provider_key, status),
  KEY idx_plugin_status (plugin_id, status),
  CONSTRAINT fk_pub_product FOREIGN KEY (product_id)
    REFERENCES catalog_products (id) ON DELETE RESTRICT,
  CONSTRAINT ck_pub_auto_setup CHECK (auto_setup IN (0, 1))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='商品上游绑定表，记录商品对应的上游商品、开通策略与同步状态';

-- ─────────────────────────────────────────────────────────────
-- 11. 服务实例（交易四表之一，无软删）
-- ─────────────────────────────────────────────────────────────
-- 旧 4 个跨域 FK（user_id → users、invoice_id → invoices、order_id → orders）
-- 按域隔离规则不建 FK；product_id 为域内 FK，保留。
-- provison_data 内的 connection_secret 是旧 Crypt::encryptString 密文
-- （MIGRATION-MAP §4 R-23⑨），ETL 必须解密后按新密钥重加密；列注释标明加密存储。
CREATE TABLE catalog_services (
  id                   BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT '服务实例自增主键',
  user_id              BIGINT UNSIGNED NOT NULL COMMENT '所属用户 ID（identity 域，跨域只存 ID 不建 FK）',
  product_id           BIGINT UNSIGNED NOT NULL COMMENT '关联商品 ID',
  order_id             BIGINT UNSIGNED NULL COMMENT '内部订单/开通投影 ID（billing 域，仅用于流程追踪，不建 FK）',
  invoice_id           BIGINT UNSIGNED NULL COMMENT '最近一次关联账单 ID（billing 域，不建 FK）',
  name                 VARCHAR(200) NOT NULL DEFAULT '' COMMENT '服务自定义名称',
  domain               VARCHAR(200) NOT NULL DEFAULT '' COMMENT '服务域名或主机名',
  billing_cycle        VARCHAR(20) NOT NULL COMMENT '计费周期',
  amount_cents         BIGINT NOT NULL COMMENT '服务续费/购买金额（分）；旧 amount DECIMAL(12,2) → 分',
  locked_pricing       JSON NULL COMMENT '锁定续费定价 JSON；NULL 表示跟随商品定价；金额键为整数分',
  renew_coupon_id      BIGINT UNSIGNED NULL COMMENT '续费持续优惠绑定的优惠券 ID（billing 域，跨域只存 ID 不建 FK）',
  renew_coupon_snapshot JSON NULL COMMENT '续费持续优惠参数快照（discount_type/discount_value/max_discount_amount 等）',
  status               TINYINT NOT NULL DEFAULT 0 COMMENT '服务状态：0 开通中 1 运行中 2 已暂停 3 已删除 4 异常',
  provision_data       JSON NULL COMMENT '开通和上游实例数据 JSON；**内含 connection_secret，加密存储**（需解密重加密迁移）',
  expires_at           DATETIME(3) NULL COMMENT '服务到期时间',
  auto_renew           TINYINT NOT NULL DEFAULT 0 COMMENT '是否自动续费：0 关闭 1 开启',
  suspended_reason     VARCHAR(200) NULL COMMENT '暂停原因',
  created_at           DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) COMMENT '创建时间',
  updated_at           DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3) COMMENT '更新时间',
  remark               VARCHAR(255) NULL COMMENT '服务备注',
  operator             VARCHAR(50) NULL COMMENT '操作人快照',
  trace_id             VARCHAR(64) NULL COMMENT '链路追踪号',
  provision_lease_token CHAR(48) NULL COMMENT '开通租约令牌，非空表示有执行者正在开通',
  provision_lease_until DATETIME(3) NULL COMMENT '开通租约到期时间，过期允许他人抢占',
  provision_attempts   INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '累计开通尝试次数',
  PRIMARY KEY (id),
  KEY idx_expires_at (expires_at),
  KEY idx_user_status_id (user_id, status, id),
  KEY idx_status_expires_id (status, expires_at, id),
  KEY idx_trace_id (trace_id),
  KEY idx_product (product_id),
  KEY idx_order (order_id),
  KEY idx_invoice (invoice_id),
  KEY idx_lease_until (provision_lease_until),
  CONSTRAINT fk_services_product FOREIGN KEY (product_id)
    REFERENCES catalog_products (id) ON DELETE RESTRICT,
  CONSTRAINT ck_services_status CHECK (status BETWEEN 0 AND 4),
  CONSTRAINT ck_services_auto_renew CHECK (auto_renew IN (0, 1)),
  CONSTRAINT ck_services_amount CHECK (amount_cents >= 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='服务实例表，记录用户已购买产品的生命周期、计费、上游和续费状态';

-- ─────────────────────────────────────────────────────────────
-- 12. 服务上游绑定（含上游账号与加密凭据快照）
-- ─────────────────────────────────────────────────────────────
-- 旧跨域 FK（plugin_id / supplier_plugin_binding_id）不建；
-- service_id 与 product_upstream_binding_id 为域内 FK，保留。
-- runtime_snapshot_json / connection_snapshot_json 内含上游凭据密文，
-- 属 R-23 加密存储点（MIGRATION-MAP §4），必须解密重加密后迁移。
CREATE TABLE catalog_service_upstream_bindings (
  id                           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  service_id                   BIGINT UNSIGNED NOT NULL,
  product_upstream_binding_id  BIGINT UNSIGNED NULL,
  supplier_plugin_binding_id   BIGINT UNSIGNED NULL COMMENT '上游供应方插件绑定 ID（upstream 域，跨域只存 ID 不建 FK）',
  plugin_id                    BIGINT UNSIGNED NOT NULL COMMENT '插件 ID（plugin 域，跨域只存 ID 不建 FK）',
  provider_key                 VARCHAR(120) NOT NULL,
  upstream_service_id          VARCHAR(120) NOT NULL,
  upstream_account_id          VARCHAR(120) NULL,
  runtime_snapshot_json        JSON NULL COMMENT '运行时快照；**含上游凭据，加密存储**',
  connection_snapshot_json     JSON NULL COMMENT '连接快照；**含上游凭据，加密存储**',
  status_snapshot              VARCHAR(60) NULL,
  last_synced_at               DATETIME(3) NULL,
  last_sync_error              VARCHAR(500) NULL,
  created_at                   DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at                   DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_service_plugin_upstream (service_id, plugin_id, upstream_service_id),
  KEY idx_product_upstream_binding (product_upstream_binding_id),
  KEY idx_supplier_binding (supplier_plugin_binding_id),
  KEY idx_provider_status (provider_key, status_snapshot),
  KEY idx_plugin_sync (plugin_id, last_synced_at),
  CONSTRAINT fk_sub_service FOREIGN KEY (service_id)
    REFERENCES catalog_services (id) ON DELETE RESTRICT,
  CONSTRAINT fk_sub_product_upstream FOREIGN KEY (product_upstream_binding_id)
    REFERENCES catalog_product_upstream_bindings (id) ON DELETE SET NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='服务上游绑定表，记录服务实例对应的上游服务账号与同步状态';

-- ─────────────────────────────────────────────────────────────
-- 13. 服务跟踪留言
-- ─────────────────────────────────────────────────────────────
-- 旧表无任何 FK；service_id 属域内，新增 FK 保证不悬空（服务行不物理删除）。
-- user_id / operator_id 属 identity 域，只存 ID；operator_name 为快照。
CREATE TABLE catalog_service_tracking_records (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  service_id    BIGINT UNSIGNED NOT NULL,
  user_id       BIGINT UNSIGNED NOT NULL COMMENT '跟踪人（identity 域，跨域只存 ID 不建 FK）',
  tracked_at    DATETIME(3) NOT NULL COMMENT '跟踪时间',
  content       TEXT NOT NULL COMMENT '留言内容',
  images        JSON NULL COMMENT '截图列表',
  operator_id   BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '操作管理员 ID（identity 域，0=无）',
  operator_name VARCHAR(64) NOT NULL DEFAULT '' COMMENT '操作管理员名称快照',
  created_at    DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at    DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_service_time (service_id, tracked_at),
  KEY idx_user (user_id),
  CONSTRAINT fk_str_service FOREIGN KEY (service_id)
    REFERENCES catalog_services (id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='服务跟踪留言表，记录用户针对服务提交的跟踪内容与图片';

-- ─────────────────────────────────────────────────────────────
-- 体验模板注册表（原误归 marketing，经 LEGACY-TABLES §7 冲突① 裁决归 catalog）
-- ─────────────────────────────────────────────────────────────
-- 裁决依据：它是商品购买页/控制台模板，被 catalog 的 product_types/products 引用；
-- MIGRATION-MAP.md:112 亦写 catalog.experience_templates。
-- 旧表 5 行，运行时在用（ProductRegistryController.php:82-150、
-- app/Services/ProductCatalog/TemplateRegistry.php:121-139），非半死表，
-- 见 docs/reviews/review-P0-2.md #10 与 docs/design/p1/LEGACY-TABLES.md §2.5。
-- kind 旧值只有 purchase/console（App\Models\ExperienceTemplate::KIND_*），故可收紧枚举。
CREATE TABLE catalog_experience_templates (
  id                        BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  kind                      VARCHAR(16) NOT NULL
                            COMMENT '模板类型：purchase 购买页 / console 控制台',
  template_key              VARCHAR(64) NOT NULL
                            COMMENT '模板键，如 compute / port_mapping / package（旧列名 `key`，保留字故改名）',
  name                      VARCHAR(64) NOT NULL COMMENT '展示名称',
  version                   INT UNSIGNED NOT NULL DEFAULT 1
                            COMMENT '模板版本，前端按此协商',
  schema_json               JSON NULL COMMENT '布局与槽位描述',
  component_whitelist_json  JSON NULL COMMENT '允许使用的注册组件键',
  checksum                  VARCHAR(64) NOT NULL DEFAULT ''
                            COMMENT 'schema 内容校验和',
  is_builtin                TINYINT(1) NOT NULL DEFAULT 0
                            COMMENT '是否内置模板（不可删除）',
  is_enabled                TINYINT(1) NOT NULL DEFAULT 1 COMMENT '是否启用',
  created_at                DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at                DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
                            ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 原索引 experience_templates_kind_key_unique（列 key → template_key，语义不变）
  UNIQUE KEY uk_kind_key (kind, template_key)
    COMMENT '原索引 experience_templates_kind_key_unique',
  -- 新增索引（旧库无）：TemplateRegistry 按 kind + is_enabled 全量取模板并缓存，
  -- 见 app/Services/ProductCatalog/TemplateRegistry.php:121-127。非复刻旧索引。
  KEY idx_kind_enabled (kind, is_enabled)
    COMMENT '新增：kind+is_enabled 取启用模板',
  CONSTRAINT ck_template_kind CHECK (kind IN ('purchase', 'console'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='体验模板注册表：购买页与控制台模板，kind+template_key 唯一，前端按 key 渲染';
