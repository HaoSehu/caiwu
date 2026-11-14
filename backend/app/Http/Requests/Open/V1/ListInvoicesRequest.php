<?php

declare(strict_types=1);

namespace App\Http\Requests\Open\V1;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;

/**
 * 开放 API 账单列表过滤（字段与 InvoiceV2QueryService::paginateClientInvoices() 一致）。
 *
 * type 允许多值逗号分隔，沿用用户端口径；错误文案保持简体中文并由 42200 统一出口。
 */
class ListInvoicesRequest extends ClientFormRequest
{
    protected function prepareForValidation(): void
    {
        $status = $this->input('status');
        if ($status !== null && $status !== '' && is_numeric($status)) {
            $this->merge(['status' => (int) $status]);
        }
    }

    public function rules(): array
    {
        return [
            'status' => ['sometimes', 'integer'],
            'type' => ['sometimes', 'string', 'max:200'],
            'keyword' => ['sometimes', 'string', 'max:80'],
            'start_date' => ['sometimes', 'date_format:Y-m-d'],
            'end_date' => ['sometimes', 'date_format:Y-m-d'],
            'date_range' => ['prohibited'],
            ...$this->paginationRules(),
            'pageSize' => ['prohibited'],
            'per_page' => ['prohibited'],
        ];
    }

    public function pageNumber(): int
    {
        return max(1, (int) $this->integer('page', 1));
    }
}
