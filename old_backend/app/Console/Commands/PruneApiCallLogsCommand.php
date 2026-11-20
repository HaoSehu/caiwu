<?php

declare(strict_types=1);

namespace App\Console\Commands;

use App\Models\ApiCallLog;
use App\Support\SchemaMetadataCache;
use Illuminate\Console\Command;
use Illuminate\Support\Carbon;

/**
 * 清理超期开放 API 调用记录（config/open_api.php 的 retention_days 承诺的命令）。
 *
 * api_call_logs 随调用量线性增长，超期行只对「最近 90 天调用排查」有价值；
 * 默认 dry-run 只统计，--execute 才真正删除，与 finance:prune-operations 的口径一致。
 */
class PruneApiCallLogsCommand extends Command
{
    protected $signature = 'open-api:prune-call-logs
        {--execute : 真正删除（默认 dry-run 只统计）}
        {--days= : 覆盖保留天数（默认取 config open_api.retention_days）}';

    protected $description = '清理过期开放 API 调用记录（默认 dry-run）';

    public function handle(): int
    {
        if (! SchemaMetadataCache::hasTable('api_call_logs')) {
            $this->error('api_call_logs 表不存在');

            return self::FAILURE;
        }

        $days = (int) ($this->option('days') ?: config('open_api.retention_days', 90));
        if ($days <= 0) {
            $this->error('保留天数必须大于 0');

            return self::FAILURE;
        }

        $cutoff = Carbon::now()->subDays($days);
        $query = ApiCallLog::query()->where('created_at', '<', $cutoff);
        $candidates = (clone $query)->count();

        if (! (bool) $this->option('execute')) {
            $this->info(sprintf('dry-run：%d 条早于 %s 的调用记录待清理（保留 %d 天）', $candidates, $cutoff->toDateTimeString(), $days));

            return self::SUCCESS;
        }

        $deleted = 0;
        $query->orderBy('id')->chunkById(500, function ($rows) use (&$deleted): void {
            $deleted += ApiCallLog::query()->whereIn('id', $rows->pluck('id')->all())->delete();
        });

        $this->info(sprintf('已清理 %d 条调用记录（保留 %d 天）', $deleted, $days));

        return self::SUCCESS;
    }
}
