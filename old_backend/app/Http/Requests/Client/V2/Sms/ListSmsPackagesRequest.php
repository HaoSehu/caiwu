<?php

declare(strict_types=1);

namespace App\Http\Requests\Client\V2\Sms;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;
use Illuminate\Validation\Rule;

/**
 * 我的资源包筛选。
 *
 * 不按「有效/过期」分两个接口：「有效」需要同时判 status 与 expires_at，
 * 与概览共用同一套判据（SmsPackageService::summaryForUser），
 * 分接口会让两处口径漂移。
 */
class ListSmsPackagesRequest extends ClientFormRequest
{
    public function rules(): array
    {
        return [
            'status' => ['sometimes', 'string', Rule::in(['active', 'expired', 'depleted'])],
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
        return $this->safe()->only(['status']);
    }
}
