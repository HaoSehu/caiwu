<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Schema;

/**
 * 索引治理批次 1：三条前缀冗余索引转 INVISIBLE 灰度观察（数据库全域审查 §C 索引清单）。
 *
 * 依据（2026-11-15 实库实测，information_schema.STATISTICS）：
 * - `api_call_logs.api_call_logs_api_key_id_index(api_key_id)` 是
 *   `api_call_logs_key_time_index(api_key_id, created_at)` 的最左前缀；
 * - `api_call_logs.api_call_logs_user_id_index(user_id)` 是
 *   `api_call_logs_user_time_index(user_id, created_at)` 的最左前缀；
 * - `invoices.invoices_service_id_idx(service_id)` 是
 *   `invoices_service_status_id_idx(service_id, status, id)` 的最左前缀。
 * 三条均为非唯一二级索引，且覆盖它们的复合索引同为非唯一：优化器可用后者完成
 * 前者能做的全部访问路径（EXPLAIN 实测两条 api_call_logs 查询已各自命中复合索引，
 * invoices 单列查询在灰度期由复合索引兜底）。
 *
 * 为什么先 INVISIBLE 而不是直接 DROP：INVISIBLE 只改元数据（不重建表、秒级、可秒回），
 * 灰度一轮完整回归 + 前端构建后确认无回归，再由后续独立迁移 DROP。
 *
 * 幂等与回滚：重复执行时 `IS_VISIBLE='NO'` 的行自然跳过；`down()` 恢复 VISIBLE。
 * 表/索引不存在时跳过，符合迁移只追加与守卫要求。
 */
return new class extends Migration
{
    /**
     * @var array<string, list<string>>
     */
    private const TARGETS = [
        'api_call_logs' => [
            'api_call_logs_api_key_id_index',
            'api_call_logs_user_id_index',
        ],
        'invoices' => [
            'invoices_service_id_idx',
        ],
    ];

    public function up(): void
    {
        $this->setVisibility('NO');
    }

    public function down(): void
    {
        $this->setVisibility('YES');
    }

    private function setVisibility(string $visibility): void
    {
        foreach (self::TARGETS as $table => $indexes) {
            if (! Schema::hasTable($table)) {
                continue;
            }

            foreach ($indexes as $index) {
                if (! $this->indexExists($table, $index)) {
                    continue;
                }

                $current = DB::table('information_schema.STATISTICS')
                    ->where('TABLE_SCHEMA', DB::getDatabaseName())
                    ->where('TABLE_NAME', $table)
                    ->where('INDEX_NAME', $index)
                    ->value('IS_VISIBLE');

                if (strtoupper((string) $current) === $visibility) {
                    continue;
                }

                DB::statement(sprintf(
                    'ALTER TABLE `%s` ALTER INDEX `%s` %s',
                    $table,
                    $index,
                    $visibility === 'NO' ? 'INVISIBLE' : 'VISIBLE',
                ));
            }
        }
    }

    private function indexExists(string $table, string $index): bool
    {
        return DB::table('information_schema.STATISTICS')
            ->where('TABLE_SCHEMA', DB::getDatabaseName())
            ->where('TABLE_NAME', $table)
            ->where('INDEX_NAME', $index)
            ->exists();
    }
};
