<?php

declare(strict_types=1);

namespace App\Http\Requests\Client\V2\ApiKey;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;
use Illuminate\Validation\Rule;

/**
 * 创建 API 密钥。
 *
 * 控制台不直接勾选 scope，而是选「只读 / 读写」两档模板，由后端展开为具体集合——
 * 模板只在一处定义，避免前端与后端各存一份白名单后漂移。
 */
class StoreApiKeyRequest extends ClientFormRequest
{
    public const MODE_READ = 'read';

    public const MODE_READWRITE = 'readwrite';

    /**
     * 权限模板：mode => scope 列表（目录见 config/open_api.scopes）。
     *
     * 读写档包含只读档的全部 scope：调用方通常先查后改，缺失读权限会让操作链路断裂。
     *
     * @var array<string, list<string>>
     */
    public const SCOPES_BY_MODE = [
        self::MODE_READ => ['service:read', 'network:read', 'billing:read', 'sms:read', 'key:read'],
        self::MODE_READWRITE => [
            'service:read',
            'service:operate',
            'network:read',
            'network:write',
            'billing:read',
            'sms:read',
            'sms:send',
            'key:read',
        ],
    ];

    public function rules(): array
    {
        return [
            'name' => ['required', 'string', 'min:1', 'max:50'],
            'mode' => ['required', 'string', Rule::in(array_keys(self::SCOPES_BY_MODE))],
            'allowed_ips' => ['nullable', 'string', 'max:2000'],
            'rate_limit_per_minute' => ['sometimes', 'integer', 'min:1', 'max:600'],
            'expires_at' => ['nullable', 'date'],
        ];
    }

    /**
     * 转换为 ApiKeyService 需要的创建载荷（mode 已展开为 scopes）。
     *
     * @return array<string, mixed>
     */
    public function payload(): array
    {
        $validated = $this->validated();
        $mode = (string) ($validated['mode'] ?? self::MODE_READ);

        $payload = [
            'name' => $validated['name'] ?? '',
            'scopes' => self::SCOPES_BY_MODE[$mode] ?? self::SCOPES_BY_MODE[self::MODE_READ],
        ];

        foreach (['allowed_ips', 'rate_limit_per_minute', 'expires_at'] as $key) {
            if (array_key_exists($key, $validated)) {
                $payload[$key] = $validated[$key];
            }
        }

        return $payload;
    }
}
