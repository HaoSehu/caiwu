<?php

declare(strict_types=1);

namespace App\Http\Requests\Client\V2\ApiKey;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;
use App\Http\Requests\Concerns\HasDateRangeFilter;

/**
 * 查询单个密钥的开放 API 调用记录。
 *
 * 密钥归属由路由参数携带，不接受请求体里的 api_key_id——否则就成了「查别人的密钥」入口。
 */
class ListApiCallLogsRequest extends ClientFormRequest
{
    use HasDateRangeFilter;

    public function rules(): array
    {
        return [
            'method' => ['sometimes', 'string', 'in:GET,POST,PUT,PATCH,DELETE'],
            'path' => ['sometimes', 'string', 'max:120'],
            'status' => ['sometimes', 'integer', 'between:100,599'],
            ...$this->dateRangeRules(),
            ...$this->paginationRules(),
            'pageSize' => ['prohibited'],
            'per_page' => ['prohibited'],
            'api_key_id' => ['prohibited'],
        ];
    }

    /**
     * @return array<string, mixed>
     */
    public function filters(): array
    {
        return $this->safe()->only([
            'method',
            'path',
            'status',
            'start_date',
            'end_date',
            'page',
            'page_size',
        ]);
    }
}
