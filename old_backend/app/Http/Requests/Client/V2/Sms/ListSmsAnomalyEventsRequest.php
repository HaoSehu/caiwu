<?php

declare(strict_types=1);

namespace App\Http\Requests\Client\V2\Sms;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;
use App\Http\Requests\Concerns\HasDateRangeFilter;

/**
 * 智能检查触发记录筛选。
 *
 * status 枚举：triggered 已触发 / suppressed 观察期内抑制 / alerted 已通知 /
 * no_channel 无可用通知渠道。
 */
class ListSmsAnomalyEventsRequest extends ClientFormRequest
{
    use HasDateRangeFilter;

    public function rules(): array
    {
        return [
            'rule_code' => ['sometimes', 'string', 'max:32'],
            'status' => ['sometimes', 'string', 'in:triggered,suppressed,alerted,no_channel'],
            ...$this->dateRangeRules(),
            ...$this->paginationRules(),
            'pageSize' => ['prohibited'],
            'per_page' => ['prohibited'],
        ];
    }

    /**
     * @return array<string, mixed>
     */
    public function filters(): array
    {
        return $this->safe()->only(['rule_code', 'status', 'start_date', 'end_date']);
    }
}
