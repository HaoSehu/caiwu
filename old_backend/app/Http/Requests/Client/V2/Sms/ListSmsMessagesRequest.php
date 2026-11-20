<?php

declare(strict_types=1);

namespace App\Http\Requests\Client\V2\Sms;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;
use App\Http\Requests\Concerns\HasDateRangeFilter;
use Illuminate\Validation\Rule;

/**
 * 发送记录分页查询。
 *
 * recipient 只做精确匹配（服务层转 HMAC 等值），不接受模糊前缀：
 * 模糊搜索手机号等于把全量号码变成可拖库的检索面。
 */
class ListSmsMessagesRequest extends ClientFormRequest
{
    use HasDateRangeFilter;

    public function rules(): array
    {
        return [
            'status' => ['sometimes', 'string', Rule::in(['pending', 'partial', 'success', 'failed', 'blocked', 'unknown'])],
            'signature_id' => ['sometimes', 'integer', 'min:1'],
            'message_id' => ['sometimes', 'string', 'max:24'],
            'recipient' => ['sometimes', 'string', 'max:32'],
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
        return $this->safe()->only([
            'status',
            'signature_id',
            'message_id',
            'recipient',
            'start_date',
            'end_date',
        ]);
    }
}
