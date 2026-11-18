-- serviceconsole 域初始化
--
-- 结构真源：backend/database/schema/mysql-schema.sql:455-469（CREATE TABLE `customer_menu_profiles`）
-- 建表来源：backend/database/migrations/2026_11_14_000003_add_customer_type_and_menu_profiles.php:32-43
-- 表名映射：docs/TABLE-MAP.md:56（customer_menu_profiles → serviceconsole_customer_menu_profiles）
--
-- 本域只负责「控制台菜单模板」这一份数据；服务详情 / 电源 / 重装 / VNC / NAT /
-- 安全组 / 流量包 / 升降配 的持久化能力在 catalog 的 service_* 与 provisioning 的
-- *_snapshots 表，不在此重复建表（见 docs/DOMAIN-MODEL.md:431）。
--
-- 金额：本表无金额列。
-- 触发器：不写。实测本机 DB 用户无 SUPER 权限，CREATE TRIGGER 报 error 1419
-- （见 000001_init_finance.up.sql 末尾注释），写入迁移会让 migrate up 直接失败。
-- 跨域外键：不建。customer_type 指向 identity_users.customer_type，跨域只经 api.go /
-- 领域事件，且旧库本表也无外键，ETL 不受影响。
--
-- 存量：旧库实测 0 行（docs/MIGRATION-MAP.md:113），直接拷贝即可。

CREATE TABLE serviceconsole_customer_menu_profiles (
  id                   BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  -- 商业分群：personal / enterprise / channel（CustomerMenuProfile.php:23-27，
  -- docs/DOMAIN-MODEL.md:336）。**不加枚举 CHECK**：旧写入口
  -- ProductRegistryController::saveMenuProfile 直接接受路径参数 customerType、
  -- 未做枚举校验，DB 若比写路径更严会让原本可成功的请求失败。取值范围由
  -- 应用层（identity 域）负责，schema 只保证长度。
  customer_type        VARCHAR(16) NOT NULL COMMENT '对应 identity_users.customer_type：personal/enterprise/channel',
  menu_keys_json       JSON NOT NULL COMMENT '菜单键数组，按顺序下发；前端按 key 映射静态路由',
  action_whitelist_json JSON NULL COMMENT '该分群允许的动作键数组；NULL=不额外限制，按能力与状态判定',
  version              INT UNSIGNED NOT NULL DEFAULT 1 COMMENT '模板版本，进缓存键；每次保存自增',
  created_at           DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at           DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_customer_type (customer_type),
  -- 菜单键必须是数组：新版写路径校验 menu_keys 为 array（ProductRegistryController.php:242），
  -- 读取路径按数组遍历（CustomerMenuProfile::menuKeysFor）。旧代码用 (array) 强转容忍
  -- 标量，但存量 0 行，收紧到数组不会阻断 ETL。
  CONSTRAINT ck_menu_keys_array CHECK (JSON_TYPE(menu_keys_json) = 'ARRAY'),
  -- 白名单可为 NULL（= 不额外限制），非 NULL 必须是数组。
  CONSTRAINT ck_action_whitelist_array CHECK (
    action_whitelist_json IS NULL OR JSON_TYPE(action_whitelist_json) = 'ARRAY'
  ),
  CONSTRAINT ck_version_positive CHECK (version >= 1)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='客户类型菜单模板：后端下发菜单键，前端按 key 映射静态路由';
