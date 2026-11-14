<?php

declare(strict_types=1);

namespace App\Http\Requests\Client\V2\ApiKey;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;
use Illuminate\Validation\Rule;

/**
 * 更新 API 密钥可编辑字段。
 *
 * 全部字段都是 sometimes：未提交的键不会被写回（尤其是 allowed_ips——
 * 「不传」与「传空串清空白名单」是两种语义，由 ApiKeyService 按 array_key_exists 区分）。
 */
class UpdateApiKeyRequest extends ClientFormRequest
{
    public function rules(): array
    {
        return [
            'name' => ['sometimes', 'required', 'string', 'min:1', 'max:50'],
            'mode' => ['sometimes', 'required', 'string', Rule::in(array_keys(StoreApiKeyRequest::SCOPES_BY_MODE))],
            'allowed_ips' => ['sometimes', 'nullable', 'string', 'max:2000'],
            'rate_limit_per_minute' => ['sometimes', 'integer', 'min:1', 'max:600'],
            'expires_at' => ['sometimes', 'nullable', 'date'],
        ];
    }

    /**
     * 转换为 ApiKeyService 需要的更新载荷（mode 展开为 scopes）。
     *
     * @return array<string, mixed>
     */
    public function payload(): array
    {
        $payload = $this->validated();

        if (array_key_exists('mode', $payload)) {
            $mode = (string) $payload['mode'];
            unset($payload['mode']);

            $payload['scopes'] = StoreApiKeyRequest::SCOPES_BY_MODE[$mode]
                ?? StoreApiKeyRequest::SCOPES_BY_MODE[StoreApiKeyRequest::MODE_READ];
        }

        return $payload;
    }
}
