-- upstream 域建表：供应商主数据 + 供应商插件绑定
--
-- 取证来源（唯一结构真源）：
--   backend/database/schema/mysql-schema.sql:2595-2647
--     · supplier_plugin_bindings（:2598-2624，旧 AUTO_INCREMENT=105）
--     · suppliers               （:2630-2646，旧 AUTO_INCREMENT=93）
-- 表名映射：docs/TABLE-MAP.md:34-35
--   suppliers                → upstream_suppliers
--   supplier_plugin_bindings → upstream_supplier_plugin_bindings
--
-- 建模裁决（逐条有据）：
--   1. 本域**无金额列**：旧两表均无余额/单价/金额字段，供应商余额由上游实时返回
--      （API SupplierBalance），不落库。若二期引入余额快照，一律 `*_cents BIGINT`，
--      禁 DECIMAL / FLOAT（SCHEMA-DESIGN §0 原则 2）。
--   2. 外键仅限域内（SCHEMA-DESIGN §0 原则 9）：
--      · 保留 supplier_id → upstream_suppliers(id)（域内，旧同名 FK
--        `supplier_plugin_bindings_supplier_id_foreign`，mysql-schema.sql:2623）。
--      · **不建** plugin_id → integration_plugins(id) 的跨域 FK
--        （旧 `supplier_plugin_bindings_plugin_id_foreign`，:2622）；plugin 域
--        由 00022_plugin 建表，建 FK 会让迁移顺序互相依赖。仅存 ID + 逻辑外键注释。
--   3. 加密列 `secret_json` 沿用旧列名与行内形态（LONGTEXT），列注释标「加密存储」。
--      内容含 api_key / web_session_cookie / provider_config 等，禁止明文落库
--      （UpstreamBindingWriter.php:57-79；web_session_cookie 允许 4000 字符，
--      :326）。二期按 docs/design/p1/ENCRYPTED-SECRETS.md §2.6 收敛为
--      `platform_secrets` 逐键，scope=`upstream.supplier.<id>.<key>`（形态 A，
--      无行=未配置）。本次迁移不改存储形态，避免 ETL 双写。
--      允许 NULL = 该绑定尚未配置凭据；「有行但解密失败」必须由应用层 fail-fast
--      区分，禁止回写 NULL/空串（ENCRYPTED-SECRETS §1.3 D1、P0 R-23）。
--   4. 不写触发器：本机 DB 用户无 SUPER 权限（MySQL error 1419），触发器会让
--      migrate up 失败（见 000001_init_finance.up.sql 第 9 节分层方案）。
--   5. 软删：旧两表**均无 deleted_at**，本域不是软删域；停用用 status=0
--      （SCHEMA-DESIGN §0 原则 7）。不新增 deleted_at。
--   6. 索引与唯一约束按旧库逐一保留，改名后在 COMMENT 注明原索引名。
--      旧库已删除的 `backfill_batch_id` 列与 `supplier_plugin_backfill_batch_idx`
--      索引（backend/database/migrations/2026_10_25_110300_drop_backfill_trace_columns.php:29）
--      不再重建。
--   7. 时间列：旧两表 created_at / updated_at 均为 `timestamp NULL DEFAULT NULL`
--      （mysql-schema.sql:2616-2617、2641-2642）。新列保持**可空**并保留
--      `DEFAULT CURRENT_TIMESTAMP(3)` 仅供新写入生效；历史 NULL 必须原样带入，
--      不得在 ETL 中伪造为迁移时刻（同 000011_catalog.up.sql 头部原则 2、
--      000016_ticket.up.sql:21-22）。时间一律 DATETIME(3)、UTC 存储。
--   8. ETL 提示：两表 ID 均被历史行引用（catalog_product_upstream_bindings.
--      supplier_plugin_binding_id、catalog 的 supplier_id 等），迁移必须**显式写入旧 id**；
--      载入完成后建议 `ALTER TABLE ... AUTO_INCREMENT = 105/93` 保留旧序列，
--      避免复用已被历史行引用、但主键已不存在的 id。
--   9. 值域取证：
--      · suppliers.status：0=停用 1=启用（UpsertSupplierRequest.php:67 `in:0,1`、
--        ListSuppliersRequest.php:23；UpdateSupplierStatusRequest 收 boolean）。
--        旧列为 `tinyint`（有符号），此处保持 TINYINT。
--      · bindings.status：0=停用 1=启用（UpstreamBindingWriter.php:67 取自
--        bindingPayload / 既有行 / supplier.status；旧列为 `tinyint unsigned`）。
--      · bindings.environment：旧默认 'production'；取值来自 provider 配置，
--        非闭集，故不加 CHECK（UpstreamBindingWriter.php:66、:242）。
--      · bindings.last_check_status：应用只写 'success' / 'failed'
--        （AdminConfigurationV2QueryService.php:965-985），旧列宽 30，故保留
--        VARCHAR(30) 不加 CHECK（历史可能含其它词）。
--      · bindings.provider_key：闭集由 ProviderRegistry::keys() 提供，随插件增减，
--        不适合落成 DB CHECK（UpsertSupplierRequest.php:48）。

-- 1. 供应商主数据
CREATE TABLE upstream_suppliers (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  name          VARCHAR(120) NOT NULL COMMENT '供应商名称',
  code          VARCHAR(50)  NOT NULL COMMENT '供应商标识编码，全局唯一',
  contact_name  VARCHAR(60)  NULL COMMENT '联系人',
  contact_phone VARCHAR(30)  NULL COMMENT '联系电话',
  contact_email VARCHAR(100) NULL COMMENT '联系邮箱',
  website       VARCHAR(255) NULL COMMENT '官网地址',
  status        TINYINT NOT NULL DEFAULT 1 COMMENT '0=停用 1=启用',
  sort_order    INT NOT NULL DEFAULT 0 COMMENT '列表排序，升序',
  notes         TEXT NULL COMMENT '备注',
  -- 旧库两列均可空（mysql-schema.sql:2641-2642）；历史 NULL 原样带入，不伪造时间。
  created_at    DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at    DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3)
                ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_code (code)
    COMMENT '原 suppliers_code_unique',
  KEY idx_status_sort (status, sort_order)
    COMMENT '原 suppliers_status_sort_order_index；管理端按状态筛选 + 排序',
  CONSTRAINT ck_supplier_status CHECK (status IN (0, 1))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='供应商表，记录供应商编码、联系方式、启用状态与备注';

-- 2. 供应商插件绑定（供应商 × 插件 × 环境）
CREATE TABLE upstream_supplier_plugin_bindings (
  id               BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  supplier_id      BIGINT UNSIGNED NOT NULL COMMENT '所属供应商；域内 FK',
  plugin_id        BIGINT UNSIGNED NOT NULL
                   COMMENT '插件域 integration_plugins.id；跨域只存 ID，不建 FK',
  provider_key     VARCHAR(120) NOT NULL COMMENT '上游 provider 标识，闭集见 ProviderRegistry::keys()',
  environment      VARCHAR(30) NOT NULL DEFAULT 'production'
                   COMMENT '运行环境：production/sandbox/...（一个插件可按环境多绑）',
  status           TINYINT UNSIGNED NOT NULL DEFAULT 1 COMMENT '0=停用 1=启用',
  priority         INT NOT NULL DEFAULT 0 COMMENT '同 provider 下的路由优先级，数值大优先',
  base_url         VARCHAR(255) NULL COMMENT '上游 API 基地址',
  account_name     VARCHAR(120) NULL COMMENT '上游账号名（明文标识，非密钥）',
  config_json      JSON NULL COMMENT '非敏感插件配置（legacy_supplier_code / provider_config_present / source）',
  -- 加密存储：整块 JSON 密文（旧系统 Laravel Crypt 信封；新系统写 cw1 信封）。
  -- 内容含 api_key / web_session_cookie / provider_config 等，禁止明文落库。
  -- 二期收敛为 platform_secrets，scope=`upstream.supplier.<id>.<key>`
  -- （docs/design/p1/ENCRYPTED-SECRETS.md §2.6，形态 A：无行=未配置）。
  -- 允许 NULL = 该绑定尚未配置凭据；「已配置但打不开」必须 fail-fast，禁止回写 NULL。
  secret_json      LONGTEXT NULL COMMENT '加密存储：凭据 JSON 密文，禁止明文；指向 platform_secrets 方案',
  has_secret_json  JSON NULL COMMENT '派生投影：各密钥键是否存在（仅布尔，不含密文）',
  last_checked_at  DATETIME(3) NULL COMMENT '最近一次连通性检查时间',
  last_check_status VARCHAR(30) NULL COMMENT '最近检查结果：success/failed/...（应用只写前两者）',
  last_check_error VARCHAR(500) NULL COMMENT '最近检查失败摘要，不含凭据（应用截断 500）',
  created_by       BIGINT UNSIGNED NULL COMMENT '创建人 admin id（identity 域，不建 FK）',
  updated_by       BIGINT UNSIGNED NULL COMMENT '最后修改人 admin id（identity 域，不建 FK）',
  -- 旧库两列均可空（mysql-schema.sql:2616-2617）；历史 NULL 原样带入，不伪造时间。
  created_at       DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at       DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3)
                   ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_supplier_plugin_env (supplier_id, plugin_id, environment)
    COMMENT '原 supplier_plugin_unique；同供应商同插件同环境只允许一条绑定',
  KEY idx_provider_status (provider_key, status)
    COMMENT '原 supplier_plugin_provider_status_idx；按 provider 选可用绑定',
  KEY idx_plugin_status (plugin_id, status)
    COMMENT '原 supplier_plugin_plugin_status_idx；按插件反查绑定',
  CONSTRAINT fk_binding_supplier FOREIGN KEY (supplier_id)
    REFERENCES upstream_suppliers (id) ON DELETE RESTRICT,
  -- 逻辑外键（不建 FK）：plugin_id → plugin_integration_plugins(id)，见头部裁决 2。
  CONSTRAINT ck_binding_status CHECK (status IN (0, 1))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='供应商插件绑定表，记录供应商接入的插件、环境、优先级与连通状态';
