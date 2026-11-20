<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Support\Facades\Schema;

/**
 * 删除三张「已执行删除迁移、却被 2026-11-11 整库回灌带回」的退役表。
 *
 * 背景与证据（详见 docs/执行计划/进行中/数据库全域审查与治理-2026-11-15.md）：
 * - `operation_logs`（1848 行）：2026-10-25 的 2026_10_25_110000 已 DROP 并经账本记录，
 *   但 2026-11-11 01:16 的整库回灌在 DROP 之后又重建了同名表（binlog
 *   mysql-bin.000117 中 `DROP TABLE IF EXISTS operation_logs` 紧随 `CREATE TABLE`）。
 *   日志中心真源早已切到 activity_logs / admin_login_logs / gateway_logs 等，
 *   本表业务零读写；仅 `MigrateServiceLifecycleLogsCommand` 与
 *   `ServiceMigrationService::deriveServiceLifecycleLogPayloads()` 引用，且该命令受
 *   `RefusesLegacyMigrationExecution` 硬拒绝、永不执行。
 * - `product_groups`（43 行）：2026-08-14 / 2026-10-10 两次 DROP 迁移已执行；商品分类
 *   真源是 first/second/third_product_groups 三层实体表（products.product_group_id
 *   指向 third_product_groups）。表内仅自引用外键 product_groups_parent_fk。
 * - `agent_applications`（0 行）：2026-10-21 的 000023 已删除；无模型、无代码引用，
 *   曾是「代理商入驻申请」未上线功能，含历史明文 api_key 列。
 *
 * 数据已归档（不依赖本迁移的回滚能力）：
 * - 全库备份：idc-before-drop.sql.gz（2026-11-15 12:41，9.5MB）
 * - 明细 JSON：storage/app/archives/operation_logs_*.json（1848 行）、
 *   product_groups_*.json（43 行），由 `php backend/scripts/archive_retired_tables.php --execute` 产出
 *
 * 因此 down() 不重建表结构：历史数据只存在于上述备份与归档中，伪造一个空表会被误当
 * 「表还在、只是没数据」。需要恢复时按备份/归档导入，并在执行计划留痕。
 *
 * 幂等：表不存在则跳过（回灌前的正常环境本就没有这些表）。
 */
return new class extends Migration
{
    /**
     * @var list<string>
     */
    private const RETIRED_TABLES = [
        'operation_logs',
        'product_groups',
        'agent_applications',
    ];

    public function up(): void
    {
        // 先删有外键指向的一方：product_groups 有自引用外键，MySQL 允许同表自引用随表删除。
        // agent_applications 有指向 users 的外键（子表方向），删除不受影响。
        foreach (self::RETIRED_TABLES as $table) {
            if (! Schema::hasTable($table)) {
                continue;
            }

            Schema::drop($table);
        }
    }

    public function down(): void
    {
        // 不重建结构：这三张表的数据只在 idc-before-drop.sql.gz 与 storage/app/archives/*.json 中，
        // 空表重建会制造「表存在但数据没了」的假象。恢复路径见类注释。
    }
};
