-- 回滚 000041：删除本迁移新建的 7 张表。
--
-- **顺序与建表相反**：`platform_schedule_task_runs` 引用了 `platform_schedule_ticks`
-- 的 id（逻辑引用，不是外键），但没有外键约束，所以顺序其实不影响。
-- 仍按反序写，便于读者对照。
--
-- 注意：这些表若已有数据，DROP 会**永久销毁**审计/调度/网关日志。
-- 回滚前必须先导出（`platform_activity_logs` 与 `billing_gateway_logs`
-- 是事后追责的证据来源）。

DROP TABLE IF EXISTS marketing_product_group_items;
DROP TABLE IF EXISTS billing_gateway_logs;
DROP TABLE IF EXISTS platform_schedule_task_runs;
DROP TABLE IF EXISTS platform_schedule_run_logs;
DROP TABLE IF EXISTS platform_schedule_ticks;
DROP TABLE IF EXISTS platform_automation_logs;
DROP TABLE IF EXISTS platform_activity_logs;
DROP TABLE IF EXISTS platform_settings;
