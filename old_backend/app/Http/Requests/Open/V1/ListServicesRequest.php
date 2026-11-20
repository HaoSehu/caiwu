<?php

declare(strict_types=1);

namespace App\Http\Requests\Open\V1;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;

/**
 * 开放 API 实例列表过滤。
 *
 * 有意不复用控制台的 IndexRequest：后者带 status_scope / quick_filter 等网页专用语义，
 * 且 page_size 上限被收紧到 50；第三方不需要这些，公开契约只保留最小可解释集合。
 * 字段与 ServiceOverviewService::paginateForUser() 实际消费的过滤键一致。
 */
class ListServicesRequest extends ClientFormRequest
{
    public function rules(): array
    {
        return [
            'keyword' => ['nullable', 'string', 'max:100'],
            'status' => ['nullable', 'integer'],
            'catalog_type' => ['nullable', 'string', 'max:50'],
            ...$this->paginationRules(),
            'per_page' => ['prohibited'],
            'pageSize' => ['prohibited'],
        ];
    }

    /**
     * @return array<string, mixed>
     */
    public function filters(): array
    {
        $validated = $this->validated();

        return array_filter([
            'keyword' => $validated['keyword'] ?? null,
            'status' => $validated['status'] ?? null,
            'catalog_type' => $validated['catalog_type'] ?? null,
            'page' => $this->pageNumber(),
            'page_size' => $this->perPage(12),
        ], static fn (mixed $value): bool => $value !== null);
    }

    public function pageNumber(): int
    {
        return max(1, (int) $this->integer('page', 1));
    }
}
