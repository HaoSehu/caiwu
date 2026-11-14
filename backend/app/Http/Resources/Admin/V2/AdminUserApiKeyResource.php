<?php

declare(strict_types=1);

namespace App\Http\Resources\Admin\V2;

use App\Models\ApiKey;
use Illuminate\Http\Request;
use Illuminate\Http\Resources\Json\JsonResource;

/**
 * 管理端用户 API 密钥列表项（只读，供风控与客服排查）。
 *
 * 与用户端 ApiKeyResource 的差别：额外带 user_id 便于按用户聚合；
 * 依旧不输出 secret_ciphertext / 明文——管理端也不具备二次查看密钥的能力。
 *
 * @property ApiKey $resource
 */
class AdminUserApiKeyResource extends JsonResource
{
    /**
     * @return array<string, mixed>
     */
    public function toArray(Request $request): array
    {
        $apiKey = $this->resource;

        return [
            'id' => (int) $apiKey->id,
            'user_id' => (int) $apiKey->user_id,
            'name' => (string) $apiKey->name,
            'api_id' => (string) $apiKey->api_id,
            'secret_hint' => (string) $apiKey->secret_hint,
            'scopes' => array_values(array_map(
                static fn (mixed $scope): string => (string) $scope,
                (array) ($apiKey->scopes ?? [])
            )),
            'allowed_ips' => $apiKey->allowed_ips !== null ? (string) $apiKey->allowed_ips : null,
            'rate_limit_per_minute' => (int) $apiKey->rate_limit_per_minute,
            'expires_at' => $apiKey->expires_at?->format('Y-m-d H:i:s'),
            'last_used_at' => $apiKey->last_used_at?->format('Y-m-d H:i:s'),
            'last_used_ip' => (string) ($apiKey->last_used_ip ?? ''),
            'disabled_at' => $apiKey->disabled_at?->format('Y-m-d H:i:s'),
            'created_at' => $apiKey->created_at?->format('Y-m-d H:i:s'),
        ];
    }
}
