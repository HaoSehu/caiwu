<?php

declare(strict_types=1);

namespace App\Services\Client\V2;

use App\Models\ApiCallLog;
use App\Support\Concerns\FiltersDateRange;
use App\Support\Pagination;
use App\Support\SchemaMetadataCache;
use Illuminate\Contracts\Pagination\LengthAwarePaginator;
use Illuminate\Database\Eloquent\Builder;
use Illuminate\Pagination\LengthAwarePaginator as Paginator;

/**
 * 开放 API 调用记录查询（控制台密钥详情与开放 API 的 /call-logs 共用）。
 *
 * 一切查询按 user_id 收敛：api_key_id 过滤只是附加条件，不带 user_id 的调用不存在。
 * 表不存在时返回空分页（迁移前/升级窗口的空转口径），不抛异常。
 */
class ApiCallLogQueryService
{
    use FiltersDateRange;

    /**
     * @param  array<string, mixed>  $filters  api_key_id / method / status / start_date / end_date / page_size
     */
    public function paginate(int $userId, array $filters): LengthAwarePaginator
    {
        if (! SchemaMetadataCache::hasTable('api_call_logs')) {
            return $this->emptyPaginator($filters);
        }

        $query = ApiCallLog::query()
            ->where('user_id', $userId)
            ->orderByDesc('id');

        $this->applyFilters($query, $filters);
        $this->applyDateFilter($query, $filters, 'created_at');

        return $query->paginate($this->pageSize($filters));
    }

    /**
     * 只按单个密钥收敛（密钥详情页用），仍带 user_id 双条件防止越权。
     *
     * @param  array<string, mixed>  $filters
     */
    public function paginateForKey(int $userId, int $apiKeyId, array $filters): LengthAwarePaginator
    {
        return $this->paginate($userId, array_merge($filters, ['api_key_id' => $apiKeyId]));
    }

    /**
     * @param  Builder<ApiCallLog>  $query
     * @param  array<string, mixed>  $filters
     */
    private function applyFilters(Builder $query, array $filters): void
    {
        $apiKeyId = (int) ($filters['api_key_id'] ?? 0);
        if ($apiKeyId > 0) {
            $query->where('api_key_id', $apiKeyId);
        }

        $method = strtoupper(trim((string) ($filters['method'] ?? '')));
        if ($method !== '') {
            $query->where('method', $method);
        }

        $status = trim((string) ($filters['status'] ?? ''));
        if ($status !== '' && is_numeric($status)) {
            $query->where('status', (int) $status);
        }

        $path = trim((string) ($filters['path'] ?? ''));
        if ($path !== '') {
            // 只做前缀匹配：调用方通常按接口路径过滤，通配符会让用户以为支持正则。
            $query->where('path', 'like', $path.'%');
        }
    }

    /**
     * @param  array<string, mixed>  $filters
     */
    private function pageSize(array $filters): int
    {
        return Pagination::clamp((int) ($filters['page_size'] ?? 20));
    }

    /**
     * @param  array<string, mixed>  $filters
     */
    private function emptyPaginator(array $filters): LengthAwarePaginator
    {
        $page = max(1, (int) ($filters['page'] ?? 1));
        $perPage = $this->pageSize($filters);

        return new Paginator([], 0, $perPage, $page);
    }
}
