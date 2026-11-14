<?php

declare(strict_types=1);

namespace App\Http\Requests\Client\V2\Sms;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;

/**
 * 创建短信签名。
 *
 * name 的 max:64 只是防脏数据；真正的长度校验（归一化后 2–20 字）在服务层，
 * 因为「归一化」要先去【】〖〗与空白，只有服务层知道那个规则。
 */
class StoreSmsSignatureRequest extends ClientFormRequest
{
    public function rules(): array
    {
        return [
            'name' => ['required', 'string', 'max:64'],
            'remark' => ['nullable', 'string', 'max:255'],
            'submit_now' => ['sometimes', 'boolean'],
            'pageSize' => ['prohibited'],
            'per_page' => ['prohibited'],
        ];
    }

    /**
     * @return array<string, mixed>
     */
    public function payload(): array
    {
        $validated = $this->validated();

        return [
            'name' => (string) $validated['name'],
            'remark' => (string) ($validated['remark'] ?? ''),
            'submit_now' => (bool) ($validated['submit_now'] ?? false),
        ];
    }
}
