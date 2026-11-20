<?php

declare(strict_types=1);

namespace App\Http\Requests\Admin\V2\Sms;

use App\Http\Requests\Admin\V2\Common\AdminFormRequest;
use App\Http\Requests\Concerns\HasDateRangeFilter;
use Illuminate\Validation\Rule;

/**
 * 全局发送监控总览 / 趋势。
 */
class SmsMonitorOverviewRequest extends AdminFormRequest
{
    use HasDateRangeFilter;

    public function rules(): array
    {
        return [
            'granularity' => ['sometimes', 'string', Rule::in(['day', 'hour'])],
            ...$this->dateRangeRules(),
            'page' => ['prohibited'],
            'page_size' => ['prohibited'],
        ];
    }

    /**
     * @return array<string, mixed>
     */
    public function filters(): array
    {
        return $this->safe()->only(['granularity', 'start_date', 'end_date']);
    }
}
