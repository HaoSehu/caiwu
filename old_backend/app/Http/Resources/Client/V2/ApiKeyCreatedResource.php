<?php

declare(strict_types=1);

namespace App\Http\Resources\Client\V2;

use Illuminate\Http\Request;

/**
 * API 密钥创建响应。
 *
 * 在列表字段基础上追加一次性明文 secret，并用 secret_once / secret_notice 明示
 * 「仅此一次」——服务端不保存明文、不提供二次下发，丢失只能删除重建。
 * 资源形态为 ApiKeyService::createForUser() 的返回值：['api_key' => ApiKey, 'secret' => string]。
 */
class ApiKeyCreatedResource extends ApiKeyResource
{
    /**
     * @return array<string, mixed>
     */
    public function toArray(Request $request): array
    {
        $payload = is_array($this->resource) ? $this->resource : [];

        return array_merge(parent::toArray($request), [
            'secret' => (string) ($payload['secret'] ?? ''),
            'secret_once' => true,
            'secret_notice' => 'API Key 仅在此处显示一次，请立即保存；关闭后无法再次查看，丢失只能删除重建。',
        ]);
    }
}
