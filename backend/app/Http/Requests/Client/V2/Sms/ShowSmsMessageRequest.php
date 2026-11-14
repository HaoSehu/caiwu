<?php

declare(strict_types=1);

namespace App\Http\Requests\Client\V2\Sms;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;

/**
 * 发送记录详情 / 号码明细查询。
 *
 * 详情与明细共用：明细只需要 status / reason_code 两个筛选维度，
 * 详情忽略它们即可，不必为此多建一个 Request 类。
 */
class ShowSmsMessageRequest extends ClientFormRequest
{
    public function rules(): array
    {
        return [
            'status' => ['sometimes', 'string', 'max:16'],
            'reason_code' => ['sometimes', 'string', 'max:48'],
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
        return $this->safe()->only(['status', 'reason_code']);
    }
}
