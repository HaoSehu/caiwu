<?php

declare(strict_types=1);

namespace App\Http\Requests\Open\V1;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;

/**
 * 开放 API 新建安全组规则。
 */
class CreateSecurityRuleRequest extends ClientFormRequest
{
    public function rules(): array
    {
        return [
            'direction' => ['required', 'string', 'max:20'],
            'protocol' => ['required', 'string', 'max:50'],
            'port' => ['required', 'string', 'max:100'],
            'ip' => ['required', 'string', 'max:100'],
            'description' => ['nullable', 'string', 'max:255'],
        ];
    }
}
