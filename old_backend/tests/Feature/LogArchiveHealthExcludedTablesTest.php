<?php

declare(strict_types=1);

namespace Tests\Feature;

use Illuminate\Foundation\Testing\DatabaseTransactions;
use Illuminate\Support\Facades\Artisan;
use Illuminate\Support\Facades\DB;
use Tests\TestCase;

/**
 * 归档健康判定语义：excluded_tables（审计/主数据表）永久在线，超期积压只做
 * 可见性输出，不得降级 status；白名单日志表超期仍必须 warning。
 */
class LogArchiveHealthExcludedTablesTest extends TestCase
{
    use DatabaseTransactions;

    private function clearWhitelistBacklog(): void
    {
        $retentionDays = (int) config('log_archive.retention_days', 30);
        $schema = DB::getSchemaBuilder();

        foreach (array_keys((array) config('log_archive.tables', [])) as $table) {
            if (! $schema->hasTable($table)) {
                continue;
            }
            if (! in_array('created_at', $schema->getColumnListing($table), true)) {
                continue;
            }
            DB::table($table)
                ->where('created_at', '<', now()->subDays($retentionDays))
                ->delete();
        }
    }

    private function seedAudit(string $batchId, string $status, \DateTimeInterface $finishedAt): void
    {
        DB::table('archive_audit_logs')->insert([
            'batch_id' => $batchId,
            'table_name' => 'activity_logs',
            'mode' => 'archive',
            'row_count' => 0,
            'status' => $status,
            'finished_at' => $finishedAt,
            'created_at' => $finishedAt,
        ]);
    }

    /** @return array<string, mixed> */
    private function health(): array
    {
        $exit = Artisan::call('db:logs:archive:health', ['--json' => true]);

        $payload = json_decode(Artisan::output(), true, 512, JSON_THROW_ON_ERROR);
        $this->assertIsArray($payload);
        // 命令对 critical 返回非零退出码，其余状态返回 0。
        $this->assertSame(($payload['status'] ?? null) === 'critical' ? 1 : 0, $exit);

        return $payload;
    }

    public function test_excluded_table_backlog_does_not_degrade_health_status(): void
    {
        $this->clearWhitelistBacklog();
        // archive_audit_logs 属于 excluded_tables；100 天前的记录只应出现在
        // 可见性字段里，不能把整体状态降级为 warning。
        $this->seedAudit('excluded-old', 'completed', now()->subDays(100));
        $this->seedAudit('recent-success', 'completed', now()->subMinute());

        $payload = $this->health();

        $this->assertGreaterThan(0, (int) ($payload['excluded_eligible_rows'] ?? 0));
        $this->assertSame(0, (int) ($payload['total_eligible_rows'] ?? -1));
        $this->assertSame('healthy', $payload['status'] ?? null);
    }

    public function test_whitelist_backlog_still_degrades_health_status(): void
    {
        $this->clearWhitelistBacklog();
        $this->seedAudit('recent-success', 'completed', now()->subMinute());

        DB::table('activity_logs')->insert([
            'actor_type' => 'system',
            'actor_name' => '',
            'module' => 'test',
            'action' => 'health-warning',
            'description' => 'whitelist backlog',
            'created_at' => now()->subDays(100),
            'updated_at' => now()->subDays(100),
        ]);

        $payload = $this->health();

        $this->assertGreaterThan(0, (int) ($payload['total_eligible_rows'] ?? 0));
        $this->assertSame('warning', $payload['status'] ?? null);
    }

    public function test_failure_after_success_is_critical(): void
    {
        $this->clearWhitelistBacklog();
        $this->seedAudit('recent-success', 'completed', now()->subDays(2));
        $this->seedAudit('recent-failure', 'failed', now()->subMinute());

        $payload = $this->health();

        $this->assertSame('critical', $payload['status'] ?? null);
    }
}
