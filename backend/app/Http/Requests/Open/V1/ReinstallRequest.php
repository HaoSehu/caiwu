<?php

declare(strict_types=1);

namespace App\Http\Requests\Open\V1;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;

/**
 * 开放 API 重装系统：os_id 必须来自 reinstallations/options 的返回。
 */
class ReinstallRequest extends ClientFormRequest
{
    public function rules(): array
    {
        return [
            'os_id' => ['required', 'string', 'max:50'],
        ];
    }
}
