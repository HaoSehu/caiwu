<?php

declare(strict_types=1);

namespace App\Models;

use App\Casts\EncryptedApiSecret;
use Illuminate\Database\Eloquent\Model;
use Illuminate\Database\Eloquent\Relations\BelongsTo;
use Illuminate\Support\Carbon;

/**
 * 用户开放 API 密钥。
 *
 * secret_ciphertext 经 EncryptedApiSecret cast 后，属性访问得到的是明文；
 * 该列同时列在 $hidden 里，任何 JSON 序列化都不会带出，Resource 也一律用白名单字段。
 * 判定顺序由中间件统一控制，模型只提供单点判据，不在此处拼装错误响应。
 *
 * @property int $id
 * @property int $user_id
 * @property string $name
 * @property string $api_id
 * @property string $secret_ciphertext
 * @property string $secret_hint
 * @property array<int, string>|null $scopes
 * @property string|null $allowed_ips
 * @property int $rate_limit_per_minute
 * @property Carbon|null $expires_at
 * @property Carbon|null $last_used_at
 * @property string|null $last_used_ip
 * @property Carbon|null $disabled_at
 * @property Carbon|null $created_at
 * @property Carbon|null $updated_at
 * @property-read User|null $user
 */
class ApiKey extends Model
{
    protected $fillable = [
        'user_id',
        'name',
        'api_id',
        'secret_ciphertext',
        'secret_hint',
        'scopes',
        'allowed_ips',
        'rate_limit_per_minute',
        'expires_at',
    ];

    protected $hidden = [
        'secret_ciphertext',
    ];

    /**
     * @return array<string, mixed>
     */
    protected function casts(): array
    {
        return [
            'user_id' => 'integer',
            'secret_ciphertext' => EncryptedApiSecret::class,
            'scopes' => 'array',
            'rate_limit_per_minute' => 'integer',
            'expires_at' => 'datetime',
            'last_used_at' => 'datetime',
            'disabled_at' => 'datetime',
        ];
    }

    public function user(): BelongsTo
    {
        return $this->belongsTo(User::class, 'user_id');
    }

    /**
     * 密钥当前是否可被用于调用（未禁用、未过期）。
     *
     * 归属用户的状态与此无关：用户禁用由中间件按 EnsureClientAuthenticated 的口径单独判定，
     * 避免模型层为一个纯内存判据去触发关联查询。
     */
    public function isUsable(): bool
    {
        return $this->disabled_at === null && ! $this->isExpired();
    }

    public function isExpired(): bool
    {
        $expiresAt = $this->expires_at;

        return $expiresAt !== null && $expiresAt->isPast();
    }

    /**
     * 是否允许来自该 IP 的调用。
     *
     * allowed_ips 为空（含纯空白）表示不限制；支持换行与逗号混合分隔，
     * 每项可以是纯 IPv4/IPv6 地址或 CIDR（如 10.0.0.0/8、2001:db8::/32）。
     */
    public function allowsIp(string $ip): bool
    {
        $whitelist = $this->allowedIpList();
        if ($whitelist === []) {
            return true;
        }

        $trimmed = trim($ip);
        if ($trimmed === '') {
            return false;
        }

        foreach ($whitelist as $entry) {
            if ($this->ipMatches($trimmed, $entry)) {
                return true;
            }
        }

        return false;
    }

    /**
     * 是否授予了指定 scope。
     *
     * scope 目录见 config open_api.scopes；这里只做精确匹配，不做层级继承
     * （service:operate 不会自动包含 service:read，创建时由控制台按模板展开）。
     */
    public function hasScope(string $scope): bool
    {
        $scopes = $this->scopes;

        if (! is_array($scopes)) {
            return false;
        }

        foreach ($scopes as $granted) {
            if ((string) $granted === $scope) {
                return true;
            }
        }

        return false;
    }

    /**
     * @return list<string>
     */
    public function allowedIpList(): array
    {
        $raw = trim((string) ($this->allowed_ips ?? ''));
        if ($raw === '') {
            return [];
        }

        $parts = preg_split('/[\s,]+/', $raw) ?: [];

        return array_values(array_filter(
            array_map('trim', $parts),
            static fn (string $item): bool => $item !== '',
        ));
    }

    private function ipMatches(string $ip, string $entry): bool
    {
        if (! str_contains($entry, '/')) {
            // 纯地址：按二进制比较，避免 IPv6 大小写与压缩写法（::1 与 0:0:0:0:0:0:0:1）不一致。
            $left = @inet_pton($ip);
            $right = @inet_pton($entry);

            return $left !== false && $right !== false && $left === $right;
        }

        [$network, $prefix] = explode('/', $entry, 2);
        $network = trim($network);
        $prefixLength = trim($prefix);

        if ($network === '' || ! ctype_digit($prefixLength)) {
            return false;
        }

        $ipBinary = @inet_pton($ip);
        $networkBinary = @inet_pton($network);

        if ($ipBinary === false || $networkBinary === false) {
            return false;
        }

        // 只比较同族地址：inet_pton 对 IPv4 返回 4 字节、IPv6 返回 16 字节。
        if (strlen($ipBinary) !== strlen($networkBinary)) {
            return false;
        }

        $bits = (int) $prefixLength;
        $totalBits = strlen($ipBinary) * 8;

        if ($bits < 0 || $bits > $totalBits) {
            return false;
        }

        $fullBytes = intdiv($bits, 8);
        $remainingBits = $bits % 8;

        if ($fullBytes > 0 && substr($ipBinary, 0, $fullBytes) !== substr($networkBinary, 0, $fullBytes)) {
            return false;
        }

        if ($remainingBits === 0) {
            return true;
        }

        $mask = (0xFF << (8 - $remainingBits)) & 0xFF;

        return (ord($ipBinary[$fullBytes]) & $mask) === (ord($networkBinary[$fullBytes]) & $mask);
    }
}
