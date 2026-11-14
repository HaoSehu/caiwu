<?php

declare(strict_types=1);

namespace App\Http\Requests\Open\V1;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;

/**
 * 开放 API 重置实例密码。
 *
 * 与控制台同口径要求 password_confirmation；开放 API 的请求体不进 api_call_logs，
 * activity_logs 侧由 AuditParamRedactor 剔除 password 族键，明文不会落库。
 */
class PasswordResetRequest extends ClientFormRequest
{
    public function rules(): array
    {
        return [
            'password' => ['required', 'string', 'min:8', 'max:100', 'confirmed'],
        ];
    }
}
