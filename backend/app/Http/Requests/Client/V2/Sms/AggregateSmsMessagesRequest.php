<?php

declare(strict_types=1);

namespace App\Http\Requests\Client\V2\Sms;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;
use App\Http\Requests\Concerns\HasDateRangeFilter;
use Illuminate\Validation\Rule;

/**
 * 发送数据按维度聚合（状态 / 签名 / 天 / 小时）。
 *
 * 只允许这四种维度：接受任意 group_by 会把聚合接口变成慢查询入口。
 * 本接口不分页（聚合结果行数天然有限）。
 */
class AggregateSmsMessagesRequest extends ClientFormRequest
{
    use HasDateRangeFilter;

    public function rules(): array
    {
        return [
            'group_by' => ['sometimes', 'string', Rule::in(['status', 'signature', 'day', 'hour'])],
            ...$this->dateRangeRules(),
            'page' => ['prohibited'],
            'page_size' => ['prohibited'],
            'pageSize' => ['prohibited'],
            'per_page' => ['prohibited'],
        ];
    }

    /**
     * @return array<string, mixed>
     */
    public function filters(): array
    {
        return $this->safe()->only(['group_by', 'start_date', 'end_date']);
    }
}
