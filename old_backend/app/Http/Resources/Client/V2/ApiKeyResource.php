<?php

declare(strict_types=1);

namespace App\Http\Resources\Client\V2;

use App\Models\ApiKey;
use Illuminate\Http\Request;
use Illuminate\Http\Resources\Json\JsonResource;

/**
 * 控制台 API 密钥列表项。
 *
 * 白名单字段：只暴露用户可读元信息与末 4 位提示。
 * secret_ciphertext（属性访问即明文）与一次性 secret 绝不出现在这里——
 * 明文只允许由 ApiKeyCreatedResource 在创建响应里下发一次。
 *
 * resource 有两种形态：直接传 ApiKey 模型，或传 ApiKeyService::createForUser()
 * 的 ['api_key' => ApiKey, 'secret' => string]，由 apiKey() 统一归一。
 */
class ApiKeyResource extends JsonResource
{
    /**
     * @return array<string, mixed>
     */
    public function toArray(Request $request): array
    {
        $apiKey = $this->apiKey();

        if (! $apiKey instanceof ApiKey) {
            return [];
        }

        return [
            'id' => (int) $apiKey->id,
            'name' => (string) $apiKey->name,
            'api_id' => (string) $apiKey->api_id,
            'secret_hint' => (string) $apiKey->secret_hint,
            'scopes' => array_values(array_map(
                static fn (mixed $scope): string => (string) $scope,
                (array) ($apiKey->scopes ?? [])
            )),
            // 保留原始换行文本：控制台按行展示，编辑时原样回填，避免前端再拼接一次分隔符。
            'allowed_ips' => $apiKey->allowed_ips !== null ? (string) $apiKey->allowed_ips : null,
            'rate_limit_per_minute' => (int) $apiKey->rate_limit_per_minute,
            'expires_at' => $apiKey->expires_at?->format('Y-m-d H:i:s'),
            'last_used_at' => $apiKey->last_used_at?->format('Y-m-d H:i:s'),
            'last_used_ip' => (string) ($apiKey->last_used_ip ?? ''),
            'disabled_at' => $apiKey->disabled_at?->format('Y-m-d H:i:s'),
            'created_at' => $apiKey->created_at?->format('Y-m-d H:i:s'),
        ];
    }

    /**
     * 同时接受「直接传模型」与「创建响应的 api_key + secret 数组」两种资源形态，
     * 供 ApiKeyCreatedResource 复用同一份字段白名单。
     */
    protected function apiKey(): ?ApiKey
    {
        if ($this->resource instanceof ApiKey) {
            return $this->resource;
        }

        $apiKey = is_array($this->resource) ? ($this->resource['api_key'] ?? null) : null;

        return $apiKey instanceof ApiKey ? $apiKey : null;
    }
}
