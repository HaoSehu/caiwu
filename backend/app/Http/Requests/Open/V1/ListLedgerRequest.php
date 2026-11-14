<?php

declare(strict_types=1);

namespace App\Http\Requests\Open\V1;

use App\Constants\FinanceLedgerEventType;
use App\Http\Requests\Client\V2\Common\ClientFormRequest;
use App\Http\Requests\Concerns\HasDateRangeFilter;
use Illuminate\Validation\Rule;

/**
 * 开放 API 余额流水过滤（字段与 ClientLedgerV2QueryService::paginate() 一致）。
 */
class ListLedgerRequest extends ClientFormRequest
{
    use HasDateRangeFilter;

    public function rules(): array
    {
        return [
            'tab' => ['sometimes', Rule::in(['all', 'invoices', 'balance', 'recharge', 'adjustment'])],
            'event_type' => ['sometimes', Rule::in(FinanceLedgerEventType::allowedFilterValues())],
            'direction' => ['sometimes', Rule::in([FinanceLedgerEventType::DIRECTION_IN, FinanceLedgerEventType::DIRECTION_OUT])],
            'status' => ['sometimes', 'integer'],
            'service_id' => ['sometimes', 'integer', 'min:1'],
            'invoice_no' => ['sometimes', 'string', 'max:50'],
            'payment_no' => ['sometimes', 'string', 'max:50'],
            'start_date' => ['sometimes', 'date_format:Y-m-d'],
            'end_date' => ['sometimes', 'date_format:Y-m-d'],
            'date_range' => ['prohibited'],
            ...$this->paginationRules(),
            'per_page' => ['prohibited'],
            'pageSize' => ['prohibited'],
        ];
    }

    public function pageNumber(): int
    {
        return max(1, (int) $this->integer('page', 1));
    }
}
