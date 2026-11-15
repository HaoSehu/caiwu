<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Schema;

/**
 * 补齐两张「已执行删除迁移、但被 2026-11-11 整库回灌带回」的表的表注释。
 *
 * 背景：`operation_logs` / `agent_applications` 的删除迁移已在账本（batch 112），
 * 但 2026-11-11 01:16 的整库回灌在 DROP 之后又重建了同名表（binlog
 * mysql-bin.000117 可见 `DROP TABLE IF EXISTS operation_logs` 紧随 `CREATE TABLE`）。
 * 重新导出 schema baseline 后，这两张无注释的表随之进入测试库，触发
 * `DatabaseTableCommentCoverageTest`（断言所有基础表必须有中文注释）。
 *
 * 本迁移只补注释（`ALTER TABLE ... COMMENT`，MySQL 8 元数据级操作，不重建表、
 * 不改数据、不动索引），不改变「这两张表待人工确认后 DROP」的结论：
 * 在 DROP 之前补注释，既能让注释覆盖率断言真实反映现状，也避免用放宽测试的方式绕过。
 *
 * 幂等：先读 information_schema 比较，一致则跳过；表不存在则跳过。
 */
return new class extends Migration
{
    /**
     * @var array<string, string>
     */
    private const COMMENTS = [
        'operation_logs' => '旧版操作日志表（已退役，零业务写入）：2026-10-25 删除后被整库回灌带回，待人工确认后删除',
        'agent_applications' => '旧版代理商入驻申请表（已退役，零业务写入）：曾含明文 API Key，删除后被回灌带回，待人工确认后删除',
    ];

    public function up(): void
    {
        $this->apply();
    }

    public function down(): void
    {
        // 注释属说明性元数据，回滚时保留，避免丢失「该表已退役」的说明。
    }

    private function apply(): void
    {
        foreach (self::COMMENTS as $table => $comment) {
            if (! Schema::hasTable($table)) {
                continue;
            }

            $current = DB::table('information_schema.TABLES')
                ->where('TABLE_SCHEMA', DB::getDatabaseName())
                ->where('TABLE_NAME', $table)
                ->value('TABLE_COMMENT');

            if ((string) $current === $comment) {
                continue;
            }

            DB::statement(sprintf('ALTER TABLE `%s` COMMENT = %s', $table, DB::getPdo()->quote($comment)));
        }
    }
};
