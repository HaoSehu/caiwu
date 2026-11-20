<?php

declare(strict_types=1);

namespace App\Http\Requests\Open\V1;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;
use App\Http\Requests\Concerns\HasDateRangeFilter;

/**
 * 开放 API 短信记录查询。
 *
 * 复用客户端 Request 基类（分页/日期规则一致），不复用控制台 Request：
 * 后者带 status_scope 等网页专用语义，第三方不需要。
 */
class ListSmsMessagesRequest extends ClientFormRequest
{
    use HasDateRangeFilter;

    public function rules(): array
    {
        return [
            'status' => ['nullable', 'string', 'max:16'],
            'message_id' => ['nullable', 'string', 'max:24'],
            ...$this->dateRangeRules(),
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
        return array_filter($this->safe()->only([
            'status',
            'message_id',
            'start_date',
            'end_date',
            'page',
            'page_size',
        ]), static fn (mixed $value): bool => $value !== null && $value !== '');
    }
}
