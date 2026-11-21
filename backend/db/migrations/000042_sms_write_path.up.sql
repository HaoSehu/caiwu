-- sms 写路径所需的列与表
--
-- 背景：000019_sms.up.sql 建表时只考虑了**只读查询**（本域首批实现
-- 15 个只读端点）。实现 43 个写端点时逐条比对 openapi schema 才发现
-- 若干字段无处落库。本迁移只补「无法用现有列等价表达」的部分。
--
-- # 判定原则
--
-- 能用现有列等价推导的，**不加列**（避免双真源）：
--   - `SmsChannelRoute.scope`：由 `user_id IS NULL`（platform）与否（tenant）推导
--   - `SmsChannel.enabled`：由 `status` 推导
--   - `SmsChannel.driver`：等价于 `provider_key`
--   - `SmsTemplate.category`：由 `scene` 映射（verify→verification 等）
--
-- 无法等价表达的，**必须加列**（否则只能用 remark 之类的字段混用，
-- 那会在生产上造成「审核意见」与「资质说明」互相覆盖）：
--   - `sms_templates.signature_id`：模板必须绑定签名，否则发信时不知道用哪个签名
--   - `sms_channel_routes.signature_id/template_id/category`：路由规则按签名/模板匹配
--   - `sms_channels.endpoint`：上游 API 地址
--   - `sms_signatures.source_proof`：资质证明（审核必看），与申请备注语义不同
--
-- # 凭据的处置
--
-- `sms_channels.credentials` **不落本表**：000019 头部注释说「本域 13 张表
-- 无密文列，故不需要 platform_secrets 收敛」——该结论对写路径已不成立。
-- 凭据写入 `platform_secrets`（`owner_kind='sms_channel'`，`secret_name='credentials'`），
-- 与其它域的密钥同一套生命周期（轮换、审计、最小权限读取）。
-- 本迁移同步修正 000019 的那条注释。

-- ── 1. 模板绑定签名 ──────────────────────────────────────────────────
ALTER TABLE sms_templates
  ADD COLUMN signature_id BIGINT UNSIGNED NULL
    COMMENT '绑定签名（sms_signatures.id，跨域不建 FK）；NULL=未绑定，提交上游前必须填写';

ALTER TABLE sms_templates
  ADD KEY idx_template_signature (signature_id);

-- ── 2. 路由规则匹配签名/模板/类目 ────────────────────────────────────
ALTER TABLE sms_channel_routes
  ADD COLUMN signature_id BIGINT UNSIGNED NULL
    COMMENT '按签名匹配（sms_signatures.id）；NULL=不限',
  ADD COLUMN template_id BIGINT UNSIGNED NULL
    COMMENT '按模板匹配（sms_templates.id）；NULL=不限',
  ADD COLUMN category VARCHAR(16) NULL
    COMMENT '按类目匹配：verification / notification / marketing；NULL=不限';

ALTER TABLE sms_channel_routes
  ADD CONSTRAINT ck_sms_route_category
    CHECK (category IS NULL OR category IN ('verification','notification','marketing'));

ALTER TABLE sms_channel_routes
  ADD KEY idx_route_signature (signature_id),
  ADD KEY idx_route_template (template_id);

-- ── 3. 渠道上游地址 ──────────────────────────────────────────────────
ALTER TABLE sms_channels
  ADD COLUMN endpoint VARCHAR(255) NULL
    COMMENT '上游网关 API 地址；凭据另存 platform_secrets，不在此列';

-- ── 4. 签名资质证明 ──────────────────────────────────────────────────
--
-- 与 `remark` 分开：remark 是「申请备注」（用户填），
-- source_proof 是「资质材料」（审核员看，如营业执照/授权书编号）。
-- 混用会让用户在改备注时把资质说明覆盖掉，审核员就失去了判断依据。
ALTER TABLE sms_signatures
  ADD COLUMN source_proof VARCHAR(500) NOT NULL DEFAULT ''
    COMMENT '资质证明材料（营业执照号/授权书编号等）；与 remark 语义不同';

-- ── 5. 租户级设置（防刷黑名单、观察期默认值）─────────────────────────
--
-- 为什么不能复用 platform_settings：那张表是**平台级**键值
-- （无 user_id 维度）。防刷黑名单需要「租户可覆盖平台默认」的两级结构，
-- 塞进平台表就得把 user_id 编码进 group_key（`sms:blocklist:508`），
-- 那样按租户查询要 LIKE 扫描，且无法用唯一键约束。
CREATE TABLE sms_settings (
  id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id     BIGINT UNSIGNED NULL COMMENT 'NULL=平台默认；非 NULL=该租户的覆盖值',
  setting_key VARCHAR(64) NOT NULL COMMENT '如 blocklist / smart_check_threshold / observation_days',
  value_json  JSON NOT NULL,
  created_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 唯一键含 user_id，但 MySQL 的唯一索引把多个 NULL 视为互不相等——
  -- 平台默认行（user_id IS NULL）会因此可以重复插入。
  -- 用生成列把 NULL 折叠成 0 来避免这个陷阱。
  default_scope_key BIGINT UNSIGNED
    GENERATED ALWAYS AS (COALESCE(user_id, 0)) STORED
    COMMENT '仅用于唯一键：把 NULL 折叠成 0，防止平台默认行重复',
  UNIQUE KEY uk_scope_key (default_scope_key, setting_key),
  KEY idx_user (user_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='短信租户级设置：平台默认 + 租户覆盖两级';

-- ── 6. 修正 000019 的过时结论 ────────────────────────────────────────
--
-- 原文：「本域 13 张表无密文列，故不需要 platform_secrets 收敛」
-- 现在：渠道凭据走 platform_secrets（owner_kind='sms_channel'）。
-- 迁移文件本身不可编辑（已执行），因此把订正写在这里，并在
-- docs/architecture/database-schema.md 同步。
