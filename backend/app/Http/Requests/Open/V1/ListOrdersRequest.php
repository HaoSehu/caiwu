<?php

declare(strict_types=1);

namespace App\Http\Requests\Open\V1;

use App\Constants\OrderType;
use App\Http\Requests\Client\V2\Common\ClientFormRequest;
use App\Http\Requests\Concerns\HasDateRangeFilter;
use Illuminate\Validation\Rule;

/**
 * 开放 API 订单列表过滤（字段与 ClientOrderQueryService::paginate() 一致）。
 */
class ListOrdersRequest extends ClientFormRequest
{
    use HasDateRangeFilter;

    public function rules(): array
    {
        return [
            'status' => ['nullable', 'integer'],
            'type' => ['nullable', 'string', Rule::in(OrderType::values())],
            'keyword' => ['nullable', 'string', 'max:80'],
            ...$this->dateRangeRules(),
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
