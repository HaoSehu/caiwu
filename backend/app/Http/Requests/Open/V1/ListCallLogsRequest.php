<?php

declare(strict_types=1);

namespace App\Http\Requests\Open\V1;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;

/**
 * 开放 API 调用记录过滤（只允许查当前密钥自身的记录，密钥范围由控制器按 user_id 收敛）。
 */
class ListCallLogsRequest extends ClientFormRequest
{
    public function rules(): array
    {
        return [
            'method' => ['nullable', 'string', 'max:8'],
            'status' => ['nullable', 'integer'],
            'path' => ['nullable', 'string', 'max:120'],
            'start_date' => ['sometimes', 'date_format:Y-m-d'],
            'end_date' => ['sometimes', 'date_format:Y-m-d'],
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
        return array_filter([
            'method' => $this->input('method'),
            'status' => $this->input('status'),
            'path' => $this->input('path'),
            'start_date' => $this->input('start_date'),
            'end_date' => $this->input('end_date'),
            'page' => max(1, (int) $this->integer('page', 1)),
            'page_size' => $this->perPage(20),
        ], static fn (mixed $value): bool => $value !== null && $value !== '');
    }
}
