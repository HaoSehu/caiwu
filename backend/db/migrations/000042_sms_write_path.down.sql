-- 回滚 000042。
--
-- **必须先确认没有数据依赖新列**：`sms_templates.signature_id` 与
-- `sms_channel_routes.signature_id/template_id/category` 一旦被写入，
-- DROP COLUMN 会丢失「哪个模板绑了哪个签名」的业务关系，
-- 重建后只能靠人工核对恢复。
--
-- `sms_settings` 里是租户级防刷配置（黑名单、阈值），
-- DROP TABLE 会**直接关掉防刷**——回滚前必须导出。

DROP TABLE IF EXISTS sms_settings;

ALTER TABLE sms_signatures DROP COLUMN source_proof;

ALTER TABLE sms_channels DROP COLUMN endpoint;

ALTER TABLE sms_channel_routes
  DROP KEY idx_route_template,
  DROP KEY idx_route_signature,
  DROP CONSTRAINT ck_sms_route_category,
  DROP COLUMN category,
  DROP COLUMN template_id,
  DROP COLUMN signature_id;

ALTER TABLE sms_templates
  DROP KEY idx_template_signature,
  DROP COLUMN signature_id;
