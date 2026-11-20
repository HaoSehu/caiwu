<?php

declare(strict_types=1);

namespace App\Http\Requests\Open\V1;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;

/**
 * 开放 API 新建端口转发。
 */
class CreateNatForwardingRequest extends ClientFormRequest
{
    public function rules(): array
    {
        return [
            'name' => ['required', 'string', 'max:255'],
            'ext_port' => ['nullable', 'integer', 'between:1,65535'],
            'int_port' => ['required', 'integer', 'between:1,65535'],
            'protocol' => ['required', 'string', 'in:1,2,3'],
        ];
    }
}
