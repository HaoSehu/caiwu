<?php

declare(strict_types=1);

namespace App\Http\Requests\Open\V1;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;

/**
 * 开放 API 电源操作：动作集合与控制台完全一致，不多不少。
 */
class PowerActionRequest extends ClientFormRequest
{
    public function rules(): array
    {
        return [
            'action' => ['required', 'string', 'in:on,off,reboot,hard_off,hard_reboot'],
        ];
    }
}
